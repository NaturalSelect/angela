// Package mcp provides functionality for managing Model Context Protocol (MCP)
// clients within the Angela application.
package mcp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/containermcp"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/executil"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/lock"
	"github.com/NaturalSelect/angela/internal/oauth"
	mcpoauth "github.com/NaturalSelect/angela/internal/oauth/mcp"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/version"
)

// parseLevel converts an MCP logging level string to a slog.Level. The
// entire MCP logging feature is deprecated per SEP-2577 but remains
// functional; servers may still send log notifications during the
// deprecation window.
func parseLevel(level string) slog.Level {
	switch level {
	case "info":
		return slog.LevelInfo
	case "notice":
		return slog.LevelInfo
	case "warning":
		return slog.LevelWarn
	default:
		return slog.LevelDebug
	}
}

// ClientSession wraps an mcp.ClientSession with a context cancel function so
// that the context created during session establishment is properly cleaned up
// on close.
type ClientSession struct {
	*mcp.ClientSession
	cancel       context.CancelFunc
	oauthHandler *mcpoauth.Handler
	// NOTE: Rejected requests can require a newer grant.
	cfg *config.ConfigStore
}

// Close cancels the session context and then closes the underlying session.
func (s *ClientSession) Close() error {
	s.cancel()
	if s.oauthHandler != nil {
		s.oauthHandler.Close()
	}
	return s.safeError("close", s.ClientSession.Close())
}

// NOTE: Only local method names are safe, never tool names or URIs.
func (s *ClientSession) safeError(method string, err error) error {
	if err == nil || s.oauthHandler == nil {
		return err
	}
	return fmt.Errorf("MCP %s: %w", method, mcpoauth.SafeError(err))
}

// ClientSet manages the MCP sessions and registries for one workspace.
// Use NewClientSet to create an independent set.
type ClientSet struct {
	sessions     *csync.Map[string, *ClientSession]
	states       *csync.Map[string, ClientInfo]
	authURLs     *csync.Map[string, *mcpoauth.Handler]
	allTools     *csync.Map[string, []*Tool]
	allPrompts   *csync.Map[string, []*Prompt]
	allResources *csync.Map[string, []*Resource]
	broker       *pubsub.Broker[Event]

	initOnce sync.Once
	initDone chan struct{}

	// initStarted records whether Initialize has been armed. WaitForInit only
	// blocks once initialization is expected; coordinators built outside app
	// startup never arm it and so must not wait forever.
	initMu      sync.Mutex
	initStarted bool

	// renewMus serializes lazy session renewals per server so concurrent tool
	// calls cannot race to rebuild the same session.
	renewMusMu sync.Mutex
	renewMus   map[string]*sync.Mutex

	// gens hands out a per-server generation number. teardown bumps a
	// server's generation; an init goroutine captures it at launch and only
	// commits its session if the generation is still current. A config
	// change that restarts a server mid-connect thus invalidates the
	// in-flight attempt instead of letting it register a stale session.
	gens *csync.Map[string, uint64]

	// commitMus holds one mutex per server. teardown and every generation-
	// gated publish take it, so a check and the publish it gates cannot be
	// split by a teardown.
	commitMusMu sync.Mutex
	commitMus   map[string]*sync.Mutex

	// suppressMus serializes browser-suppression per server so only one
	// remote (server-driven) OAuth flow is active for a server at a time.
	suppressMus *csync.Map[string, *sync.Mutex]

	// Attach waits for each server's latest initialization attempt to settle.
	attemptsMu sync.Mutex
	attempts   map[string]chan struct{}
	// Serialize Attach so a second caller cannot see a starting server
	// before its attempt is registered.
	attachMu sync.Mutex

	// Reconciliation flags are guarded by reinitMu.
	reinitMu      sync.Mutex
	reinitRunning bool
	reinitDirty   bool

	// newSession creates a client session. It is a seam so tests can exercise
	// connect and renewal races without spawning a real transport.
	newSession    func(context.Context, *config.ConfigStore, string, config.MCPConfig, uint64, config.VariableResolver, bool) (*ClientSession, error)
	openContainer func(context.Context, containermcp.Endpoint, containermcp.Group) (containerSession, error)
}

// NewClientSet returns an empty set with its own event broker and init gate.
func NewClientSet() *ClientSet {
	clients := &ClientSet{
		sessions:      csync.NewMap[string, *ClientSession](),
		states:        csync.NewMap[string, ClientInfo](),
		authURLs:      csync.NewMap[string, *mcpoauth.Handler](),
		allTools:      csync.NewMap[string, []*Tool](),
		allPrompts:    csync.NewMap[string, []*Prompt](),
		allResources:  csync.NewMap[string, []*Resource](),
		broker:        pubsub.NewBroker[Event](),
		initDone:      make(chan struct{}),
		renewMus:      make(map[string]*sync.Mutex),
		gens:          csync.NewMap[string, uint64](),
		commitMus:     make(map[string]*sync.Mutex),
		suppressMus:   csync.NewMap[string, *sync.Mutex](),
		attempts:      make(map[string]chan struct{}),
		openContainer: openContainerSession,
	}
	clients.newSession = clients.createSession
	return clients
}

// suppressBrowserKey marks a context as requesting the OAuth handler not
// open a local browser; the caller surfaces the authorization URL itself.
type suppressBrowserKey struct{}

// ArmInit marks that MCP initialization is expected so WaitForInit blocks
// until it completes. Call this synchronously before launching Initialize in a
// goroutine; otherwise WaitForInit could observe the not-yet-started state and
// return early, letting the tool list be read before MCP tools register.
func (clients *ClientSet) ArmInit() {
	clients.initMu.Lock()
	clients.initStarted = true
	clients.initMu.Unlock()
}

// DisarmInit undoes ArmInit so WaitForInit stops blocking and returns
// immediately. It exists for tests in other packages that arm the gate
// without ever running Initialize and must not leak a permanently-blocking
// gate into the rest of the test binary. Production code never needs it.
func (clients *ClientSet) DisarmInit() {
	clients.initMu.Lock()
	clients.initStarted = false
	clients.initMu.Unlock()
}

// renewLock returns the per-server mutex used to serialize session renewals,
// creating it on first use.
func (clients *ClientSet) renewLock(name string) *sync.Mutex {
	clients.renewMusMu.Lock()
	defer clients.renewMusMu.Unlock()
	mu, ok := clients.renewMus[name]
	if !ok {
		mu = &sync.Mutex{}
		clients.renewMus[name] = mu
	}
	return mu
}

// commitLock returns the per-server mutex that orders publishes against
// teardown, creating it on first use.
func (clients *ClientSet) commitLock(name string) *sync.Mutex {
	clients.commitMusMu.Lock()
	defer clients.commitMusMu.Unlock()
	mu, ok := clients.commitMus[name]
	if !ok {
		mu = &sync.Mutex{}
		clients.commitMus[name] = mu
	}
	return mu
}

// State represents the current state of an MCP client
type State int

const (
	StateDisabled State = iota
	StateStarting
	StateConnected
	StateError
	StateNeedsAuth
)

func (s State) String() string {
	switch s {
	case StateDisabled:
		return "disabled"
	case StateStarting:
		return "starting"
	case StateConnected:
		return "connected"
	case StateError:
		return "error"
	case StateNeedsAuth:
		return "needs auth"
	default:
		return "unknown"
	}
}

// EventType represents the type of MCP event
type EventType uint

const (
	EventStateChanged EventType = iota
	EventToolsListChanged
	EventPromptsListChanged
	EventResourcesListChanged
	// EventChannelMessage is published when a channel server pushes a
	// notifications/claude/channel event. ChannelMessage carries the rendered,
	// escaped <channel> element ready for injection into the session.
	EventChannelMessage
)

// Event represents an event in the MCP system
type Event struct {
	Type   EventType
	Name   string
	State  State
	Error  error
	Counts Counts
	// ChannelMessage is set only for EventChannelMessage: the fully rendered
	// and escaped <channel>...</channel> element to inject into the session.
	ChannelMessage string
}

// Counts number of available tools, prompts, etc.
type Counts struct {
	Tools     int
	Prompts   int
	Resources int
}

// ClientInfo holds information about an MCP client's state.
type ClientInfo struct {
	Name        string
	State       State
	Error       error
	Client      *ClientSession
	Counts      Counts
	ConnectedAt time.Time

	// Config is the configuration the server last successfully connected
	// with. Reconcile compares it against the live config to decide whether
	// a connected server needs a restart. It is recorded by updateState on
	// StateConnected and cleared on StateDisabled, so it never has to be
	// synced by hand.
	Config config.MCPConfig

	// PendingConfig is the configuration an in-flight initialization is
	// connecting with. It is set on StateStarting so a config change that
	// arrives mid-connect is compared against the attempt actually in
	// progress rather than the last successful one, which would leave the
	// server skipped as "starting" and never restarted for the new config.
	PendingConfig *config.MCPConfig
}

// SubscribeEvents returns a channel for MCP events.
//
// Channel messages carry no session identity. Until they can be routed to
// their intended session, exclude them from the shared event stream.
func (clients *ClientSet) SubscribeEvents(ctx context.Context) <-chan pubsub.Event[Event] {
	raw := clients.broker.Subscribe(ctx)
	filtered := make(chan pubsub.Event[Event], 64)
	go func() {
		defer close(filtered)
		for ev := range raw {
			if ev.Payload.Type == EventChannelMessage {
				continue
			}
			select {
			case filtered <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return filtered
}

// GetStates returns the current state of all MCP clients
func (clients *ClientSet) GetStates() map[string]ClientInfo {
	return clients.states.Copy()
}

// GetState returns the state of a specific MCP client
func (clients *ClientSet) GetState(name string) (ClientInfo, bool) {
	return clients.states.Get(name)
}

// Close closes all MCP clients. This should be called during application shutdown.
func (clients *ClientSet) Close(ctx context.Context) error {
	var wg sync.WaitGroup
	for name, session := range clients.sessions.Seq2() {
		wg.Go(func() {
			done := make(chan error, 1)
			go func() {
				done <- session.Close()
			}()
			select {
			case err := <-done:
				if err != nil &&
					!errors.Is(err, io.EOF) &&
					!errors.Is(err, context.Canceled) &&
					err.Error() != "signal: killed" {
					slog.Warn("Failed to shutdown MCP client", "name", name, "error", err)
				}
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
	// Clean up any remaining OAuth handlers.
	for _, h := range clients.authURLs.Seq2() {
		h.Close()
	}
	clients.broker.Shutdown()
	return nil
}

// Initialize initializes MCP clients based on the provided configuration.
func (clients *ClientSet) Initialize(ctx context.Context, cfg *config.ConfigStore) {
	clients.ArmInit()
	slog.Info("Initializing MCP clients")
	start := time.Now()

	var wg sync.WaitGroup
	// Initialize states for all configured MCPs
	for name, m := range cfg.Config().MCP {
		if m.Disabled {
			clients.updateState(name, StateDisabled, nil, nil, Counts{})
			slog.Debug("Skipping disabled MCP", "name", name)
			continue
		}

		// Set initial starting state
		wg.Add(1)
		clients.goInitClient(ctx, cfg, name, m, &wg)
	}
	wg.Wait()
	clients.initOnce.Do(func() { close(clients.initDone) })
	// Non-interactive runs wait for this to finish before sending a prompt, so
	// the total is the floor on their startup latency. Interactive runs do not
	// wait, but the total still explains when late-arriving tools show up.
	slog.Debug("Finished initializing MCP clients", "duration", time.Since(start).Truncate(time.Millisecond).String())
}

// WaitForInit blocks until MCP initialization is complete, i.e. until
// Initialize has finished and closed initDone. If initialization was never
// armed (ArmInit was not called, e.g. a coordinator built outside app
// startup), there is nothing to wait for and this returns nil immediately
// rather than blocking until ctx is cancelled.
func (clients *ClientSet) WaitForInit(ctx context.Context) error {
	clients.initMu.Lock()
	started := clients.initStarted
	clients.initMu.Unlock()
	if !started {
		return nil
	}
	select {
	case <-clients.initDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InitializeSingle initializes a single MCP client by name. Unlike
// [ClientSet.Initialize], it attempts to connect even if the server's
// config marks it Disabled: callers use it for the runtime
// MCP-enable action, whose entire purpose is to start a config-disabled
// server for the current session without persisting the change.
func (clients *ClientSet) InitializeSingle(ctx context.Context, name string, cfg *config.ConfigStore) error {
	m, exists := cfg.Config().MCP[name]
	if !exists {
		return fmt.Errorf("mcp '%s' not found in configuration", name)
	}

	return clients.initClient(ctx, cfg, name, m, clients.currentGen(name), cfg.Resolver())
}

// AuthenticateMCP initiates the OAuth flow for an MCP server that is in
// StateNeedsAuth. It creates the OAuth handler (which starts a local
// callback server), connects to the server (which triggers the browser
// auth flow on 401), and transitions to StateConnected on success.
func (clients *ClientSet) AuthenticateMCP(ctx context.Context, cfg *config.ConfigStore, name string) error {
	m, exists := cfg.Config().MCP[name]
	if !exists {
		return fmt.Errorf("mcp '%s' not found in configuration", name)
	}

	if !usesOAuth(m) {
		return fmt.Errorf("mcp '%s' does not use OAuth authentication", name)
	}

	clients.updateState(name, StateStarting, nil, nil, Counts{}, withPending(m))

	// This is the user-initiated flow, so permit the interactive browser
	// authorization the handler otherwise withholds during startup.
	ctx = mcpoauth.WithInteractive(ctx)

	// The OAuth handler persists the token automatically as it is
	// exchanged, so a successful connection has already saved it.
	_, err := clients.connectAndRegister(ctx, cfg, name, m, clients.currentGen(name), cfg.Resolver(), false)
	if err != nil {
		return err
	}
	return nil
}

// PendingAuthServer describes an MCP server awaiting OAuth.
type PendingAuthServer struct {
	Name string
	URL  string
}

// MCPAuthURL returns the current OAuth authorization URL for the named
// MCP, or empty if none is in progress.
func (clients *ClientSet) MCPAuthURL(name string) string {
	h, ok := clients.authURLs.Get(name)
	if !ok || h == nil {
		return ""
	}
	return h.AuthURL()
}

// PendingAuthMCPs returns MCP servers in StateNeedsAuth with their URLs.
func (clients *ClientSet) PendingAuthMCPs(cfg *config.ConfigStore) []PendingAuthServer {
	var pending []PendingAuthServer
	for name, info := range clients.states.Seq2() {
		if info.State == StateNeedsAuth {
			url := ""
			if m, ok := cfg.Config().MCP[name]; ok {
				url = m.URL
			}
			pending = append(pending, PendingAuthServer{Name: name, URL: url})
		}
	}
	slices.SortFunc(pending, func(a, b PendingAuthServer) int {
		return strings.Compare(a.Name, b.Name)
	})
	return pending
}

// BeginAuth starts the OAuth flow for a server in StateNeedsAuth but
// suppresses opening a local browser; the caller is responsible for
// surfacing the authorization URL (via [ClientSet.MCPAuthURL]) to the user.
// Call the returned finish function exactly once with the request context;
// it blocks until the flow completes and returns the result.
//
// Only one browser-suppressed flow per server may be in progress. The
// returned cancel function aborts the flow without waiting; use it when the
// caller's context is cancelled.
func (clients *ClientSet) BeginAuth(cfg *config.ConfigStore, name string) (finish func(ctx context.Context) error, cancel context.CancelFunc, err error) {
	m, exists := cfg.Config().MCP[name]
	if !exists {
		return nil, nil, fmt.Errorf("mcp '%s' not found in configuration", name)
	}
	if !usesOAuth(m) {
		return nil, nil, fmt.Errorf("mcp '%s' does not use OAuth authentication", name)
	}

	lock := clients.suppressLock(name)
	if !lock.TryLock() {
		return nil, nil, fmt.Errorf("mcp '%s' already has an authentication in progress", name)
	}

	flowCtx, flowCancel := context.WithCancel(context.Background())
	flowCtx = mcpoauth.WithInteractive(flowCtx)
	flowCtx = context.WithValue(flowCtx, suppressBrowserKey{}, true)

	finish = func(ctx context.Context) error {
		defer lock.Unlock()
		defer flowCancel()

		done := make(chan error, 1)
		go func() {
			done <- clients.runAuthFlow(flowCtx, cfg, name, m)
		}()

		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			flowCancel()
			<-done
			return ctx.Err()
		}
	}
	return finish, flowCancel, nil
}

// runAuthFlow executes the OAuth connect for BeginAuth with browser
// suppression enabled on the freshly created handler.
func (clients *ClientSet) runAuthFlow(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig) error {
	clients.updateState(name, StateStarting, nil, nil, Counts{}, withPending(m))
	_, err := clients.connectAndRegister(ctx, cfg, name, m, clients.currentGen(name), cfg.Resolver(), false)
	return err
}

// suppressLock returns the per-server mutex used to serialize
// browser-suppressed OAuth flows, creating it on first use.
func (clients *ClientSet) suppressLock(name string) *sync.Mutex {
	mu, ok := clients.suppressMus.Get(name)
	if !ok {
		mu = &sync.Mutex{}
		clients.suppressMus.Set(name, mu)
	}
	return mu
}

// initClient initializes a single MCP client with the given configuration.
// gen is the server generation captured when the attempt was launched; the
// resulting session is only committed if the generation is still current, so
// a config change that restarts the server mid-connect discards this attempt.
func (clients *ClientSet) initClient(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, resolver config.VariableResolver) error {
	if !clients.commitIfCurrent(name, gen, func() {
		clients.updateState(name, StateStarting, nil, nil, Counts{}, withPending(m))
	}) {
		return context.Canceled
	}
	_, err := clients.connectAndRegister(ctx, cfg, name, m, gen, resolver, false)
	if err != nil && usesOAuth(m) && isOAuthInitErr(err) {
		if clients.commitIfCurrent(name, gen, func() {
			clients.clearMCPData(name)
			clients.updateState(name, StateNeedsAuth, nil, nil, Counts{})
		}) {
			slog.Info("MCP server requires OAuth authentication", "name", name)
			return nil
		}
	}
	return err
}

// connectAndRegister creates a session, lists tools and prompts,
// registers them in the client set, and transitions to StateConnected.
// Returns the session so callers can perform post-processing (e.g.
// token persistence).
//
// gen is the generation captured when this attempt was launched. If the
// server was torn down since (generation bumped), the freshly built session
// is closed and discarded instead of being registered over whatever the
// newer attempt is doing. This is what makes a config change that lands
// mid-connect converge on the latest config rather than a stale one.
func (clients *ClientSet) connectAndRegister(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, resolver config.VariableResolver, renew bool) (*ClientSession, error) {
	session, err := clients.connectOnce(ctx, cfg, name, m, gen, resolver, renew)
	// NOTE: Retry once if a peer replaced the rejected token.
	if errors.Is(err, mcpoauth.ErrTokenReplaced) && ctx.Err() == nil && clients.currentGen(name) == gen {
		return clients.connectOnce(ctx, cfg, name, m, gen, resolver, renew)
	}
	return session, err
}

func (clients *ClientSet) connectOnce(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, resolver config.VariableResolver, renew bool) (*ClientSession, error) {
	channelOptIn := channelEnabled(cfg.Overrides().EnabledChannels, name)
	session, err := clients.newSession(ctx, cfg, name, m, gen, resolver, channelOptIn)
	if err != nil {
		return nil, err
	}

	// A teardown ran while we were connecting: a newer attempt owns this
	// server now. Bail before writing to any shared registry so we don't
	// clobber the newer attempt's registrations; just drop our own session.
	if clients.currentGen(name) != gen {
		slog.Debug("Discarding stale MCP session after config change", "name", name)
		closeSession(name, session)
		return nil, context.Canceled
	}

	// NOTE: Only editor-supplied servers get a bound on listing. The timeout
	// of a config-file server is documented as a connection timeout, and a
	// server that is slow to list must not start failing because of it.
	var listTimeout time.Duration
	if cfg.IsRuntimeMCP(name) {
		listTimeout = mcpTimeout(ctx, m)
	}
	var stopListing func() bool
	if session.oauthHandler != nil {
		// NOTE: The SDK detaches the refresh context during listing.
		stopListing = context.AfterFunc(ctx, session.oauthHandler.Close)
		defer stopListing()
	}
	fail := func(err error) (*ClientSession, error) {
		// NOTE: List errors already carry a sanitized operation name.
		if isOAuthInitErr(err) {
			err = clients.connectionError(name, gen, session.oauthHandler, err)
		}
		clients.failIfCurrent(name, gen, err)
		closeSession(name, session)
		return nil, err
	}
	toolList, err := listBounded(ctx, listTimeout, "tools", func(c context.Context) ([]*Tool, error) {
		return getTools(c, session)
	})
	if err != nil {
		return fail(err)
	}

	prompts, err := listBounded(ctx, listTimeout, "prompts", func(c context.Context) ([]*Prompt, error) {
		return getPrompts(c, session)
	})
	if err != nil {
		return fail(err)
	}

	// NOTE: Renewal clears the resource registry too.
	var resources []*Resource
	if renew {
		resources, err = listBounded(ctx, listTimeout, "resources", func(c context.Context) ([]*Resource, error) {
			return getResources(c, session)
		})
		if err != nil {
			return fail(err)
		}
	}

	// NOTE: Listing is read-only on purpose. A teardown that lands during
	// the network calls above must find nothing of ours to clean up, so
	// publish everything in one commit that rejects a stale generation.
	committed := clients.commitIfCurrent(name, gen, func() {
		// NOTE: Cancellation may have won while waiting for this lock.
		if (stopListing != nil && !stopListing()) || ctx.Err() != nil {
			err = ctx.Err()
			return
		}
		if stopListing != nil {
			session.oauthHandler.EndInteractive()
			session.cfg = cfg
		}
		counts := Counts{Tools: clients.updateTools(cfg, name, toolList), Prompts: len(prompts)}
		clients.updatePrompts(name, prompts)
		if renew {
			counts.Resources = clients.updateResources(name, resources)
		}
		clients.sessions.Set(name, session)
		clients.updateState(name, StateConnected, nil, session, counts, withConfig(m))
	})
	if err != nil {
		return fail(err)
	}
	if !committed {
		slog.Debug("Discarding stale MCP session after config change", "name", name)
		closeSession(name, session)
		return nil, context.Canceled
	}

	return session, nil
}

// listBounded runs list with ctx limited to timeout. A timeout of zero or
// less leaves ctx as the only bound.
//
// NOTE: The connect step has its own timeout, but a server that answers
// initialize and then never answers a list call would otherwise hold the
// attempt, and everything waiting on it, until ctx ends.
func listBounded[T any](ctx context.Context, timeout time.Duration, what string, list func(context.Context) (T, error)) (T, error) {
	if timeout <= 0 {
		return list(ctx)
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v, err := list(lctx)
	if err != nil && ctx.Err() == nil && errors.Is(lctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("listing %s timed out after %s", what, timeout)
	}
	return v, err
}

// DisableSingle disables and closes a single MCP client by name.
func (clients *ClientSet) DisableSingle(cfg *config.ConfigStore, name string) error {
	// teardown bumps the generation, invalidating any in-flight connect, and
	// the StateDisabled transition clears the recorded config so a later
	// re-enable (even with an unchanged config) is seen as new and restarts.
	clients.teardown(name)
	clients.updateState(name, StateDisabled, nil, nil, Counts{})
	slog.Info("Disabled mcp client", "name", name)
	return nil
}

// goInitClient launches initClient in a goroutine with panic recovery.
// Shared by Initialize and Reinitialize so the panic-to-state policy
// lives in one place. wg, if non-nil, is Done when the attempt finishes
// (success or failure); Initialize uses it to await startup. The goroutine
// captures the server's generation at launch so a concurrent teardown
// invalidates its result rather than letting it register a stale session.
func (clients *ClientSet) goInitClient(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, wg *sync.WaitGroup) {
	gen := clients.currentGen(name)
	settle := clients.trackAttempt(name)
	go func() {
		defer settle()
		if wg != nil {
			defer wg.Done()
		}
		defer func() {
			if r := recover(); r != nil {
				var err error
				switch v := r.(type) {
				case error:
					err = v
				case string:
					err = fmt.Errorf("panic: %s", v)
				default:
					err = fmt.Errorf("panic: %v", v)
				}
				if usesOAuth(m) {
					err = errors.New("MCP OAuth initialization failed")
				}
				clients.failIfCurrent(name, gen, err)
				slog.Error("Panic in MCP client initialization", "error", err, "name", name)
			}
		}()
		start := time.Now()
		err := clients.initClient(ctx, cfg, name, m, gen, cfg.Resolver())
		slog.Debug(
			"MCP client initialization finished",
			"name", name,
			"duration", time.Since(start).Truncate(time.Millisecond).String(),
			"error", err,
		)
	}()
}

// trackAttempt records an initialization attempt for name and returns the
// function that settles it. A newer attempt replaces the record, so waiters
// follow the latest one.
func (clients *ClientSet) trackAttempt(name string) (settle func()) {
	done := make(chan struct{})
	clients.attemptsMu.Lock()
	clients.attempts[name] = done
	clients.attemptsMu.Unlock()
	return func() {
		clients.attemptsMu.Lock()
		if clients.attempts[name] == done {
			delete(clients.attempts, name)
		}
		clients.attemptsMu.Unlock()
		close(done)
	}
}

// attemptDone returns the channel that closes when name's in-flight attempt
// settles, or nil when none is running.
func (clients *ClientSet) attemptDone(name string) <-chan struct{} {
	clients.attemptsMu.Lock()
	defer clients.attemptsMu.Unlock()
	if done, ok := clients.attempts[name]; ok {
		return done
	}
	return nil
}

// currentGen returns a server's current generation without bumping it.
func (clients *ClientSet) currentGen(name string) uint64 {
	g, _ := clients.gens.Get(name)
	return g
}

// teardown closes a server's session and clears its tools, prompts,
// resources, and auth state, then bumps the server's generation so any
// in-flight initialization for it is discarded on commit. It leaves the
// states entry intact; callers decide whether to delete or update it.
// Shared by DisableSingle, removeServer, and the restart path in
// Reinitialize.
func (clients *ClientSet) teardown(name string) {
	if session := clients.detach(name); session != nil {
		closeSession(name, session)
	}
}

// detach is the part of teardown that must be ordered against publishes. It
// bumps the generation and clears the registries under the commit lock, and
// returns the session for the caller to close outside it.
//
// NOTE: The bump is a read followed by a write. Two unserialized teardowns
// can both read N and both write N+1, losing a bump that an in-flight
// attempt relies on to read as stale.
func (clients *ClientSet) detach(name string) *ClientSession {
	mu := clients.commitLock(name)
	mu.Lock()
	defer mu.Unlock()

	g, _ := clients.gens.Get(name)
	clients.gens.Set(name, g+1)
	session, _ := clients.sessions.Take(name)
	clients.clearMCPData(name)
	return session
}

// commitIfCurrent runs publish only if gen is still the server's current
// generation, and reports whether it ran.
//
// NOTE: Checking the generation and then writing is not enough on its own.
// A teardown landing between the two finds nothing to clear, and the write
// then resurrects a removed server nothing will ever clean up. Holding the
// commit lock across both puts a publish entirely before a teardown, which
// clears it, or entirely after, which rejects it. publish must not block on
// the network or call teardown.
func (clients *ClientSet) commitIfCurrent(name string, gen uint64, publish func()) bool {
	mu := clients.commitLock(name)
	mu.Lock()
	defer mu.Unlock()

	if clients.currentGen(name) != gen {
		return false
	}
	publish()
	return true
}

// NOTE: Renewal can replace a session without changing its generation.
func (clients *ClientSet) commitSession(name string, gen uint64, session *ClientSession, publish func()) bool {
	var committed bool
	clients.commitIfCurrent(name, gen, func() {
		if current, ok := clients.sessions.Get(name); ok && current == session {
			publish()
			committed = true
		}
	})
	return committed
}

// NOTE: Reconnect on grant replacement, but never replay the operation.
func (clients *ClientSet) operationError(ctx context.Context, name string, gen uint64, session *ClientSession, err error) error {
	if session.oauthHandler != nil && (isOAuthInitErr(err) || errors.Is(err, mcpoauth.ErrTokenReplaced)) {
		clients.sessionFailed(ctx, name, gen, session, err)
	}
	return err
}

func (clients *ClientSet) sessionFailed(ctx context.Context, name string, gen uint64, session *ClientSession, err error) {
	mu := clients.renewLock(name)
	mu.Lock()
	defer mu.Unlock()

	var retry *config.MCPConfig
	detached := clients.commitSession(name, gen, session, func() {
		if session.oauthHandler != nil && isOAuthInitErr(err) {
			err = rejectCredential(session.oauthHandler, err)
		}
		clients.sessions.Del(name)
		switch {
		case session.oauthHandler != nil && isOAuthInitErr(err):
			clients.clearMCPData(name)
			clients.updateState(name, StateNeedsAuth, nil, nil, Counts{})
		case errors.Is(err, mcpoauth.ErrTokenReplaced) && session.cfg != nil:
			clients.clearMCPData(name)
			info, _ := clients.states.Get(name)
			retry = &info.Config
			clients.updateState(name, StateStarting, nil, nil, Counts{}, withPending(*retry))
		default:
			clients.updateState(name, StateError, err, nil, Counts{})
		}
	})
	if !detached {
		return
	}
	closeSession(name, session)
	if retry != nil && clients.currentGen(name) == gen {
		_, _ = clients.reconnect(ctx, session.cfg, name, *retry, gen)
	}
}

func (clients *ClientSet) getOrRenewClient(ctx context.Context, cfg *config.ConfigStore, name string) (*ClientSession, error) {
	// NOTE: The generation is captured with the config it belongs to, before
	// any ping. A teardown landing during a ping or while waiting for the
	// renewal lock then reads as stale instead of becoming the baseline,
	// which would let this call rebuild a removed server from its old config.
	gen := clients.currentGen(name)
	m := cfg.Config().MCP[name]
	timeout := mcpTimeout(ctx, m)

	// Fast path: reuse a healthy session without taking the renewal lock.
	if sess, ok := clients.sessions.Get(name); ok {
		if err := pingSession(ctx, sess, timeout); err == nil {
			return sess, nil
		} else if errors.Is(err, mcpoauth.ErrProtection) || errors.Is(err, mcpoauth.ErrSave) {
			return nil, err
		}
	}

	// Serialize renewals per server. Two concurrent tool calls can both
	// observe a dead session and race to rebuild it: one may close the
	// session the other just registered, or overwrite and leak a live
	// replacement. Under this lock only the first arrival rebuilds; later
	// arrivals re-check and reuse the healthy result.
	mu := clients.renewLock(name)
	mu.Lock()
	defer mu.Unlock()

	// Under the lock the map is stable: any in-flight renewal has finished and
	// either re-registered its session or failed and left none. A renewal
	// removes the session transiently (StateError takes it before rebuilding),
	// so this check must happen here rather than before the lock — otherwise a
	// caller arriving mid-renewal sees no session and wrongly reports the
	// server unavailable.
	sess, ok := clients.sessions.Get(name)
	if !ok {
		return nil, fmt.Errorf("mcp '%s' not available", name)
	}

	// A concurrent goroutine may have already renewed the session while we
	// waited for the lock. Reuse it if it is now healthy.
	pingErr := pingSession(ctx, sess, timeout)
	if pingErr == nil {
		return sess, nil
	}
	if errors.Is(pingErr, mcpoauth.ErrProtection) || errors.Is(pingErr, mcpoauth.ErrSave) {
		return nil, pingErr
	}

	// NOTE: The server was removed or restarted while we were pinging.
	// Recording StateError now would recreate an entry the teardown deleted.
	// The commit also keeps a teardown from landing between this check and
	// the write.
	if !clients.commitIfCurrent(name, gen, func() {
		state, _ := clients.states.Get(name)
		// StateError closes the dead session and clears its tools,
		// prompts, and resources from the registry.
		clients.updateState(name, StateError, maybeTimeoutErr(pingErr, timeout), nil, state.Counts)
	}) {
		return nil, context.Canceled
	}

	return clients.reconnect(ctx, cfg, name, m, gen)
}

// NOTE: The caller holds the renewal lock across all three lists.
func (clients *ClientSet) reconnect(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64) (*ClientSession, error) {
	newSess, err := clients.connectAndRegister(ctx, cfg, name, m, gen, cfg.Resolver(), true)
	if err != nil {
		// NOTE: A teardown ran while rebuilding; the newer attempt owns the
		// registries and the server's state now.
		if clients.currentGen(name) != gen {
			return nil, err
		}
		// If an OAuth MCP fails to reconnect because the token is no
		// longer valid, clear the stale token and prompt the user to
		// re-authenticate instead of leaving it in an error state.
		oauthLapsed := usesOAuth(m) && isOAuthInitErr(err)
		committed := clients.commitIfCurrent(name, gen, func() {
			clients.clearMCPData(name)
			if oauthLapsed {
				clients.updateState(name, StateNeedsAuth, nil, nil, Counts{})
			}
		})
		if committed && oauthLapsed {
			slog.Info("MCP OAuth session expired, re-authentication required", "name", name)
		}
		return nil, err
	}

	return newSess, nil
}

// pingSession pings a session with the server's configured timeout.
func pingSession(ctx context.Context, s *ClientSession, timeout time.Duration) error {
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.safeError("ping", s.Ping(pingCtx, nil))
}

// closeSession closes an MCP session, logging only unexpected errors. EOF,
// context cancellation, and a killed child are the ordinary result of tearing
// a session down and are not worth surfacing.
func closeSession(name string, s *ClientSession) {
	if err := s.Close(); err != nil &&
		!errors.Is(err, io.EOF) &&
		!errors.Is(err, context.Canceled) &&
		err.Error() != "signal: killed" {
		slog.Warn("Error closing MCP session", "name", name, "error", err)
	}
}

// stateOpt mutates the ClientInfo a transition is about to publish. Config
// recording is opt-in: only the sites that actually own a config (the connect
// and starting paths) pass one, so the many error and count-refresh call sites
// can't accidentally clobber the recorded config by passing a zero value.
type stateOpt func(*ClientInfo)

// withConfig records the config now in effect. Used on StateConnected.
func withConfig(m config.MCPConfig) stateOpt {
	return func(i *ClientInfo) {
		i.Config = m
		i.PendingConfig = nil
	}
}

// withPending records the config an in-flight attempt is connecting with.
// Used on StateStarting.
func withPending(m config.MCPConfig) stateOpt {
	return func(i *ClientInfo) {
		mc := m
		i.PendingConfig = &mc
	}
}

// updateState updates the state of an MCP client and publishes an event.
//
// Config bookkeeping is split between the caller and the state machine:
//   - Callers that own a config opt in via withConfig (StateConnected) or
//     withPending (StateStarting). Everyone else leaves the recorded config
//     untouched, so an error or count refresh can't wipe it.
//   - The state machine owns the transitions with fixed semantics:
//     StateDisabled clears both so a later re-enable with an unchanged config
//     is seen as new rather than skipped as already initialized.
func (clients *ClientSet) updateState(name string, state State, err error, client *ClientSession, counts Counts, opts ...stateOpt) {
	prev, _ := clients.states.Get(name)
	info := prev
	info.Name = name
	info.State = state
	info.Error = err
	info.Client = client
	info.Counts = counts
	for _, opt := range opts {
		opt(&info)
	}
	switch state {
	case StateConnected:
		info.ConnectedAt = time.Now()
	case StateDisabled:
		info.Config = config.MCPConfig{}
		info.PendingConfig = nil
	case StateError:
		// A session that has errored is dead to us. Atomically remove it and
		// close it so the child process and its stdio pipes are released — the
		// bare map delete this used to do leaked both. Clearing the tool
		// registry keeps the agent from advertising tools it can no longer
		// call: without it, angela_info / the `/mcp` menu and the tool list
		// handed to the LLM diverge, so a server still reads "connected, N
		// tools" while every call fails with "tool not found".
		if old, ok := clients.sessions.Take(name); ok {
			closeSession(name, old)
		}
		// Drop every registry entry for the dead server. Leaving prompts or
		// resources behind lets a disconnected server keep advertising
		// capabilities the agent can no longer fulfil, the same divergence the
		// tool clear prevents.
		clients.clearMCPData(name)
	}
	clients.states.Set(name, info)

	// Publish state change event
	clients.broker.Publish(pubsub.UpdatedEvent, Event{
		Type:   EventStateChanged,
		Name:   name,
		State:  state,
		Error:  err,
		Counts: counts,
	})
}

// NOTE: A stale attempt must not record StateError, or it resurrects a
// server that teardown already removed.
func (clients *ClientSet) failIfCurrent(name string, gen uint64, err error) {
	clients.commitIfCurrent(name, gen, func() {
		clients.updateState(name, StateError, err, nil, Counts{})
	})
}

// NOTE: Stale attempts must not erase a newer session's credentials.
func (clients *ClientSet) connectionError(name string, gen uint64, handler *mcpoauth.Handler, err error) error {
	if handler == nil {
		return err
	}
	if !isOAuthInitErr(err) {
		return mcpoauth.SafeError(err)
	}
	if !clients.commitIfCurrent(name, gen, func() { err = rejectCredential(handler, err) }) {
		return context.Canceled
	}
	return err
}

// NOTE: The caller holds the server's commit lock during invalidation.
func rejectCredential(handler *mcpoauth.Handler, err error) error {
	if clearErr := handler.ClearToken(err); clearErr != nil {
		return clearErr
	}
	return mcpoauth.ErrInteractiveAuthRequired
}

func (clients *ClientSet) createSession(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, resolver config.VariableResolver, channelOptIn bool) (*ClientSession, error) {
	timeout := mcpTimeout(ctx, m)
	parent := ctx
	if usesOAuth(m) {
		// NOTE: The session must outlive login or the tool call that
		// renewed it. Follow the caller only while connecting.
		parent = context.WithoutCancel(ctx)
	}
	mcpCtx, cancel := context.WithCancel(parent)
	var stopCaller func() bool
	if usesOAuth(m) {
		stopCaller = context.AfterFunc(ctx, cancel)
		defer stopCaller()
	}
	cancelTimer := time.AfterFunc(timeout, cancel)

	transport, oauthHandler, err := clients.createTransport(mcpCtx, cfg, name, m, resolver)
	if err != nil {
		if !errors.Is(err, mcpoauth.ErrInteractiveAuthRequired) {
			clients.failIfCurrent(name, gen, err)
			slog.Error("Error creating MCP client", "error", err, "name", name)
		}
		cancel()
		cancelTimer.Stop()
		return nil, err
	}

	// If the caller requested a browser-suppressed flow (server-driven
	// remote auth), suppress the handler's local browser open; the caller
	// surfaces MCPAuthURL(name) to the user on their own machine.
	if oauthHandler != nil {
		if !clients.commitIfCurrent(name, gen, func() { clients.authURLs.Set(name, oauthHandler) }) {
			oauthHandler.Close()
			cancel()
			cancelTimer.Stop()
			return nil, context.Canceled
		}
		if suppress, _ := ctx.Value(suppressBrowserKey{}).(bool); suppress {
			oauthHandler.SetBrowserSuppress(true)
		}
	}

	// Wrap the transport so channel notifications can be intercepted. The
	// gate starts undecided: notifications that arrive during capability
	// negotiation are buffered. After Connect resolves, the gate is opened
	// (and the buffer drained) only when the server declares the channel
	// capability AND was opted in via --channels; otherwise it is closed
	// (buffer discarded). This prevents early notifications from being lost.
	channelGate := newChannelGate()
	started := transport
	transport = &channelTransport{inner: transport, name: name, gate: channelGate, publish: clients.publishChannelMessage}

	client := mcp.NewClient(
		&mcp.Implementation{
			Name:    "angela",
			Version: version.Version,
			Title:   "Angela",
		},
		&mcp.ClientOptions{
			ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
				clients.broker.Publish(pubsub.UpdatedEvent, Event{
					Type: EventToolsListChanged,
					Name: name,
				})
			},
			PromptListChangedHandler: func(context.Context, *mcp.PromptListChangedRequest) {
				clients.broker.Publish(pubsub.UpdatedEvent, Event{
					Type: EventPromptsListChanged,
					Name: name,
				})
			},
			ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) {
				clients.broker.Publish(pubsub.UpdatedEvent, Event{
					Type: EventResourcesListChanged,
					Name: name,
				})
			},
			// NOTE: MCP deprecated logging in SEP-2577, but it keeps working
			// through the deprecation window.
			LoggingMessageHandler: func(ctx context.Context, req *mcp.LoggingMessageRequest) { //nolint:staticcheck
				level := parseLevel(string(req.Params.Level))
				if oauthHandler == nil {
					slog.Log(ctx, level, "MCP log", "name", name, "logger", req.Params.Logger, "data", req.Params.Data)
				}
			},
		},
	)

	session, err := client.Connect(mcpCtx, transport, nil)
	stoppedTimer := cancelTimer.Stop()
	if err == nil && stopCaller != nil {
		// NOTE: Neither callback may cancel an established session.
		if !stopCaller() || ctx.Err() != nil {
			err = ctx.Err()
		} else if !stoppedTimer {
			err = context.DeadlineExceeded
		}
		if err != nil {
			cancel()
			_ = session.Close()
		}
	}
	if err != nil {
		err = maybeStdioErr(err, transport, stdioCheckDefaultTimeout)
		err = maybeContainerErr(err, started)
		err = clients.connectionError(name, gen, oauthHandler, err)
		if oauthHandler != nil {
			oauthHandler.Close()
		}
		clients.failIfCurrent(name, gen, maybeTimeoutErr(err, timeout))
		slog.Error("MCP client failed to initialize", "error", err, "name", name)
		cancel()
		return nil, err
	}

	slog.Debug("MCP client initialized", "name", name)

	// Resolve the channel gate: open only for a server that both declares
	// the claude/channel capability and was opted in via --channels.
	// Otherwise close it (fail closed). Resolving drains buffered messages
	// that arrived during negotiation so a fast server does not lose early
	// events.
	if channelOptIn && hasChannelCapability(session.InitializeResult()) {
		buffered := channelGate.resolve(true)
		for _, raw := range buffered {
			clients.publishChannelMessage(mcpCtx, name, raw)
		}
		slog.Info("MCP channel enabled", "name", name, "buffered", len(buffered))
	} else {
		channelGate.resolve(false)
	}

	return &ClientSession{
		ClientSession: session,
		cancel:        cancel,
		oauthHandler:  oauthHandler,
	}, nil
}

// maybeStdioErr if a stdio mcp prints an error in non-json format, it'll fail
// to parse, and the cli will then close it, causing the EOF error.
// so, if we got an EOF err, and the transport is STDIO, we try to exec it
// again with a timeout and collect the output so we can add details to the
// error.
// this happens particularly when starting things with npx, e.g. if node can't
// be found or some other error like that.
func maybeStdioErr(err error, transport mcp.Transport, timeout time.Duration) error {
	if !errors.Is(err, io.EOF) {
		return err
	}
	ct, ok := transport.(*mcp.CommandTransport)
	if !ok {
		return err
	}
	if err2 := stdioCheck(ct.Command, timeout); err2 != nil {
		err = errors.Join(err, err2)
	}
	return err
}

func maybeTimeoutErr(err error, timeout time.Duration) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("timed out after %s", timeout)
	}
	return err
}

// mcpFieldResolver selects the resolver for an MCP data field (url,
// headers, oauth_client_id/secret), routing through cfg's trust-aware
// ConfigStore.MCPFieldResolver when a config store is available. Unit
// tests exercise createTransport directly with a nil cfg and their own
// resolver, bypassing trust routing entirely.
func mcpFieldResolver(cfg mcpHTTPConfig, resolver config.VariableResolver, name, field string) config.VariableResolver {
	if cfg == nil {
		return resolver
	}
	return cfg.MCPFieldResolver(name, field)
}

func (clients *ClientSet) createTransport(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, resolver config.VariableResolver) (mcp.Transport, *mcpoauth.Handler, error) {
	if m.Type == config.MCPHttp || m.Type == config.MCPSSE {
		var httpCfg mcpHTTPConfig
		if cfg != nil {
			httpCfg = cfg
		}
		return clients.createHTTPTransport(ctx, httpCfg, name, m, resolver)
	}
	// NOTE: Values an editor passes are literal. Expanding them would let a
	// "$(...)" in an argument or header run a command, and would mangle a
	// literal "$" in a token.
	if cfg != nil && cfg.IsRuntimeMCP(name) {
		resolver = config.IdentityResolver()
	}
	switch m.Type {
	case config.MCPStdio:
		command, err := resolver.ResolveValue(m.Command)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid mcp command: %w", err)
		}
		if strings.TrimSpace(command) == "" {
			return nil, nil, fmt.Errorf("mcp stdio config requires a non-empty 'command' field")
		}
		args, err := m.ResolvedArgs(resolver)
		if err != nil {
			return nil, nil, err
		}
		envs, err := m.ResolvedEnv(resolver)
		if err != nil {
			return nil, nil, err
		}
		cmd := exec.CommandContext(ctx, home.Long(command), args...)
		cmd.Env = append(os.Environ(), envs...)
		// Run the child in its own process group and kill the whole group when
		// the session context is cancelled. A stdio server often spawns its own
		// children (signal-mcp launches signal-cli); os/exec's default
		// cancellation kills only the direct child, orphaning the rest with
		// PPID 1 — production accumulated 15+ such zombies over two days.
		executil.CancelProcessGroup(cmd)
		return &mcp.CommandTransport{
			Command: cmd,
		}, nil, nil
	case config.MCPContainer:
		transport, err := clients.createContainerTransport(ctx, cfg, name, m, resolver)
		return transport, nil, err
	default:
		return nil, nil, fmt.Errorf("unsupported mcp type: %s", m.Type)
	}
}

type mcpHTTPConfig interface {
	IsRuntimeMCP(string) bool
	MCPFieldResolver(string, string) config.VariableResolver
	LoadMCPOAuth(string, oauth.MCPBinding) (*oauth.Token, error)
	UpdateMCPOAuth(context.Context, string, oauth.MCPBinding, *oauth.Token, *oauth.Token) (*oauth.Token, error)
	LockDir() string
	EnsureOAuthProtection() error
}

func (clients *ClientSet) createHTTPTransport(ctx context.Context, cfg mcpHTTPConfig, name string, m config.MCPConfig, resolver config.VariableResolver) (mcp.Transport, *mcpoauth.Handler, error) {
	// NOTE: Editor servers must not borrow credentials even for the same URL.
	if cfg != nil && cfg.IsRuntimeMCP(name) {
		cfg = nil
		resolver = config.IdentityResolver()
	}
	endpoint, err := m.ResolvedURL(mcpFieldResolver(cfg, resolver, name, "url"))
	if err != nil {
		if m.OAuth {
			return nil, nil, errors.New("failed to resolve MCP OAuth server URL")
		}
		return nil, nil, err
	}
	if strings.TrimSpace(endpoint) == "" {
		return nil, nil, fmt.Errorf("mcp %s config requires a non-empty 'url' field", m.Type)
	}

	client := &http.Client{}
	if !m.OAuth || m.Type == config.MCPSSE {
		if m.OAuth {
			// NOTE: Static headers run after the OAuth transport.
			m.Headers = maps.Clone(m.Headers)
			maps.DeleteFunc(m.Headers, func(k, _ string) bool { return strings.EqualFold(k, "Authorization") })
		}
		headers, err := m.ResolvedHeaders(mcpFieldResolver(cfg, resolver, name, "headers"))
		if err != nil {
			if m.OAuth {
				return nil, nil, errors.New("failed to resolve MCP OAuth headers")
			}
			return nil, nil, err
		}
		client.Transport = &headerRoundTripper{headers: headers}
	}

	var handler *mcpoauth.Handler
	if m.OAuth {
		u, err := url.Parse(endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, nil, errors.New("invalid MCP OAuth server URL")
		}
		handler, err = newOAuthHandler(ctx, cfg, name, m, endpoint, resolver)
		if err != nil {
			return nil, nil, err
		}
		// NOTE: Neither SSE endpoints nor redirects may change origin.
		if m.Type == config.MCPSSE {
			client.Transport = newOAuthRoundTripper(handler, client.Transport, u)
		}
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || req.URL.Scheme != u.Scheme || req.URL.Host != u.Host {
				return http.ErrUseLastResponse
			}
			return nil
		}
	}
	if m.Type == config.MCPSSE {
		return &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: client}, handler, nil
	}
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client}
	if handler != nil {
		transport.OAuthHandler = handler
	}
	return transport, handler, nil
}

func newOAuthHandler(ctx context.Context, cfg mcpHTTPConfig, name string, m config.MCPConfig, endpoint string, resolver config.VariableResolver) (*mcpoauth.Handler, error) {
	// NOTE: A trailing slash inside a query value can be significant.
	end := strings.IndexAny(endpoint, "?#")
	if end < 0 {
		end = len(endpoint)
	}
	binding := oauth.MCPBinding{
		ServerURL:    strings.TrimRight(endpoint[:end], "/") + endpoint[end:],
		CallbackPort: m.OAuthCallbackPort,
	}
	var client *oauth.OAuthClient
	if strings.TrimSpace(m.OAuthClientID) != "" {
		id, err := mcpFieldResolver(cfg, resolver, name, "oauth_client_id").ResolveValue(m.OAuthClientID)
		if err != nil {
			return nil, errors.New("failed to resolve oauth_client_id")
		}
		binding.ClientID = strings.TrimSpace(id)
		if binding.ClientID != "" {
			secret, err := mcpFieldResolver(cfg, resolver, name, "oauth_client_secret").ResolveValue(m.OAuthClientSecret)
			if err != nil {
				return nil, errors.New("failed to resolve oauth_client_secret")
			}
			client = &oauth.OAuthClient{ClientID: binding.ClientID, ClientSecret: strings.TrimSpace(secret)}
		}
	}

	// NOTE: Environment changes must not redirect later writes or deletions.
	var saved *oauth.Token
	var persistence mcpoauth.Persistence
	if cfg != nil {
		var err error
		saved, err = cfg.LoadMCPOAuth(name, binding)
		if err != nil {
			return nil, errors.New("failed to load MCP OAuth credentials")
		}
		persistence = mcpoauth.Persistence{
			EnsureProtection: cfg.EnsureOAuthProtection,
			Load:             func() (*oauth.Token, error) { return cfg.LoadMCPOAuth(name, binding) },
			Update: func(ctx context.Context, previous, next *oauth.Token) (*oauth.Token, error) {
				return cfg.UpdateMCPOAuth(ctx, name, binding, previous, next)
			},
			LockRefresh: func(ctx context.Context) (func(), error) {
				dir := cfg.LockDir()
				if dir == "" {
					return nil, errors.New("MCP OAuth lock directory unavailable")
				}
				// NOTE: URLs can contain secrets.
				key := fmt.Sprintf("%q:%q:%q:%d", name, binding.ServerURL, binding.ClientID, binding.CallbackPort)
				return lock.File(ctx, filepath.Join(dir, fmt.Sprintf("mcp-%x.lock", sha256.Sum256([]byte(key)))))
			},
		}
	}
	interactive := mcpoauth.IsInteractive(ctx)
	if !mcpoauth.CanRestore(saved, binding.ClientID) {
		saved = nil
		if !interactive {
			return nil, mcpoauth.ErrInteractiveAuthRequired
		}
	}
	return mcpoauth.NewHandler(ctx, name, binding.ServerURL, saved, client, persistence, interactive, binding.CallbackPort)
}

type headerRoundTripper struct {
	headers map[string]string
}

func (rt headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	for k, v := range rt.headers {
		req.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(req)
}

// oauthRoundTripper wraps an HTTP transport with OAuth bearer token
// injection and 401-triggered authorization. Used for SSE transports
// that don't support the SDK's OAuthHandler natively. Based on Bruno
// Krugel's implementation from PR #3396.
type oauthRoundTripper struct {
	base    http.RoundTripper
	handler auth.OAuthHandler
	origin  *url.URL
}

func newOAuthRoundTripper(handler auth.OAuthHandler, base http.RoundTripper, origin *url.URL) *oauthRoundTripper {
	return &oauthRoundTripper{base: base, handler: handler, origin: origin}
}

func (rt *oauthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.origin != nil && (req.URL.Scheme != rt.origin.Scheme || req.URL.Host != rt.origin.Host) {
		return nil, errors.New("MCP OAuth endpoint origin changed")
	}
	resp, err := rt.doRequestWithToken(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		if authErr := rt.handler.Authorize(req.Context(), req, resp); authErr != nil {
			resp.Body.Close()
			return nil, authErr
		}
		resp.Body.Close()
		retry := req.Clone(req.Context())
		if req.Body != nil && req.Body != http.NoBody {
			if req.GetBody == nil {
				return nil, errors.New("cannot replay MCP OAuth request")
			}
			retry.Body, err = req.GetBody()
			if err != nil {
				return nil, err
			}
		}
		return rt.doRequestWithToken(retry)
	}

	return resp, nil
}

func (rt *oauthRoundTripper) doRequestWithToken(req *http.Request) (*http.Response, error) {
	ts, err := rt.handler.TokenSource(req.Context())
	if err != nil {
		return nil, fmt.Errorf("oauth token source: %w", err)
	}
	if ts != nil {
		token, err := ts.Token()
		if err != nil {
			return nil, err
		}
		if token != nil {
			req.Header.Set("Authorization", "Bearer "+token.AccessToken)
		}
	}
	return rt.base.RoundTrip(req)
}

func mcpTimeout(ctx context.Context, m config.MCPConfig) time.Duration {
	if m.Timeout > 0 {
		return time.Duration(m.Timeout) * time.Second
	}
	// The interactive, user-initiated flow waits on a human: opening the
	// browser, logging in, and clicking through MFA or consent screens.
	// 30s is routinely not enough, so give it minutes instead. Background
	// connections never reach the browser step — they fail fast with
	// ErrInteractiveAuthRequired — so they keep the short default.
	if m.OAuth && mcpoauth.IsInteractive(ctx) {
		return 5 * time.Minute
	}
	if m.OAuth {
		return 30 * time.Second
	}
	return 10 * time.Second
}

func usesOAuth(m config.MCPConfig) bool {
	return m.OAuth && (m.Type == config.MCPHttp || m.Type == config.MCPSSE)
}

// NOTE: Never invalidate credentials based on server-controlled text.
func isOAuthInitErr(err error) bool {
	if errors.Is(err, mcpoauth.ErrProtection) || errors.Is(err, mcpoauth.ErrSave) {
		return false
	}
	return errors.Is(err, mcpoauth.ErrInteractiveAuthRequired) || mcpoauth.RejectedGrant(err) != nil
}

// clearMCPData removes a stale MCP server's tools, prompts,
// resources, and auth handlers from the client set so they are not
// served to the agent.
func (clients *ClientSet) clearMCPData(name string) {
	clients.allTools.Del(name)
	clients.allPrompts.Del(name)
	clients.allResources.Del(name)
	if h, ok := clients.authURLs.Get(name); ok {
		h.Close()
		clients.authURLs.Del(name)
	}
}

// stdioCheckDefaultTimeout bounds how long stdioCheck waits for the
// recheck to exit in production use.
const stdioCheckDefaultTimeout = 5 * time.Second

// stdioCheck runs the recheck with an explicit timeout. Production code
// always passes stdioCheckDefaultTimeout; tests pass a more generous
// budget so process spawn time on slow or heavily loaded CI runners
// doesn't trip the "treat a timed-out recheck as no additional info"
// branch below and make the assertions flaky.
func stdioCheck(old *exec.Cmd, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, old.Path, old.Args...)
	cmd.Env = old.Env
	out, err := cmd.CombinedOutput()
	if err == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil
	}
	return fmt.Errorf("%w: %s", err, string(out))
}
