package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/containermcp"
	"github.com/NaturalSelect/angela/internal/csync"
	mcpoauth "github.com/NaturalSelect/angela/internal/oauth/mcp"
	"github.com/NaturalSelect/angela/internal/shim"
)

const workerControlTimeout = 10 * time.Second

// Only editor-supplied definitions cross this boundary. The worker already
// has the trusted store and must use its own resolvers and OAuth persistence.
type workerRequest struct {
	Generation      string                   `json:"generation"`
	Name            string                   `json:"name,omitempty"`
	Names           []string                 `json:"names,omitempty"`
	Runtime         config.MCPs              `json:"runtime,omitempty"`
	RuntimeRevision uint64                   `json:"runtime_revision,omitempty"`
	Choices         map[string]sessionChoice `json:"choices,omitempty"`
	ConfigID        string                   `json:"config_id,omitempty"`
	Prompt          string                   `json:"prompt,omitempty"`
	Args            map[string]string        `json:"args,omitempty"`
	URI             string                   `json:"uri,omitempty"`
	Pending         uint64                   `json:"pending,omitempty"`
	Flow            string                   `json:"flow,omitempty"`
}

type workerReply struct {
	Servers   []workerServer      `json:"servers,omitempty"`
	Messages  []string            `json:"messages,omitempty"`
	Resources []*Resource         `json:"resources,omitempty"`
	Contents  []*ResourceContents `json:"contents,omitempty"`
	URL       string              `json:"url,omitempty"`
	Flow      string              `json:"flow,omitempty"`
	Stopped   []string            `json:"stopped,omitempty"`
	Error     string              `json:"error,omitempty"`
}

// Never marshal ClientInfo, ClientSession, connection inputs or transport
// errors. They can contain credentials, command lines and private URLs.
type workerServer struct {
	Name         string      `json:"name"`
	Revision     uint64      `json:"revision"`
	Removed      bool        `json:"removed,omitempty"`
	State        State       `json:"state"`
	Error        string      `json:"error,omitempty"`
	Counts       Counts      `json:"counts"`
	ConnectedAt  time.Time   `json:"connected_at"`
	Instructions string      `json:"instructions,omitempty"`
	SourceID     string      `json:"source_id,omitempty"`
	ConfigID     string      `json:"config_id,omitempty"`
	Auth         uint64      `json:"auth,omitempty"`
	Tools        []*Tool     `json:"tools,omitempty"`
	Prompts      []*Prompt   `json:"prompts,omitempty"`
	Resources    []*Resource `json:"resources,omitempty"`
}

type workerEvent struct {
	Generation string        `json:"generation"`
	Type       EventType     `json:"type"`
	Name       string        `json:"name"`
	Server     *workerServer `json:"server,omitempty"`
	Channel    string        `json:"channel,omitempty"`
}

type workerService struct {
	ctx             context.Context
	cancel          context.CancelFunc
	cfg             *config.ConfigStore
	generation      string
	ready           chan struct{}
	start           sync.Once
	serial          atomic.Uint64
	pending         sync.WaitGroup
	flows           *csync.Map[string, *workerFlow]
	runtimeMu       sync.Mutex
	runtimeRevision uint64
}

// NOTE: Bind choices to a definition without copying its credentials.
type sessionChoice struct {
	ConfigID string `json:"config_id"`
	Disabled bool   `json:"disabled"`
}

// NOTE: A server can disappear and return between service refreshes.
func (clients *ClientSet) PruneSessionChoices(servers config.MCPs) {
	for name, choice := range clients.choices.Seq2() {
		if m, ok := servers[name]; !ok || configID(m) != choice.ConfigID {
			clients.choices.CompareAndDelete(name, choice)
		}
	}
}

// NOTE: A delayed reply must not overwrite a newer choice or definition.
func (clients *ClientSet) recordSessionChoice(cfg *config.ConfigStore, req workerRequest, disabled bool) {
	m, ok := cfg.Config().MCP[req.Name]
	if !ok || configID(m) != req.ConfigID {
		return
	}
	info, ok := clients.GetState(req.Name)
	if !ok || (info.State == StateDisabled) != disabled {
		return
	}
	if disabled == m.Disabled {
		clients.choices.Del(req.Name)
		return
	}
	clients.choices.Set(req.Name, sessionChoice{ConfigID: req.ConfigID, Disabled: disabled})
}

func (clients *ClientSet) disabled(name string, m config.MCPConfig) bool {
	if choice, ok := clients.choices.Get(name); ok && choice.ConfigID == configID(m) {
		return choice.Disabled
	}
	return m.Disabled
}

func (clients *ClientSet) AuthInProgress() bool {
	return clients.worker != nil && clients.worker.flows.Len() != 0
}

// ServeWorker subscribes synchronously, including to the private channel
// stream. Initialization is a separate request from the parent.
func (clients *ClientSet) ServeWorker(ctx context.Context, peer shim.Client, cfg *config.ConfigStore) {
	ctx, cancel := context.WithCancel(ctx)
	w := &workerService{
		ctx: ctx, cancel: cancel, cfg: cfg, generation: rand.Text(),
		ready: make(chan struct{}), flows: csync.NewMap[string, *workerFlow](),
	}
	clients.worker = w
	events := clients.broker.Subscribe(ctx)
	w.pending.Go(func() {
		for ev := range events {
			if ctx.Err() != nil {
				return
			}
			e := ev.Payload
			msg := workerEvent{Generation: w.generation, Type: e.Type, Name: e.Name, Channel: e.ChannelMessage}
			if e.Type == EventStateChanged {
				server := clients.workerSnapshot(e.Name)
				msg.Server = &server
			}
			if err := peer.Request(ctx, "mcp.event", msg, nil); err != nil && ctx.Err() == nil {
				slog.Warn("Failed to forward MCP worker event", "type", e.Type)
			}
		}
	})
}

// Called under the commit lock. An opaque ID avoids exposing the resolver
// digest (which may fingerprint a single secret) to identify a tool source.
func (w *workerService) stamp(info *ClientInfo, prev ClientInfo) {
	info.revision = w.serial.Add(1)
	if info.State == StateConnected && (prev.sourceID == "" || !ConfigEqual(prev.Config, info.Config) || !prev.inputs.same(info.inputs)) {
		info.sourceID = rand.Text()
	}
	if info.State == StateDisabled {
		info.sourceID = ""
	}
}

// Match the raw definition already held on each side, without sending it
// back to the parent or evaluating any templates there.
func configID(m config.MCPConfig) string {
	data, _ := json.Marshal(m)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// NOTE: Even executable paths and image names can contain resolved secrets.
func workerError(err error, m config.MCPConfig) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return context.Canceled.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded.Error()
	case usesOAuth(m):
		return mcpoauth.SafeError(err).Error()
	case errors.Is(err, containermcp.ErrImageAndCompose):
		return containermcp.ErrImageAndCompose.Error()
	case errors.Is(err, errContainerConfig):
		return "Invalid MCP container configuration; check the image, volumes and network or the Compose file and service"
	case errors.Is(err, errContainerEndpoint):
		return "Cannot find the container engine; start Docker or Podman and check DOCKER_HOST or CONTAINER_HOST"
	case errors.Is(err, containermcp.ErrSandboxNeedsUnixSocket):
		return "The sandbox requires a Unix socket for the container engine; check DOCKER_HOST or CONTAINER_HOST"
	case errors.Is(err, containermcp.ErrSandboxSocketDenied):
		return "The sandbox blocks the container engine socket; review access before using --sandbox-allow-docker-socket"
	case errors.Is(err, containermcp.ErrImageNotLocal):
		return "A required container image is not present locally; pull it with Docker or Podman before starting the server"
	case errors.Is(err, errContainerStart):
		return "Cannot start the MCP container; check Docker or Podman access, socket permissions and service settings"
	case m.Type == config.MCPStdio:
		switch {
		case errors.Is(err, errStdioCommand):
			return errStdioCommand.Error()
		case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
			return "MCP server executable not found; check the command and PATH"
		case errors.Is(err, os.ErrPermission):
			return "Permission denied launching the MCP server; check executable permissions and sandbox access"
		case errors.Is(err, exec.ErrDot):
			return "MCP server executable resolves relative to the working directory; use an absolute path"
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return fmt.Sprintf("MCP server exited during startup (exit code %d); check the command, arguments and environment", exit.ExitCode())
		}
	}
	return "MCP operation failed in the sandbox worker"
}

func (clients *ClientSet) workerSnapshot(name string) workerServer {
	mu := clients.commitLock(name)
	mu.Lock()
	defer mu.Unlock()
	info, ok := clients.states.Get(name)
	if !ok {
		return workerServer{Name: name, Revision: clients.worker.serial.Add(1), Removed: true}
	}
	m, _ := info.authConfig()
	s := workerServer{
		Name: name, Revision: info.revision, State: info.State, Counts: info.Counts,
		ConnectedAt: info.ConnectedAt, Error: workerError(info.Error, m), Auth: info.authGeneration,
		SourceID: info.sourceID, ConfigID: configID(m),
	}
	if info.Client != nil {
		s.Instructions = info.Client.InitializeResult().Instructions
	}
	s.Tools, _ = clients.allTools.Get(name)
	s.Prompts, _ = clients.allPrompts.Get(name)
	s.Resources, _ = clients.allResources.Get(name)
	return s
}

// WorkerRequest handles only the parent-to-worker MCP control plane. Tool
// execution goes through the ordinary worker tool dispatcher, not this RPC.
func (clients *ClientSet) WorkerRequest(ctx context.Context, method string, data []byte) ([]byte, error) {
	w := clients.worker
	if w == nil || w.ctx.Err() != nil || ctx.Err() != nil {
		return nil, context.Canceled
	}
	if method == "mcp.generation" {
		return json.Marshal(w.generation)
	}
	return shim.Handle(func(ctx context.Context, req workerRequest) (workerReply, error) {
		if req.Generation != w.generation {
			return workerReply{}, context.Canceled
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(w.ctx, cancel)
		defer stop()
		return clients.dispatchWorker(ctx, method, req)
	})(ctx, data)
}

// Attach is asynchronous. A delayed attach must not replace a definition
// from a later attach or reload. Only runtime definitions are mutable here.
func (clients *ClientSet) installRuntime(req workerRequest) {
	w := clients.worker
	w.runtimeMu.Lock()
	defer w.runtimeMu.Unlock()
	if req.RuntimeRevision <= w.runtimeRevision {
		return
	}
	w.runtimeRevision = req.RuntimeRevision
	if len(req.Runtime) != 0 {
		w.cfg.AddRuntimeMCP(req.Runtime)
	}
	clients.PruneSessionChoices(w.cfg.Config().MCP)
}

func (clients *ClientSet) disableInWorker(ctx context.Context, req workerRequest) error {
	w := clients.worker
	// NOTE: Reload must see the choice before teardown, and Close must
	// still wait for the detached session.
	var retire func()
	mu := clients.commitLock(req.Name)
	w.runtimeMu.Lock()
	mu.Lock()
	clients.attemptsMu.Lock()
	current, exists := w.cfg.Config().MCP[req.Name]
	if !clients.closed && ctx.Err() == nil && exists && configID(current) == req.ConfigID {
		w.pending.Add(1)
		_, retire = clients.stopServerLocked(req.Name, reinitDisable)
		clients.recordSessionChoice(w.cfg, req, true)
	}
	clients.attemptsMu.Unlock()
	mu.Unlock()
	w.runtimeMu.Unlock()
	if retire == nil {
		return context.Canceled
	}
	defer w.pending.Done()
	retire()
	return nil
}

func (clients *ClientSet) dispatchWorker(ctx context.Context, method string, req workerRequest) (workerReply, error) {
	w := clients.worker
	cfg := w.cfg
	var reply workerReply
	var err error
	name := req.Name
	names := []string{name}
	if method == "mcp.initialize" {
		clients.installRuntime(req)
		// NOTE: Restore choices before any request can start a transport.
		w.start.Do(func() {
			if len(req.Choices) != 0 {
				clients.choices.Reset(req.Choices)
				clients.PruneSessionChoices(cfg.Config().MCP)
			}
			close(w.ready)
		})
	} else {
		select {
		case <-w.ready:
		case <-ctx.Done():
			return reply, ctx.Err()
		}
	}
	switch method {
	case "mcp.initialize", "mcp.reinitialize":
		if method == "mcp.initialize" {
			clients.Initialize(ctx, cfg)
		} else {
			clients.installRuntime(req)
			err = clients.Reinitialize(w.ctx, cfg)
		}
		// Generations outlive removal, so include tombstones for deletions.
		names = slices.Collect(maps.Keys(clients.gens.Copy()))
	case "mcp.attach":
		clients.installRuntime(req)
		names = req.Names
		select {
		case <-clients.Attach(w.ctx, cfg, names):
		case <-ctx.Done():
			return reply, ctx.Err()
		}
	case "mcp.enable":
		clients.installRuntime(req)
		// The Docker toggle stages its built-in definition in memory before
		// it is persisted, so it may not be in the worker's store yet.
		if name == config.DockerMCPName && req.ConfigID == configID(config.DockerMCPConfig()) && !cfg.Config().IsDockerMCPEnabled() {
			_, err = cfg.PrepareDockerMCPConfig()
		}
		if err == nil && req.ConfigID != configID(cfg.Config().MCP[name]) {
			return reply, context.Canceled
		}
		if err == nil {
			err = clients.InitializeSingle(ctx, name, cfg)
		}
	case "mcp.disable":
		err = clients.disableInWorker(ctx, req)
	case "mcp.stopContainers":
		reply.Stopped = clients.StopContainerServers(cfg, func(name string) error {
			if slices.Contains(req.Names, name) {
				return errors.New("container MCP stopped for sandbox transition")
			}
			return nil
		})
		names = reply.Stopped
	case "mcp.refreshTools":
		clients.RefreshTools(ctx, cfg, name)
	case "mcp.refreshPrompts":
		clients.RefreshPrompts(ctx, name)
	case "mcp.refreshResources":
		clients.RefreshResources(ctx, name)
	case "mcp.getPrompt", "mcp.readResource", "mcp.listResources":
		if req.ConfigID != configID(cfg.Config().MCP[name]) {
			return reply, context.Canceled
		}
		switch method {
		case "mcp.getPrompt":
			reply.Messages, err = clients.GetPromptMessages(ctx, cfg, name, req.Prompt, req.Args)
		case "mcp.readResource":
			reply.Contents, err = clients.ReadResource(ctx, cfg, name, req.URI)
		case "mcp.listResources":
			reply.Resources, err = clients.ListResources(ctx, cfg, name)
		}
	case "mcp.authURL":
		reply.URL = clients.MCPAuthURL(name)
		return reply, nil
	case "mcp.authenticate", "mcp.beginAuth":
		if req.ConfigID != configID(cfg.Config().MCP[name]) {
			return reply, context.Canceled
		}
		switch {
		case method == "mcp.beginAuth":
			reply.Flow, err = clients.startWorkerFlow(name)
		case req.Pending != 0:
			err = clients.AuthenticatePendingMCP(ctx, cfg, PendingAuthServer{Name: name, Generation: req.Pending})
		default:
			err = clients.AuthenticateMCP(ctx, cfg, name)
		}
	case "mcp.finishAuth", "mcp.abortAuth":
		err = w.finishFlow(ctx, req.Flow, method == "mcp.abortAuth")
	default:
		return reply, errors.New("unknown MCP worker request")
	}
	if ctx.Err() != nil {
		if reply.Flow != "" {
			_ = w.finishFlow(ctx, reply.Flow, true)
		}
		return workerReply{}, ctx.Err()
	}
	if err == nil && method == "mcp.enable" {
		w.runtimeMu.Lock()
		clients.recordSessionChoice(cfg, req, false)
		w.runtimeMu.Unlock()
	}
	// A synchronous caller must see at least this revision before returning,
	// even if the asynchronous notification is still in flight.
	for _, n := range names {
		reply.Servers = append(reply.Servers, clients.workerSnapshot(n))
	}
	reply.Error = workerError(err, cfg.Config().MCP[name])
	return reply, nil
}
