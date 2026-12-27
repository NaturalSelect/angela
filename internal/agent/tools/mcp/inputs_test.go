package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

func reloadProject(t *testing.T, cfg *config.ConfigStore, project map[string]any) {
	t.Helper()
	data, err := json.Marshal(project)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cfg.WorkingDir(), "angela.json"), data, 0o600))
	require.NoError(t, cfg.ReloadFromDisk(t.Context()))
}

func TestReinitializeReloadsTransportInputs(t *testing.T) {
	const name = "shared"
	var last atomic.Value
	var posts atomic.Int32
	server := oauthMCPServer()
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			last.Store(r.URL.Path + ":" + r.Header.Get("X-Route"))
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	marker := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_MCP_MARKER", marker)
	t.Setenv("TEST_MCP_URL", srv.URL+"/one")
	t.Setenv("TEST_MCP_HEADER", "first")
	t.Setenv("TEST_MCP_OTHER", "")
	m := config.MCPConfig{
		Type: config.MCPHttp, URL: "${TEST_MCP_URL}",
		Headers: map[string]string{"X-Route": `$(printf x >> "$TEST_MCP_MARKER"; printf %s "$TEST_MCP_HEADER")`},
	}
	cfg := oauthStore(t, m)
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	clients.newSession = func(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, r config.VariableResolver, channels bool) (*ClientSession, error) {
		if _, ok := clients.sessions.Get(name); ok {
			t.Error("an incompatible session must be detached before connecting")
		}
		return clients.createSession(ctx, cfg, name, m, gen, r, channels)
	}
	ctx := t.Context()
	require.NoError(t, clients.InitializeSingle(ctx, name, cfg))
	initial := cfg.Config().MCP[name]
	require.Equal(t, "/one:first", last.Load())

	vars := map[string]string{}
	project := map[string]any{"env": vars}
	check := func(changed bool, route, calls string) {
		t.Helper()
		previous, _ := clients.sessions.Get(name)
		reloadProject(t, cfg, project)
		require.True(t, ConfigEqual(initial, cfg.Config().MCP[name]))
		if changed {
			before := posts.Load()
			got, err := clients.getOrRenewClient(ctx, cfg, name)
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, got)
			require.Equal(t, before, posts.Load(), "do not ping the obsolete endpoint")
		}
		clients.Reinitialize(ctx, cfg)
		if done := clients.attemptDone(name); done != nil {
			awaitSignal(t, done)
		}
		got, err := clients.getOrRenewClient(ctx, cfg, name)
		require.NoError(t, err)
		require.Equal(t, changed, got != previous)
		require.Equal(t, route, last.Load())
		data, err := os.ReadFile(marker)
		require.NoError(t, err)
		require.Equal(t, calls, string(data), "only a trusted connection runs the command")
	}
	check(false, "/one:first", "x")
	// NOTE: Commands can use variables not named in the template.
	vars["TEST_MCP_OTHER"] = "unrelated"
	check(true, "/one:first", "xx")
	vars["TEST_MCP_URL"] = srv.URL + "/two"
	check(true, "/two:first", "xxx")
	vars["TEST_MCP_HEADER"] = "second"
	check(true, "/two:second", "xxxx")
	check(false, "/two:second", "xxxx")

	// NOTE: The exact same template from a project is environment-only.
	project["mcp"] = config.MCPs{name: {Type: m.Type, Headers: m.Headers}}
	literal := strings.NewReplacer("$TEST_MCP_MARKER", marker, "$TEST_MCP_HEADER", "second").Replace(m.Headers["X-Route"])
	check(true, "/two:"+literal, "xxxx")
	vars["TEST_MCP_OTHER"] = "still unrelated"
	check(false, "/two:"+literal, "xxxx")
	delete(project, "mcp")
	check(true, "/two:second", "xxxxx")
}

func TestReloadCommandWithoutParameterExpansion(t *testing.T) {
	if _, err := exec.LookPath("printenv"); err != nil {
		t.Skip("printenv not available")
	}
	for _, command := range []string{"$(printenv REVIEW_MCP_ROUTE)", "`printenv REVIEW_MCP_ROUTE`"} {
		t.Run(command, func(t *testing.T) {
			const name = "shared"
			t.Setenv("REVIEW_MCP_ROUTE", "old")
			m := config.MCPConfig{Type: config.MCPHttp, URL: "http://127.0.0.1/" + command}
			cfg := oauthStore(t, m)
			old := captureResolver(cfg, name, m)
			require.True(t, old.inputs.current(cfg, name, m))
			reloadProject(t, cfg, map[string]any{"env": map[string]string{"REVIEW_MCP_ROUTE": "new"}})
			require.False(t, old.inputs.current(cfg, name, m))
			current := captureResolver(cfg, name, m)
			require.False(t, old.inputs.same(current.inputs))
			for route, r := range map[string]*attemptResolver{"old": old, "new": current} {
				tr, _, err := NewClientSet().createTransport(t.Context(), cfg, name, m, r)
				require.NoError(t, err)
				require.Equal(t, "http://127.0.0.1/"+route, tr.(*mcp.StreamableClientTransport).Endpoint)
			}
		})
	}
}

func TestNamedInputTracksEffectiveValue(t *testing.T) {
	const key = "TEST_MCP_NAMED_INPUT"
	for _, k := range []string{key, "ANGELA_" + key} {
		t.Setenv(k, "")
		require.NoError(t, os.Unsetenv(k))
	}
	m := config.MCPConfig{Type: config.MCPStdio, Command: "${TEST_MCP_NAMED_INPUT-default}"}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"server": m}})
	unset := captureResolver(cfg, "server", m).inputs
	t.Setenv("TEST_MCP_OTHER", "unrelated")
	require.True(t, unset.current(cfg, "server", m))
	t.Setenv(key, "")
	require.False(t, unset.current(cfg, "server", m))
	empty := captureResolver(cfg, "server", m).inputs
	t.Setenv("ANGELA_"+key, "")
	t.Setenv(key, "shadowed")
	require.True(t, empty.current(cfg, "server", m))
	t.Setenv("ANGELA_"+key, "override")
	require.False(t, empty.current(cfg, "server", m))
}

func TestReinitializeReloadsPendingInputs(t *testing.T) {
	const name = "shared"
	t.Setenv("TEST_PENDING_ENDPOINT", "http://127.0.0.1/old")
	m := config.MCPConfig{Type: config.MCPHttp, URL: "$TEST_PENDING_ENDPOINT"}
	cfg := oauthStore(t, m)
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	ctx, attempt, err := clients.beginAttempt(t.Context(), cfg, name, m, nil)
	require.NoError(t, err)
	defer clients.settleAttempt(name, attempt)
	reloadProject(t, cfg, map[string]any{})
	clients.Reinitialize(t.Context(), cfg)
	require.NoError(t, ctx.Err())
	require.Equal(t, (<-chan struct{})(attempt.done), clients.attemptDone(name))

	reloadProject(t, cfg, map[string]any{"env": map[string]string{"TEST_PENDING_ENDPOINT": "http://127.0.0.1/new"}})
	// NOTE: An attempt delayed before building the transport still uses
	// the exact inputs that were compared at admission.
	transport, _, err := clients.createTransport(ctx, cfg, name, m, attempt.resolver)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1/old", transport.(*mcp.StreamableClientTransport).Endpoint)
	winner, _ := liveSession(t, "updated")
	clients.stubNewSession(t, func() (*ClientSession, error) { return winner, nil })
	clients.Reinitialize(t.Context(), cfg)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	if done := clients.attemptDone(name); done != nil {
		awaitSignal(t, done)
	}
	got, err := clients.getOrRenewClient(t.Context(), cfg, name)
	require.NoError(t, err)
	require.Same(t, winner, got)
}

func TestReloadDuringPingOrRenewal(t *testing.T) {
	for _, method := range []string{"ping", "resources/list"} {
		t.Run(method, func(t *testing.T) {
			const name = "shared"
			t.Setenv("TEST_MCP_ARG", "old")
			m := config.MCPConfig{Type: config.MCPStdio, Command: "server", Args: []string{"$TEST_MCP_ARG"}}
			cfg := oauthStore(t, m)
			clients := NewClientSet()
			clients.cleanupServer(t, name)
			sess := liveSessionIntercept(t, "read", "prompt", "res://test", nil, func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, op string, req mcp.Request) (mcp.Result, error) {
					result, err := next(ctx, op, req)
					if op == method && err == nil {
						reloadProject(t, cfg, map[string]any{"env": map[string]string{"TEST_MCP_ARG": "new"}})
					}
					return result, err
				}
			})
			first := sess
			if method == "resources/list" {
				first, _ = liveSession(t, "old")
			}
			clients.stubNewSession(t, func() (*ClientSession, error) { return first, nil })
			require.NoError(t, clients.InitializeSingle(t.Context(), name, cfg))
			if method == "resources/list" {
				require.NoError(t, first.Close())
				clients.stubNewSession(t, func() (*ClientSession, error) { return sess, nil })
			}
			got, err := clients.getOrRenewClient(t.Context(), cfg, name)
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, got)
			require.Equal(t, "new", os.Getenv("TEST_MCP_ARG"))
		})
	}
}

func TestTransportVariableDependencies(t *testing.T) {
	const key = "TEST_MCP_INPUT"
	for _, tc := range []struct {
		name      string
		m         config.MCPConfig
		unchanged bool
	}{
		{"OAuth ID", config.MCPConfig{Type: config.MCPHttp, OAuth: true, OAuthClientID: "$" + key}, false},
		{"OAuth secret", config.MCPConfig{Type: config.MCPSSE, OAuth: true, OAuthClientID: "registered", OAuthClientSecret: "$" + key}, false},
		{"OAuth ignores static bearer", config.MCPConfig{Type: config.MCPSSE, OAuth: true, Headers: map[string]string{"authorization": "$" + key}}, true},
		{"SSE header", config.MCPConfig{Type: config.MCPSSE, Headers: map[string]string{"Test": "$" + key}}, false},
		{"stdio command", config.MCPConfig{Type: config.MCPStdio, Command: "${TEST_MCP_INPUT:-server}"}, false},
		{"stdio env", config.MCPConfig{Type: config.MCPStdio, Env: map[string]string{"Test": "$" + key}}, false},
		{"escaped", config.MCPConfig{Type: config.MCPStdio, Args: []string{`\$TEST_MCP_INPUT`}}, true},
		{"container image", config.MCPConfig{Type: config.MCPContainer, Image: "$" + key}, false},
		{"compose path", config.MCPConfig{Type: config.MCPContainer, Compose: "$" + key}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, "one")
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"server": tc.m}})
			inputs := captureResolver(cfg, "server", tc.m).inputs
			editor := config.NewTestStore(&config.Config{})
			editor.AddRuntimeMCP(config.MCPs{"server": tc.m})
			literal := captureResolver(editor, "server", tc.m).inputs
			t.Setenv("ANGELA_"+key, "override")
			require.Equal(t, tc.unchanged, inputs.current(cfg, "server", tc.m))
			require.True(t, literal.current(editor, "server", tc.m))
			require.False(t, literal.current(cfg, "server", tc.m))
		})
	}
}
