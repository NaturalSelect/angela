package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"charm.land/fantasy"
	"github.com/google/uuid"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/browserhttp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/datamasking"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/hooks"
	"github.com/NaturalSelect/angela/internal/images"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/scratch"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// Coordinator errors.
//
// The exported ones are what a caller can get wrong: they name an
// agent or a preset that does not fit, ask for a model change a session
// may not make, or mix edits that land in different places. Transports
// answer them as a bad request, so they have to be nameable from
// outside this package. The rest describe a broken configuration or a
// broken process, which is nobody's request to fix.
var (
	ErrAgentNotAvailable   = errors.New("agent not available")
	ErrVariantNotAvailable = errors.New("model variant not available")

	// ErrSubAgentModelLocked reports a session-level model edit aimed at a
	// sub-agent's session. Its model follows the session tree, so the
	// change belongs on the agent, not on this session.
	ErrSubAgentModelLocked = errors.New("a sub-agent's model follows its session tree; switch the agent's model instead")

	// ErrMixedActiveAgentEdit reports an edit that changes the session
	// tree's picks and the session's own state at once. The two land on
	// different sessions, so one request cannot be atomic across them.
	ErrMixedActiveAgentEdit = errors.New("an edit cannot change both the session tree's agent picks and the session's own model")

	errCoderAgentNotConfigured    = errors.New("coder agent not configured")
	errModelProviderNotConfigured = errors.New("model provider not configured")
	errModelNotSelected           = errors.New("model config not selected")
	errModelNotFound              = errors.New("model not found in provider config")
)

type Coordinator interface {
	// INFO: (kujtim) this is not used yet we will use this when we have multiple agents
	// SetMainAgent(string)
	Run(ctx context.Context, sessionID string, prompt message.QueuedPrompt) (*fantasy.AgentResult, error)
	// NOTE: Submit owns the reservation and returns one terminal result even if the prompt queues.
	Submit(ctx context.Context, accept *AcceptedRun, sessionID, prompt string, attachments ...message.Attachment) <-chan RunResult
	// BeginAccepted reserves the accept slot the handle above carries.
	// For a child session this process has not dispatched itself it
	// also rebuilds the session's route, which costs one database read
	// and one agent resolution, once per child session per process.
	BeginAccepted(ctx context.Context, sessionID string) *AcceptedRun
	// LockSession resolves sessionID's executor (rebuilding a child
	// session's route from the database if this process has not
	// dispatched on it itself yet, the same as BeginAccepted) and
	// blocks until it can guarantee the session is not about to
	// transition to a new active turn, returning a release func the
	// caller must call exactly once. ok is false when the session has
	// no resolvable executor, meaning nothing runs there and there is
	// nothing to guard against.
	LockSession(ctx context.Context, sessionID string) (release func(), ok bool)
	// Cancel interrupts a running turn. On a parent suspended waiting on
	// one or more branches it reaches through and interrupts those too,
	// since the parent has nothing of its own running — but it never
	// abandons a branch, on the branch itself or through its parent.
	// AbandonBranch is the only call that does that.
	Cancel(sessionID string)
	// AbandonBranch gives a branch up whether or not a turn is running,
	// releasing the parent call suspended on it. This is the only call
	// that ever abandons a branch — Cancel never does, on the branch or
	// on the parent it suspends — so a user always reaches this outcome
	// by naming it outright.
	AbandonBranch(sessionID string) bool
	CancelAll()
	IsSessionBusy(sessionID string) bool
	// IsSessionBranch reports whether a session is a branch this
	// process still has a parent tool call suspended on. It asks the
	// rendezvous, not the config: an agent configured in branch mode
	// says nothing about whether this process is holding a turn open
	// for it, and a restart leaves the config behind while the
	// suspended call it described is gone.
	IsSessionBranch(sessionID string) bool
	// BackgroundAgentsRunning reports how many background agents are
	// running in a session or in any session below it. A background agent
	// outlives the turn that launched it, so this is what tells an idle
	// session from one that is still working.
	BackgroundAgentsRunning(sessionID string) int
	// SubSessions lists the direct children of a session in dispatch
	// order. Children that an earlier process dispatched are read from the
	// database the first time a session is asked about, and reported as
	// ended, because how they finished was not kept.
	SubSessions(ctx context.Context, parentSessionID string) ([]tools.SubSession, error)
	IsBusy() bool
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []message.QueuedPrompt
	// TakeQueuedPrompts atomically removes and returns every
	// user-queued prompt for sessionID, complete with attachment
	// bytes. See SessionAgent.TakeQueuedPrompts.
	TakeQueuedPrompts(sessionID string) []message.QueuedPrompt
	ClearQueue(sessionID string)
	Summarize(ctx context.Context, sessionID string) error
	// AskSideQuestion answers a one-off question from a session's
	// existing context, concurrently with any turn already running on
	// it, without adding the question or its answer to the session's
	// message history.
	AskSideQuestion(ctx context.Context, sessionID, question string) (message.SideExchange, error)
	// GenerateCommitMessage writes a commit message describing diff
	// (the output of `git diff --cached`), using a tool-free internal
	// agent. It never reads or writes sessionID's message history.
	GenerateCommitMessage(ctx context.Context, sessionID, diff string) (string, error)
	// GenerateChangeDescription writes a description of what head
	// changed relative to base, from changes (the commit subjects,
	// diffstat and diff of `git diff base...head`), using a tool-free
	// internal agent. It never reads or writes sessionID's message
	// history.
	GenerateChangeDescription(ctx context.Context, sessionID, base, head, changes string) (string, error)
	// WaitForTranslations waits for reply translations already queued for
	// this session. A failed translation leaves the original text in place.
	WaitForTranslations(ctx context.Context, sessionID string) error
	// NOTE: Decision calls never fall back to chat models.
	Decide(ctx context.Context, call fantasy.DecisionCall) (*fantasy.DecisionResponse, error)
	// DefaultModel reports what a brand new session would run on.
	// Callers asking what a specific session runs want ActiveAgent.
	DefaultModel() Model

	// ActiveAgent reports the agent instance a session owns, together
	// with the model resolved from it. An empty sessionID answers with
	// the configured default.
	ActiveAgent(ctx context.Context, sessionID string) (config.ActiveAgent, Model, error)

	UpdateModels(ctx context.Context) error
	GenerateTitle(ctx context.Context, sessionID, prompt string)
	TranslateTitleInput(ctx context.Context, sessionID, title string) message.BilingualText
	// RegenerateTitle names sessionID again from the prompt that opened
	// it, for when the automatic attempt failed. A non-blank guidance
	// tells the title agent what the title should focus on or how it
	// should read. Unlike GenerateTitle it reports failure and keeps the
	// current title when it does. It returns ErrSessionBusy while the
	// session runs a turn or is being titled, since a compaction would
	// otherwise save over the new title.
	RegenerateTitle(ctx context.Context, sessionID, guidance string) error
	GenerateAgent(ctx context.Context, description string) (config.Agent, string, error)

	// SwitchAgent points the session at a different primary agent from
	// the next turn on, and records the switch in the transcript.
	SwitchAgent(ctx context.Context, sessionID, agentID string) error
	SwitchVariant(ctx context.Context, sessionID, variant string) error

	// EditActiveAgent is the general form of the two above: it moves
	// any combination of the session's agent, model, preset and
	// thinking flag in one atomic edit, and reports the instance the
	// session ends up on.
	EditActiveAgent(ctx context.Context, sessionID string, edit config.ActiveAgentEdit) (config.ActiveAgent, error)

	// AdoptDraft copies the landing page's draft pick onto sessionID,
	// a session that was just created, so a model or preset chosen
	// before any session existed carries into the first one instead
	// of being silently discarded. A no-op when the draft was never
	// touched.
	AdoptDraft(ctx context.Context, sessionID string) error

	// SeedDraft copies the model picks of fromSessionID's session tree
	// onto the draft, so the next session started in this process
	// begins on them instead of on the config's defaults.
	SeedDraft(ctx context.Context, fromSessionID string) error
}

type coordinator struct {
	cfg         *config.ConfigStore
	sessions    session.Service
	messages    message.Service
	permissions permission.Service
	questions   question.Service
	history     history.Service
	filetracker filetracker.Service
	fileLocks   *fsext.FileLocks
	lspManager  *lsp.Manager
	mcpClients  *mcp.ClientSet
	notify      pubsub.Publisher[notify.Notification]
	runComplete pubsub.Publisher[notify.RunComplete]
	interactive bool
	// noBranchAgents refuses branch forks and background agents even in an
	// interactive session, for front ends that cannot hand a conversation
	// to a sub-session.
	noBranchAgents bool

	// rootExecutor runs every top-level session. Which agent a turn uses is
	// decided per session by its ActiveAgent, not by this field.
	rootExecutor SessionAgent
	subagents    *subagentRegistry

	// subagentRoutes maps a child session ID to the executor that owns it.
	subagentRoutes *csync.Map[string, subagentRoute]

	// branches holds the rendezvous for every dispatch currently
	// suspended on a branch session.
	branches *branchController

	// background tracks the agents launched with run_in_background and
	// notices holds what they have to tell the session that launched
	// them. Both are nil on a coordinator built without them, which
	// then does not offer background agents (see
	// backgroundAgentsAvailable); every use outside the launch path is
	// nil-safe.
	background *backgroundAgents
	notices    *noticeInbox

	// inSandbox reports whether the process is confined. Nil leaves the
	// sandbox notice out of every turn.
	inSandbox func() bool

	// subSessions records every sub-session this process dispatched, whether
	// it runs in the foreground, in the background or as a branch. It is nil
	// on a hand-built coordinator, and every use is nil-safe.
	subSessions *subSessionTree

	// NOTE: Concurrent launches need a slot before their sessions exist.
	subagentMu     sync.Mutex
	activeChildren map[string]int

	// lifetime outlives any single turn. A wake runs on it, because the
	// turn that happens to be finishing is not the one that owns the
	// work. Nil on a hand-built coordinator, which never wakes.
	lifetime context.Context

	// proposals holds the document each branch is drafting, which is
	// what its merge hands back.
	proposals *tools.ProposalStore

	// active holds each session's own agent instance. Everything a
	// user changes at runtime lands here, never in cfg. The zero value
	// is ready to use.
	active activeAgentStore

	// titles serializes the automatic and the manual title writers per
	// session. The zero value is ready to use.
	titles titleClaims

	billingMu sync.Mutex
	billing   map[string]*costWindow

	runTranslation *config.TranslationPolicy
	// Keep reply translations in order across turns and executor changes.
	translations translationJobs

	// providers keeps the providers whose Responses continuation state has
	// to outlive a turn. The zero value is ready to use.
	providers providerCache

	// NOTE: Overlapping turns share one expansion of a rejected key.
	keyRefreshMu sync.Mutex
	keyRefreshes map[string]*apiKeyRefresh

	// NOTE: Nil only in test struct literals; NewCoordinator always sets it.
	skills       *skills.Manager
	skillTracker *skills.Tracker

	// images stores generated images for the built-in ImageGenerate
	// and ImageEdit tools; imageSupport reports whether the connected
	// client has ever proven it can render them. Both are nil-safe: a
	// nil images, or a nil or false-returning imageSupport, simply
	// keeps buildTools from registering the two tools. See
	// imageToolsAvailable.
	images       images.Service
	maskings     datamasking.Store
	imageSupport func() bool

	// reload backs the AngelaReload tool. Nil leaves the tool unregistered.
	reload func(context.Context) (string, error)
}

// CoordinatorOptions holds the dependencies for NewCoordinator. Using a
// struct keeps the constructor self-documenting and avoids a long
// positional parameter list.
type CoordinatorOptions struct {
	Config      *config.ConfigStore
	Sessions    session.Service
	Messages    message.Service
	Permissions permission.Service
	Questions   question.Service
	History     history.Service
	FileTracker filetracker.Service
	// FileLocks serializes file writes across processes sharing a data
	// directory. Nil serializes only within the current process.
	FileLocks    *fsext.FileLocks
	LSPManager   *lsp.Manager
	MCPClients   *mcp.ClientSet
	Notify       pubsub.Publisher[notify.Notification]
	RunComplete  pubsub.Publisher[notify.RunComplete]
	Skills       *skills.Manager
	Images       images.Service
	Maskings     datamasking.Store
	ImageSupport func() bool
	// Reload backs the AngelaReload tool. Nil leaves the tool unregistered.
	Reload         func(context.Context) (string, error)
	Interactive    bool
	RunTranslation *config.TranslationPolicy
	// InSandbox reports whether the process is confined. Nil leaves the
	// sandbox notice out of every turn.
	InSandbox func() bool
	// NoBranchAgents disables branch agents and background agents while
	// leaving the other interactive tools, such as question, available.
	NoBranchAgents bool
}

func NewCoordinator(ctx context.Context, opts CoordinatorOptions) (Coordinator, error) {
	// Skills are pre-discovered by the caller (see app.New) and passed in
	// via the manager. If no manager was provided (legacy callers), fall
	// back to an in-line discovery so the coordinator still works.
	skillsMgr := opts.Skills
	if skillsMgr == nil {
		allSkills, activeSkills := discoverSkills(opts.Config)
		skillsMgr = skills.NewManager(allSkills, activeSkills, nil)
	}
	skillTracker := skills.NewTracker(skillsMgr.ActiveSkills())

	c := &coordinator{
		cfg:            opts.Config,
		sessions:       opts.Sessions,
		messages:       opts.Messages,
		permissions:    opts.Permissions,
		questions:      opts.Questions,
		history:        opts.History,
		filetracker:    opts.FileTracker,
		fileLocks:      opts.FileLocks,
		lspManager:     opts.LSPManager,
		mcpClients:     opts.MCPClients,
		notify:         opts.Notify,
		runComplete:    opts.RunComplete,
		subagents:      newSubagentRegistry(),
		subagentRoutes: csync.NewMap[string, subagentRoute](),
		branches:       newBranchController(),
		background:     newBackgroundAgents(),
		subSessions:    newSubSessionTree(),
		notices:        newNoticeInbox(),
		lifetime:       ctx,
		proposals:      tools.NewProposalStore(),
		skills:         skillsMgr,
		skillTracker:   skillTracker,
		images:         opts.Images,
		maskings:       opts.Maskings,
		imageSupport:   opts.ImageSupport,
		reload:         opts.Reload,
		inSandbox:      opts.InSandbox,
		interactive:    opts.Interactive,
		runTranslation: opts.RunTranslation,
		noBranchAgents: opts.NoBranchAgents,
	}

	// No agent is bound here. Which agent drives a turn is read from
	// the session's own ActiveAgent on every turn, so a session
	// switched to another primary takes effect without rebuilding
	// anything. The coder is checked only because it is the fallback
	// every session lands on when its own agent is unset or has since
	// disappeared from config.
	coderCfg, ok := opts.Config.Config().Agents[config.AgentCoder]
	if !ok {
		return nil, errCoderAgentNotConfigured
	}
	if coderCfg.Mode != config.AgentModePrimary {
		slog.Warn("Coder agent is not in primary mode; sessions falling back to it will run it as primary anyway",
			"mode", coderCfg.Mode)
	}

	// Populate the dispatch table before the first turn resolves its
	// tool list, which reaches agentTool and reads this table.
	// Reconcile only snapshots config, so the subagents themselves are
	// still built lazily on first dispatch.
	c.reconcileSubagents()

	c.rootExecutor = c.buildAgent(config.AgentCoder, false)
	go c.forgetDeletedSessions(ctx, opts.Sessions.Subscribe(ctx))
	return c, nil
}

// forgetDeletedSessions evicts a session's cached agent and routing entry
// as the session goes away. Deletion runs through several entry points
// (CLI and workspace), so the stores follow the event instead of
// asking each of them to remember; a surviving entry would keep answering
// for a session that no longer exists.
func (c *coordinator) forgetDeletedSessions(ctx context.Context, events <-chan pubsub.Event[session.Session]) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			if ev.Type == pubsub.DeletedEvent {
				c.active.forget(ev.Payload.ID)
				c.translations.cancelCompaction(ev.Payload.ID)
				c.skillTracker.ForgetSession(ev.Payload.ID)
				c.forgetSubagentRoute(ev.Payload.ID)
				c.background.sessionDeleted(ev.Payload.ID)
				c.subSessions.sessionDeleted(ev.Payload.ID)
				c.notices.Close(ev.Payload.ID)
			}
		}
	}
}

// Run implements Coordinator.
func (c *coordinator) Run(ctx context.Context, sessionID string, prompt message.QueuedPrompt) (*fantasy.AgentResult, error) {
	return c.run(ctx, SessionAgentCall{
		SessionID:     sessionID,
		RunID:         RunIDFromContext(ctx),
		Prompt:        prompt.Prompt,
		typed:         !prompt.Generated,
		Attachments:   prompt.Attachments,
		PromptContext: prompt.Context,
	})
}

func (c *coordinator) Submit(ctx context.Context, accept *AcceptedRun, sessionID, prompt string, attachments ...message.Attachment) <-chan RunResult {
	done := make(chan RunResult, 1)
	var once sync.Once
	finish := func(result RunResult) {
		once.Do(func() {
			done <- result
			close(done)
		})
	}
	runID := RunIDFromContext(ctx)
	if runID == "" {
		runID = uuid.NewString()
	}
	go func() {
		defer accept.Close()
		_, err := c.run(ctx, SessionAgentCall{
			SessionID:   sessionID,
			Prompt:      prompt,
			typed:       true,
			Attachments: attachments,
			Accepted:    accept,
			RunID:       runID,
			onComplete:  finish,
		})
		if err != nil {
			finish(RunResult{Err: err})
		}
	}()
	return done
}

func (c *coordinator) run(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
	sessionID := call.SessionID
	ended, err := c.branchAdmission(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	call.branchEnded = ended

	// MCP servers connect asynchronously.
	//
	// Interactive runs never wait for that to finish: the tool list below
	// is built from whatever is registered right now, servers still
	// connecting are simply absent from this run's palette, and they are
	// picked up by later runs once they register and publish
	// EventToolsListChanged. Blocking here froze the TUI for the duration
	// of the slowest server's connect timeout whenever a prompt was sent
	// before initialization finished — most visibly on the first message.
	//
	// Non-interactive runs get a single shot at the tool palette, so they
	// do wait for initialization to settle. The wait is bounded by each
	// server's own connect timeout, so a hung server cannot stall the run
	// indefinitely.
	if !c.interactive {
		if err := c.mcpClients.WaitForInit(ctx); err != nil {
			return nil, fmt.Errorf("failed to wait for MCP initialization: %w", err)
		}
	}

	// Bring the dispatch table in line with the config as it stands now.
	// An agent whose permissions changed is replaced wholesale, so the
	// next dispatch rebuilds it against the new config rather than
	// reusing a cached agent that still holds revoked tools.
	c.reconcileSubagents()

	target, err := c.turnExecutorFor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if target.child && target.resolved.Host.Agent.Mode == config.AgentModeBranch && call.branchEnded == nil {
		return nil, ErrBranchNotReady
	}
	call.Resolve = func(ctx context.Context, queued SessionAgentCall) (SessionAgentCall, error) {
		resolved, err := target.resolve(ctx)
		if err != nil {
			return queued, err
		}
		return c.configureCall(ctx, queued, resolved)
	}
	call, err = c.configureCall(ctx, call, target.resolved)
	if err != nil {
		return nil, err
	}

	run := func() (*fantasy.AgentResult, error) {
		if call.branchClosed() {
			return nil, ErrBranchNotReady
		}
		return target.executor.Run(ctx, call)
	}
	if target.child {
		run = c.rollingUpCost(ctx, sessionID, run)
	}
	beforeLoaded := c.skillTracker.LoadedNames(sessionID)
	result, originalErr := run()
	logTurnSkillUsage(sessionID, call.Prompt, c.activeSkills(), c.skillTracker, beforeLoaded)
	return result, originalErr
}

func (c *coordinator) configureCall(ctx context.Context, call SessionAgentCall, resolved resolvedAgent) (SessionAgentCall, error) {
	provider, ok := c.cfg.Config().Providers.Get(resolved.Model.ModelCfg.Provider)
	if !ok {
		return call, errModelProviderNotConfigured
	}
	if err := c.refreshTokenIfExpired(ctx, provider); err != nil {
		slog.Error("Failed to refresh OAuth2 token. Proceeding with existing token.", "error", err)
	}
	c.restoreBackgroundTools(ctx, call.SessionID, &resolved)
	call.Agent = resolved
	call.MaxOutputTokens = resolved.MaxTokens
	call.ProviderOptions, call.Temperature, call.TopP, call.TopK, call.FrequencyPenalty, call.PresencePenalty = mergeCallOptions(resolved.Model, provider, buildPromptCacheKey(call.SessionID, resolved.ID))
	call.OnAuthRefresh = c.makeAuthRefreshCallback(provider)
	compact := c.compactFor(ctx, call.SessionID, resolved)
	call.Compact, call.SummarizeProviderOptions, call.SummarizeOnAuthRefresh = compact.agent, compact.options, compact.onAuthRefresh
	return call, nil
}

// compactCall bundles the compact agent with everything its own
// stream needs from its provider. Compaction can run on a different
// provider than the turn that triggers it, so deriving these from the
// running model would hand one provider's options to another and, on
// a 401, refresh the wrong credentials while the real failure stands.
//
// provider, options and onAuthRefresh are only meaningful when ready
// is true. A compact agent that did not resolve, or whose provider is
// not configured, yields the rest zero: a turn still runs, and only
// compaction itself fails, which is what the previous shape did too.
type compactCall struct {
	agent         resolvedAgent
	provider      config.ProviderConfig
	options       fantasy.ProviderOptions
	onAuthRefresh func(context.Context, *fantasy.ProviderError) error
	ready         bool
}

// compactFor resolves the compact agent for a session and derives the
// provider settings that belong to it. host is the agent the session is
// running on: compaction resolves through it, and when both end up on the
// same model the summary request borrows its tools and system prompt so
// it can read the cache the host's turns wrote.
func (c *coordinator) compactFor(ctx context.Context, sessionID string, host resolvedAgent) compactCall {
	call := compactCall{agent: c.buildCompactAgent(ctx, host.Host)}
	if !call.agent.Available() {
		return call
	}
	cacheKey := buildPromptCacheKey(sessionID, call.agent.ID)
	if host.Model.Model != nil && sameRequestModel(call.agent.Model, host.Model) {
		call.agent = shareHostPrefix(call.agent, host)
		cacheKey = buildPromptCacheKey(sessionID, host.ID)
	}
	providerCfg, ok := c.cfg.Config().Providers.Get(call.agent.Model.ModelCfg.Provider)
	if !ok {
		return call
	}
	call.provider = providerCfg
	// NOTE: A compact agent on its own model sends a different system
	// prompt than a normal turn, and two different compact agents send
	// different prompts from each other, so each keys its cache route by
	// its own ID. One that shares the host's prefix sends the host's
	// request, so it must use the host's key to land on the same route.
	call.options = getProviderOptions(call.agent.Model, providerCfg, cacheKey)
	call.onAuthRefresh = c.makeAuthRefreshCallback(providerCfg)
	call.ready = true
	return call
}

// buildAgent creates the executor an agent runs on. The model, tools
// and system prompt are deliberately absent: they are resolved per turn
// and arrive on the SessionAgentCall, so nothing here can be rewritten
// underneath a turn already in flight. Only the ID is taken, and it is
// a label — the primary executor serves whichever agent the session is
// currently pointed at.
func (c *coordinator) buildAgent(agentID string, isSubAgent bool) SessionAgent {
	return NewSessionAgent(SessionAgentOptions{
		IsSubAgent:          isSubAgent,
		MCPClients:          c.mcpClients,
		AgentID:             agentID,
		Compaction:          c.cfg.Config().Options.Compaction,
		IsYolo:              c.permissions.Mode() == permission.ModeYolo,
		Sessions:            c.sessions,
		Messages:            c.messages,
		Notify:              c.notify,
		RunComplete:         c.runComplete,
		GenerateTitle:       c.generateSessionTitle,
		TranslateInput:      c.translateInput,
		TranslateReply:      c.translateReply,
		CompactTranslations: c.compactTranslations,
		SkillTracker:        c.skillTracker,
		Reminders:           c.cfg.Config().Options.Reminders,
		ImageToolContext: func() bool {
			return c.cfg.Config().Options.ImageToolContextEnabled()
		},
		InSandbox: c.inSandbox,

		Notices:        c.notices,
		WakeForNotices: c.wakeForNotices,
		RunningBackgroundAgents: func(sessionID string) []backgroundAgentInfo {
			return c.background.running(sessionID)
		},
	})
}

// NOTE: Both limits can change after the caller received its tools.
func (c *coordinator) reserveSubagent(parentID string, callerDepth int) (func(), error) {
	c.subagentMu.Lock()
	defer c.subagentMu.Unlock()
	limits := c.cfg.SubagentLimits()
	if callerDepth >= limits.Depth {
		return nil, errors.New("subagent depth limit reached; continue without delegating")
	}
	if !limits.AllowsAnother(c.activeChildren[parentID]) {
		return nil, fmt.Errorf("too many concurrent subagents in this session (limit %d); wait for a child to finish", limits.MaxConcurrent)
	}
	if c.activeChildren == nil {
		c.activeChildren = make(map[string]int)
	}
	c.activeChildren[parentID]++
	return sync.OnceFunc(func() {
		c.subagentMu.Lock()
		defer c.subagentMu.Unlock()
		c.activeChildren[parentID]--
		if c.activeChildren[parentID] == 0 {
			delete(c.activeChildren, parentID)
		}
	}), nil
}

// NOTE: Bash attributes commits to this turn's model, not the default.
func (c *coordinator) buildTools(agent config.Agent, parent config.ActiveAgent, modelName string, depth int) ([]fantasy.AgentTool, error) {
	var allTools []fantasy.AgentTool
	isSubAgent := depth > 0
	var manageBackgroundAgents bool

	if agent.AllowedTools.Allows(toolnames.Agent) && depth < c.cfg.SubagentLimits().Depth {
		agentTool, err := c.agentTool(depth, agent, parent)
		if err != nil {
			return nil, err
		}
		if agentTool == nil {
			slog.Info("No subagents available; omitting the agent tool")
		} else {
			allTools = append(allTools, agentTool)
			manageBackgroundAgents = c.backgroundAgentsAvailable(agent, depth)
		}
	}

	logFile := filepath.Join(c.cfg.Config().Options.DataDirectory, "logs", "angela.log")

	pageClient := browserhttp.NewClient(browserhttp.Options{})
	fetchConfig := c.cfg.Config()
	downloadClient := browserhttp.NewClient(browserhttp.Options{Timeout: tools.DownloadHTTPTimeout})

	webSearchRouter, err := c.newWebSearchRouter(pageClient)
	if err != nil {
		return nil, fmt.Errorf("build web search router: %w", err)
	}

	lspEnabled := len(c.cfg.Config().LSP) > 0 || c.cfg.Config().Options.AutoLSPEnabled()
	// NOTE: Without any LSP, read touches no shared state, so it may run in parallel.
	readLSPManager := c.lspManager
	if !lspEnabled {
		readLSPManager = nil
	}

	allTools = append(
		allTools,
		tools.NewBashTool(c.cfg.WorkingDir(), c.cfg.Config().Options.Attribution, modelName),
		tools.NewGitTool(c.cfg.WorkingDir()),
		tools.NewAngelaInfoTool(c.cfg, c.lspManager, c.skills, c.skillTracker, c.mcpClients),
		tools.NewAngelaLogsTool(logFile),
		tools.NewJobOutputTool(),
		tools.NewJobKillTool(),
		tools.NewDownloadTool(c.cfg.WorkingDir(), downloadClient),
		tools.NewEditTool(c.lspManager, c.history, c.filetracker, c.fileLocks, c.cfg.WorkingDir()),
		tools.NewMultiEditTool(c.lspManager, c.history, c.filetracker, c.fileLocks, c.cfg.WorkingDir()),
		tools.NewFetchTool(c.cfg.WorkingDir(), pageClient),
		tools.NewWebFetchTool(filepath.Join(fetchConfig.Options.DataDirectory, scratch.WebFetchDir), pageClient, fetchConfig.Tools.WebFetch),
		tools.NewWebSearchTool(webSearchRouter),
		tools.NewMultiSearchTool(webSearchRouter),
		tools.NewGlobTool(c.cfg.WorkingDir(), c.cfg.Config().Tools.Glob),
		tools.NewGrepTool(c.cfg.WorkingDir(), c.cfg.Config().Tools.Grep),
		tools.NewLsTool(c.cfg.WorkingDir(), c.cfg.Config().Tools.Ls),
		tools.NewSourcegraphTool(pageClient),
		tools.NewTodosTool(c.sessions, c.translateTodos),
		tools.NewReadTool(readLSPManager, c.filetracker, c.skillTracker, c.cfg.WorkingDir(), c.cfg.Config().Tools.Read, c.cfg.Config().Options.SkillsPaths...),
		tools.NewWriteTool(c.lspManager, c.history, c.filetracker, c.fileLocks, c.cfg.WorkingDir()),
	)

	if c.shouldEnableQuestionTool(agent, isSubAgent) {
		allTools = append(allTools, tools.NewQuestionTool(c.questions, c.questionTranslator))
	}

	if c.reload != nil {
		allTools = append(allTools, tools.NewAngelaReloadTool(c.reload))
	}

	// Add LSP tools only when an LSP is configured or auto_lsp is on.
	if lspEnabled {
		allTools = append(
			allTools,
			tools.NewDiagnosticsTool(c.lspManager),
			tools.NewReferencesTool(c.lspManager),
			tools.NewLSPRestartTool(c.lspManager),
			tools.NewSymbolsTool(c.lspManager),
			tools.NewDefinitionTool(c.lspManager),
			tools.NewCallHierarchyTool(c.lspManager),
			tools.NewRenameTool(c.lspManager, c.history, c.filetracker, c.fileLocks),
			tools.NewReplaceSymbolTool(c.lspManager, c.history, c.filetracker, c.fileLocks),
		)
	}

	if len(c.cfg.Config().MCP) > 0 {
		allTools = append(
			allTools,
			tools.NewListMCPResourcesTool(c.cfg, c.mcpClients),
			tools.NewReadMCPResourceTool(c.cfg, c.mcpClients),
		)
	}

	// Appended here, before the AllowedTools/disabled_tools filtering
	// below, so a restrictive allowed_tools list or a global
	// disabled_tools entry excludes these two tools the same way it
	// would any other built-in, with no special-casing needed.
	if available, reason := c.imageToolsAvailable(agent, parent.AgentPicks, depth); available {
		allTools = append(
			allTools,
			tools.NewImageGenerateTool(c.newImageClient(parent.AgentPicks), c.images),
			tools.NewImageEditTool(c.newImageClient(parent.AgentPicks), c.images, c.cfg.WorkingDir()),
		)
	} else {
		slog.Debug("Image tools unavailable", "agent", agent.ID, "depth", depth, "reason", reason)
	}

	var filteredTools []fantasy.AgentTool
	for _, tool := range allTools {
		if agent.AllowedTools.Allows(tool.Info().Name) {
			filteredTools = append(filteredTools, tool)
		}
	}

	// NOTE: Past the whitelist so no allowed_tools can strand a report id.
	if agent.Mode == config.AgentModePrimary || agent.Mode == config.AgentModeBranch {
		filteredTools = append(filteredTools, tools.NewLoadReportTool(c.sessions, c.messages))
	}

	// NOTE: The Agent grant includes management of the work it launches.
	if manageBackgroundAgents {
		filteredTools = append(filteredTools, c.backgroundTools()...)
	}

	// Appended past the whitelist rather than through it: these are the
	// only way a branch can draft its result and end, and the
	// conversation that forked it stays suspended until it does. A user
	// narrowing their branch agent's tools would otherwise strand both
	// sides with no way back.
	if agent.Mode == config.AgentModeBranch {
		filteredTools = append(
			filteredTools,
			c.mergeTool(),
			tools.NewProposalWriteTool(c.proposals),
			tools.NewProposalEditTool(c.proposals),
			tools.NewProposalReadTool(c.proposals),
		)
	}

	for _, tool := range tools.GetMCPTools(c.cfg, c.cfg.WorkingDir(), c.mcpClients) {
		if agent.AllowedMCP.Allows(tool.MCP(), tool.MCPToolName()) {
			filteredTools = append(filteredTools, tool)
			continue
		}
		slog.Debug("MCP not allowed", "tool", tool.Name(), "agent", agent.Name)
	}
	slices.SortFunc(filteredTools, func(a, b fantasy.AgentTool) int {
		return strings.Compare(a.Info().Name, b.Info().Name)
	})

	return c.wrapTools(filteredTools, c.toolHookRunner(agent.ID, depth), agent.AllowYoloMerge), nil
}

func (c *coordinator) backgroundTools() []fantasy.AgentTool {
	return []fantasy.AgentTool{c.agentStatusTool(), c.agentStopTool()}
}

// NOTE: Lowering the depth must not strand a session's running children.
func (c *coordinator) restoreBackgroundTools(ctx context.Context, sessionID string, resolved *resolvedAgent) {
	agent := resolved.Host.Agent
	if !agent.AllowedTools.Allows(toolnames.Agent) || hasAgentTool(resolved.ActualTools) {
		return
	}
	if c.background == nil || !c.background.hasRunning(sessionID, agent.AllowedAgents) {
		return
	}
	depth := c.dispatchDepth(ctx, sessionID)
	if !c.backgroundAgentsAvailable(agent, depth) {
		return
	}
	management := c.wrapTools(c.backgroundTools(), c.toolHookRunner(agent.ID, depth), agent.AllowYoloMerge)
	resolved.FormalTools = slices.Concat(resolved.FormalTools, management)
	resolved.ActualTools = slices.Concat(resolved.ActualTools, management)
}

func (c *coordinator) toolHookRunner(agentID string, depth int) *hooks.Runner {
	preToolHooks := c.cfg.Config().Hooks[hooks.EventPreToolUse]
	if len(preToolHooks) == 0 {
		return nil
	}
	return hooks.NewRunner(preToolHooks, c.cfg.WorkingDir(), c.cfg.WorkingDir(),
		hooks.AgentIdentity{ID: agentID, Depth: depth})
}

func (c *coordinator) wrapTools(filteredTools []fantasy.AgentTool, hookRunner *hooks.Runner, allowYoloMerge *bool) []fantasy.AgentTool {
	// The wrappers compose outside in as safety -> hooks -> spill ->
	// permissions -> tool. A hook must run first so its allow decision is
	// already on the context when the gate looks for one, and the gate must
	// run before the tool so a tool cannot forget to ask. Spill stays
	// outside the gate because the gate type-asserts on the real tool.
	wrapped := wrapToolsWithPermissions(filteredTools, c.permissions, c.cfg.WorkingDir(), allowYoloMerge)

	wrapped = wrapToolsWithSpill(wrapped, ToolOutputRoot(c.cfg.Config().Options.DataDirectory))

	// Every tool call runs through the user's PreToolUse hooks, including
	// the ones a sub-agent makes. A delegated `bash` is still a bash
	// command on the user's machine, so it must face the same policy as
	// a top-level one; the payload's agent_id and depth let a hook tell
	// the two apart. The top-level `agent` call and the tool calls the
	// sub-agent then makes are distinct events, not duplicates.
	wrapped = wrapToolsWithHooks(wrapped, hookRunner)

	// Outermost: catches a stray Go error from any tool (builtin, MCP,
	// or otherwise) before it reaches fantasy's step loop, where it
	// would be classified alongside provider errors and could trigger
	// an unrelated retry. See safe_tool.go.
	wrapped = wrapToolsWithSafety(wrapped)
	for i, tool := range filteredTools {
		if id, ok := tool.(tools.MCPIdentity); ok {
			wrapped[i] = identifiedMCPTool{wrapped[i], id}
		}
	}

	return wrapped
}

type identifiedMCPTool struct {
	fantasy.AgentTool
	tools.MCPIdentity
}

// shouldEnableQuestionTool reports whether an agent may ask the user
// questions. It needs someone to ask, which rules out a non-interactive run
// and an ordinary sub-agent, whose output is read by another agent rather
// than a person. A branch is dispatched like a sub-agent but hands the
// conversation over, so asking is the reason it exists.
func (c *coordinator) shouldEnableQuestionTool(agent config.Agent, isSubAgent bool) bool {
	if !c.interactive {
		return false
	}
	return !isSubAgent || agent.Mode == config.AgentModeBranch
}

// removeWebFetchScratch clears the web_fetch pages cached for one
// delegated session, once its run is done reading them. A top-level
// session keeps its pages across turns, since the model may reread
// them later; the tool prunes those by age. Sessions that never
// triggered a large fetch never created the directory, so this is a
// no-op for them.
func removeWebFetchScratch(dataDirectory, sessionID string) {
	dir, err := tools.SessionScratchDir(filepath.Join(dataDirectory, scratch.WebFetchDir), sessionID)
	if err != nil {
		slog.Warn("Refusing to remove web_fetch scratch directory", "session", sessionID, "error", err)
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("Failed to remove web_fetch scratch directory", "session", sessionID, "error", err)
	}
}

// BeginAccepted reserves an accept slot for sessionID on the active
// agent and returns the ownership handle. It is the fire-and-forget
// dispatch path's only way to mark a run as accepted-but-not-yet-active
// so a cancel arriving before the run registers in activeRequests is not
// lost.
//
// It resolves through acceptExecutorFor, not executorForSession: this
// path is synchronous but not latency-critical, so unlike Cancel it can
// afford to rebuild a persisted child session's route from the database.
// A nil return means the session has no executor to run on at all, and
// the run that follows reports why.
func (c *coordinator) BeginAccepted(ctx context.Context, sessionID string) *AcceptedRun {
	executor, ok := c.acceptExecutorFor(ctx, sessionID)
	if !ok {
		return nil
	}
	return executor.BeginAccepted(sessionID)
}

// LockSession resolves sessionID the same way BeginAccepted does, then
// blocks on its executor's per-session dispatch mutex. See the
// Coordinator interface doc for what holding it guarantees.
func (c *coordinator) LockSession(ctx context.Context, sessionID string) (func(), bool) {
	executor, ok := c.acceptExecutorFor(ctx, sessionID)
	if !ok {
		return nil, false
	}
	return executor.LockSession(sessionID), true
}

// branchAbandonedMessage is what a parent's suspended tool call resolves to
// when the user gives up the branch through /abort — the only call that
// ever produces this outcome.
const branchAbandonedMessage = "The user ended this branch without merging it."

func (c *coordinator) Cancel(sessionID string) {
	// A sub-session is stopped through its own dispatch context. Going
	// through the executor alone would do nothing before the run registers
	// as active.
	c.subSessions.stop(sessionID)
	// Reaching through to a parent's branches below never abandons them:
	// interruptBranchTree only interrupts whatever turn each one has
	// running, the same as the branch directly in front of the user gets
	// when its own turn is cancelled. Giving one up outright, on demand,
	// is what AbandonBranch is for.
	//
	// Cancelling sessionID's own context, below, is different: when
	// sessionID is itself a parent suspended on a branch, that context is
	// exactly what runBranchAgent's select is blocked on, so this ends
	// that wait through its ctx.Done() case — the third way a branch can
	// end, alongside a merge and an AbandonBranch, and one that never
	// goes through Signal at all.
	for _, branchSessionID := range c.branches.branchesOf(sessionID) {
		c.interruptBranchTree(branchSessionID)
	}
	if executor, ok := c.executorForSession(sessionID); ok {
		executor.Cancel(sessionID)
	}
}

// interruptBranchTree stops whatever turn is running on a branch, then
// does the same for every branch it has forked in turn. Ordinarily that
// only interrupts: a turn cut short survives, same as the branch directly
// in front of the user does when its own turn is cancelled. But when a
// branch in the tree is itself suspended waiting on the next one down,
// its context is exactly what that wait is blocked on, so cancelling it
// here ends the wait too — the third way a branch can end, alongside a
// merge and an AbandonBranch, and the reason this walks the whole tree
// instead of stopping at the first level.
//
// Children are read before the branch itself is touched, for the same
// reason AbandonBranch reads them first: interrupting a branch suspended
// on another can unblock its dispatch and let it forget that child before
// this walk gets a chance to see it.
func (c *coordinator) interruptBranchTree(sessionID string) {
	children := c.branches.branchesOf(sessionID)
	if executor, ok := c.executorForSession(sessionID); ok {
		executor.Cancel(sessionID)
	}
	for _, childID := range children {
		c.interruptBranchTree(childID)
	}
}

// AbandonBranch gives a branch up outright and reports whether it was one.
// Unlike Cancel it does not care whether a turn is running: the user named
// this outcome, so a turn still in flight is given up along with the branch
// rather than merely interrupted.
//
// The order is load-bearing. Signalling first claims the rendezvous for the
// abandonment, so a merge the branch's own turn is racing to complete
// arrives second and is discarded. Cancelling first would leave a window
// in which that in-flight turn could still merge successfully and win,
// leaving the parent with an outcome the user never chose.
//
// It also cascades. A branch can fork branches of its own, within the same
// delegation budget as any other dispatch, and once this one is gone
// nothing else is left to resolve them. Its children are read before it is
// touched, because cancelling it can race with its own dispatch unwinding
// and forgetting them first; losing that race would leave a nested branch
// waiting on a parent that no longer exists. A branch only ever hangs under
// the top-level session or another branch, never under a subagent, so
// following branchesOf reaches every nested branch.
func (c *coordinator) AbandonBranch(sessionID string) bool {
	children := c.branches.branchesOf(sessionID)
	if !c.branches.Signal(sessionID, branchOutcome{Payload: branchAbandonedMessage}) {
		return false
	}
	if executor, ok := c.executorForSession(sessionID); ok {
		executor.Cancel(sessionID)
	}
	for _, childID := range children {
		c.AbandonBranch(childID)
	}
	return true
}

// CancelAll is the shutdown hook, so it also ends the background agents,
// which a plain Cancel of their parent deliberately leaves running. They
// go first: once the registry is closed, an agent unwinding under the
// cancel below reports nothing and wakes nobody.
func (c *coordinator) CancelAll() {
	c.background.shutdown()
	c.eachExecutor(SessionAgent.CancelAll)
	// NOTE: A finished translation writes its cost and then its text.
	ctx, cancel := context.WithTimeout(context.Background(), 2*translationWriteTimeout)
	defer cancel()
	if err := c.translations.shutdown(ctx); err != nil {
		slog.Warn("Timed out draining translation jobs", "error", err)
	}
}

func (c *coordinator) ClearQueue(sessionID string) {
	if executor, ok := c.executorForSession(sessionID); ok {
		executor.ClearQueue(sessionID)
	}
}

func (c *coordinator) IsBusy() bool {
	busy := false
	c.eachExecutor(func(executor SessionAgent) {
		busy = busy || executor.IsBusy()
	})
	return busy
}

func (c *coordinator) IsSessionBusy(sessionID string) bool {
	executor, ok := c.executorForSession(sessionID)
	return ok && executor.IsSessionBusy(sessionID)
}

func (c *coordinator) IsSessionBranch(sessionID string) bool {
	return c.branches.Waiting(sessionID)
}

func (c *coordinator) BackgroundAgentsRunning(sessionID string) int {
	return c.subSessions.backgroundRunningUnder(sessionID)
}

func (c *coordinator) SubSessions(ctx context.Context, parentSessionID string) ([]tools.SubSession, error) {
	err := c.subSessions.hydrate(parentSessionID, func() ([]tools.SubSession, error) {
		rows, err := c.sessions.ListChildren(ctx, parentSessionID)
		if err != nil {
			return nil, fmt.Errorf("list sub-sessions of %q: %w", parentSessionID, err)
		}
		infos := make([]tools.SubSession, len(rows))
		for i, row := range rows {
			infos[i] = endedSubSession(row)
		}
		return infos, nil
	})
	if err != nil {
		return nil, err
	}
	return c.subSessions.childrenOf(parentSessionID), nil
}

// DefaultModel reports the model a brand new session would run on. It
// resolves the coder from config, so it answers "what is configured",
// not "what is this session running" — callers that mean the latter
// want ActiveAgent.
func (c *coordinator) DefaultModel() Model {
	active, ok := c.cfg.Config().InstantiateAgent(config.AgentCoder)
	if !ok {
		return Model{}
	}
	model, err := c.models().buildModel(context.Background(), active, false)
	if err != nil {
		slog.Error("Failed to resolve the primary model", "error", err)
		return Model{}
	}
	return model
}

// ActiveAgent reports the agent instance a session runs on, along with
// the model resolved from it. An empty sessionID answers with the
// configured default, which is what the landing page shows before any
// session exists.
// ActiveAgent reports the agent instance a session runs on, along with
// the model resolved from it. An empty sessionID reports the draft
// instance the landing page edits before any session exists.
func (c *coordinator) ActiveAgent(ctx context.Context, sessionID string) (config.ActiveAgent, Model, error) {
	active, err := c.runningInstance(ctx, sessionID)
	if err != nil {
		return config.ActiveAgent{}, Model{}, err
	}
	model, err := c.models().buildModel(ctx, active, false)
	if err != nil {
		return config.ActiveAgent{}, Model{}, err
	}
	return active, model, nil
}

// UpdateModels reconciles the dispatch table against the config as it
// stands now. It no longer refreshes any model: every turn resolves its
// own agent, so a config change is picked up by the next turn without
// anything being mutated in place.
func (c *coordinator) UpdateModels(ctx context.Context) error {
	if _, ok := c.cfg.Config().Agents[config.AgentCoder]; !ok {
		return errCoderAgentNotConfigured
	}
	c.reconcileSubagents()
	c.skillTracker.SetActive(c.activeSkills())
	return nil
}

// activeSkills returns the current active skills, or nil when the
// coordinator has no skills manager.
func (c *coordinator) activeSkills() []*skills.Skill {
	if c.skills == nil {
		return nil
	}
	return c.skills.ActiveSkills()
}

func (c *coordinator) QueuedPrompts(sessionID string) int {
	executor, ok := c.executorForSession(sessionID)
	if !ok {
		return 0
	}
	return executor.QueuedPrompts(sessionID)
}

func (c *coordinator) QueuedPromptsList(sessionID string) []message.QueuedPrompt {
	executor, ok := c.executorForSession(sessionID)
	if !ok {
		return nil
	}
	return executor.QueuedPromptsList(sessionID)
}

func (c *coordinator) TakeQueuedPrompts(sessionID string) []message.QueuedPrompt {
	executor, ok := c.executorForSession(sessionID)
	if !ok {
		return nil
	}
	return executor.TakeQueuedPrompts(sessionID)
}

func (c *coordinator) Summarize(ctx context.Context, sessionID string) error {
	// A child session's turns run on its own sub-agent executor, which
	// owns the busy-check and per-session bookkeeping Summarize relies
	// on. Resolving rootExecutor unconditionally here would let a
	// summarize pass rootExecutor's busy check while the child's own
	// executor is mid-turn, then race that turn writing the same
	// session's messages.
	executor, err := c.summarizeExecutorFor(ctx, sessionID)
	if err != nil {
		return err
	}

	// The compact agent is resolved first because it decides which
	// provider this call talks to. Taking the provider from the
	// primary model instead would refresh credentials for one provider
	// and then send the request to another.
	host, err := c.summarizeHost(ctx, sessionID)
	if err != nil {
		return err
	}
	compact := c.compactFor(ctx, sessionID, host)
	if !compact.agent.Available() {
		return fmt.Errorf("resolve the compact agent: %w", compact.agent.Err)
	}
	if !compact.ready {
		return errModelProviderNotConfigured
	}

	if err := c.refreshTokenIfExpired(ctx, compact.provider); err != nil {
		slog.Error("Failed to refresh OAuth2 token before summarize. Proceeding with existing token.", "error", err)
	}

	// NOTE: Manual compaction has no enclosing turn, even on failed retries.
	defer c.trackCost(ctx, sessionID, "")()
	// Auth failures during summarize flow through fantasy's OnAuthRefresh,
	// the same path used by regular turns.
	return executor.Summarize(ctx, sessionID, compact.agent, compact.options, compact.onAuthRefresh)
}

// summarizeHost resolves the agent a session's next turn runs as, which
// compaction resolves through and may borrow its tools and system
// prompt from. When that agent cannot be built, compaction still goes
// ahead on the bare instance, only without a shared cache prefix.
func (c *coordinator) summarizeHost(ctx context.Context, sessionID string) (resolvedAgent, error) {
	target, err := c.turnExecutorFor(ctx, sessionID)
	if err == nil {
		return target.resolved, nil
	}
	slog.Warn("Failed to resolve the session's agent for compaction; compacting without a shared cache prefix", "session_id", sessionID, "reason", "agent resolution failed (details redacted)")
	active, err := c.runningInstance(ctx, sessionID)
	if err != nil {
		return resolvedAgent{}, err
	}
	return resolvedAgent{Host: active}, nil
}

// GenerateTitle names a session from a user prompt, using the title
// agent's own model and system prompt.
func (c *coordinator) GenerateTitle(ctx context.Context, sessionID, prompt string) {
	c.generateSessionTitle(ctx, sessionID, prompt)
}
