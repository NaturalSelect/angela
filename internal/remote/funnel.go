//go:build !android && !netbsd

package remote

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"

	"github.com/NaturalSelect/angela/internal/lock"
)

const (
	funnelSupported      = true
	funnelStartupTimeout = 3 * time.Minute
)

type funnelNode struct {
	up       func(context.Context) (*ipnstate.Status, error)
	certPair func(context.Context, string) ([]byte, []byte, error)
	listen   func() (net.Listener, error)
	close    func() error
}

func openFunnel(ctx context.Context, stateDir, authKey string, report func(Progress)) (endpoint, error) {
	return openFunnelWith(ctx, stateDir, report, func(dir string) (funnelNode, error) {
		srv := &tsnet.Server{
			Dir: dir,
			// NOTE: Project env must not redirect auth via TS_CONTROL_URL.
			ControlURL: ipn.DefaultControlURL,
			AuthKey:    authKey,
			Hostname:   filepath.Base(dir),
			UserLogf:   func(string, ...any) {},
		}
		lc, err := srv.LocalClient()
		if err != nil {
			// NOTE: tsnet cleans up failed starts before Close is safe.
			return funnelNode{}, err
		}
		return funnelNode{
			up: func(ctx context.Context) (*ipnstate.Status, error) {
				watch, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState)
				if err != nil {
					return nil, err
				}
				err = waitForFunnelNetwork(watch.Next, report)
				_ = watch.Close()
				if err != nil {
					return nil, err
				}
				// NOTE: Up also resets persisted serving rules before sharing.
				return srv.Up(ctx)
			},
			certPair: lc.CertPair,
			listen:   func() (net.Listener, error) { return srv.ListenFunnel("tcp", ":443", tsnet.FunnelOnly()) },
			close:    srv.Close,
		}, nil
	})
}

func openFunnelWith(ctx context.Context, stateDir string, report func(Progress), start func(string) (funnelNode, error)) (endpoint, error) {
	if !filepath.IsAbs(stateDir) {
		return endpoint{}, errors.New("remote Funnel requires an absolute state directory")
	}
	ctx, cancelStartup := context.WithTimeout(ctx, funnelStartupTimeout)
	defer cancelStartup()
	node, unlock, err := startFunnelNode(ctx, stateDir, report, start)
	if err != nil {
		return endpoint{}, err
	}
	closeNode := sync.OnceFunc(func() { _ = node.close() })
	var listener net.Listener
	release := func() {
		if listener != nil {
			_ = listener.Close()
		}
		closeNode()
		unlock()
	}
	fail := func(err error) (endpoint, error) {
		release()
		return endpoint{}, err
	}

	status, err := node.up(ctx)
	if err != nil {
		return fail(fmt.Errorf("connect to Tailscale: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}

	domains := status.CertDomains
	if len(domains) == 0 || domains[0] == "" {
		return fail(errors.New("missing Tailscale Funnel hostname"))
	}
	host, err := canonicalWSSHost(strings.TrimSuffix(domains[0], "."))
	if err != nil {
		return fail(err)
	}
	reportProgress(report, "Preparing Tailscale HTTPS certificate", "")
	certCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, _, err := node.certPair(certCtx, host); err != nil {
		return fail(fmt.Errorf("prewarm Tailscale certificate: %w", err))
	}
	reportProgress(report, "Enabling Tailscale Funnel", "")
	if err := ctx.Err(); err != nil {
		return fail(err)
	}

	// NOTE: ListenFunnel has no context. Close interrupts it under lock.
	stop := context.AfterFunc(ctx, closeNode)
	listener, err = node.listen()
	stop()
	if canceled := ctx.Err(); canceled != nil {
		return fail(canceled)
	}
	if err != nil {
		return fail(fmt.Errorf("enable Tailscale Funnel: %w", err))
	}
	return endpoint{listener: listener, scheme: "wss", host: host, release: release}, nil
}

func startFunnelNode(ctx context.Context, stateDir string, report func(Progress), start func(string) (funnelNode, error)) (funnelNode, func(), error) {
	type result struct {
		node   funnelNode
		unlock func()
		err    error
	}
	// NOTE: LocalClient cannot be canceled. Only a rendezvous hands off
	// ownership of the node and the lock protecting its state files.
	ready := make(chan result)
	go func() {
		dir, unlock, err := allocateFunnelNode(stateDir)
		var node funnelNode
		if err == nil {
			if ctx.Err() != nil {
				unlock()
				return
			}
			reportProgress(report, "Connecting to Tailscale", "")
			node, err = start(dir)
			if err != nil {
				unlock()
				err = fmt.Errorf("start Tailscale: %w", err)
			}
		}
		select {
		case ready <- result{node, unlock, err}:
		case <-ctx.Done():
			if err == nil {
				_ = node.close()
				unlock()
			}
		}
	}()
	select {
	case r := <-ready:
		return r.node, r.unlock, r.err
	case <-ctx.Done():
		return funnelNode{}, nil, ctx.Err()
	}
}

func allocateFunnelNode(stateDir string) (string, func(), error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", nil, fmt.Errorf("create Funnel state directory: %w", err)
	}
	for n := 0; ; n++ {
		name := fmt.Sprintf("node-%d", n)
		lockPath := filepath.Join(stateDir, name+".lock")
		unlock, err := lock.TryFile(lockPath)
		if err != nil {
			if errors.Is(err, lock.ErrContended) {
				continue
			}
			return "", nil, fmt.Errorf("lock Tailscale node %q: %w", name, err)
		}
		nodeDir := filepath.Join(stateDir, name)
		if err := os.MkdirAll(nodeDir, 0o700); err != nil {
			unlock()
			return "", nil, fmt.Errorf("create Tailscale node directory %q: %w", nodeDir, err)
		}
		return nodeDir, unlock, nil
	}
}

func reportProgress(report func(Progress), text, rawURL string) {
	if report == nil {
		return
	}
	report(Progress{Text: text, URL: funnelURL(rawURL)})
}

func funnelURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "tailscale.com" && !strings.HasSuffix(host, ".tailscale.com") {
		return ""
	}
	return raw
}

func waitForFunnelNetwork(next func() (ipn.Notify, error), report func(Progress)) error {
	for {
		n, err := next()
		if err != nil {
			return err
		}
		if n.ErrMessage != nil {
			return errors.New(*n.ErrMessage)
		}
		// NOTE: NeedsLogin can precede or follow the URL, even with an auth key.
		switch {
		case n.State != nil && *n.State == ipn.Running:
			return nil
		case n.State != nil && *n.State == ipn.NeedsMachineAuth:
			reportProgress(report, "Waiting for Tailscale device approval", "")
		case n.BrowseToURL != nil:
			reportProgress(report, "Sign in to Tailscale in your browser", *n.BrowseToURL)
		case n.LoginFinished != nil || n.State != nil && *n.State == ipn.Starting:
			reportProgress(report, "Joining the Tailscale network", "")
		}
	}
}
