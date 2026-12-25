//go:build !android

package remote

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"tailscale.com/ipn/ipnstate"
)

func requireFunnelNodeReleased(t *testing.T, stateDir string) {
	t.Helper()
	dir, unlock, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	defer unlock()
	require.Equal(t, filepath.Join(stateDir, "node-0"), dir)
}

func TestFunnelStartupFailureReleasesNode(t *testing.T) {
	t.Parallel()
	failure := errors.New("startup failed")
	for _, tt := range []struct {
		name                                  string
		startErr, authErr, certErr, listenErr error
	}{
		{name: "start", startErr: failure},
		{name: "authentication", authErr: failure},
		{name: "certificate", certErr: failure},
		{name: "listen", listenErr: failure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			closed := false
			ep, err := openFunnelWith(t.Context(), stateDir, nil, func(dir string) (funnelNode, error) {
				require.Equal(t, filepath.Join(stateDir, "node-0"), dir)
				return funnelNode{
					up: func(context.Context) (*ipnstate.Status, error) {
						return &ipnstate.Status{CertDomains: []string{"Node.Example.ts.net."}}, tt.authErr
					},
					certPair: func(_ context.Context, host string) ([]byte, []byte, error) {
						require.NoError(t, tt.authErr)
						require.Equal(t, "node.example.ts.net", host)
						return nil, nil, tt.certErr
					},
					listen: func() (net.Listener, error) {
						require.NoError(t, tt.certErr)
						return nil, tt.listenErr
					},
					close: func() error { closed = true; return nil },
				}, tt.startErr
			})
			require.ErrorIs(t, err, failure)
			require.Nil(t, ep.listener)
			require.Equal(t, tt.startErr == nil, closed)
			requireFunnelNodeReleased(t, stateDir)
		})
	}
}

type lateFunnelListener struct {
	net.Listener
	closed bool
}

func (l *lateFunnelListener) Close() error {
	l.closed = true
	return nil
}

func TestFunnelCancelDuringListenClosesLateListener(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	closed := make(chan struct{})
	listener := &lateFunnelListener{}
	ep, err := openFunnelWith(ctx, stateDir, nil, func(string) (funnelNode, error) {
		return funnelNode{
			up: func(context.Context) (*ipnstate.Status, error) {
				return &ipnstate.Status{CertDomains: []string{"node.example.ts.net"}}, nil
			},
			certPair: func(context.Context, string) ([]byte, []byte, error) { return nil, nil, nil },
			listen: func() (net.Listener, error) {
				cancel()
				select {
				case <-closed:
					return listener, nil
				case <-time.After(ioTimeout):
					t.Fatal("cancel did not interrupt ListenFunnel")
					return nil, context.DeadlineExceeded
				}
			},
			close: func() error { close(closed); return nil },
		}, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, ep.listener)
	require.True(t, listener.closed)
	requireFunnelNodeReleased(t, stateDir)
}

func TestFunnelProgressOnlyOffersTailscaleHTTPSLinks(t *testing.T) {
	t.Parallel()
	var got Progress
	report := func(p Progress) { got = p }
	for _, raw := range []string{"file://local/path", "https://tailscale.com.invalid/login", "https://evil@tailscale.com/", "http://tailscale.com/"} {
		reportProgress(report, "login", raw)
		require.Empty(t, got.URL)
	}
	const login = "https://login.tailscale.com/a/test"
	reportLogf(report, "Login: (%s)", login)
	reportLogf(report, "Waiting for authentication")
	require.Equal(t, login, got.URL)
}

func TestAllocateFunnelNodeUsesIndependentDirectories(t *testing.T) {
	stateDir := t.TempDir()

	node0, release0, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	node1, release1, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	require.NotEqual(t, node0, node1)

	release0()
	node0Again, release0Again, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	require.Equal(t, node0, node0Again)

	release0Again()
	release1()
}
