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
	// The parent holds only the advertised instructions, not a transport.
	advertised   *mcp.InitializeResult
	cancel       context.CancelFunc
	oauthHandler *mcpoauth.Handler
	// NOTE: Set before publication and immutable thereafter.
	gen uint64
	// NOTE: Rejected requests can require a newer grant.
	cfg *config.ConfigStore
}

// InitializeResult also works on the parent's metadata-only session.
func (s *ClientSession) InitializeResult() *mcp.InitializeResult {
	if s.advertised != nil {
		return s.advertised
	}
	return s.ClientSession.InitializeResult()
}

func (s *ClientSession) addCancel(parent context.CancelFunc) {
	cancel := s.cancel
	s.cancel = func() {
		parent()
		cancel()
	}
}

// Close cancels the session context and then closes the underlying session.
func (s *ClientSession) Close() error {
	if s.advertised != nil {
		return nil
	}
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
	// Set before startup. Only the worker or an in-process set owns sessions.
	proxy  *workerProxy
	worker *workerService

	choices *csync.Map[string, sessionChoice]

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

	// NOTE: Each connection attempt and teardown advances the generation
	// under the commit lock. Only the latest attempt may publish.
	gens *csync.Map[string, uint64]

	// commitMus holds one mutex per server. teardown and every generation-
	// gated publish take it, so a check and the publish it gates cannot be
	// split by a teardown.
	commitMusMu sync.Mutex
	commitMus   map[string]*sync.Mutex

	// suppressMus serializes browser-suppression per server so only one
	// remote (server-driven) OAuth flow is active for a server at a time.
	suppressMus *csync.Map[string, *sync.Mutex]

	// NOTE: Take the server's commit lock before attemptsMu when both are
	// needed. Reconciliation snapshots and shutdown take only attemptsMu.
	attemptsMu sync.Mutex
	attempts   map[string]*connectionAttempt
	closed     bool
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

// NOTE: Publication transfers cancellation to the session. Attach can
// still be waiting for done after another attempt takes over.
type connectionAttempt struct {
	resolver *attemptResolver
	gen      uint64
	cancel   context.CancelFunc
	done     chan struct{}
}

// NewClientSet returns an empty set with its own event broker and init gate.
func NewClientSet() *ClientSet {
	clients := &ClientSet{
		choices:       csync.NewMap[string, sessionChoice](),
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
		attempts:      make(map[string]*connectionAttempt),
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
	if clients.proxy != nil {
		clients.proxy.arm(clients)
		return
	}
	clients.initMu.Lock()
	clients.initStarted = true
	clients.initMu.Unlock()
}

// DisarmInit undoes ArmInit so WaitForInit stops blocking and returns
// immediately. It exists for tests in other packages that arm the gate
// without ever running Initialize and must not leak a permanently-blocking
// gate into the rest of the test binary. Production code never needs it.
func (clients *ClientSet) DisarmInit() {
	if clients.proxy != nil {
		clients.proxy.reset(clients, false)
		return
	}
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

	// NOTE: These follow Config and PendingConfig through state changes.
	inputs, pendingInputs *connectionInputs
	authGeneration        uint64
	sourceID              string
	revision              uint64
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
	if clients.proxy != nil {
		clients.proxy.reset(clients, true)
		clients.broker.Shutdown()
		return nil
	}
	if clients.worker != nil {
		clients.worker.cancel()
	}
	// NOTE: A server listing capabilities may not have a session yet.
	clients.attemptsMu.Lock()
	clients.closed = true
	names := make(map[string]struct{})
	for name := range clients.attempts {
		names[name] = struct{}{}
	}
	for name := range clients.sessions.Seq2() {
		names[name] = struct{}{}
	}
	for name := range clients.authURLs.Seq2() {
		names[name] = struct{}{}
	}
	clients.attemptsMu.Unlock()

	var wg sync.WaitGroup
	for name := range names {
		wg.Go(func() { clients.removeServer(name) })
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		if clients.worker != nil {
			clients.worker.pending.Wait()
		}
		close(done)
	}()
	var err error
	select {
	case <-done:
	case <-ctx.Done():
		if clients.worker != nil {
			err = ctx.Err()
		}
	}
	clients.broker.Shutdown()
	return err
}

// Initialize initializes MCP clients based on the provided configuration.
func (clients *ClientSet) Initialize(ctx context.Context, cfg *config.ConfigStore) {
	if clients.proxy != nil {
		clients.proxy.initialize(ctx, clients, cfg)
		return
	}
	clients.ArmInit()
	slog.Info("Initializing MCP clients")
	start := time.Now()

	var wg sync.WaitGroup
	// Initialize states for all configured MCPs
	current, running, gens := clients.reconcileSnapshot(cfg)
	actions := clients.reconcile(cfg, current, running)
	for name, m := range current {
		if clients.disabled(name, m) {
			clients.stopServer(name, cfg, reinitDisable)
			slog.Debug("Skipping disabled MCP", "name", name)
			continue
		}

		if actions[name] == reinitStart {
			clients.goInitClient(ctx, cfg, name, m, gens[name], &wg)
		}
	}
	wg.Wait()
	// NOTE: Reinitialize can win admission before or during this pass.
	// Successful attempts publish tools before leaving the map.
	for name, m := range current {
		if clients.disabled(name, m) || (actions[name] != reinitStart && running[name].State != StateStarting) {
			continue
		}
		if done := clients.attemptDone(name); done != nil {
			select {
			case <-done:
			case <-ctx.Done():
			}
		}
	}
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
	if clients.proxy != nil {
		return clients.proxy.wait(ctx)
	}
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
	if clients.proxy != nil {
		return clients.enableWorker(ctx, cfg, name)
	}
	m, exists := cfg.Config().MCP[name]
	if !exists {
		return fmt.Errorf("mcp '%s' not found in configuration", name)
	}

	ctx, attempt, err := clients.beginAttempt(ctx, cfg, name, m, nil)
	if err != nil {
		return err
	}
	defer clients.settleAttempt(name, attempt)
	return clients.initClient(ctx, cfg, name, m, attempt.gen, attempt.resolver)
}

// NOTE: An explicit sign-in need not originate from a pending prompt.
func (clients *ClientSet) AuthenticateMCP(ctx context.Context, cfg *config.ConfigStore, name string) error {
	if clients.proxy != nil {
		return clients.authenticateWorker(ctx, cfg, name, nil)
	}
	return clients.authenticateMCP(ctx, cfg, name, attemptGuard{generation: clients.currentGen(name), auth: true})
}

// NOTE: A dialog may approve only the server generation it displayed.
func (clients *ClientSet) AuthenticatePendingMCP(ctx context.Context, cfg *config.ConfigStore, server PendingAuthServer) error {
	if clients.proxy != nil {
		return clients.authenticateWorker(ctx, cfg, server.Name, &server)
	}
	return clients.authenticateMCP(ctx, cfg, server.Name, attemptGuard{generation: server.Generation, auth: true, requirePending: true})
}

func (clients *ClientSet) authenticateMCP(ctx context.Context, cfg *config.ConfigStore, name string, guard attemptGuard) error {
	m, exists := cfg.Config().MCP[name]
	if !exists {
		return fmt.Errorf("mcp '%s' not found in configuration", name)
	}

	if !usesOAuth(m) {
		return fmt.Errorf("mcp '%s' does not use OAuth authentication", name)
	}

	ctx, attempt, err := clients.beginAttempt(ctx, cfg, name, m, &guard)
	if err != nil {
		return err
	}
	defer clients.settleAttempt(name, attempt)
	return clients.runAuthFlow(mcpoauth.WithInteractive(ctx), cfg, name, m, attempt)
}

// PendingAuthServer describes an MCP server awaiting OAuth.
type PendingAuthServer struct {
	Name       string
	URL        string
	Generation uint64
}

// NOTE: A challenge can come from startup or a previously live session.
func (info ClientInfo) authConfig() (config.MCPConfig, *connectionInputs) {
	if info.PendingConfig != nil {
		return *info.PendingConfig, info.pendingInputs
	}
	return info.Config, info.inputs
}

// MCPAuthURL returns the current OAuth authorization URL for the named
// MCP, or empty if none is in progress.
func (clients *ClientSet) MCPAuthURL(name string) string {
	if clients.proxy != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		reply, err := clients.requestWorker(ctx, "mcp.authURL", workerRequest{Name: name})
		if err != nil {
			return ""
		}
		return reply.URL
	}
	h, ok := clients.authURLs.Get(name)
	if !ok || h == nil {
		return ""
	}
	return h.AuthURL()
}

func (clients *ClientSet) authDisabled(name string, m config.MCPConfig, info ClientInfo, exists bool) bool {
	if exists && info.State == StateDisabled {
		return true
	}
	// NOTE: Direct clients have no worker choice mirror. Only an explicit
	// enable can start a connection for this exact disabled definition.
	if clients.proxy == nil && clients.worker == nil && m.Disabled && (info.State == StateNeedsAuth || info.State == StateConnected) {
		original, _ := info.authConfig()
		return !ConfigEqual(original, m)
	}
	return clients.disabled(name, m)
}

// PendingAuthMCPs returns MCP servers in StateNeedsAuth with their URLs.
func (clients *ClientSet) PendingAuthMCPs(cfg *config.ConfigStore) []PendingAuthServer {
	var pending []PendingAuthServer
	servers := cfg.Config().MCP
	for name, info := range clients.states.Seq2() {
		m, ok := servers[name]
		if info.State != StateNeedsAuth || !ok || clients.authDisabled(name, m, info, true) {
			continue
		}
		if original, _ := info.authConfig(); original.Type != "" && !ConfigEqual(original, m) {
			continue
		}
		pending = append(pending, PendingAuthServer{Name: name, URL: m.URL, Generation: info.authGeneration})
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
	if clients.proxy != nil {
		return clients.beginWorkerAuth(cfg, name)
	}
	guard := &attemptGuard{generation: clients.currentGen(name), auth: true}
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

	flowCtx, attempt, err := clients.beginAttempt(context.Background(), cfg, name, m, guard)
	if err != nil {
		lock.Unlock()
		return nil, nil, err
	}
	flowCtx = mcpoauth.WithInteractive(flowCtx)
	flowCtx = context.WithValue(flowCtx, suppressBrowserKey{}, true)

	finish = func(ctx context.Context) error {
		defer lock.Unlock()
		defer clients.settleAttempt(name, attempt)
		defer attempt.cancel()
		if err := flowCtx.Err(); clients.worker != nil && err != nil {
			// An abort can arrive before the finish RPC. Retire the attempt
			// without opening a canceled login's listener or transport.
			clients.failIfCurrent(name, attempt.gen, err)
			return err
		}

		done := make(chan error, 1)
		go func() {
			done <- clients.runAuthFlow(flowCtx, cfg, name, m, attempt)
		}()

		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			attempt.cancel()
			<-done
			return ctx.Err()
		}
	}
	return finish, attempt.cancel, nil
}

// NOTE: Unlike startup, interactive flows return authentication failures.
func (clients *ClientSet) runAuthFlow(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, attempt *connectionAttempt) error {
	_, err := clients.connectAndRegister(ctx, cfg, name, m, attempt.gen, attempt.resolver, false)
	if errors.Is(err, mcpoauth.ErrInteractiveAuthRequired) {
		clients.disconnectIfCurrent(name, attempt.gen, StateNeedsAuth, nil)
	}
	return err
}

// suppressLock returns the per-server mutex used to serialize
// browser-suppressed OAuth flows, creating it on first use.
func (clients *ClientSet) suppressLock(name string) *sync.Mutex {
	return clients.suppressMus.GetOrSet(name, func() *sync.Mutex { return &sync.Mutex{} })
}

// initClient initializes a single MCP client with the given configuration.
// gen is the server generation captured when the attempt was launched; the
// resulting session is only committed if the generation is still current, so
// a config change that restarts the server mid-connect discards this attempt.
func (clients *ClientSet) initClient(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, resolver config.VariableResolver) error {
	_, err := clients.connectAndRegister(ctx, cfg, name, m, gen, resolver, false)
	if err != nil && usesOAuth(m) && isOAuthInitErr(err) {
		if clients.disconnectIfCurrent(name, gen, StateNeedsAuth, nil) {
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
	if clients.currentGen(name) != gen {
		return nil, context.Canceled
	}
	// A renewed session must outlive the turn, and a worker session must
	// outlive the RPC. Follow caller cancellation until publication.
	sessionCtx := ctx
	var cancelSession context.CancelFunc
	var stopCaller func() bool
	if (renew || clients.worker != nil) && !usesOAuth(m) {
		parent := context.WithoutCancel(ctx)
		if clients.worker != nil {
			parent = clients.worker.ctx
		}
		sessionCtx, cancelSession = context.WithCancel(parent)
		stopCaller = context.AfterFunc(ctx, cancelSession)
		defer stopCaller()
	}
	channelOptIn := channelEnabled(cfg.Overrides().EnabledChannels, name)
	session, err := clients.newSession(sessionCtx, cfg, name, m, gen, resolver, channelOptIn)
	if err != nil {
		if cancelSession != nil {
			cancelSession()
		}
		return nil, err
	}
	if cancelSession != nil {
		session.addCancel(cancelSession)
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
	if runtimeMCP(cfg, resolver, name) {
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
	var displaced *ClientSession
	committed := clients.commitIfCurrent(name, gen, func() {
		// NOTE: Cancellation may have won while waiting for this lock.
		if stopCaller != nil {
			stopCaller()
		}
		if (stopListing != nil && !stopListing()) || ctx.Err() != nil {
			err = ctx.Err()
			return
		}
		// NOTE: Renewal can return without another ping after a
		// reload, before reconciliation starts.
		if r, ok := resolver.(*attemptResolver); ok && !r.inputs.current(cfg, name, m) {
			err = context.Canceled
			return
		}
		if stopListing != nil {
			session.oauthHandler.EndInteractive()
			session.cfg = cfg
		}
		counts := Counts{Tools: clients.updateTools(m, name, toolList), Prompts: len(prompts)}
		clients.updatePrompts(name, prompts)
		counts.Resources = clients.updateResources(name, resources)
		displaced, _ = clients.sessions.Get(name)
		session.gen = gen
		clients.publishSessionLocked(name, session, counts, m)
	})
	if err != nil {
		return fail(err)
	}
	if !committed {
		slog.Debug("Discarding stale MCP session after config change", "name", name)
		closeSession(name, session)
		return nil, context.Canceled
	}

	// NOTE: Retire the previous transport immediately after the swap. Its
	// outstanding calls may fail and are never replayed. Close can wait for
	// those calls, so it must not hold the commit lock they need to finish.
	if displaced != nil && displaced != session {
		closeSession(name, displaced)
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
	if clients.proxy != nil {
		// NOTE: Container teardown may span several timeouts. The worker
		// generation still bounds the request.
		_, err := clients.requestWorker(context.Background(), "mcp.disable", workerRequest{Name: name, ConfigID: configID(cfg.Config().MCP[name])})
		return err
	}
	// NOTE: A runtime disable overrides the config, unlike reconciliation.
	clients.stopServer(name, nil, reinitDisable)
	slog.Info("Disabled mcp client", "name", name)
	return nil
}

// NOTE: Only Initialize waits for all admitted starts to finish.
func (clients *ClientSet) goInitClient(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, expected uint64, wg *sync.WaitGroup) {
	ctx, attempt, err := clients.beginAttempt(ctx, cfg, name, m, &attemptGuard{generation: expected})
	if err != nil {
		return
	}
	if wg != nil {
		wg.Add(1)
	}
	go func() {
		if wg != nil {
			defer wg.Done()
		}
		defer clients.settleAttempt(name, attempt)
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
				clients.failIfCurrent(name, attempt.gen, err)
				slog.Error("Panic in MCP client initialization", "error", err, "name", name)
			}
		}()
		start := time.Now()
		err := clients.initClient(ctx, cfg, name, m, attempt.gen, attempt.resolver)
		slog.Debug(
			"MCP client initialization finished",
			"name", name,
			"duration", time.Since(start).Truncate(time.Millisecond).String(),
			"error", err,
		)
	}()
}

// NOTE: A superseded attempt must not erase its successor.
func (clients *ClientSet) settleAttempt(name string, attempt *connectionAttempt) {
	clients.attemptsMu.Lock()
	if clients.attempts[name] == attempt {
		delete(clients.attempts, name)
		attempt.cancel()
	}
	clients.attemptsMu.Unlock()
	close(attempt.done)
	if clients.worker != nil {
		clients.worker.pending.Done()
	}
}

// NOTE: A published session must survive both settlement and the start of
// a same-config replacement.
func (clients *ClientSet) publishSessionLocked(name string, session *ClientSession, counts Counts, m config.MCPConfig) {
	clients.attemptsMu.Lock()
	defer clients.attemptsMu.Unlock()
	if attempt := clients.attempts[name]; attempt != nil && attempt.gen == session.gen {
		delete(clients.attempts, name)
		session.addCancel(attempt.cancel)
	}
	clients.sessions.Set(name, session)
	clients.updateState(name, StateConnected, nil, session, counts, withConfig(m))
}

// attemptDone returns the channel that closes when name's in-flight attempt
// settles, or nil when none is running.
func (clients *ClientSet) attemptDone(name string) <-chan struct{} {
	clients.attemptsMu.Lock()
	defer clients.attemptsMu.Unlock()
	if attempt := clients.attempts[name]; attempt != nil {
		return attempt.done
	}
	return nil
}

// currentGen returns a server's current generation without bumping it.
func (clients *ClientSet) currentGen(name string) uint64 {
	g, _ := clients.gens.Get(name)
	return g
}

// NOTE: With the commit lock and attemptsMu held, invalidate ownership
// before waking a blocked connect or list so it cannot publish a failure.
func (clients *ClientSet) nextGenLocked(name string) uint64 {
	gen := clients.currentGen(name) + 1
	clients.gens.Set(name, gen)
	if attempt := clients.attempts[name]; attempt != nil {
		delete(clients.attempts, name)
		attempt.cancel()
	}
	return gen
}

// NOTE: Only explicit restarts can override a disabled server. A renewal
// also needs the session whose ping failed.
type attemptGuard struct {
	generation     uint64
	renew          *ClientSession
	auth           bool
	requirePending bool
}

// NOTE: Check the config while claiming ownership so a completed removal
// cannot be undone by an attempt that read the old config.
func (clients *ClientSet) beginAttempt(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, guard *attemptGuard) (context.Context, *connectionAttempt, error) {
	mu := clients.commitLock(name)
	var resolver *attemptResolver
	for {
		// NOTE: Wait for reload outside both locks. A changed
		// pointer means the captured inputs may span two configs.
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		before := cfg.Config()
		if live, ok := before.MCP[name]; !ok || !ConfigEqual(live, m) {
			return nil, nil, context.Canceled
		}
		resolver = captureResolver(cfg, name, m)
		mu.Lock()
		clients.attemptsMu.Lock()
		if before == cfg.Config() {
			break
		}
		clients.attemptsMu.Unlock()
		mu.Unlock()
	}
	var retire func()
	defer func() {
		clients.attemptsMu.Unlock()
		mu.Unlock()
		if retire != nil {
			retire()
		}
	}()

	if clients.closed || guard != nil && clients.currentGen(name) != guard.generation {
		return nil, nil, context.Canceled
	}
	current, _ := clients.sessions.Get(name)
	info, exists := clients.states.Get(name)
	if guard != nil && guard.auth {
		if clients.authDisabled(name, m, info, exists) {
			return nil, nil, fmt.Errorf("mcp '%s' is disabled", name)
		}
		if guard.requirePending {
			original, inputs := info.authConfig()
			if info.State != StateNeedsAuth || info.authGeneration != guard.generation ||
				!ConfigEqual(original, m) || !inputs.same(resolver.inputs) {
				return nil, nil, context.Canceled
			}
		}
	}
	changed := info.Config.Type != "" && (!ConfigEqual(info.Config, m) || !info.inputs.same(resolver.inputs))
	if guard != nil && guard.renew != nil && (changed || current != guard.renew) {
		return nil, nil, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	attempt := &connectionAttempt{gen: clients.nextGenLocked(name), cancel: cancel, done: make(chan struct{}), resolver: resolver}
	clients.attempts[name] = attempt
	if clients.worker != nil {
		// Close seals admission under attemptsMu before waiting.
		clients.worker.pending.Add(1)
	}
	if changed {
		// NOTE: Only a same-config replacement can keep serving until the swap.
		retire = clients.detachLocked(name)
	} else if pending, _ := clients.authURLs.Take(name); pending != nil && (current == nil || current.oauthHandler != pending) {
		// NOTE: Release a superseded login's port, not a live token source.
		retire = pending.Close
	}
	clients.updateState(name, StateStarting, nil, nil, Counts{}, withPending(m, resolver.inputs))
	return ctx, attempt, nil
}

// NOTE: A new attempt can start while Close waits on outstanding calls.
// Callers must use the returned generation for any subsequent state change.
func (clients *ClientSet) teardown(name string) uint64 {
	return clients.stopServer(name, nil, reinitDetach)
}

// NOTE: Only config-driven stops can go stale before the commit lock.
func (clients *ClientSet) stopServer(name string, cfg *config.ConfigStore, action reinitAction) uint64 {
	mu := clients.commitLock(name)
	mu.Lock()
	clients.attemptsMu.Lock()
	if cfg != nil {
		m, exists := cfg.Config().MCP[name]
		if clients.closed || (action == reinitRemove && exists) || (action == reinitDisable && (!exists || !clients.disabled(name, m))) {
			clients.attemptsMu.Unlock()
			mu.Unlock()
			return clients.currentGen(name)
		}
	}
	gen, retire := clients.stopServerLocked(name, action)
	clients.attemptsMu.Unlock()
	mu.Unlock()
	retire()
	return gen
}

// NOTE: Retire the transport outside the commit and attempts locks.
func (clients *ClientSet) stopServerLocked(name string, action reinitAction) (uint64, func()) {
	gen := clients.nextGenLocked(name)
	retire := clients.detachLocked(name)
	switch action {
	case reinitDisable:
		clients.updateState(name, StateDisabled, nil, nil, Counts{})
	case reinitRemove:
		clients.states.Del(name)
		if clients.worker != nil {
			clients.broker.Publish(pubsub.DeletedEvent, Event{Type: EventStateChanged, Name: name})
		}
	}
	return gen, retire
}

// NOTE: Transport and OAuth callback shutdown can block. The caller must
// retire the detached resources after releasing the commit lock.
func (clients *ClientSet) detachLocked(name string) (retire func()) {
	session, _ := clients.sessions.Take(name)
	handler, _ := clients.authURLs.Take(name)
	clients.allTools.Del(name)
	clients.allPrompts.Del(name)
	clients.allResources.Del(name)
	return func() {
		if handler != nil && (session == nil || session.oauthHandler != handler) {
			handler.Close()
		}
		if session != nil {
			closeSession(name, session)
		}
	}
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

// NOTE: A session may still be installed while its successor is connecting.
// Never let it borrow the successor's generation for a refresh or renewal.
func (clients *ClientSet) commitSession(name string, session *ClientSession, publish func()) bool {
	var committed bool
	clients.commitIfCurrent(name, session.gen, func() {
		if current, ok := clients.sessions.Get(name); ok && current == session {
			publish()
			committed = true
		}
	})
	return committed
}

// NOTE: Reconnect on grant replacement, but never replay the operation.
func (clients *ClientSet) operationError(ctx context.Context, name string, session *ClientSession, err error) error {
	if session.oauthHandler != nil && (isOAuthInitErr(err) || errors.Is(err, mcpoauth.ErrTokenReplaced)) {
		clients.sessionFailed(ctx, name, session, err)
	}
	return err
}

func (clients *ClientSet) sessionFailed(ctx context.Context, name string, session *ClientSession, err error) {
	mu := clients.renewLock(name)
	mu.Lock()
	defer mu.Unlock()

	var retry *config.MCPConfig
	var retire func()
	clients.commitSession(name, session, func() {
		if session.oauthHandler != nil && isOAuthInitErr(err) {
			err = rejectCredential(session.oauthHandler, err)
		}
		switch {
		case session.oauthHandler != nil && isOAuthInitErr(err):
			retire = clients.transition(name, StateNeedsAuth, nil, nil, Counts{})
		case errors.Is(err, mcpoauth.ErrTokenReplaced) && session.cfg != nil:
			info, _ := clients.states.Get(name)
			retry = &info.Config
		default:
			retire = clients.transition(name, StateError, err, nil, Counts{})
		}
	})
	if retry != nil {
		_, _ = clients.reconnect(ctx, session.cfg, name, *retry, session)
	} else if retire != nil {
		retire()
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

	// NOTE: A concurrent renewal can win between lookup and either
	// validation. Recheck its replacement under the renewal lock, just
	// as for a failed ping. Removal or stale inputs alone are terminal.
	stale := func(sess *ClientSession) (*ClientSession, error) {
		if current, ok := clients.sessions.Get(name); ok && current != sess {
			return sess, context.Canceled
		}
		return nil, context.Canceled
	}
	ping := func() (*ClientSession, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sess, ok := clients.sessions.Get(name)
		if !ok {
			return nil, fmt.Errorf("mcp '%s' not available", name)
		}
		if !clients.currentSession(cfg, name, m, sess) {
			return stale(sess)
		}
		err := pingSession(ctx, sess, timeout)
		// NOTE: Caller cancellation says nothing about shared session health.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, mcpoauth.ErrProtection) || errors.Is(err, mcpoauth.ErrSave) {
			return nil, err
		}
		if err == nil && !clients.currentSession(cfg, name, m, sess) {
			return stale(sess)
		}
		return sess, err
	}
	if sess, err := ping(); err == nil || sess == nil {
		return sess, err
	}

	// NOTE: Recheck under the lock to reuse a concurrent renewal.
	mu := clients.renewLock(name)
	mu.Lock()
	defer mu.Unlock()
	sess, err := ping()
	if err == nil || sess == nil {
		return sess, err
	}

	if sess.gen != gen {
		return nil, context.Canceled
	}
	return clients.reconnect(ctx, cfg, name, m, sess)
}

// NOTE: The caller holds the renewal lock across all three lists.
func (clients *ClientSet) reconnect(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, session *ClientSession) (*ClientSession, error) {
	ctx, attempt, err := clients.beginAttempt(ctx, cfg, name, m, &attemptGuard{generation: session.gen, renew: session})
	if err != nil {
		return nil, err
	}
	defer clients.settleAttempt(name, attempt)
	gen := attempt.gen
	newSess, err := clients.connectAndRegister(ctx, cfg, name, m, gen, attempt.resolver, true)
	if err != nil {
		// NOTE: A teardown ran while rebuilding; the newer attempt owns the
		// registries and the server's state now.
		if clients.currentGen(name) != gen {
			return nil, err
		}
		// If an OAuth MCP fails to reconnect because the token is no
		// longer valid, clear the stale token and prompt the user to
		// re-authenticate instead of leaving it in an error state.
		if usesOAuth(m) && isOAuthInitErr(err) {
			if clients.disconnectIfCurrent(name, gen, StateNeedsAuth, nil) {
				slog.Info("MCP OAuth session expired, re-authentication required", "name", name)
			}
		} else if info, ok := clients.states.Get(name); ok && info.State == StateStarting {
			clients.failIfCurrent(name, gen, err)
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
		i.inputs, i.pendingInputs = i.pendingInputs, nil
	}
}

// withPending records the config an in-flight attempt is connecting with.
// Used on StateStarting.
func withPending(m config.MCPConfig, inputs *connectionInputs) stateOpt {
	return func(i *ClientInfo) {
		i.pendingInputs = inputs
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
	if retire := clients.transition(name, state, err, client, counts, opts...); retire != nil {
		retire()
	}
}

// NOTE: Disconnecting under the commit lock must use transition directly
// and close the detached session after unlocking.
func (clients *ClientSet) transition(name string, state State, err error, client *ClientSession, counts Counts, opts ...stateOpt) (retire func()) {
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
		info.inputs, info.pendingInputs = nil, nil
	case StateError, StateNeedsAuth:
		if state == StateNeedsAuth {
			info.authGeneration = clients.currentGen(name)
		}
		retire = clients.detachLocked(name)
	}
	if clients.worker != nil {
		clients.worker.stamp(&info, prev)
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
	return retire
}

// NOTE: A stale attempt must not record StateError, or it resurrects a
// server that teardown already removed.
func (clients *ClientSet) failIfCurrent(name string, gen uint64, err error) {
	clients.disconnectIfCurrent(name, gen, StateError, err)
}

func (clients *ClientSet) disconnectIfCurrent(name string, gen uint64, state State, err error) bool {
	var retire func()
	committed := clients.commitIfCurrent(name, gen, func() {
		retire = clients.transition(name, state, err, nil, Counts{})
	})
	if retire != nil {
		retire()
	}
	return committed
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

	if cmd, ok := transport.(*mcp.CommandTransport); ok {
		transport = &stdioTransport{CommandTransport: cmd}
	}

	// Wrap the transport so channel notifications can be intercepted. The
	// gate starts undecided: notifications that arrive during capability
	// negotiation are buffered. After Connect resolves, the gate is opened
	// (and the buffer drained) only when the server declares the channel
	// capability AND was opted in via --channels; otherwise it is closed
	// (buffer discarded). This prevents early notifications from being lost.
	channelGate := newChannelGate()
	wrapped := &channelTransport{inner: transport, name: name, gate: channelGate, publish: clients.publishChannelMessage}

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

	session, err := client.Connect(mcpCtx, wrapped, nil)
	stoppedTimer := cancelTimer.Stop()
	if err == nil {
		err = finishConnect(ctx, session, cancel, stopCaller, stoppedTimer)
	}
	if err != nil {
		err = maybeStdioErr(err, transport)
		err = maybeContainerErr(err, transport)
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

// NOTE: A timer can win before its callback cancels the session context.
// Only OAuth has a caller callback, but all transports have a timer.
func finishConnect(ctx context.Context, session *mcp.ClientSession, cancel context.CancelFunc, stopCaller func() bool, stoppedTimer bool) error {
	if stopCaller != nil {
		stopCaller()
	}
	err := ctx.Err()
	if err == nil && !stoppedTimer {
		err = context.DeadlineExceeded
	}
	if err != nil {
		cancel()
		_ = session.Close()
	}
	return err
}

// NOTE: The SDK discards the close error when the handshake fails. Its
// command connection caches the original Wait result across Close calls.
type stdioTransport struct {
	*mcp.CommandTransport
	conn mcp.Connection
}

func (t *stdioTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.CommandTransport.Connect(ctx)
	t.conn = conn
	return conn, err
}

func maybeStdioErr(err error, transport mcp.Transport) error {
	if !errors.Is(err, io.EOF) && !errors.Is(err, mcp.ErrConnectionClosed) {
		return err
	}
	if t, ok := transport.(*stdioTransport); ok && t.conn != nil {
		if exit, ok := errors.AsType[*exec.ExitError](t.conn.Close()); ok {
			return errors.Join(err, exit)
		}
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
	if r, ok := resolver.(*attemptResolver); ok {
		if r.inputs.shell[field] {
			return r.VariableResolver
		}
		return r.envOnly
	}
	return cfg.MCPFieldResolver(name, field)
}

func runtimeMCP(cfg mcpHTTPConfig, resolver config.VariableResolver, name string) bool {
	if r, ok := resolver.(*attemptResolver); ok {
		return r.inputs.runtime
	}
	return cfg.IsRuntimeMCP(name)
}

var errStdioCommand = errors.New("mcp stdio config requires a non-empty 'command' field")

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
	if _, captured := resolver.(*attemptResolver); !captured && cfg != nil && cfg.IsRuntimeMCP(name) {
		resolver = config.IdentityResolver()
	}
	switch m.Type {
	case config.MCPStdio:
		command, err := resolver.ResolveValue(m.Command)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid mcp command: %w", err)
		}
		if strings.TrimSpace(command) == "" {
			return nil, nil, errStdioCommand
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
	if cfg != nil && runtimeMCP(cfg, resolver, name) {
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

	var headers map[string]string
	if !m.OAuth || m.Type == config.MCPSSE {
		if m.OAuth {
			// NOTE: Static headers run after the OAuth transport.
			m.Headers = maps.Clone(m.Headers)
			maps.DeleteFunc(m.Headers, func(k, _ string) bool { return strings.EqualFold(k, "Authorization") })
		}
		headers, err = m.ResolvedHeaders(mcpFieldResolver(cfg, resolver, name, "headers"))
		if err != nil {
			if m.OAuth {
				return nil, nil, errors.New("failed to resolve MCP OAuth headers")
			}
			return nil, nil, err
		}
	}

	// NOTE: Any configured header can carry credentials. Check the origin
	// on every request, including SDK-generated SSE endpoint POSTs.
	rt := &headerRoundTripper{headers: headers}
	client := &http.Client{Transport: rt}
	u, err := url.Parse(endpoint)
	if m.OAuth || len(headers) > 0 || (u != nil && u.User != nil) {
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			if m.OAuth {
				return nil, nil, errors.New("invalid MCP OAuth server URL")
			}
			return nil, nil, errors.New("invalid MCP server URL")
		}
		rt.origin = u
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !sameOrigin(u, req.URL) {
				return http.ErrUseLastResponse
			}
			return nil
		}
	}

	var handler *mcpoauth.Handler
	if m.OAuth {
		handler, err = newOAuthHandler(ctx, cfg, name, m, endpoint, resolver)
		if err != nil {
			return nil, nil, err
		}
		if m.Type == config.MCPSSE {
			client.Transport = newOAuthRoundTripper(handler, rt, u)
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

func sameOrigin(origin, target *url.URL) bool {
	return origin != nil && origin.Scheme == target.Scheme && origin.Host == target.Host
}

type headerRoundTripper struct {
	origin  *url.URL
	headers map[string]string
}

func (rt headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if (rt.origin != nil || len(rt.headers) > 0) && !sameOrigin(rt.origin, req.URL) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("MCP endpoint origin changed")
	}
	if len(rt.headers) > 0 {
		req = req.Clone(req.Context())
		for k, v := range rt.headers {
			req.Header.Set(k, v)
		}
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
	if rt.origin != nil && !sameOrigin(rt.origin, req.URL) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("MCP OAuth endpoint origin changed")
	}
	req = req.Clone(req.Context())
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
