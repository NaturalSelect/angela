package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/shim"
)

var errNoWorker = errors.New("MCP sandbox worker unavailable")

type workerProxy struct {
	client      shim.Client
	mu          sync.Mutex
	active      *workerGeneration
	closed      bool
	nextAuth    uint64
	nextRuntime atomic.Uint64
}

// The shim client and the parent ClientSet survive a policy transition, but
// neither queued requests nor advertised catalogs may cross that boundary.
type workerGeneration struct {
	ctx      context.Context
	cancel   context.CancelFunc
	cfg      *config.ConfigStore
	id       string
	ready    chan struct{}
	done     chan struct{}
	err      error
	versions map[string]uint64
	auth     map[string]uint64
}

// UseWorker binds this set to the shim before initialization. A failed or
// missing peer must never fall back to creating local transports.
func (clients *ClientSet) UseWorker(client shim.Client) {
	clients.proxy = &workerProxy{client: client}
}

func (p *workerProxy) reset(clients *ClientSet, shutdown bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = p.closed || shutdown
	p.clearLocked(clients)
	p.active = nil
}

func (p *workerProxy) clearLocked(clients *ClientSet) {
	if p.active != nil {
		p.active.cancel()
	}
	for name := range clients.states.Seq2() {
		mu := clients.commitLock(name)
		mu.Lock()
		clients.removeMirror(name)
		mu.Unlock()
	}
}

func (clients *ClientSet) removeMirror(name string) {
	clients.allTools.Del(name)
	clients.allPrompts.Del(name)
	clients.allResources.Del(name)
	if _, ok := clients.states.Take(name); ok {
		clients.broker.Publish(pubsub.DeletedEvent, Event{Type: EventStateChanged, Name: name})
	}
}

func (p *workerProxy) arm(clients *ClientSet) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armLocked(clients)
}

func (p *workerProxy) armLocked(clients *ClientSet) {
	if p.closed || (p.active != nil && p.active.cfg == nil) {
		return
	}
	p.clearLocked(clients)
	ctx, cancel := context.WithCancel(context.Background())
	p.active = &workerGeneration{
		ctx: ctx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{}),
		versions: make(map[string]uint64), auth: make(map[string]uint64),
	}
}

func (p *workerProxy) initialize(ctx context.Context, clients *ClientSet, cfg *config.ConfigStore) {
	p.mu.Lock()
	p.armLocked(clients)
	g := p.active
	if g == nil {
		p.mu.Unlock()
		return
	}
	g.cfg = cfg
	p.mu.Unlock()
	_ = p.initializeGeneration(ctx, clients, g)
}

func (p *workerProxy) reinitialize(ctx context.Context, clients *ClientSet, cfg *config.ConfigStore) error {
	p.mu.Lock()
	g := p.active
	if g != nil && g.err != nil {
		// NOTE: A failed handshake cancels the MCP generation, not the worker.
		p.armLocked(clients)
		g = p.active
		g.cfg = cfg
		p.mu.Unlock()
		return p.initializeGeneration(ctx, clients, g)
	}
	p.mu.Unlock()
	_, err := clients.callWorker(ctx, g, "mcp.reinitialize", p.runtimeRequest(cfg))
	return err
}

func (p *workerProxy) initializeGeneration(ctx context.Context, clients *ClientSet, g *workerGeneration) error {
	cfg := g.cfg
	// Bind requests to the actual worker, not just to a local counter. A
	// delayed request reaching a replacement process will be rejected there.
	var id string
	var err error
	if p.client != nil {
		handshake, cancel := context.WithTimeout(ctx, workerControlTimeout)
		stop := context.AfterFunc(g.ctx, cancel)
		err = p.client.Request(handshake, "mcp.generation", nil, &id)
		stop()
		cancel()
	}
	if id == "" && err == nil {
		err = errNoWorker
	}
	p.mu.Lock()
	if g != p.active {
		p.mu.Unlock()
		return context.Canceled
	}
	clients.PruneSessionChoices(cfg.Config().MCP)
	choices := clients.choices.Copy()
	g.id = id
	close(g.ready)
	p.mu.Unlock()
	if err == nil {
		req := p.runtimeRequest(cfg)
		req.Choices = choices
		_, err = clients.callWorker(ctx, g, "mcp.initialize", req)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active != g {
		return context.Canceled
	}
	g.err = err
	close(g.done)
	if err != nil {
		slog.Error("Failed to initialize MCP sandbox worker")
		p.clearLocked(clients)
	}
	return err
}

func (p *workerProxy) current() *workerGeneration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active
}

func (p *workerProxy) wait(ctx context.Context) error {
	g := p.current()
	if g == nil {
		return nil
	}
	select {
	case <-g.done:
	case <-g.ctx.Done():
	case <-ctx.Done():
		return ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if g != p.active {
		return context.Canceled
	}
	return g.err
}

func (clients *ClientSet) requestWorker(ctx context.Context, method string, req workerRequest) (workerReply, error) {
	return clients.callWorker(ctx, clients.proxy.current(), method, req)
}

func (clients *ClientSet) callWorker(ctx context.Context, g *workerGeneration, method string, req workerRequest) (workerReply, error) {
	var reply workerReply
	if g == nil {
		return reply, errNoWorker
	}
	select {
	case <-g.ready:
	case <-g.ctx.Done():
		return reply, context.Canceled
	case <-ctx.Done():
		return reply, ctx.Err()
	}
	if g.id == "" || g.ctx.Err() != nil {
		return reply, errNoWorker
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(g.ctx, cancel)
	defer stop()
	req.Generation = g.id
	p := clients.proxy
	if err := p.client.Request(ctx, method, req, &reply); err != nil {
		return workerReply{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if g != p.active || g.ctx.Err() != nil {
		return workerReply{}, context.Canceled
	}
	for _, s := range reply.Servers {
		clients.applyWorkerServer(g, s)
	}
	switch method {
	case "mcp.reinitialize", "mcp.attach":
		clients.PruneSessionChoices(g.cfg.Config().MCP)
	case "mcp.enable", "mcp.disable":
		if reply.Error == "" {
			clients.recordSessionChoice(g.cfg, req, method == "mcp.disable")
		}
	}
	return reply, remoteError(reply.Error)
}

func remoteError(text string) error {
	switch text {
	case "":
		return nil
	case context.Canceled.Error():
		return context.Canceled
	case context.DeadlineExceeded.Error():
		return context.DeadlineExceeded
	default:
		return errors.New(text)
	}
}

func (clients *ClientSet) updateWorker(ctx context.Context, method string, req workerRequest) {
	if _, err := clients.requestWorker(ctx, method, req); err != nil && ctx.Err() == nil {
		slog.Warn("Failed to update MCP worker", "method", method)
	}
}

// WorkerEvent accepts callbacks only from the generation being mirrored.
// Channel messages use the private stream, just as in the in-process case.
func (clients *ClientSet) WorkerEvent(ctx context.Context, method string, data []byte) ([]byte, error) {
	p := clients.proxy
	if p == nil || method != "mcp.event" {
		return nil, errors.New("unknown MCP worker event")
	}
	return shim.Handle(func(ctx context.Context, ev workerEvent) (struct{}, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		g := p.active
		if g == nil || g.id == "" || ev.Generation != g.id || g.ctx.Err() != nil || ctx.Err() != nil {
			return struct{}{}, context.Canceled
		}
		switch ev.Type {
		case EventStateChanged:
			if ev.Server == nil || ev.Server.Name != ev.Name {
				return struct{}{}, errors.New("invalid MCP worker state")
			}
			clients.applyWorkerServer(g, *ev.Server)
		case EventToolsListChanged, EventPromptsListChanged, EventResourcesListChanged:
			clients.broker.Publish(pubsub.UpdatedEvent, Event{Type: ev.Type, Name: ev.Name})
		case EventChannelMessage:
			if channelEnabled(g.cfg.Overrides().EnabledChannels, ev.Name) {
				clients.broker.PublishMustDeliver(ctx, pubsub.CreatedEvent, Event{Type: ev.Type, Name: ev.Name, ChannelMessage: ev.Channel})
			}
		default:
			return struct{}{}, errors.New("invalid MCP worker event type")
		}
		return struct{}{}, nil
	})(ctx, data)
}

// Apply replies and callbacks through the same revision check. The proxy
// lock orders generations; the commit lock keeps Tools and its source paired.
func (clients *ClientSet) applyWorkerServer(g *workerGeneration, s workerServer) {
	name := s.Name
	if s.Revision <= g.versions[name] {
		return
	}
	g.versions[name] = s.Revision
	mu := clients.commitLock(name)
	mu.Lock()
	defer mu.Unlock()
	if s.Removed {
		clients.removeMirror(name)
		return
	}
	info := ClientInfo{Name: name, State: s.State, Error: remoteError(s.Error), Counts: s.Counts, ConnectedAt: s.ConnectedAt, sourceID: s.SourceID}
	m, ok := g.cfg.Config().MCP[name]
	if s.State != StateDisabled && (!ok || s.ConfigID != configID(m)) {
		// A reload has overtaken this notification. Never attribute the old
		// catalog or auth prompt to the replacement definition.
		clients.removeMirror(name)
		return
	}
	switch s.State {
	case StateStarting:
		info.PendingConfig = &m
	case StateConnected:
		info.Client = &ClientSession{advertised: &mcp.InitializeResult{Instructions: s.Instructions}}
		info.Config = m
	case StateNeedsAuth:
		// The worker's server counter restarts at one in each process. Issue
		// a parent-local generation so old login dialogs cannot authorize it.
		clients.proxy.nextAuth++
		info.authGeneration = clients.proxy.nextAuth
		g.auth[name] = s.Auth
		info.PendingConfig = &m
	}
	clients.updateTools(m, name, s.Tools)
	clients.updatePrompts(name, s.Prompts)
	clients.updateResources(name, s.Resources)
	clients.states.Set(name, info)
	clients.broker.Publish(pubsub.UpdatedEvent, Event{Type: EventStateChanged, Name: name, State: s.State, Error: info.Error, Counts: s.Counts})
}

func (p *workerProxy) runtimeRequest(cfg *config.ConfigStore) workerRequest {
	for {
		revision := p.nextRuntime.Add(1)
		before := cfg.Config()
		runtime := make(config.MCPs)
		for name, m := range before.MCP {
			if cfg.IsRuntimeMCP(name) {
				runtime[name] = m
			}
		}
		if before == cfg.Config() {
			return workerRequest{Runtime: runtime, RuntimeRevision: revision}
		}
	}
}

func (clients *ClientSet) attachWorker(ctx context.Context, cfg *config.ConfigStore, names []string) <-chan struct{} {
	g := clients.proxy.current()
	req := clients.proxy.runtimeRequest(cfg)
	req.Names = slices.Clone(names)
	settled := make(chan struct{})
	go func() {
		defer close(settled)
		if _, err := clients.callWorker(ctx, g, "mcp.attach", req); err != nil && ctx.Err() == nil {
			slog.Warn("Failed to attach MCP servers in sandbox worker")
		}
	}()
	return settled
}

func (clients *ClientSet) enableWorker(ctx context.Context, cfg *config.ConfigStore, name string) error {
	m, ok := cfg.Config().MCP[name]
	if !ok {
		return fmt.Errorf("mcp '%s' not found in configuration", name)
	}
	req := clients.proxy.runtimeRequest(cfg)
	req.Name, req.ConfigID = name, configID(m)
	_, err := clients.requestWorker(ctx, "mcp.enable", req)
	return err
}
