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

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"

	"github.com/NaturalSelect/angela/internal/lock"
)

const funnelSupported = true

type funnelNode struct {
	up       func(context.Context) (*ipnstate.Status, error)
	certPair func(context.Context, string) ([]byte, []byte, error)
	listen   func() (net.Listener, error)
	close    func() error
}

func openFunnel(ctx context.Context, stateDir, authKey string, report func(Progress)) (endpoint, error) {
	return openFunnelWith(ctx, stateDir, report, func(dir string) (funnelNode, error) {
		srv := &tsnet.Server{
			Dir:      dir,
			AuthKey:  authKey,
			Hostname: filepath.Base(dir),
			Logf:     func(string, ...any) {},
			UserLogf: func(format string, args ...any) { reportLogf(report, format, args...) },
		}
		lc, err := srv.LocalClient()
		if err != nil {
			// NOTE: tsnet cleans up failed starts before Close is safe.
			return funnelNode{}, err
		}
		if status, err := lc.Status(ctx); err == nil {
			reportProgress(report, "Tailscale: "+status.BackendState, status.AuthURL)
		}
		return funnelNode{
			up:       srv.Up,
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
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return endpoint{}, fmt.Errorf("create Funnel state directory: %w", err)
	}

	nodeDir, unlock, err := allocateFunnelNode(stateDir)
	if err != nil {
		return endpoint{}, err
	}

	reportProgress(report, "Connecting to Tailscale", "")
	node, err := start(nodeDir)
	if err != nil {
		unlock()
		return endpoint{}, fmt.Errorf("start Tailscale: %w", err)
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

func allocateFunnelNode(stateDir string) (string, func(), error) {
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

func reportLogf(report func(Progress), format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if report == nil || text == "" {
		return
	}
	// NOTE: Ordinary status logs must not overwrite a pending sign-in link.
	for _, field := range strings.Fields(text) {
		field = strings.Trim(field, "()[]{}<>,.;")
		if link := funnelURL(field); link != "" {
			report(Progress{Text: text, URL: link})
			return
		}
	}
}
