//go:build !android && !netbsd

package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/empty"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/remote/remotetest"
)

func requireFunnelNodeReleased(t *testing.T, stateDir string) {
	t.Helper()
	dir, unlock, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	defer unlock()
	require.Equal(t, filepath.Join(stateDir, "node-0"), dir)
}

func TestFunnelDecodesNetworkMapWithSSHPolicy(t *testing.T) {
	t.Parallel()
	// NOTE: A rejected map leaves tsnet retrying even after login succeeds.
	const response = `{"SSHPolicy":{"rules":[{"action":{"sessionDuration":1000000000}}]}}`
	var networkMap tailcfg.MapResponse
	require.NoError(t, json.Unmarshal([]byte(response), &networkMap))
	require.Equal(t, time.Second, networkMap.SSHPolicy.Rules[0].Action.SessionDuration)
}

func TestControllerForwardsFunnelAuthKey(t *testing.T) {
	t.Parallel()
	c := New(nil, nil)
	t.Cleanup(c.Close)
	offline := errors.New("offline Funnel opener")
	var got string
	c.openFunnel = func(_ context.Context, _, authKey string, _ func(Progress)) (endpoint, error) {
		got = authKey
		return endpoint{}, offline
	}
	for _, want := range []string{"synthetic-first", "synthetic-second"} {
		_, err := c.Start(t.Context(), Connection{Mode: Funnel, AuthKey: want})
		require.ErrorIs(t, err, offline)
		require.True(t, got == want, "Funnel opener did not receive the current auth key")
	}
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

func funnelTLS(t *testing.T, host string) (net.Listener, *http.Client) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		DNSNames:  []string{host},
		NotBefore: time.Now().Add(-time.Minute),
		NotAfter:  time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(cert)

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	listener := tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	})
	// NOTE: Redirect only TCP so TLS and HTTP use the public name.
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, ln.Addr().String())
		},
	}}
	t.Cleanup(client.CloseIdleConnections)
	return listener, client
}

func TestFunnelEndpointLifecycle(t *testing.T) {
	t.Parallel()
	const host = "node.example.ts.net"
	listener, client := funnelTLS(t, host)
	dataDir := t.TempDir()
	stateDir := filepath.Join(dataDir, "funnel")
	messages := make(chan any, 16)
	c := New(func(msg any) {
		messages <- msg
	}, func() string { return dataDir })
	t.Cleanup(c.Close)
	closed := make(chan struct{})
	var certHost string
	start := func(dir string) (funnelNode, error) {
		require.Equal(t, filepath.Join(stateDir, "node-0"), dir)
		return funnelNode{
			up: func(context.Context) (*ipnstate.Status, error) {
				return &ipnstate.Status{CertDomains: []string{"Node.Example.ts.net."}}, nil
			},
			certPair: func(_ context.Context, name string) ([]byte, []byte, error) {
				certHost = name
				return nil, nil, nil
			},
			listen: func() (net.Listener, error) { return listener, nil },
			close:  func() error { close(closed); return nil },
		}, nil
	}
	c.openFunnel = func(ctx context.Context, dir, _ string, report func(Progress)) (endpoint, error) {
		return openFunnelWith(ctx, dir, report, start)
	}
	shareCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	link, err := c.Start(shareCtx, Connection{Mode: Funnel})
	require.NoError(t, err)
	require.Equal(t, host, certHost)
	require.Equal(t, Progress{Text: "Connecting to Tailscale"}, next[Progress](t, messages))
	require.Equal(t, Progress{Text: "Preparing Tailscale HTTPS certificate"}, next[Progress](t, messages))
	require.Equal(t, Progress{Text: "Enabling Tailscale Funnel"}, next[Progress](t, messages))
	addr, token, _ := strings.Cut(link, "#")
	require.Equal(t, "wss://"+host+"/ws", addr)
	key, err := base64.RawURLEncoding.DecodeString(token)
	require.NoError(t, err)
	require.Len(t, key, 32)

	dir, unlock, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	defer unlock()
	require.Equal(t, filepath.Join(stateDir, "node-1"), dir)

	// NOTE: The client must outlive the share to observe the close.
	ctx, stop := context.WithTimeout(t.Context(), ioTimeout)
	defer stop()
	dial := func(addr, authority, origin string) (*websocket.Conn, error) {
		return remotetest.Dial(ctx, addr, &websocket.DialOptions{
			HTTPClient: client, Host: authority, HTTPHeader: http.Header{"Origin": {origin}},
		})
	}
	_, err = dial("wss://other.invalid/ws", "", webOrigin)
	require.ErrorAs(t, err, new(x509.HostnameError))
	_, err = dial(addr, listener.Addr().String(), webOrigin)
	require.Error(t, err)
	_, err = dial(addr, "", "https://other.invalid")
	require.Error(t, err)
	conn, err := dial(addr, "", webOrigin)
	require.NoError(t, err)
	defer conn.CloseNow()
	require.Empty(t, messages)
	peer, err := remotetest.Handshake(ctx, conn, key)
	require.NoError(t, err)
	attach := next[Attach](t, messages)
	require.True(t, attach.First)
	snapshot := Event{Seq: 1, Kind: "snapshot"}
	require.True(t, c.Publish(attach.Generation, snapshot))
	var got Event
	require.NoError(t, json.Unmarshal(peer.Receive(t, ctx), &got))
	require.Equal(t, snapshot, got)
	peer.SendInput(t, ctx, []byte(`{"kind":"paste","payload":{"text":"draft"}}`))
	delivery := next[Delivery](t, messages)
	require.Equal(t, "draft", delivery.Input.Payload.Text)
	require.True(t, c.Accepts(delivery))
	select {
	case <-closed:
		t.Fatal("Funnel node closed while paired")
	default:
	}

	cancel()
	_, _, err = conn.Read(ctx)
	require.Error(t, err)
	require.NoError(t, ctx.Err())
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("cancellation did not close the Funnel node")
	}
	c.Close()
	require.False(t, c.Connected(attach.Generation))
	require.False(t, c.Accepts(delivery))
	require.ErrorIs(t, listener.Close(), net.ErrClosed)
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
	reportProgress(report, "login", login)
	require.Equal(t, login, got.URL)
}

func TestFunnelLoginProgress(t *testing.T) {
	t.Parallel()
	const login = "https://login.tailscale.com/a/test"
	notifications := []ipn.Notify{
		{State: new(ipn.NeedsLogin)},
		{BrowseToURL: new(login)},
		{State: new(ipn.NeedsLogin)},
		{LoginFinished: &empty.Message{}},
		{State: new(ipn.NeedsMachineAuth)},
		{State: new(ipn.Starting)},
		{State: new(ipn.Running)},
	}
	var progress []Progress
	err := waitForFunnelNetwork(func() (ipn.Notify, error) {
		n := notifications[0]
		notifications = notifications[1:]
		return n, nil
	}, func(p Progress) { progress = append(progress, p) })
	require.NoError(t, err)
	require.Empty(t, notifications)
	require.Equal(t, []Progress{
		{Text: "Sign in to Tailscale in your browser", URL: login},
		{Text: "Joining the Tailscale network"},
		{Text: "Waiting for Tailscale device approval"},
		{Text: "Joining the Tailscale network"},
	}, progress)
}

func TestFunnelLoginError(t *testing.T) {
	t.Parallel()
	err := waitForFunnelNetwork(func() (ipn.Notify, error) {
		return ipn.Notify{ErrMessage: new("registration failed")}, nil
	}, nil)
	require.ErrorContains(t, err, "registration failed")
}

func TestFunnelDeadlineDuringInitialization(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		startErr error
	}{
		{name: "late node"},
		{name: "late error", startErr: errors.New("start failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				stateDir := t.TempDir()
				closed := false
				before := time.Now()
				ep, err := openFunnelWith(t.Context(), stateDir, nil, func(string) (funnelNode, error) {
					time.Sleep(funnelStartupTimeout + time.Minute)
					return funnelNode{close: func() error { closed = true; return nil }}, tc.startErr
				})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Nil(t, ep.listener)
				require.Equal(t, funnelStartupTimeout, time.Since(before))
				dir, release, err := allocateFunnelNode(stateDir)
				require.NoError(t, err)
				defer release()
				require.Equal(t, filepath.Join(stateDir, "node-1"), dir)
				time.Sleep(time.Minute)
				synctest.Wait()
				require.Equal(t, tc.startErr == nil, closed)
				requireFunnelNodeReleased(t, stateDir)
			})
		})
	}
}

func TestFunnelStartupTimeoutReleasesNode(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stateDir := t.TempDir()
		closed := false
		ep, err := openFunnelWith(t.Context(), stateDir, nil, func(string) (funnelNode, error) {
			return funnelNode{
				up: func(ctx context.Context) (*ipnstate.Status, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
				close: func() error { closed = true; return nil },
			}, nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, ep.listener)
		require.True(t, closed)
		requireFunnelNodeReleased(t, stateDir)
	})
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
