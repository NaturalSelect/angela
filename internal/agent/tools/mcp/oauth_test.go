package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/lock"
	"github.com/NaturalSelect/angela/internal/oauth"
	mcpoauth "github.com/NaturalSelect/angela/internal/oauth/mcp"
)

// NOTE: Independent instances share only the global directory.
func oauthStore(t *testing.T, m config.MCPConfig) *config.ConfigStore {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	data, err := json.Marshal(map[string]any{
		"options": map[string]bool{"disable_provider_auto_update": true},
		"mcp":     config.MCPs{"shared": m},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"), data, 0o600))
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	return store
}

func expiredGrant(endpoint string) *oauth.Token {
	return &oauth.Token{
		AccessToken: "old", RefreshToken: "once", ExpiresAt: time.Now().Add(-time.Hour).Unix(),
		Client: &oauth.OAuthClient{ClientID: "registered", TokenURL: endpoint, AuthStyle: int(oauth2.AuthStyleInParams)},
	}
}

func TestMCPOAuthRefreshSerializesAndAdoptsRotation(t *testing.T) {
	var exchanges atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if exchanges.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"fresh","refresh_token":"rotated","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)
	m := config.MCPConfig{OAuth: true, Type: config.MCPHttp, URL: srv.URL + "/mcp"}
	binding := oauth.MCPBinding{ServerURL: m.URL}
	first := oauthStore(t, m)
	second, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	require.NoError(t, first.SaveMCPOAuth("shared", binding, expiredGrant(srv.URL)))
	var sources []oauth2.TokenSource
	for _, store := range []*config.ConfigStore{first, second} {
		h, err := newOAuthHandler(t.Context(), store, "shared", m, m.URL, store.Resolver())
		require.NoError(t, err)
		t.Cleanup(h.Close)
		src, err := h.TokenSource(t.Context())
		require.NoError(t, err)
		sources = append(sources, src)
	}
	results := make(chan error, len(sources))
	for i, src := range sources {
		go func() {
			tok, err := src.Token()
			if err == nil && (tok.AccessToken != "fresh" || tok.RefreshToken != "rotated") {
				err = fmt.Errorf("handler did not adopt the rotation")
			}
			results <- err
		}()
		if i == 0 {
			awaitSignal(t, started)
			files, err := filepath.Glob(filepath.Join(second.LockDir(), "mcp-*.lock"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			unlock, err := lock.TryFile(files[0])
			if unlock != nil {
				unlock()
			}
			require.ErrorIs(t, err, lock.ErrContended)
		}
	}
	// NOTE: Neither the config nor the store lock may span the exchange.
	err = first.SaveMCPOAuth("other", binding, &oauth.Token{AccessToken: "unrelated"})
	close(release)
	require.NoError(t, err)
	for range sources {
		require.NoError(t, <-results)
	}
	require.Equal(t, int32(1), exchanges.Load())
	tok, err := second.LoadMCPOAuth("shared", binding)
	require.NoError(t, err)
	require.Equal(t, "rotated", tok.RefreshToken)
}

func TestMCPOAuthRefreshCanceled(t *testing.T) {
	for _, teardown := range []bool{false, true} {
		t.Run(fmt.Sprintf("teardown=%t", teardown), func(t *testing.T) {
			started, canceled := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(started)
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-time.After(4 * time.Second):
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"access_token":"late","expires_in":3600}`)
				}
			}))
			t.Cleanup(srv.Close)
			m := config.MCPConfig{Type: config.MCPHttp, URL: srv.URL + "/mcp", OAuth: true, Timeout: 1}
			if teardown {
				m.Timeout = 30
			}
			store := oauthStore(t, m)
			binding := oauth.MCPBinding{ServerURL: m.URL}
			saved := expiredGrant(srv.URL)
			require.NoError(t, store.SaveMCPOAuth("shared", binding, saved))
			clients := NewClientSet()
			done := make(chan error, 1)
			go func() { done <- clients.InitializeSingle(t.Context(), "shared", store) }()
			awaitSignal(t, started)
			if teardown {
				clients.removeServer("shared")
			}
			awaitSignal(t, canceled)
			require.Error(t, <-done)
			got, err := store.LoadMCPOAuth("shared", binding)
			require.NoError(t, err)
			require.Equal(t, saved, got)
			if teardown {
				clients.requireNothingRegistered(t, "shared")
			}
		})
	}
}

func oauthMCPServer() *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: "oauth-test"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{}, Prompts: &mcp.PromptCapabilities{}, Resources: &mcp.ResourceCapabilities{},
		},
	})
}

func TestMCPOAuthStaleRejectionAdoptsNewLogin(t *testing.T) {
	server := oauthMCPServer()
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	seen, release := make(chan struct{}, 1), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer replacement" {
			select {
			case seen <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	m := config.MCPConfig{Type: config.MCPHttp, URL: srv.URL + "/mcp", OAuth: true}
	store := oauthStore(t, m)
	binding := oauth.MCPBinding{ServerURL: m.URL}
	old := &oauth.Token{AccessToken: "old", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, store.SaveMCPOAuth("shared", binding, old))
	clients := NewClientSet()
	clients.cleanupServer(t, "shared")
	done := make(chan error, 1)
	go func() { done <- clients.InitializeSingle(t.Context(), "shared", store) }()
	awaitSignal(t, seen)
	newer := &oauth.Token{AccessToken: "replacement", ExpiresAt: old.ExpiresAt}
	err := store.SaveMCPOAuth("shared", binding, newer)
	close(release)
	require.NoError(t, err)
	require.NoError(t, <-done)
	info, ok := clients.GetState("shared")
	require.True(t, ok)
	require.Equal(t, StateConnected, info.State)
	got, err := store.LoadMCPOAuth("shared", binding)
	require.NoError(t, err)
	require.Equal(t, newer, got)
}

func oauthMethodServer(t *testing.T, method string, status int, reject func(*http.Request) bool) *httptest.Server {
	t.Helper()
	server := oauthMCPServer()
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			data, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(data))
			var req struct {
				Method string          `json:"method"`
				ID     json.RawMessage `json:"id"`
			}
			if json.Unmarshal(data, &req) == nil && req.Method == method && reject(r) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"invalid_client_version"}}`, req.ID)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestMCPOAuthRenewListFailures(t *testing.T) {
	for _, tc := range []struct {
		method string
		status int
	}{
		{"tools/list", http.StatusUnauthorized},
		{"prompts/list", http.StatusUnauthorized},
		{"resources/list", http.StatusUnauthorized},
		{"tools/list", http.StatusForbidden},
		{"tools/list", http.StatusOK},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.method, tc.status), func(t *testing.T) {
			var rejected atomic.Bool
			srv := oauthMethodServer(t, tc.method, tc.status, func(*http.Request) bool {
				rejected.Store(true)
				return true
			})
			m := config.MCPConfig{Type: config.MCPHttp, URL: srv.URL + "/mcp", OAuth: true}
			store := oauthStore(t, m)
			binding := oauth.MCPBinding{ServerURL: m.URL}
			saved := &oauth.Token{AccessToken: "cached", ExpiresAt: time.Now().Add(time.Hour).Unix()}
			require.NoError(t, store.SaveMCPOAuth("shared", binding, saved))
			clients := NewClientSet()
			clients.cleanupServer(t, "shared")
			dead, _ := liveSession(t, "tool")
			require.NoError(t, dead.Close())
			clients.sessions.Set("shared", dead)
			clients.updateState("shared", StateConnected, nil, dead, Counts{})
			var closed bool
			clients.stubNewSession(t, func() (*ClientSession, error) {
				s, err := clients.createSession(t.Context(), store, "shared", m, clients.currentGen("shared"), store.Resolver(), false)
				if err == nil {
					cancel := s.cancel
					s.cancel = func() { closed = true; cancel() }
				}
				return s, err
			})
			_, err := clients.getOrRenewClient(t.Context(), store, "shared")
			require.Error(t, err)
			require.True(t, rejected.Load())
			require.True(t, closed)
			info, ok := clients.GetState("shared")
			require.True(t, ok)
			got, loadErr := store.LoadMCPOAuth("shared", binding)
			require.NoError(t, loadErr)
			if tc.status == http.StatusUnauthorized {
				require.ErrorIs(t, err, mcpoauth.ErrInteractiveAuthRequired)
				require.Equal(t, StateNeedsAuth, info.State)
				require.Nil(t, got)
			} else {
				require.Equal(t, StateError, info.State)
				require.Equal(t, saved, got)
			}
		})
	}
}

// NOTE: A peer can replace a grant while the session still uses the old one.
func connectedOAuthClient(t *testing.T, binding oauth.MCPBinding, replace bool) (*ClientSet, *config.ConfigStore, *oauth.Token) {
	t.Helper()
	store := oauthStore(t, config.MCPConfig{Type: config.MCPHttp, URL: binding.ServerURL, OAuth: true})
	saved := &oauth.Token{AccessToken: "original", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, store.SaveMCPOAuth("shared", binding, saved))
	clients := NewClientSet()
	clients.cleanupServer(t, "shared")
	require.NoError(t, clients.InitializeSingle(t.Context(), "shared", store))
	info, _ := clients.GetState("shared")
	require.Equal(t, StateConnected, info.State)
	clients.allTools.Set("shared", []*Tool{{Name: "old"}})
	clients.allPrompts.Set("shared", []*Prompt{{Name: "old"}})
	clients.allResources.Set("shared", []*Resource{{Name: "old"}})
	if replace {
		saved = &oauth.Token{AccessToken: "replacement", ExpiresAt: saved.ExpiresAt}
		require.NoError(t, store.SaveMCPOAuth("shared", binding, saved))
	}
	return clients, store, saved
}

func TestMCPOAuthRefreshListFailures(t *testing.T) {
	for _, tc := range []struct {
		method   string
		status   int
		replaced bool
	}{
		{"tools/list", http.StatusUnauthorized, false},
		{"prompts/list", http.StatusUnauthorized, false},
		{"resources/list", http.StatusUnauthorized, false},
		{"tools/list", http.StatusUnauthorized, true},
		{"prompts/list", http.StatusUnauthorized, true},
		{"resources/list", http.StatusUnauthorized, true},
		{"tools/list", http.StatusForbidden, false},
		{"prompts/list", http.StatusOK, false},
	} {
		t.Run(fmt.Sprintf("%s/%d/replaced=%t", tc.method, tc.status, tc.replaced), func(t *testing.T) {
			var reject, retried atomic.Bool
			srv := oauthMethodServer(t, tc.method, tc.status, func(r *http.Request) bool {
				if r.Header.Get("Authorization") == "Bearer replacement" {
					retried.Store(true)
					return false
				}
				return reject.Load()
			})
			binding := oauth.MCPBinding{ServerURL: srv.URL + "/mcp"}
			clients, store, saved := connectedOAuthClient(t, binding, tc.replaced)
			before, _ := clients.GetState("shared")
			reject.Store(true)
			switch tc.method {
			case "tools/list":
				clients.RefreshTools(t.Context(), store, "shared")
			case "prompts/list":
				clients.RefreshPrompts(t.Context(), "shared")
			case "resources/list":
				clients.RefreshResources(t.Context(), "shared")
			}
			info, _ := clients.GetState("shared")
			got, err := store.LoadMCPOAuth("shared", binding)
			require.NoError(t, err)
			require.Empty(t, clients.allTools.Copy())
			require.Empty(t, clients.allPrompts.Copy())
			require.Empty(t, clients.allResources.Copy())
			if tc.status != http.StatusUnauthorized {
				require.Equal(t, StateError, info.State)
				require.ErrorContains(t, info.Error, tc.method)
				require.NotContains(t, info.Error.Error(), "invalid_client_version")
				require.Equal(t, saved, got)
				return
			}
			require.NoError(t, info.Error)
			if tc.replaced {
				require.Equal(t, StateConnected, info.State)
				require.NotSame(t, before.Client, info.Client)
				require.True(t, retried.Load())
				require.Equal(t, saved, got)
				// NOTE: The old session can still have pending requests.
				clients.sessionFailed(t.Context(), "shared", before.Client, mcpoauth.ErrInteractiveAuthRequired)
				current, _ := clients.GetState("shared")
				require.Same(t, info.Client, current.Client)
			} else {
				require.Equal(t, StateNeedsAuth, info.State)
				require.Empty(t, clients.sessions.Copy())
				require.Empty(t, clients.authURLs.Copy())
				require.Nil(t, got)
			}
		})
	}
}

func TestMCPOAuthDirectOperationFailures(t *testing.T) {
	for _, tc := range []struct {
		method   string
		status   int
		replaced bool
	}{
		{"tools/call", http.StatusUnauthorized, false},
		{"resources/list", http.StatusUnauthorized, false},
		{"resources/read", http.StatusUnauthorized, false},
		{"prompts/get", http.StatusUnauthorized, false},
		{"tools/call", http.StatusUnauthorized, true},
		{"resources/read", http.StatusForbidden, false},
		{"resources/list", http.StatusOK, false},
	} {
		t.Run(fmt.Sprintf("%s/%d/replaced=%t", tc.method, tc.status, tc.replaced), func(t *testing.T) {
			var calls atomic.Int32
			srv := oauthMethodServer(t, tc.method, tc.status, func(*http.Request) bool {
				calls.Add(1)
				return true
			})
			binding := oauth.MCPBinding{ServerURL: srv.URL + "/mcp"}
			clients, store, saved := connectedOAuthClient(t, binding, tc.replaced)
			before, _ := clients.GetState("shared")
			ctx := t.Context()

			var err error
			switch tc.method {
			case "tools/call":
				_, err = clients.RunTool(ctx, store, "shared", "write", `{}`)
			case "resources/list":
				_, err = clients.ListResources(ctx, store, "shared")
			case "resources/read":
				_, err = clients.ReadResource(ctx, store, "shared", "res://test")
			case "prompts/get":
				_, err = clients.GetPromptMessages(ctx, store, "shared", "prompt", nil)
			}
			require.ErrorContains(t, err, tc.method)
			require.NotContains(t, err.Error(), "invalid_client_version")
			require.Equal(t, int32(1), calls.Load(), "never replay the failed operation")
			info, _ := clients.GetState("shared")
			got, loadErr := store.LoadMCPOAuth("shared", binding)
			require.NoError(t, loadErr)
			require.NoError(t, info.Error)
			if tc.status != http.StatusUnauthorized {
				require.Equal(t, StateConnected, info.State)
				require.Same(t, before.Client, info.Client)
				require.Equal(t, saved, got)
				return
			}
			require.ErrorIs(t, err, mcpoauth.ErrInteractiveAuthRequired)
			require.Empty(t, clients.allTools.Copy())
			require.Empty(t, clients.allPrompts.Copy())
			require.Empty(t, clients.allResources.Copy())
			if tc.replaced {
				require.Equal(t, StateConnected, info.State)
				require.NotSame(t, before.Client, info.Client)
				require.Equal(t, saved, got)
			} else {
				require.Equal(t, StateNeedsAuth, info.State)
				require.Empty(t, clients.sessions.Copy())
				require.Empty(t, clients.authURLs.Copy())
				require.Nil(t, got)
			}
		})
	}
}

func TestMCPOAuthStaleListRejection(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%t", remote), func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var reject atomic.Bool
			srv := oauthMethodServer(t, "prompts/list", http.StatusUnauthorized, func(r *http.Request) bool {
				if !reject.Swap(false) {
					return false
				}
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
				}
				return true
			})
			binding := oauth.MCPBinding{ServerURL: srv.URL + "/mcp"}
			clients, store, saved := connectedOAuthClient(t, binding, false)
			ctx := t.Context()
			reject.Store(true)
			first := make(chan error, 1)
			go func() { first <- clients.InitializeSingle(ctx, "shared", store) }()
			awaitSignal(t, started)

			// NOTE: The replacement relies on the very same saved grant.
			authenticate := func(ctx context.Context) error { return clients.AuthenticateMCP(ctx, store, "shared") }
			if remote {
				finish, cancel, err := clients.BeginAuth(store, "shared")
				require.NoError(t, err)
				defer cancel()
				authenticate = finish
			}
			second := make(chan error, 1)
			go func() { second <- authenticate(ctx) }()
			require.NoError(t, awaitResult(t, second))
			winner, _ := clients.GetState("shared")
			unblock()
			require.ErrorIs(t, awaitResult(t, first), context.Canceled)
			info, _ := clients.GetState("shared")
			require.Equal(t, StateConnected, info.State)
			require.Same(t, winner.Client, info.Client)
			require.Same(t, winner.Client.oauthHandler, clients.authURLs.Copy()["shared"])
			got, err := store.LoadMCPOAuth("shared", binding)
			require.NoError(t, err)
			require.Equal(t, saved, got)
			require.NoError(t, winner.Client.Ping(ctx, nil))
		})
	}
}

func TestMCPOAuthStaleToolRejection(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	srv := oauthMethodServer(t, "tools/call", http.StatusUnauthorized, func(r *http.Request) bool {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return true
	})
	binding := oauth.MCPBinding{ServerURL: srv.URL + "/mcp"}
	clients, store, saved := connectedOAuthClient(t, binding, false)
	before, _ := clients.GetState("shared")
	// NOTE: Let a real 401 reach the caller after the swap but before Close
	// can turn it into a transport cancellation. Production owns the close.
	closing, resume := make(chan struct{}), make(chan struct{})
	resumeClose := sync.OnceFunc(func() { close(resume) })
	defer resumeClose()
	cancel := before.Client.cancel
	before.Client.cancel = func() {
		close(closing)
		<-resume
		cancel()
	}
	ctx := t.Context()
	done := make(chan error, 1)
	go func() {
		_, err := clients.RunTool(ctx, store, "shared", "write", `{}`)
		done <- err
	}()
	awaitSignal(t, started)
	replaced := make(chan error, 1)
	go func() { replaced <- clients.InitializeSingle(ctx, "shared", store) }()
	awaitSignal(t, closing)
	replacement, _ := clients.GetState("shared")
	unblock()
	require.NotSame(t, before.Client, replacement.Client)
	require.ErrorIs(t, awaitResult(t, done), mcpoauth.ErrInteractiveAuthRequired)
	resumeClose()
	require.NoError(t, awaitResult(t, replaced))
	current, _ := clients.GetState("shared")
	require.Equal(t, StateConnected, current.State)
	require.Same(t, replacement.Client, current.Client)
	got, err := store.LoadMCPOAuth("shared", binding)
	require.NoError(t, err)
	require.Equal(t, saved, got)
}

func TestMCPOAuthProtocolErrors(t *testing.T) {
	t.Parallel()
	clients := NewClientSet()
	clients.cleanupServer(t, "shared")
	cfg := config.NewTestStore(&config.Config{})
	session := liveSessionIntercept(t, "known", "prompt", "res://present", func(_ context.Context, method string) error {
		if method == "prompts/get" {
			return &jsonrpc.Error{
				Code: jsonrpc.CodeInvalidParams, Message: "access_denied: invalid_grant at https://private.example",
				Data: json.RawMessage(`{"body":"secret"}`),
			}
		}
		return nil
	})
	h, err := mcpoauth.NewHandler(t.Context(), "shared", "https://example.test", nil, nil, mcpoauth.Persistence{}, false, 0)
	require.NoError(t, err)
	session.oauthHandler = h
	clients.sessions.Set("shared", session)
	check := func(err error, want string) {
		t.Helper()
		require.EqualError(t, err, want)
		require.False(t, isOAuthInitErr(err))
		var rpc *jsonrpc.Error
		require.ErrorAs(t, err, &rpc)
		require.EqualValues(t, jsonrpc.CodeInvalidParams, rpc.Code)
		require.Empty(t, rpc.Data)
	}
	_, err = clients.RunTool(t.Context(), cfg, "shared", "private-tool", `{"key":"secret"}`)
	check(err, "MCP tools/call: unknown tool")
	_, err = clients.GetPromptMessages(t.Context(), cfg, "shared", "prompt", map[string]string{"key": "secret"})
	check(err, "MCP prompts/get: invalid params")
	_, err = clients.ReadResource(t.Context(), cfg, "shared", "https://private.example/?key=secret")
	check(err, "MCP resources/read: resource not found")
	require.True(t, isOAuthInitErr(session.safeError("tools/list", mcpoauth.ErrInteractiveAuthRequired)))
}

func TestMCPCancelAfterLastList(t *testing.T) {
	t.Parallel()
	t.Run("OAuth", func(t *testing.T) {
		t.Parallel()
		testCancelAfterLastList(t, true)
	})
	t.Run("non-OAuth", func(t *testing.T) {
		t.Parallel()
		testCancelAfterLastList(t, false)
	})
}

func testCancelAfterLastList(t *testing.T, useOAuth bool) {
	t.Helper()
	clients := NewClientSet()
	clients.cleanupServer(t, "shared")
	m := config.MCPConfig{Type: config.MCPHttp, OAuth: useOAuth, URL: "https://example.test"}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"shared": m}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server, err := oauthMCPServer().Connect(t.Context(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	client.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if method == "prompts/list" && err == nil {
				// NOTE: Cancel after the last successful list, before commit.
				cancel()
			}
			return result, err
		}
	})
	sessionCtx, closeClient := context.WithCancel(t.Context())
	defer closeClient()
	conn, err := client.Connect(sessionCtx, clientTransport, nil)
	require.NoError(t, err)
	session := &ClientSession{ClientSession: conn, cancel: closeClient}
	if useOAuth {
		session.oauthHandler, err = mcpoauth.NewHandler(sessionCtx, "shared", m.URL, nil, nil, mcpoauth.Persistence{}, false, 0)
		require.NoError(t, err)
	}
	clients.stubNewSession(t, func() (*ClientSession, error) {
		if useOAuth {
			clients.authURLs.Set("shared", session.oauthHandler)
		}
		return session, nil
	})
	require.ErrorIs(t, clients.InitializeSingle(ctx, "shared", cfg), context.Canceled)
	require.ErrorIs(t, sessionCtx.Err(), context.Canceled)
	info, _ := clients.GetState("shared")
	require.NotEqual(t, StateConnected, info.State)
	require.Empty(t, clients.sessions.Copy())
	require.Empty(t, clients.authURLs.Copy())
}

func TestMCPOAuthSSEInteractive(t *testing.T) {
	t.Run("refreshable", func(t *testing.T) { testSSELogin(t, false) })
	t.Run("access only without expiry", func(t *testing.T) { testSSELogin(t, true) })
}

func testSSELogin(t *testing.T, noExpiry bool) {
	t.Helper()
	var reject atomic.Bool
	server := oauthMCPServer()
	sse := mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return server }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			_, _ = fmt.Fprintf(w, `{"resource":"%s/mcp","authorization_servers":[%q]}`, base, base)
		case "/.well-known/oauth-authorization-server":
			_, _ = fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":"%s/authorize","token_endpoint":"%s/token","code_challenge_methods_supported":["S256"]}`, base, base, base)
		case "/token":
			if r.FormValue("grant_type") == "refresh_token" {
				_, _ = io.WriteString(w, `{"access_token":"refreshed","expires_in":3600}`)
			} else {
				if noExpiry {
					_, _ = io.WriteString(w, `{"access_token":"authorized"}`)
					return
				}
				// NOTE: Refresh one second after login.
				_, _ = io.WriteString(w, `{"access_token":"authorized","refresh_token":"grant","expires_in":11}`)
			}
		default:
			auth := r.Header.Get("Authorization")
			if auth == "static" || r.Header.Get("X-Tenant") != "workspace" {
				t.Error("OAuth must own Authorization and preserve the tenant header")
			}
			if reject.Load() || auth != "Bearer authorized" && auth != "Bearer refreshed" {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			sse.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	m := config.MCPConfig{
		Type: config.MCPSSE, URL: srv.URL + "/mcp", OAuth: true, OAuthClientID: "client",
		Headers: map[string]string{"authorization": "static", "Authorization": "static", "X-Tenant": "workspace"},
	}
	store := oauthStore(t, m)
	binding := oauth.MCPBinding{ServerURL: m.URL, ClientID: m.OAuthClientID}
	expired := expiredGrant(srv.URL + "/token")
	expired.RefreshToken = ""
	expired.Client.ClientID = m.OAuthClientID
	require.NoError(t, store.SaveMCPOAuth("shared", binding, expired))
	clients := NewClientSet()
	clients.cleanupServer(t, "shared")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, clients.InitializeSingle(ctx, "shared", store))
	info, _ := clients.GetState("shared")
	require.Equal(t, StateNeedsAuth, info.State)
	finish, abort, err := clients.BeginAuth(store, "shared")
	require.NoError(t, err)
	defer abort()
	done := make(chan error, 1)
	go func() { done <- finish(ctx) }()
	require.Eventually(t, func() bool { return clients.MCPAuthURL("shared") != "" }, 3*time.Second, 10*time.Millisecond)
	authURL, err := url.Parse(clients.MCPAuthURL("shared"))
	require.NoError(t, err)
	q := authURL.Query()
	callback := q.Get("redirect_uri") + "?code=code&state=" + url.QueryEscape(q.Get("state"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, callback, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.NoError(t, <-done)
	info, _ = clients.GetState("shared")
	require.Equal(t, StateConnected, info.State)
	require.Empty(t, clients.MCPAuthURL("shared"))
	if noExpiry {
		require.NoError(t, info.Client.Ping(ctx, nil))
		clients.teardown("shared")
		reloaded, err := config.Load(t.TempDir(), t.TempDir(), false)
		require.NoError(t, err)
		got, err := reloaded.LoadMCPOAuth("shared", binding)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Zero(t, got.ExpiresAt)
		require.Empty(t, got.RefreshToken)
		require.False(t, mcpoauth.CanRestore(got, binding.ClientID))
		restarted := NewClientSet()
		restarted.cleanupServer(t, "shared")
		require.NoError(t, restarted.InitializeSingle(ctx, "shared", reloaded))
		info, _ = restarted.GetState("shared")
		require.Equal(t, StateNeedsAuth, info.State)
		return
	}
	require.Eventually(t, func() bool {
		return info.Client.Ping(ctx, nil) == nil && info.Client.oauthHandler.Token().AccessToken == "refreshed"
	}, 3*time.Second, 100*time.Millisecond, "the stream and token source must outlive the login context")
	got, err := store.LoadMCPOAuth("shared", binding)
	require.NoError(t, err)
	require.Equal(t, "refreshed", got.AccessToken)
	clients.teardown("shared")
	require.NoError(t, clients.AuthenticateMCP(ctx, store, "shared"))
	info, _ = clients.GetState("shared")
	// NOTE: Never open a browser even if the regression returns.
	info.Client.oauthHandler.SetBrowserSuppress(true)
	reject.Store(true)
	require.ErrorIs(t, info.Client.Ping(ctx, nil), mcpoauth.ErrInteractiveAuthRequired)
	require.Empty(t, clients.MCPAuthURL("shared"))
}
