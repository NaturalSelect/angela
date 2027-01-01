package mcp

import (
	"context"
	"log/slog"
	"maps"
	"slices"

	"github.com/NaturalSelect/angela/internal/config"
)

// reinitAction describes how to reconcile one MCP server against the
// current config.
type reinitAction int

const (
	reinitDetach reinitAction = iota
	reinitDisable
	reinitRemove
	reinitStart
)

// reconcile diffs running MCP state against the current config and returns
// the action to take for each server. The raw config alone cannot tell
// whether the same template now refers to different connection inputs.
//
// The config a server last connected with lives on its ClientInfo (Config),
// and the config an in-flight attempt is connecting with lives on
// PendingConfig. Reconcile compares the live config against whichever is
// relevant for the server's state:
//
//   - A starting server is left alone only while it is connecting with the
//     current config. If the config changed since it started, it restarts so
//     the new config takes effect instead of being lost to the in-flight
//     attempt.
//   - A connected server restarts when its config differs from the one it
//     connected with.
//   - Every other state (new, errored, needs-auth, disabled) restarts: new
//     and disabled servers carry no config, and retrying a failed server on
//     each config write is the desired recovery path.
//
// Servers gone from config are removed entirely. In a worker, an explicit
// session choice takes precedence over the same definition's default.
func (clients *ClientSet) reconcile(cfg *config.ConfigStore, current config.MCPs, running map[string]ClientInfo) map[string]reinitAction {
	actions := map[string]reinitAction{}

	// Servers no longer in config are removed entirely.
	for name := range running {
		if _, exists := current[name]; !exists {
			actions[name] = reinitRemove
		}
	}

	for name, m := range current {
		info, exists := running[name]
		if clients.disabled(name, m) {
			if exists && info.State != StateDisabled {
				actions[name] = reinitDisable
			}
			continue
		}

		if exists {
			switch info.State {
			case StateStarting:
				// Restart only if the config changed since this attempt
				// started; otherwise let the in-flight attempt settle so
				// rapid writes don't pile up overlapping init goroutines.
				if info.PendingConfig != nil && ConfigEqual(*info.PendingConfig, m) && info.pendingInputs.current(cfg, name, m) {
					continue
				}
			case StateConnected:
				if ConfigEqual(info.Config, m) && info.inputs.current(cfg, name, m) {
					continue
				}
			}
		}
		actions[name] = reinitStart
	}

	return actions
}

// Reinitialize reconciles running MCP servers against the current config.
// Servers added since the last call are started, servers removed are torn
// down, and servers whose config changed are restarted. Unchanged servers
// keep their existing sessions.
//
// At most one reconciliation runs per set. A config write mid-run sets a
// dirty flag and returns; the running reconciliation loops once more to
// pick up the newer state. This coalesces a burst of rapid writes into at
// most two reconciles instead of queueing a redundant no-op pass per write,
// while still guaranteeing the final state reflects the latest config.
func (clients *ClientSet) Reinitialize(ctx context.Context, cfg *config.ConfigStore) {
	if clients.proxy != nil {
		clients.updateWorker(ctx, "mcp.reinitialize", clients.proxy.runtimeRequest(cfg))
		return
	}
	clients.reinitMu.Lock()
	if clients.reinitRunning {
		clients.reinitDirty = true
		clients.reinitMu.Unlock()
		return
	}
	clients.reinitRunning = true
	clients.reinitMu.Unlock()

	for {
		clients.reconcileOnce(ctx, cfg)

		clients.reinitMu.Lock()
		if !clients.reinitDirty {
			clients.reinitRunning = false
			clients.reinitMu.Unlock()
			return
		}
		clients.reinitDirty = false
		clients.reinitMu.Unlock()
	}
}

// RunningWithDifferentConfig reports whether name is connected, or connecting,
// with a config other than m. Restarting it would close a session something
// else may be using.
func (clients *ClientSet) RunningWithDifferentConfig(name string, m config.MCPConfig) bool {
	info, ok := clients.states.Get(name)
	if !ok {
		return false
	}
	switch info.State {
	case StateConnected:
		return !ConfigEqual(info.Config, m)
	case StateStarting:
		return info.PendingConfig != nil && !ConfigEqual(*info.PendingConfig, m)
	}
	return false
}

// NOTE: A same-input attempt can advance gen without replacing the
// session. Check the installed session itself after consulting the store.
func (clients *ClientSet) currentSession(cfg *config.ConfigStore, name string, m config.MCPConfig, session *ClientSession) bool {
	info, _ := clients.states.Get(name)
	if info.Config.Type != "" && !ConfigEqual(info.Config, m) {
		return false
	}
	if !info.inputs.current(cfg, name, m) {
		return false
	}
	current, _ := clients.sessions.Get(name)
	return current == session
}

// Attach starts connecting the named servers, which must already be in the
// config, and returns a channel that closes once every attempt for them has
// settled. A server that is already connected with the same config is left
// alone. A server whose attempt is already in flight is not restarted, but the
// channel still waits for that attempt.
//
// NOTE: Attach never blocks. The caller decides how long to wait, so a server
// that is slow or stuck cannot hold up a request. ctx is the lifetime of the
// sessions it starts, so it must outlive the request that asked for them.
func (clients *ClientSet) Attach(ctx context.Context, cfg *config.ConfigStore, names []string) <-chan struct{} {
	if clients.proxy != nil {
		return clients.attachWorker(ctx, cfg, names)
	}
	clients.attachMu.Lock()
	current, running, gens := clients.reconcileSnapshot(cfg)
	wanted := make(config.MCPs, len(names))
	runningWanted := make(map[string]ClientInfo, len(names))
	for _, name := range names {
		if m, ok := current[name]; ok {
			wanted[name] = m
		}
		if info, ok := running[name]; ok {
			runningWanted[name] = info
		}
	}

	for name, action := range clients.reconcile(cfg, wanted, runningWanted) {
		switch action {
		case reinitDisable:
			clients.stopServer(name, cfg, reinitDisable)
		case reinitStart:
			m := wanted[name]
			slog.Info("Connecting MCP server", "name", name)
			clients.goInitClient(ctx, cfg, name, m, gens[name], nil)
		}
	}
	var pending []<-chan struct{}
	for _, name := range names {
		if done := clients.attemptDone(name); done != nil {
			pending = append(pending, done)
		}
	}
	clients.attachMu.Unlock()

	settled := make(chan struct{})
	go func() {
		defer close(settled)
		for _, done := range pending {
			select {
			case <-done:
			case <-ctx.Done():
				return
			}
		}
	}()
	return settled
}

// NOTE: A removal must see StateStarting if an attempt has already
// checked the old config, even if the server has never connected.
// Capture generations in the same critical section, even for names
// without a state entry. A removed server can have a nonzero generation.
func (clients *ClientSet) reconcileSnapshot(cfg *config.ConfigStore) (config.MCPs, map[string]ClientInfo, map[string]uint64) {
	clients.attemptsMu.Lock()
	defer clients.attemptsMu.Unlock()
	return cfg.Config().MCP, clients.states.Copy(), clients.gens.Copy()
}

// reconcileOnce applies one reconciliation pass against the current config.
func (clients *ClientSet) reconcileOnce(ctx context.Context, cfg *config.ConfigStore) {
	current, running, gens := clients.reconcileSnapshot(cfg)
	actions := clients.reconcile(cfg, current, running)
	for name, action := range actions {
		switch action {
		case reinitRemove:
			slog.Info("Removing MCP server no longer in config", "name", name)
			clients.stopServer(name, cfg, reinitRemove)
		case reinitDisable:
			slog.Info("Disabling MCP server", "name", name)
			clients.stopServer(name, cfg, reinitDisable)
		case reinitStart:
			m := current[name]
			if _, exists := clients.states.Get(name); exists {
				slog.Info("Re-initializing MCP server after config change", "name", name)
			} else {
				slog.Info("Initializing new MCP server after config change", "name", name)
			}
			clients.goInitClient(ctx, cfg, name, m, gens[name], nil)
		}
	}
}

// removeServer fully tears down an MCP server and deletes its state
// entry. Unlike DisableSingle (which keeps the entry as StateDisabled),
// this is for servers that no longer exist in config at all.
//
// NOTE: The generation is kept so it stays monotonic. Deleting it resets it
// to 0, and a stale in-flight attempt that captured 0 would then pass the
// currentGen check and resurrect the removed server.
func (clients *ClientSet) removeServer(name string) {
	clients.stopServer(name, nil, reinitRemove)
}

// ConfigEqual reports whether two MCPConfig values are equal, ignoring
// the internally-managed OAuthToken field. Field-by-field rather than
// reflect.DeepEqual so the comparison is explicit about what matters.
// TestMCPConfigEqualExhaustive guards against drift: it fails at test
// time if a new field is added to MCPConfig without a decision about
// whether it participates here.
func ConfigEqual(a, b config.MCPConfig) bool {
	return a.Command == b.Command &&
		maps.Equal(a.Env, b.Env) &&
		slices.Equal(a.Args, b.Args) &&
		a.Type == b.Type &&
		a.URL == b.URL &&
		a.Disabled == b.Disabled &&
		slices.Equal(a.DisabledTools, b.DisabledTools) &&
		slices.Equal(a.EnabledTools, b.EnabledTools) &&
		a.Timeout == b.Timeout &&
		maps.Equal(a.Headers, b.Headers) &&
		a.OAuth == b.OAuth &&
		a.OAuthClientID == b.OAuthClientID &&
		a.OAuthClientSecret == b.OAuthClientSecret &&
		a.OAuthCallbackPort == b.OAuthCallbackPort &&
		a.Image == b.Image &&
		a.Compose == b.Compose &&
		a.Service == b.Service &&
		slices.Equal(a.Volumes, b.Volumes) &&
		a.Network == b.Network &&
		a.Workdir == b.Workdir
}
