package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	mcpoauth "github.com/NaturalSelect/angela/internal/oauth/mcp"
)

func pendingLogin(t *testing.T, clients *ClientSet, cfg *config.ConfigStore) PendingAuthServer {
	t.Helper()
	clients.stubNewSession(t, func() (*ClientSession, error) {
		return nil, mcpoauth.ErrInteractiveAuthRequired
	})
	require.NoError(t, clients.InitializeSingle(t.Context(), "login", cfg))
	pending := clients.PendingAuthMCPs(cfg)
	require.Len(t, pending, 1)
	require.NotZero(t, pending[0].Generation)
	return pending[0]
}

func TestMCPAuthDisabledAdmission(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"runtime", "configuration"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			clients := NewClientSet()
			clients.cleanupServer(t, "login")
			m := config.MCPConfig{Type: config.MCPHttp, URL: "https://login.test", OAuth: true}
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"login": m}})
			pending := pendingLogin(t, clients, cfg)
			if kind == "runtime" {
				require.NoError(t, clients.DisableSingle(cfg, pending.Name))
			} else {
				m.Disabled = true
				cfg = config.NewTestStore(&config.Config{MCP: config.MCPs{pending.Name: m}})
			}
			gen := clients.currentGen(pending.Name)
			clients.stubNewSession(t, func() (*ClientSession, error) {
				t.Fatal("authentication started a disabled server")
				return nil, nil
			})
			require.Empty(t, clients.PendingAuthMCPs(cfg))
			require.Error(t, clients.AuthenticatePendingMCP(ctx, cfg, pending))
			require.ErrorContains(t, clients.AuthenticateMCP(ctx, cfg, pending.Name), "disabled")
			_, _, err := clients.BeginAuth(cfg, pending.Name)
			require.ErrorContains(t, err, "disabled")
			require.Equal(t, gen, clients.currentGen(pending.Name))
			require.Nil(t, clients.attemptDone(pending.Name))

			// NOTE: Explicit enable still works.
			session, _ := liveSession(t, "read")
			clients.stubNewSession(t, func() (*ClientSession, error) { return session, nil })
			require.NoError(t, clients.InitializeSingle(ctx, pending.Name, cfg))
			info, _ := clients.GetState(pending.Name)
			require.Same(t, session, info.Client)
		})
	}
}

func TestMCPAuthPendingAdmission(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	clients := NewClientSet()
	clients.cleanupServer(t, "login")
	m := config.MCPConfig{Type: config.MCPHttp, URL: "https://first.test", OAuth: true}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"login": m}})
	old := pendingLogin(t, clients, cfg)
	m.URL = "https://second.test"
	replacement := config.NewTestStore(&config.Config{MCP: config.MCPs{old.Name: m}})
	require.Empty(t, clients.PendingAuthMCPs(replacement))
	require.ErrorIs(t, clients.AuthenticatePendingMCP(ctx, replacement, old), context.Canceled)
	require.Equal(t, old.Generation, clients.currentGen(old.Name))

	second := pendingLogin(t, clients, replacement)
	latest := pendingLogin(t, clients, replacement)
	require.Greater(t, latest.Generation, second.Generation)
	for _, stale := range []PendingAuthServer{old, second} {
		require.ErrorIs(t, clients.AuthenticatePendingMCP(ctx, replacement, stale), context.Canceled)
		require.Equal(t, []PendingAuthServer{latest}, clients.PendingAuthMCPs(replacement))
	}

	session, _ := liveSession(t, "read")
	clients.stubNewSession(t, func() (*ClientSession, error) { return session, nil })
	require.NoError(t, clients.AuthenticatePendingMCP(ctx, replacement, latest))
	info, _ := clients.GetState(old.Name)
	require.Same(t, session, info.Client)
	require.Empty(t, clients.PendingAuthMCPs(replacement))
	latest.Generation = clients.currentGen(old.Name)
	require.ErrorIs(t, clients.AuthenticatePendingMCP(ctx, replacement, latest), context.Canceled)

	// NOTE: A grant rejected after connection has no pending config.
	require.True(t, clients.disconnectIfCurrent(old.Name, latest.Generation, StateNeedsAuth, nil))
	require.Equal(t, []PendingAuthServer{latest}, clients.PendingAuthMCPs(replacement))
	renewed, _ := liveSession(t, "read")
	clients.stubNewSession(t, func() (*ClientSession, error) { return renewed, nil })
	require.NoError(t, clients.AuthenticatePendingMCP(ctx, replacement, latest))
}

func TestMCPAuthPendingInputsChanged(t *testing.T) {
	t.Setenv("TEST_LOGIN_URL", "https://one.test")
	clients := NewClientSet()
	m := config.MCPConfig{Type: config.MCPHttp, URL: "$TEST_LOGIN_URL", OAuth: true}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{"login": m}})
	pending := pendingLogin(t, clients, cfg)
	t.Setenv("TEST_LOGIN_URL", "https://two.test")
	require.ErrorIs(t, clients.AuthenticatePendingMCP(t.Context(), cfg, pending), context.Canceled)
	require.Equal(t, pending.Generation, clients.currentGen(pending.Name))
}
