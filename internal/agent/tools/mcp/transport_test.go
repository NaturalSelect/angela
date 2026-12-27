package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/oauth"
)

func TestAuthenticatedTransportOrigin(t *testing.T) {
	t.Parallel()
	for _, typ := range []config.MCPType{config.MCPHttp, config.MCPSSE} {
		for _, mode := range []string{"static", "oauth"} {
			t.Run(string(typ)+"/"+mode, func(t *testing.T) {
				t.Parallel()
				var foreign atomic.Int32
				other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					foreign.Add(1)
				}))
				t.Cleanup(other.Close)
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/same":
						http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
					case "/cross":
						http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
					case "/target":
						if r.Header.Get("Authorization") != "Bearer "+mode {
							t.Error("same-origin redirect lost authorization")
						}
						if (mode == "static" || typ == config.MCPSSE) && r.Header.Get("X-Key") != "test" {
							t.Error("same-origin redirect lost static header")
						}
						w.WriteHeader(http.StatusNoContent)
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(origin.Close)
				m := config.MCPConfig{
					Type: typ, URL: origin.URL + "/mcp", OAuth: mode == "oauth",
					Headers: map[string]string{"Authorization": "Bearer static", "X-Key": "test"},
				}
				store := &testOAuthStore{
					ConfigStore: config.NewTestStore(&config.Config{}),
					records: map[oauth.MCPBinding]*oauth.Token{{ServerURL: m.URL}: {
						AccessToken: "oauth", ExpiresAt: time.Now().Add(time.Hour).Unix(),
						Client: &oauth.OAuthClient{ClientID: "registered", TokenURL: origin.URL + "/token"},
					}},
				}
				tr, h, err := NewClientSet().createHTTPTransport(t.Context(), store, "shared", m, config.IdentityResolver())
				require.NoError(t, err)
				if h != nil {
					t.Cleanup(h.Close)
				}
				var client *http.Client
				if typ == config.MCPHttp {
					client = tr.(*mcp.StreamableClientTransport).HTTPClient
				} else {
					client = tr.(*mcp.SSEClientTransport).HTTPClient
				}
				request := func(target string) (int, error) {
					t.Helper()
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, nil)
					require.NoError(t, err)
					if typ == config.MCPHttp && m.OAuth {
						req.Header.Set("Authorization", "Bearer "+h.Token().AccessToken)
					}
					resp, err := client.Do(req)
					if err != nil {
						return 0, err
					}
					defer resp.Body.Close()
					require.Empty(t, req.Header.Get("X-Key"))
					return resp.StatusCode, nil
				}
				status, err := request(origin.URL + "/same")
				require.NoError(t, err)
				require.Equal(t, http.StatusNoContent, status)
				status, err = request(origin.URL + "/cross")
				require.NoError(t, err)
				require.Equal(t, http.StatusTemporaryRedirect, status)
				_, err = request(other.URL)
				require.ErrorContains(t, err, "origin changed")
				require.Zero(t, foreign.Load())
			})
		}
	}
}

func TestSSEServerSelectedEndpoint(t *testing.T) {
	t.Parallel()
	var foreign, local atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreign.Add(1)
	}))
	t.Cleanup(other.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") != "test" {
			t.Error("missing configured header")
		}
		if r.Method == http.MethodPost {
			local.Add(1)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		endpoint := "/messages"
		if r.URL.Path == "/cross" {
			endpoint = other.URL
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", endpoint)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(origin.Close)
	for _, path := range []string{"/same", "/cross"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			m := config.MCPConfig{Type: config.MCPSSE, URL: origin.URL + path, Headers: map[string]string{"X-Key": "test"}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			tr, _, err := NewClientSet().createTransport(ctx, nil, "sse", m, config.IdentityResolver())
			require.NoError(t, err)
			conn, err := tr.Connect(ctx)
			require.NoError(t, err)
			defer conn.Close()
			err = conn.Write(ctx, &jsonrpc.Request{Method: "notifications/initialized"})
			if path == "/cross" {
				require.ErrorContains(t, err, "origin changed")
				require.Zero(t, foreign.Load())
			} else {
				require.NoError(t, err)
				require.EqualValues(t, 1, local.Load())
			}
		})
	}
}

func TestFinishConnectLostTimer(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"plain", "oauth"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			session, lifetime := liveSession(t, "read")
			defer session.Close()
			var stopCaller func() bool
			if mode == "oauth" {
				stopCaller = context.AfterFunc(t.Context(), session.cancel)
			}
			// NOTE: Stop loses before the callback cancels.
			fired, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			timer := time.AfterFunc(0, func() {
				close(fired)
				<-release
				session.cancel()
			})
			awaitSignal(t, fired)
			err := finishConnect(t.Context(), session.ClientSession, session.cancel, stopCaller, timer.Stop())
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, lifetime.Err(), context.Canceled)
			require.ErrorIs(t, pingSession(t.Context(), session, time.Second), mcp.ErrConnectionClosed)
		})
	}
}
