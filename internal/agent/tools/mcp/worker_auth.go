package mcp

import (
	"context"
	"crypto/rand"
	"fmt"

	"github.com/NaturalSelect/angela/internal/config"
)

func (clients *ClientSet) workerAuthRequest(cfg *config.ConfigStore, name string, pending *PendingAuthServer) (*workerGeneration, workerRequest, error) {
	p := clients.proxy
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := cfg.Config().MCP[name]
	info, exists := clients.states.Get(name)
	req := workerRequest{Name: name, ConfigID: configID(m)}
	if pending != nil {
		original, _ := info.authConfig()
		if p.active == nil || info.State != StateNeedsAuth || info.authGeneration != pending.Generation || !ConfigEqual(original, m) {
			return nil, req, context.Canceled
		}
		req.Pending = p.active.auth[name]
		if req.Pending == 0 {
			return nil, req, context.Canceled
		}
	}
	if !ok {
		return nil, req, fmt.Errorf("mcp '%s' not found in configuration", name)
	}
	if !usesOAuth(m) {
		return nil, req, fmt.Errorf("mcp '%s' does not use OAuth authentication", name)
	}
	if m.Disabled || (exists && info.State == StateDisabled) {
		return nil, req, fmt.Errorf("mcp '%s' is disabled", name)
	}
	return p.active, req, nil
}

func (clients *ClientSet) authenticateWorker(ctx context.Context, cfg *config.ConfigStore, name string, pending *PendingAuthServer) error {
	g, req, err := clients.workerAuthRequest(cfg, name, pending)
	if err != nil {
		return err
	}
	_, err = clients.callWorker(ctx, g, "mcp.authenticate", req)
	return err
}

// Keep the two-stage contract: admission happens before BeginAuth returns,
// but the suppress-browser login is driven by the caller's finish context.
func (clients *ClientSet) beginWorkerAuth(cfg *config.ConfigStore, name string) (func(context.Context) error, context.CancelFunc, error) {
	g, req, err := clients.workerAuthRequest(cfg, name, nil)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), workerControlTimeout)
	defer cancel()
	reply, err := clients.callWorker(ctx, g, "mcp.beginAuth", req)
	if err != nil {
		return nil, nil, err
	}
	req.Flow = reply.Flow
	flow, abort := context.WithCancel(g.ctx)
	stop := context.AfterFunc(flow, func() {
		ctx, cancel := context.WithTimeout(g.ctx, workerControlTimeout)
		defer cancel()
		_, _ = clients.callWorker(ctx, g, "mcp.abortAuth", req)
	})
	finish := func(ctx context.Context) error {
		if err := flow.Err(); err != nil {
			return err
		}
		defer abort()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		unlink := context.AfterFunc(flow, cancel)
		defer unlink()
		_, err := clients.callWorker(ctx, g, "mcp.finishAuth", req)
		if err == nil {
			stop()
		}
		return err
	}
	return finish, abort, nil
}

type workerFlow struct {
	finish func(context.Context) error
	cancel context.CancelFunc
	stop   func() bool
}

func (clients *ClientSet) startWorkerFlow(name string) (string, error) {
	w := clients.worker
	finish, cancel, err := clients.BeginAuth(w.cfg, name)
	if err != nil {
		return "", err
	}
	id := rand.Text()
	flow := &workerFlow{finish: finish, cancel: cancel}
	w.flows.Set(id, flow)
	flow.stop = context.AfterFunc(w.ctx, func() {
		if _, pending := w.flows.Take(id); pending {
			cancel()
			_ = finish(w.ctx)
		}
	})
	return id, nil
}

func (w *workerService) finishFlow(ctx context.Context, id string, abort bool) error {
	flow, pending := w.flows.Take(id)
	if !pending {
		return context.Canceled
	}
	flow.stop()
	if abort {
		flow.cancel()
	}
	return flow.finish(ctx)
}
