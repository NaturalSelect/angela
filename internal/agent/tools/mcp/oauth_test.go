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
	"sync/atomic"
	"testing"
	"time"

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
			server := oauthMCPServer()
			handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
			var rejected atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					data, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(bytes.NewReader(data))
					var req struct {
						Method string          `json:"method"`
						ID     json.RawMessage `json:"id"`
					}
					if json.Unmarshal(data, &req) == nil && req.Method == tc.method {
						rejected.Store(true)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tc.status)
						_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"invalid_client_version"}}`, req.ID)
						return
					}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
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
				s, err := clients.createSession(t.Context(), store, "shared", m, 0, store.Resolver(), false)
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

func TestMCPOAuthSSEInteractive(t *testing.T) {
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
				// NOTE: Refresh one second after login.
				_, _ = io.WriteString(w, `{"access_token":"authorized","refresh_token":"grant","expires_in":11}`)
			}
		default:
			if auth := r.Header.Get("Authorization"); auth != "Bearer authorized" && auth != "Bearer refreshed" {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			sse.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	m := config.MCPConfig{Type: config.MCPSSE, URL: srv.URL + "/mcp", OAuth: true, OAuthClientID: "client"}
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
	require.Eventually(t, func() bool {
		return info.Client.Ping(ctx, nil) == nil && info.Client.oauthHandler.Token().AccessToken == "refreshed"
	}, 3*time.Second, 100*time.Millisecond, "the stream and token source must outlive the login context")
	got, err := store.LoadMCPOAuth("shared", binding)
	require.NoError(t, err)
	require.Equal(t, "refreshed", got.AccessToken)
	clients.teardown("shared")
	require.NoError(t, clients.AuthenticateMCP(ctx, store, "shared"))
}
