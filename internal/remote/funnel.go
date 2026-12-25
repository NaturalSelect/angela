//go:build !android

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
	"time"

	"tailscale.com/tsnet"

	"github.com/NaturalSelect/angela/internal/lock"
)

const funnelSupported = true

func openFunnel(ctx context.Context, stateDir, authKey string, report func(Progress)) (endpoint, error) {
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

	srv := &tsnet.Server{
		Dir:      nodeDir,
		AuthKey:  authKey,
		Hostname: filepath.Base(nodeDir),
		Logf:     func(string, ...any) {},
		UserLogf: func(format string, args ...any) { reportLogf(report, format, args...) },
	}
	fail := func(err error) (endpoint, error) {
		_ = srv.Close()
		unlock()
		return endpoint{}, err
	}

	reportProgress(report, "Connecting to Tailscale", "")
	lc, err := srv.LocalClient()
	if err != nil {
		return fail(fmt.Errorf("start Tailscale: %w", err))
	}
	if status, statusErr := lc.Status(ctx); statusErr == nil {
		reportProgress(report, "Tailscale: "+status.BackendState, status.AuthURL)
	}
	status, err := srv.Up(ctx)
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
	host := strings.TrimSuffix(domains[0], ".")
	certCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, _, err := lc.CertPair(certCtx, host); err != nil {
		return fail(fmt.Errorf("prewarm Tailscale certificate: %w", err))
	}
	reportProgress(report, "Enabling Tailscale Funnel", "")

	type listenResult struct {
		listener net.Listener
		err      error
	}
	result := make(chan listenResult, 1)
	go func() {
		listener, err := srv.ListenFunnel("tcp", ":443", tsnet.FunnelOnly())
		result <- listenResult{listener: listener, err: err}
	}()
	select {
	case <-ctx.Done():
		_ = srv.Close()
		res := <-result
		if res.listener != nil {
			_ = res.listener.Close()
		}
		unlock()
		return endpoint{}, ctx.Err()
	case res := <-result:
		if res.err != nil {
			return fail(fmt.Errorf("enable Tailscale Funnel: %w", res.err))
		}
		if err := ctx.Err(); err != nil {
			_ = res.listener.Close()
			return fail(err)
		}
		return endpoint{
			listener: res.listener,
			scheme:   "wss",
			host:     host,
			release: func() {
				_ = res.listener.Close()
				_ = srv.Close()
				unlock()
			},
		}, nil
	}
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
