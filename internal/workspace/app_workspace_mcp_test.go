package workspace

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	mcptools "github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/config"
)

// httpMCPServer starts an in-process MCP server over streamable HTTP that
// offers one tool.
func httpMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "editor-srv"}, nil)
	mcp.AddTool(
		server,
		&mcp.Tool{Name: "ping", Description: "test tool"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
		},
	)
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(srv.Close)
	return srv
}

func attachAndWait(t *testing.T, ws *AppWorkspace, servers map[string]config.MCPConfig) {
	t.Helper()
	ch, err := ws.AttachMCP(t.Context(), servers)
	require.NoError(t, err)
	requireSettled(t, ch)
}

func requireSettled(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("MCP attempt did not settle")
	}
}

func TestCredentialReloadReconcilesMCP(t *testing.T) {
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "false")
	store := newTestConfigStore(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(config.GlobalConfig()), 0o700))
	writeProvider := func(endpoint string) {
		t.Helper()
		body := fmt.Sprintf(`{"providers":{"relay":{"base_url":%q,"models":[{"id":"manual"}]}}}`, endpoint)
		require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(body), 0o600))
	}
	writeMCP := func(endpoint string) {
		t.Helper()
		body := fmt.Sprintf(`{"mcp":{"docs":{"type":"http","url":%q}}}`, endpoint)
		require.NoError(t, os.WriteFile(filepath.Join(store.WorkingDir(), "angela.json"), []byte(body), 0o600))
	}
	var firstHits, secondHits atomic.Int64
	first, second := countingMCPServer(t, &firstHits), countingMCPServer(t, &secondHits)
	writeProvider("https://original.example.test")
	writeMCP(first.URL)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	a := app.NewForTest(t.Context())
	defer a.ShutdownForTest()
	a.SetConfigForTest(store)
	ws := NewAppWorkspace(a, store)
	clients := a.MCPClients
	defer clients.Close(t.Context())
	clients.Initialize(t.Context(), store)
	checkTool := func(url string, hits *atomic.Int64) {
		t.Helper()
		require.Eventually(t, func() bool {
			info := ws.MCPGetStates()["docs"]
			return info.State == mcptools.StateConnected && info.Config.URL == url
		}, 5*time.Second, 10*time.Millisecond)
		before := hits.Load()
		result, err := clients.RunTool(t.Context(), store, "docs", "ping", `{}`)
		require.NoError(t, err)
		require.Equal(t, "pong", result.Content)
		require.Greater(t, hits.Load(), before)
	}
	checkTool(first.URL, &firstHits)

	provider := catwalk.Provider{ID: "relay", Type: catwalk.TypeOpenAICompat}
	dest, err := ws.Config().GlobalProviderDestination(provider, "https://original.example.test")
	require.NoError(t, err)
	writeProvider("https://changed.example.test")
	writeMCP(second.URL)
	err = ws.SetProviderAPIKey(config.ScopeGlobal, "relay", config.APIKeyUpdate{Key: "fixture", Destination: dest})
	require.ErrorIs(t, err, config.ErrProviderVerificationRequired)
	checkTool(first.URL, &firstHits)
	require.NoError(t, ws.ReloadFromDisk(t.Context()))
	checkTool(second.URL, &secondHits)

	writeMCP(first.URL)
	require.NoError(t, ws.SetProviderAPIKey(config.ScopeGlobal, "relay", "fixture"))
	checkTool(first.URL, &firstHits)

	writeMCP(second.URL)
	_, err = ws.CreateCustomProvider(config.CustomProviderUpdate{
		Name: "Local", BaseURL: "https://local.example.test", ModelID: "manual",
		Destination: config.ProviderDestination{ID: "local", Type: catwalk.TypeOpenAICompat, BaseURL: "https://local.example.test"},
	})
	require.NoError(t, err)
	checkTool(second.URL, &secondHits)
}

func TestAppWorkspace_MCPClientSet(t *testing.T) {
	t.Parallel()

	const name = "workspace-docs"
	resource := &mcp.Resource{Name: "guide", URI: "docs://guide"}
	server := mcp.NewServer(&mcp.Implementation{Name: name}, nil)
	server.AddResource(resource, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{}, nil
	})
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer srv.Close()
	store := config.NewTestStore(&config.Config{MCP: config.MCPs{name: {Type: config.MCPHttp, URL: srv.URL}}})
	clients := mcptools.NewClientSet()
	defer clients.Close(t.Context())
	ws := NewAppWorkspace(&app.App{MCPClients: clients}, store)

	// Only this app's gate is armed. An unarmed set would return nil.
	clients.ArmInit()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, ws.MCPWaitForInit(canceled), context.Canceled)

	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	clients.Initialize(ctx, store)
	require.NoError(t, ws.MCPWaitForInit(ctx))
	clients.RefreshResources(ctx, name)
	resources := maps.Collect(ws.MCPListResources())
	require.Len(t, resources[name], 1)
	require.Equal(t, resource.URI, resources[name][0].URI)
}

// NOTE: Not parallel, because newTestConfigStore calls t.Setenv.
func TestAppWorkspace_AttachMCP_ConnectsAnHTTPServer(t *testing.T) {
	const name = "editor-docs"
	store := newTestConfigStore(t)
	ws := NewAppWorkspace(&app.App{MCPClients: mcptools.NewClientSet()}, store)

	srv := httpMCPServer(t)
	t.Cleanup(func() { _ = ws.MCPDisable(name) })
	attachAndWait(t, ws, map[string]config.MCPConfig{
		name: {Type: config.MCPHttp, URL: srv.URL},
	})

	info, ok := ws.MCPGetStates()[name]
	require.True(t, ok)
	require.Equal(t, mcptools.StateConnected, info.State, "error: %v", info.Error)
	require.Equal(t, 1, info.Counts.Tools)
	require.True(t, store.IsRuntimeMCP(name))
}

// NOTE: A later session that passes a different config for a running editor
// server must not close the connection the earlier session is using.
func TestAppWorkspace_AttachMCP_KeepsARunningServerWhenAnotherConfigArrives(t *testing.T) {
	const name = "editor-shared"
	store := newTestConfigStore(t)
	ws := NewAppWorkspace(&app.App{MCPClients: mcptools.NewClientSet()}, store)

	first := httpMCPServer(t)
	other := httpMCPServer(t)
	t.Cleanup(func() { _ = ws.MCPDisable(name) })

	attachAndWait(t, ws, map[string]config.MCPConfig{
		name: {Type: config.MCPHttp, URL: first.URL},
	})
	before, ok := ws.MCPGetStates()[name]
	require.True(t, ok)
	require.Equal(t, mcptools.StateConnected, before.State, "error: %v", before.Error)

	for _, cfg := range []config.MCPConfig{
		{Type: config.MCPHttp, URL: other.URL},
		{Type: config.MCPHttp, URL: first.URL, Headers: map[string]string{"Authorization": "private"}},
	} {
		_, err := ws.AttachMCP(t.Context(), map[string]config.MCPConfig{name: cfg})
		require.ErrorContains(t, err, "MCP")
		require.NotContains(t, err.Error(), "private")
	}

	after, ok := ws.MCPGetStates()[name]
	require.True(t, ok)
	require.Equal(t, mcptools.StateConnected, after.State)
	require.Equal(t, first.URL, after.Config.URL, "the running server keeps its config")
	require.Equal(t, first.URL, store.Config().MCP[name].URL)
	require.True(t, after.ConnectedAt.Equal(before.ConnectedAt), "the connection was not restarted")
}

func TestAppWorkspace_AttachMCP_EmptyFirstSessionCannotGainEditorTools(t *testing.T) {
	t.Parallel()
	ws := NewAppWorkspace(&app.App{MCPClients: mcptools.NewClientSet()}, config.NewTestStore(&config.Config{}))
	attachAndWait(t, ws, nil)
	_, err := ws.AttachMCP(t.Context(), map[string]config.MCPConfig{
		"late": {Type: config.MCPHttp, URL: "http://example.invalid/mcp"},
	})
	require.ErrorContains(t, err, "MCP")
	require.Empty(t, ws.store.Config().MCP)
}

func TestAppWorkspace_AttachMCP_SameConfigAgainIsHarmless(t *testing.T) {
	const name = "editor-again"
	store := newTestConfigStore(t)
	ws := NewAppWorkspace(&app.App{MCPClients: mcptools.NewClientSet()}, store)

	srv := httpMCPServer(t)
	t.Cleanup(func() { _ = ws.MCPDisable(name) })
	servers := map[string]config.MCPConfig{name: {Type: config.MCPHttp, URL: srv.URL}}

	attachAndWait(t, ws, servers)
	before, _ := ws.MCPGetStates()[name]
	attachAndWait(t, ws, servers)
	after, _ := ws.MCPGetStates()[name]

	require.Equal(t, mcptools.StateConnected, after.State)
	require.True(t, after.ConnectedAt.Equal(before.ConnectedAt), "the connection was not restarted")
}

// countingMCPServer is httpMCPServer that also counts the requests it gets.
func countingMCPServer(t *testing.T, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "editor-srv"}, nil)
	mcp.AddTool(
		server,
		&mcp.Tool{Name: "ping", Description: "test tool"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
		},
	)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// NOTE: Sessions that disagree about one server's config, arriving together,
// must not each register their own. Only the first may start, or the second
// restart would close the connection the first session is waiting on.
func TestAppWorkspace_AttachMCP_ConcurrentConfigsStartOneServer(t *testing.T) {
	const (
		name     = "editor-racing"
		sessions = 6
	)
	store := newTestConfigStore(t)
	ws := NewAppWorkspace(&app.App{MCPClients: mcptools.NewClientSet()}, store)
	t.Cleanup(func() { _ = ws.MCPDisable(name) })

	hits := make([]atomic.Int64, sessions)
	urls := make([]string, sessions)
	for i := range sessions {
		urls[i] = countingMCPServer(t, &hits[i]).URL
	}

	start := make(chan struct{})
	settled := make([]<-chan struct{}, sessions)
	errs := make([]error, sessions)
	var wg sync.WaitGroup
	for i := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			settled[i], errs[i] = ws.AttachMCP(t.Context(), map[string]config.MCPConfig{
				name: {Type: config.MCPHttp, URL: urls[i]},
			})
		}()
	}
	close(start)
	wg.Wait()
	accepted := 0
	for i, ch := range settled {
		if errs[i] != nil {
			require.ErrorContains(t, errs[i], "MCP")
			continue
		}
		accepted++
		requireSettled(t, ch)
	}
	require.Equal(t, 1, accepted)

	info, ok := ws.MCPGetStates()[name]
	require.True(t, ok)
	require.Equal(t, mcptools.StateConnected, info.State, "error: %v", info.Error)
	require.Equal(t, info.Config.URL, store.Config().MCP[name].URL, "the store and the running server agree")

	contacted := 0
	for i := range hits {
		if hits[i].Load() > 0 {
			contacted++
		}
	}
	require.Equal(t, 1, contacted, "only one of the competing servers may be started")
}
