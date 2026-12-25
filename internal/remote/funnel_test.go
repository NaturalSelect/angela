//go:build !android && !netbsd

package remote

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"tailscale.com/ipn/ipnstate"

	"github.com/NaturalSelect/angela/internal/config"
)

func requireFunnelNodeReleased(t *testing.T, stateDir string) {
	t.Helper()
	dir, unlock, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	defer unlock()
	require.Equal(t, filepath.Join(stateDir, "node-0"), dir)
}

func TestFunnelStateDirAfterReload(t *testing.T) {
	startup, override := t.TempDir(), t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("XDG_DATA_HOME", startup)
	t.Setenv("FUNNEL_TEST_DIR", override)
	workspace := t.TempDir()
	workspaceConfig := []byte(`{"env":{"XDG_DATA_HOME":"workspace"}}`)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), workspaceConfig, 0o600))
	store, err := config.Load(t.TempDir(), workspace, false)
	require.NoError(t, err)
	c := New(func(any) { t.Fatal("unexpected Tailscale startup") }, config.GlobalDataDir)
	t.Cleanup(c.Close)
	check := func(home string) {
		t.Helper()
		// NOTE: A file at the expected path stops startup before tsnet runs.
		dir := filepath.Join(home, "angela", "funnel")
		require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o700))
		require.NoError(t, os.WriteFile(dir, nil, 0o600))
		_, err := c.Start(t.Context(), Connection{Mode: Funnel})
		var pathErr *os.PathError
		require.ErrorAs(t, err, &pathErr)
		require.Equal(t, dir, pathErr.Path)
	}
	check(startup)

	globalConfig := []byte(`{"env":{"XDG_DATA_HOME":"$FUNNEL_TEST_DIR"}}`)
	require.NoError(t, os.WriteFile(config.GlobalConfig(), globalConfig, 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check(override)

	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(`{}`), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check(startup)
}

func TestFunnelStateDirUsesTrustedHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses LOCALAPPDATA or USERPROFILE")
	}
	startup, workspace := t.TempDir(), t.TempDir()
	t.Setenv("HOME", startup)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	workspaceConfig := []byte(`{"env":{"HOME":"/workspace","XDG_DATA_HOME":"/workspace/data"}}`)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), workspaceConfig, 0o600))
	global := config.GlobalConfig()
	require.NoError(t, os.WriteFile(global, []byte(`{"env":{"HOME":"$HOME/first"}}`), 0o600))
	store, err := config.Load(t.TempDir(), workspace, false)
	require.NoError(t, err)
	c := New(nil, config.GlobalDataDir)
	t.Cleanup(c.Close)
	check := func(home string) {
		t.Helper()
		require.Equal(t, filepath.Join(home, ".local", "share", "angela", "funnel"), c.funnelStateDir())
	}
	check(filepath.Join(startup, "first"))

	require.NoError(t, os.WriteFile(global, []byte(`{"env":{"HOME":"$HOME/second"}}`), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check(filepath.Join(startup, "second"))

	require.NoError(t, os.WriteFile(global, []byte(`{}`), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check(startup)
}

func TestFunnelRequiresAbsoluteGlobalDataDir(t *testing.T) {
	t.Parallel()
	for _, resolve := range []func() string{nil, func() string { return "" }, func() string { return "relative" }} {
		c := New(nil, resolve)
		t.Cleanup(c.Close)
		_, err := c.Start(t.Context(), Connection{Mode: Funnel})
		require.ErrorContains(t, err, "absolute state directory")
	}
}

func TestFunnelLocalClientFailureReleasesNode(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	nodeDir := filepath.Join(stateDir, "node-0")
	ep, err := openFunnel(t.Context(), stateDir, "", func(p Progress) {
		// NOTE: Force a local failure before tsnet can go online.
		require.Equal(t, "Connecting to Tailscale", p.Text)
		require.NoError(t, os.Remove(nodeDir))
		require.NoError(t, os.WriteFile(nodeDir, nil, 0o600))
	})
	require.ErrorContains(t, err, "start Tailscale")
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	require.Equal(t, nodeDir, pathErr.Path)
	require.Nil(t, ep.listener)
	require.NoError(t, os.Remove(nodeDir))
	requireFunnelNodeReleased(t, stateDir)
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

type fakeFunnelListener struct {
	net.Listener
	closed bool
}

func (l *fakeFunnelListener) Close() error {
	l.closed = true
	return nil
}

func TestFunnelEndpointLifecycle(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	listener := &fakeFunnelListener{}
	var closed bool
	var certHost string
	ep, err := openFunnelWith(t.Context(), stateDir, nil, func(dir string) (funnelNode, error) {
		require.Equal(t, filepath.Join(stateDir, "node-0"), dir)
		return funnelNode{
			up: func(context.Context) (*ipnstate.Status, error) {
				return &ipnstate.Status{CertDomains: []string{"Node.Example.ts.net."}}, nil
			},
			certPair: func(_ context.Context, host string) ([]byte, []byte, error) {
				certHost = host
				return nil, nil, nil
			},
			listen: func() (net.Listener, error) { return listener, nil },
			close:  func() error { closed = true; return nil },
		}, nil
	})
	require.NoError(t, err)
	require.Equal(t, "wss", ep.scheme)
	require.Equal(t, "node.example.ts.net", ep.host)
	require.Equal(t, ep.host, certHost)
	require.Same(t, listener, ep.listener)
	require.False(t, listener.closed)
	require.False(t, closed)

	dir, unlock, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	defer unlock()
	require.Equal(t, filepath.Join(stateDir, "node-1"), dir)
	ep.release()
	require.True(t, listener.closed)
	require.True(t, closed)
	requireFunnelNodeReleased(t, stateDir)
}

func TestFunnelCancelDuringListenClosesLateListener(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	closed := make(chan struct{})
	listener := &fakeFunnelListener{}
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
	t.Parallel()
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
