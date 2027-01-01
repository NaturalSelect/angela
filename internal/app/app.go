// Package app wires together services, coordinates agents, and manages
// application lifecycle.
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/agent/notify"
	agenttools "github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/clipboard"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/datamasking"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/editorapproval"
	"github.com/NaturalSelect/angela/internal/editorcontext"
	"github.com/NaturalSelect/angela/internal/event"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/herdr"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/images"
	"github.com/NaturalSelect/angela/internal/log"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/undo"
	"github.com/NaturalSelect/angela/internal/update"
	"github.com/NaturalSelect/angela/internal/version"
)

// UpdateAvailableMsg is sent when a new version is available.
type UpdateAvailableMsg struct {
	CurrentVersion string
	LatestVersion  string
	IsDevelopment  bool
}

type App struct {
	Sessions           session.Service
	Messages           message.Service
	History            history.Service
	Permissions        permission.Service
	Questions          question.Service
	FileTracker        filetracker.Service
	Images             images.Service
	maskings           datamasking.Store
	Undo               undo.Service
	Sandbox            sandbox.Sandbox
	Worker             *shim.Supervisor
	execution          *agent.ExecutionClient
	startupPermissions *config.Permissions
	startupReadRoots   []string
	progress           sync.Map
	attachments        shim.MediaTransfers
	lspMu              sync.Mutex
	diagnostics        map[string]lsp.DiagnosticCounts
	lspStartPaths      map[string]string

	// MCP events can refresh models while the coordinator is being installed.
	coordinatorMu    sync.Mutex
	AgentCoordinator agent.Coordinator

	LSPManager       *lsp.Manager
	MCPClients       *mcp.ClientSet
	mcpListRefreshes mcpListRefreshes

	Skills *skills.Manager

	config *config.ConfigStore

	// reloadMu serializes Reload calls from the TUI, ACP and the model.
	reloadMu        sync.Mutex
	fileLocks       *fsext.FileLocks
	serviceEventsWG *sync.WaitGroup
	eventsCtx       context.Context
	events          *pubsub.Broker[any]
	tuiWG           *sync.WaitGroup

	// global context and cleanup functions
	globalCtx          context.Context
	cleanupFuncs       []func(context.Context) error
	agentNotifications *pubsub.Broker[notify.Notification]
	// runCompletions is the authoritative per-run completion signal,
	// emitted once per top-level agent turn after all message
	// updates have been flushed. Bridged into app.events so event
	// subscribers (notably the ACP front end) can drive their exit on a
	// deterministic, payload-bearing event instead of guessing from
	// message finish parts.
	runCompletions *pubsub.Broker[notify.RunComplete]

	// herdrClient reports agent state to herdr when running inside
	// a herdr-managed pane. Nil when not in a herdr environment.
	herdrClient *herdr.Client

	// NOTE: Only the current tracker may publish editor snapshots.
	editorMu      sync.Mutex
	editorWG      sync.WaitGroup
	editorContext *editorcontext.Tracker

	// clientImageSupport records whether a connected client has ever
	// reported Kitty graphics Unicode placeholder (virtual placement)
	// support. See SetClientImageSupport.
	clientImageSupport atomic.Bool
}

// coordinatorBusyChecker defers to app.AgentCoordinator at call time
// instead of capturing it directly: New constructs Undo before
// InitCoderAgent assigns AgentCoordinator, so a direct capture would
// permanently see it as nil.
type coordinatorBusyChecker struct{ app *App }

func (c coordinatorBusyChecker) IsSessionBusy(sessionID string) bool {
	return c.app.AgentCoordinator != nil && c.app.AgentCoordinator.IsSessionBusy(sessionID)
}

func (c coordinatorBusyChecker) IsSessionBranch(sessionID string) bool {
	return c.app.AgentCoordinator != nil && c.app.AgentCoordinator.IsSessionBranch(sessionID)
}

func (c coordinatorBusyChecker) LockSession(ctx context.Context, sessionID string) (func(), bool) {
	if c.app.AgentCoordinator == nil {
		return nil, false
	}
	return c.app.AgentCoordinator.LockSession(ctx, sessionID)
}

// ImportReport stores report in sessionID so LoadReport can find it, and
// refuses with agent.ErrSessionBusy while a turn runs on the session.
func (app *App) ImportReport(ctx context.Context, sessionID string, report agenttools.Report) (agenttools.ImportResult, error) {
	busy := coordinatorBusyChecker{app: app}
	// NOTE: Lock before checking, as undo does, so no turn can start between
	// the check and the writes.
	if release, ok := busy.LockSession(ctx, sessionID); ok {
		defer release()
	}
	if busy.IsSessionBusy(sessionID) {
		return agenttools.ImportResult{}, agent.ErrSessionBusy
	}
	return agenttools.ImportReport(ctx, app.Sessions, app.Messages, sessionID, report)
}

// New initializes a new application instance. skillsMgr carries the
// per-workspace skill discovery results computed by the caller; the
// caller is responsible for constructing it (typically via
// skills.NewManager + skills.DiscoverFromConfig).
func New(ctx context.Context, conn *sql.DB, store *config.ConfigStore, skillsMgr *skills.Manager) (_ *App, err error) {
	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)
	files := history.NewService(q, conn)
	fileTracker := filetracker.NewService(q)
	imageService := images.NewService(q)
	cfg := store.Config()
	fileLocks := fsext.NewFileLocks(cfg.Options.DataDirectory)

	var rules []permission.Rule
	var allowedTools []string
	prompt := permission.PromptAsk
	if cfg.Permissions != nil {
		rules = cfg.Permissions.Rules
		allowedTools = cfg.Permissions.AllowedTools
		if cfg.Permissions.Prompt != "" {
			parsed, ok := permission.ParsePromptPolicy(cfg.Permissions.Prompt)
			if !ok {
				return nil, fmt.Errorf("invalid permissions prompt policy %q", cfg.Permissions.Prompt)
			}
			prompt = parsed
		}
	}
	policy, err := permission.CompilePolicy(rules, allowedTools, prompt)
	if err != nil {
		return nil, err
	}

	permissionMode := store.Overrides().PermissionMode

	// The model is told to Read spilled tool output by path, which must not
	// prompt even when the data directory sits outside the working directory.
	readRoots := append(slices.Clone(cfg.Options.SkillsPaths), agent.ToolOutputRoot(cfg.Options.DataDirectory))
	permissions := permission.NewPermissionService(store.WorkingDir(), permissionMode, policy, readRoots...)
	permissions.SetYoloSkipMerge(store.Overrides().YoloMerge)

	// NOTE: Worker loss can publish during Bind, before subscriptions start.
	eventsCtx, cancelEvents := context.WithCancel(ctx)
	app := &App{
		Sessions:    sessions,
		Messages:    messages,
		History:     files,
		Permissions: permissions,
		Questions:   question.NewService(),
		FileTracker: fileTracker,
		Images:      imageService,
		maskings:    datamasking.NewStore(conn),
		Worker:      store.Execution(),
		MCPClients:  mcp.NewClientSet(),
		Skills:      skillsMgr,
		Sandbox:     sandbox.New(store.Overrides().NoDockerSandbox),

		globalCtx: ctx,

		config:    store,
		fileLocks: fileLocks,

		eventsCtx:          eventsCtx,
		events:             pubsub.NewBroker[any](),
		serviceEventsWG:    &sync.WaitGroup{},
		tuiWG:              &sync.WaitGroup{},
		agentNotifications: pubsub.NewBroker[notify.Notification](),
		runCompletions:     pubsub.NewBroker[notify.RunComplete](),
	}

	cleanupEvents := app.eventCleanup(cancelEvents)
	defer func() {
		if err != nil {
			if app.Worker != nil {
				app.Worker.OnLoss(nil)
			}
			_ = cleanupEvents(ctx)
		}
	}()

	if app.Worker != nil {
		app.startupPermissions = cfg.Permissions
		app.startupReadRoots = readRoots
		app.MCPClients.UseWorker(app.Worker)
		app.execution = agent.NewExecutionClient(app.Worker, permissions, files, fileTracker)
		app.Worker.OnLoss(app.workerLost)
		if err := app.Worker.Bind(ctx, app.workerEvent, app.bindWorker); err != nil {
			return nil, err
		}
	} else {
		app.LSPManager = lsp.NewManager(store, fileLocks)
	}
	app.Undo = undo.NewService(messages, files, sessions, fileTracker, coordinatorBusyChecker{app: app}, store.WorkingDir(), fileLocks, app.Worker)

	app.setupEvents()

	// Initialize clipboard support. This is best-effort; if it fails
	// (e.g., headless environment), clipboard operations will return nil.
	if err := clipboard.Init(); err != nil {
		slog.Warn("Clipboard initialization failed", "error", err)
	}

	// Arm initialization synchronously before launching it so WaitForInit
	// blocks for the in-flight init instead of racing the goroutine and
	// returning before any MCP tools register.
	app.MCPClients.ArmInit()
	if app.Worker != nil {
		app.startWorkerServices(ctx)
	} else {
		go app.MCPClients.Initialize(ctx, store)
	}

	// Start herdr integration when running inside a herdr pane.
	app.herdrClient = herdr.Init()
	herdr.BridgeLocal(ctx, app.herdrClient, herdr.BridgeSources{
		PermRequests:      app.Permissions,
		PermNotifications: app.Permissions,
		RunCompletions:    app.runCompletions,
		Messages:          app.Messages,
	})

	// Release the shared database connection on shutdown. The pool
	// closes the underlying *sql.DB when the last reference is released.
	dataDir := cfg.Options.DataDirectory
	app.cleanupFuncs = append(
		app.cleanupFuncs,
		cleanupEvents,
		func(context.Context) error { return db.Release(dataDir) },
		app.MCPClients.Close,
	)

	configured := cfg.IsConfigured()
	if configured {
		if err := app.initCoderAgent(ctx, !store.Overrides().NonInteractive, nil); err != nil {
			return nil, fmt.Errorf("failed to initialize coder agent: %w", err)
		}
	}

	// NOTE: Only a successful New has a caller to shut these services down.
	app.startEditor()
	app.serviceEventsWG.Go(func() { app.checkForUpdates(app.eventsCtx) })
	if !configured {
		slog.Warn("No agent configuration found")
		return app, nil
	}

	if app.Worker != nil {
		return app, nil
	}

	// Set up callback for LSP state updates.
	app.LSPManager.SetCallback(func(name string, client *lsp.Client) {
		if client == nil {
			updateLSPState(name, lsp.StateUnstarted, nil, nil, 0)
			return
		}
		client.SetDiagnosticsCallback(updateLSPDiagnostics)
		updateLSPState(name, client.GetServerState(), nil, client, 0)
	})

	// TrackConfigured must run after SetCallback so the callback is already
	// installed when configured-but-not-yet-started LSPs are announced.
	go app.LSPManager.TrackConfigured(ctx)

	return app, nil
}

// NOTE: The parent must not open editor connections for a confined worker.
// Docker detection alone applies equally to the parent and worker.
func (app *App) startEditor() {
	opts := app.config.Overrides()
	getenv := clientEnvGetenv(app.config)
	dir := app.config.WorkingDir()

	app.editorMu.Lock()
	defer app.editorMu.Unlock()
	if app.eventsCtx.Err() != nil {
		return
	}
	if app.Worker != nil {
		state := app.Worker.State()
		if state.Phase != shim.Ready || state.Policy.Enabled {
			return
		}
	} else if sandbox.Enforced() {
		return
	}

	if !opts.NoVSCodeDiff {
		app.Permissions.SetEditorReviewer(editorapproval.VSCodeMCP{WorkingDir: dir, Getenv: getenv})
	}
	if !opts.VSCodeContext || !app.Config().Options.VSCodeContextEnabled() {
		return
	}

	tracker := editorcontext.New(getenv, dir)
	app.editorContext = tracker
	setupSubscriber(app.eventsCtx, &app.editorWG, "vscode-context", tracker.Subscribe, app.events)
	tracker.Start(app.eventsCtx)
}

func (app *App) stopEditor() {
	app.editorMu.Lock()
	defer app.editorMu.Unlock()
	if app.Permissions != nil {
		app.Permissions.SetEditorReviewer(nil)
	}
	if app.editorContext != nil {
		// NOTE: Drain the subscription so no late update restores a selection.
		app.editorContext.Close()
		app.editorWG.Wait()
		app.editorContext = nil
		reset := pubsub.Event[editorcontext.Snapshot]{Type: pubsub.UpdatedEvent}
		app.events.PublishReliable(app.eventsCtx, pubsub.UpdatedEvent, reset)
	}
}

func (app *App) editorSnapshot() (editorcontext.Snapshot, bool) {
	app.editorMu.Lock()
	defer app.editorMu.Unlock()
	if app.editorContext == nil {
		return editorcontext.Snapshot{}, false
	}
	return app.editorContext.Snapshot(), true
}

// clientEnvGetenv returns a Getenv function for editorapproval.VSCodeMCP
// to probe TERM_PROGRAM (and anything else it needs). With
// store.Overrides().Env left nil it falls back to os.Getenv; when a caller
// supplies a snapshot, a key is looked up only in that snapshot, so a miss
// never leaks this process's own environment.
func clientEnvGetenv(store *config.ConfigStore) func(string) string {
	overrides := store.Overrides().Env
	if overrides == nil {
		return os.Getenv
	}
	env := make(map[string]string, len(overrides))
	for _, kv := range overrides {
		if key, value, ok := strings.Cut(kv, "="); ok {
			env[key] = value
		}
	}
	return func(key string) string { return env[key] }
}

// Config returns the pure-data configuration.
func (app *App) Config() *config.Config {
	return app.config.Config()
}

// Store returns the config store.
func (app *App) Store() *config.ConfigStore {
	return app.config
}

// Events returns a per-caller subscription channel for application events.
// Each caller receives its own channel; all callers receive every event.
func (app *App) Events(ctx context.Context) <-chan pubsub.Event[any] {
	return app.events.Subscribe(ctx)
}

// SendEvent publishes a message to all event subscribers.
func (app *App) SendEvent(event any) {
	app.events.Publish(pubsub.UpdatedEvent, event)
}

// AgentNotifications returns the broker for agent notification events.
func (app *App) AgentNotifications() *pubsub.Broker[notify.Notification] {
	return app.agentNotifications
}

// RunCompletions returns the broker for the authoritative per-run
// terminal RunComplete events.
func (app *App) RunCompletions() *pubsub.Broker[notify.RunComplete] {
	return app.runCompletions
}

// ReportCurrentSession tells herdr which session the user is now
// viewing so it can persist a resumable reference for the pane. Safe
// to call when not running inside a herdr pane; the underlying client
// is nil-safe. Call this whenever the active session changes (load,
// new, or select).
func (app *App) ReportCurrentSession(sessionID string) {
	app.herdrClient.SetSessionID(sessionID)
}

// resolveSession resolves which session to use for a non-interactive run
// If continueSessionID is set, it looks up that session by ID
// If useLast is set, it returns the most recently updated top-level session
// Otherwise, it creates a new session
func (app *App) resolveSession(ctx context.Context, continueSessionID string, useLast bool) (session.Session, error) {
	switch {
	case continueSessionID != "":
		if app.Sessions.IsAgentToolSession(continueSessionID) {
			return session.Session{}, fmt.Errorf("cannot continue an agent tool session: %s", continueSessionID)
		}
		sess, err := app.Sessions.Get(ctx, continueSessionID)
		if err != nil {
			return session.Session{}, fmt.Errorf("session not found: %s", continueSessionID)
		}
		if sess.ParentSessionID != "" {
			return session.Session{}, fmt.Errorf("cannot continue a child session: %s", continueSessionID)
		}
		return sess, nil

	case useLast:
		sess, err := app.Sessions.GetLast(ctx)
		if err != nil {
			return session.Session{}, fmt.Errorf("no sessions found to continue")
		}
		return sess, nil

	default:
		return app.Sessions.Create(ctx, agent.DefaultSessionName)
	}
}

// Spinner is the progress indicator a non-interactive run shows on stderr.
type Spinner interface {
	Start()
	Stop()
}

// SpinnerFunc builds the spinner for a non-interactive run. Calling cancel
// aborts the run, so a spinner that reads keys can stop it.
type SpinnerFunc func(ctx context.Context, cancel context.CancelFunc) Spinner

// RunNonInteractive runs the application in non-interactive mode with the
// given prompt, streaming every assistant message to output. It returns the
// text of the run's final response. A run that was cancelled, or that ended
// without a result, is an error, so a caller never mistakes it for a run
// that completed with nothing to say.
func (app *App) RunNonInteractive(ctx context.Context, output io.Writer, prompt, largeModel, smallModel string, newSpinner SpinnerFunc, continueSessionID string, useLast bool, attachments ...message.Attachment) (string, error) {
	slog.Info("Running in non-interactive mode")

	// NOTE: A reload cannot switch the output writer mid-run.
	policy := app.config.TranslationPolicy()
	if err := app.initCoderAgent(ctx, false, &policy); err != nil {
		return "", fmt.Errorf("failed to reinitialize agent for non-interactive mode: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mainOverride *config.SelectedModel
	if largeModel != "" || smallModel != "" {
		var err error
		mainOverride, err = app.applyModelOverrides(largeModel, smallModel)
		if err != nil {
			return "", fmt.Errorf("failed to override models: %w", err)
		}
	}

	var (
		spinner   Spinner
		stderrTTY bool
		progress  bool
	)

	stderrTTY = term.IsTerminal(os.Stderr.Fd())
	progress = app.config.Config().Options.Progress == nil || *app.config.Config().Options.Progress

	if newSpinner != nil && stderrTTY {
		spinner = newSpinner(ctx, cancel)
		spinner.Start()
	}

	// Helper function to stop spinner once.
	stopSpinner := func() {
		if spinner != nil {
			spinner.Stop()
			spinner = nil
		}
	}

	// Non-interactive runs get a single shot at the tool palette, so wait for
	// MCP initialization to settle before reading MCP tools. The coordinator
	// waits again for the same reason; doing it here too surfaces the failure
	// before we create a session, and lets the UpdateModels below see every
	// MCP tool.
	if err := app.MCPClients.WaitForInit(ctx); err != nil {
		return "", fmt.Errorf("failed to wait for MCP initialization: %w", err)
	}

	// force update of agent models before running so mcp tools are loaded
	app.AgentCoordinator.UpdateModels(ctx)

	defer stopSpinner()

	sess, err := app.resolveSession(ctx, continueSessionID, useLast)
	if err != nil {
		return "", fmt.Errorf("failed to create session for non-interactive mode: %w", err)
	}

	if continueSessionID != "" || useLast {
		slog.Info("Continuing session for non-interactive run", "session_id", sess.ID)
	} else {
		slog.Info("Created session for non-interactive run", "session_id", sess.ID)
	}

	// The model override belongs to this run's session, not to the
	// config: applying it here leaves every other session alone, and a
	// continued session without an override keeps the model it was
	// already on.
	if mainOverride != nil {
		edit := config.ActiveAgentEdit{Model: mainOverride}
		if _, err := app.AgentCoordinator.EditActiveAgent(ctx, sess.ID, edit); err != nil {
			return "", fmt.Errorf("failed to apply the model override: %w", err)
		}
	}

	// There is no terminal here to show a prompt, so mark the session
	// unattended: anything the permission mode does not already settle
	// on its own is refused rather than left to hang. Pass --yolo to
	// skip prompts instead of leaving them to be refused.
	app.Permissions.SetSessionUnattended(sess.ID, true)

	// Report session identity to herdr.
	app.ReportCurrentSession(sess.ID)

	messageEvents := app.Messages.Subscribe(ctx)
	if policy.Enabled {
		after, err := app.Messages.GetLastMessageID(ctx, sess.ID)
		if err != nil {
			return "", err
		}
		out := translatedRunOutput{
			output:    output,
			warnings:  os.Stderr,
			messages:  app.Messages,
			sessionID: sess.ID,
			after:     after,
		}
		done := app.AgentCoordinator.Submit(ctx, nil, sess.ID, prompt, attachments...)
		return out.stream(ctx, app.AgentCoordinator, messageEvents, done, stopSpinner, progress && stderrTTY)
	}
	done := app.AgentCoordinator.Submit(ctx, nil, sess.ID, prompt, attachments...)
	return streamRunOutput(ctx, output, sess.ID, messageEvents, done, stopSpinner, progress && stderrTTY)
}

func streamRunOutput(ctx context.Context, output io.Writer, sessionID string, messageEvents <-chan pubsub.Event[message.Message], done <-chan agent.RunResult, stopSpinner func(), progress bool) (final string, err error) {
	previous := make(map[string]string)
	var printed bool
	writeSnapshot := func(id, content string) error {
		prefix := previous[id]
		part, extends := strings.CutPrefix(content, prefix)
		previous[id] = content
		if prefix == "" || !extends {
			part = strings.TrimLeft(part, " \t")
		}
		// NOTE: Stdout cannot retract text, so separate a replacement attempt.
		if !extends && printed && !strings.HasSuffix(prefix, "\n") {
			part = "\n" + part
		}
		if part == "" || (!printed && strings.TrimSpace(part) == "") {
			return nil
		}
		printed = true
		return writeRunOutput(output, part)
	}

	defer func() {
		if progress {
			_, _ = fmt.Fprintf(os.Stderr, ansi.ResetProgressBar)
		}

		// Always print a newline at the end. If output is a TTY this will
		// prevent the prompt from overwriting the last line of output.
		if writeErr := writeRunOutput(output, "\n"); err == nil && writeErr != nil {
			final, err = "", writeErr
		}
	}()

	for {
		if progress {
			// HACK: Reinitialize the terminal progress bar on every iteration
			// so it doesn't get hidden by the terminal due to inactivity.
			_, _ = fmt.Fprintf(os.Stderr, ansi.SetIndeterminateProgressBar)
		}

		select {
		case result := <-done:
			stopSpinner()
			if result.Cancelled || errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, agent.ErrRequestCancelled) {
				slog.Debug("Non-interactive: agent processing cancelled", "session_id", sessionID)
				return "", agent.ErrRequestCancelled
			}
			if result.Truncated && result.Err == nil {
				return "", agent.ErrOutputTruncated
			}
			final, err := finalResponseText(result.Result, result.Err)
			if err != nil {
				return "", err
			}
			if err := writeSnapshot(result.MessageID, result.Text); err != nil {
				return "", err
			}
			return final, nil

		case event := <-messageEvents:
			msg := event.Payload
			if msg.SessionID != sessionID || msg.Role != message.Assistant {
				continue
			}
			if len(msg.Parts) > 0 {
				stopSpinner()
			}
			if err := writeSnapshot(msg.ID, msg.Content().String()); err != nil {
				return "", err
			}

		case <-ctx.Done():
			stopSpinner()
			return "", ctx.Err()
		}
	}
}

// finalResponseText turns what the coordinator returned for a run into the
// run's final response text. A cancelled run and a run with no result are
// errors rather than empty text, so a caller never mistakes them for a run
// that completed with nothing to say.
func finalResponseText(result *fantasy.AgentResult, err error) (string, error) {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, agent.ErrRequestCancelled) {
			return "", agent.ErrRequestCancelled
		}
		return "", fmt.Errorf("agent processing failed: %w", err)
	}
	if result == nil {
		return "", errors.New("agent run ended without a result")
	}
	// NOTE: The partial text already streamed to the output; failing keeps a
	// script from treating a cut-off answer as complete.
	if agent.OutputTruncated(result) {
		return "", agent.ErrOutputTruncated
	}
	return agent.ResponseText(result), nil
}

// installedCoordinator returns nil until a provider is configured and the
// coordinator is built.
func (app *App) installedCoordinator() agent.Coordinator {
	app.coordinatorMu.Lock()
	defer app.coordinatorMu.Unlock()
	return app.AgentCoordinator
}

// NOTE: Serialize manual renames with the automatic title's final check.
func (app *App) RenameSession(ctx context.Context, sessionID, title string) error {
	coord := app.installedCoordinator()
	if coord == nil {
		return app.Sessions.Rename(ctx, sessionID, title)
	}
	unlock, locked := coord.LockSession(ctx, sessionID)
	err := app.Sessions.Rename(ctx, sessionID, title)
	if locked {
		unlock()
	}
	if err != nil {
		return err
	}
	translated := coord.TranslateTitleInput(ctx, sessionID, title)
	if translated.Communication == "" {
		return nil
	}
	return app.Sessions.RenameIfProvisional(ctx, sessionID, title, translated)
}

// NOTE: A title belongs to the app, not the completed command's context.
func (app *App) GenerateShellTitle(sessionID, command string) {
	app.coordinatorMu.Lock()
	defer app.coordinatorMu.Unlock()
	coord := app.AgentCoordinator
	if coord == nil || app.eventsCtx.Err() != nil {
		return
	}
	app.serviceEventsWG.Go(func() {
		ctx := agent.WithInitialTitle(app.eventsCtx, agent.NewSessionTitle)
		coord.GenerateTitle(ctx, sessionID, "$ "+command)
	})
}

func (app *App) UpdateAgentModel(ctx context.Context) error {
	coord := app.installedCoordinator()
	if coord == nil {
		return fmt.Errorf("agent configuration is missing")
	}
	return coord.UpdateModels(ctx)
}

// NOTE: Only --small-model changes a slot; --model belongs to the session.
func (app *App) applyModelOverrides(largeModel, smallModel string) (*config.SelectedModel, error) {
	providers := app.config.Config().Providers.Copy()

	largeMatches, smallMatches, err := findModels(providers, largeModel, smallModel)
	if err != nil {
		return nil, err
	}

	// Resolve both flags before applying either, so a rejected main
	// model cannot leave the chore override already in place.
	var small, large *modelMatch
	if smallModel != "" {
		found, err := validateMatches(smallMatches, smallModel, string(config.SlotChore))
		if err != nil {
			return nil, err
		}
		small = &found
	}
	if largeModel != "" {
		found, err := validateMatches(largeMatches, largeModel, string(config.SlotMain))
		if err != nil {
			return nil, err
		}
		large = &found
	}

	if small != nil {
		slog.Info("Overriding small model for non-interactive run", "provider", small.provider, "model", small.modelID)
		app.config.OverridePreferredModel(config.SlotChore, config.SelectedModel{
			Provider: small.provider,
			Model:    small.modelID,
		})
	}

	if large == nil {
		return nil, nil
	}
	slog.Info("Overriding large model for non-interactive run", "provider", large.provider, "model", large.modelID)
	return &config.SelectedModel{
		Provider: large.provider,
		Model:    large.modelID,
	}, nil
}

func (app *App) setupEvents() {
	ctx := app.eventsCtx
	setupSubscriber(ctx, app.serviceEventsWG, "sessions", app.Sessions.Subscribe, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "messages", app.Messages.Subscribe, app.events)
	setupSubscriberMustDeliver(ctx, app.serviceEventsWG, "permissions", app.Permissions.Subscribe, app.events)
	setupSubscriberMustDeliver(ctx, app.serviceEventsWG, "permissions-notifications", app.Permissions.SubscribeNotifications, app.events)
	setupSubscriberMustDeliver(ctx, app.serviceEventsWG, "question-batches", app.Questions.Subscribe, app.events)
	setupSubscriberMustDeliver(ctx, app.serviceEventsWG, "question-notifications", app.Questions.SubscribeNotifications, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "history", app.History.Subscribe, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "agent-notifications", app.agentNotifications.Subscribe, app.events)
	setupSubscriberMustDeliver(ctx, app.serviceEventsWG, "run-completions", app.runCompletions.Subscribe, app.events)
	app.forwardMCPEvents(ctx)
	setupSubscriber(ctx, app.serviceEventsWG, "lsp", SubscribeLSPEvents, app.events)
	if app.Skills != nil {
		setupSubscriber(ctx, app.serviceEventsWG, "skills", app.Skills.SubscribeEvents, app.events)
	}
}

func (app *App) eventCleanup(cancel context.CancelFunc) func(context.Context) error {
	return func(context.Context) error {
		// NOTE: No shell titles or TUI subscribers may join after Wait starts.
		app.coordinatorMu.Lock()
		cancel()
		app.coordinatorMu.Unlock()
		app.tuiWG.Wait()
		app.serviceEventsWG.Wait()
		app.events.Shutdown()
		return nil
	}
}

// mcpListRefreshTimeout bounds one list refresh, because a server that
// announces a change can stall on the list request that follows.
const mcpListRefreshTimeout = 30 * time.Second

func (app *App) forwardMCPEvents(ctx context.Context) {
	// Subscribe before starting the loop, as in setupSubscriber.
	mcpEvents := app.MCPClients.SubscribeEvents(ctx)
	app.serviceEventsWG.Go(func() {
		for event := range mcpEvents {
			app.refreshForMCPEvent(ctx, event.Payload)
			app.events.Publish(pubsub.UpdatedEvent, event)
		}
	})
}

// refreshForMCPEvent brings the backend in line with what a server announced.
// It returns quickly, so one slow server never holds up the events behind it.
//
// NOTE: A list change is forwarded before its refresh finishes. The TUI and
// ACP re-read the lists on the state change that every refresh publishes
// when it ends, so a refresh path must keep publishing one.
func (app *App) refreshForMCPEvent(ctx context.Context, event mcp.Event) {
	switch event.Type {
	case mcp.EventStateChanged:
		// NOTE: Before a provider is configured there is no coordinator to
		// update, and the one built later reads the current MCP state.
		if app.installedCoordinator() == nil {
			return
		}
		if err := app.UpdateAgentModel(ctx); err != nil {
			slog.Warn("Failed to refresh agent model after MCP state change", "name", event.Name, "error", err)
		}
	case mcp.EventPromptsListChanged:
		app.refreshMCPListAsync(ctx, event, func(ctx context.Context) { app.MCPClients.RefreshPrompts(ctx, event.Name) })
	case mcp.EventToolsListChanged:
		app.refreshMCPListAsync(ctx, event, func(ctx context.Context) { app.MCPClients.RefreshTools(ctx, app.config, event.Name) })
	case mcp.EventResourcesListChanged:
		app.refreshMCPListAsync(ctx, event, func(ctx context.Context) { app.MCPClients.RefreshResources(ctx, event.Name) })
	}
}

// refreshMCPListAsync refreshes the list the event names in the background.
// Refreshes of one list on one server never overlap, and changes that arrive
// during one are covered by a single run after it.
func (app *App) refreshMCPListAsync(ctx context.Context, event mcp.Event, refresh func(context.Context)) {
	key := mcpListKey{server: event.Name, kind: event.Type}
	if !app.mcpListRefreshes.request(key) {
		return
	}
	app.serviceEventsWG.Go(func() {
		for {
			refreshCtx, cancel := context.WithTimeout(ctx, mcpListRefreshTimeout)
			refresh(refreshCtx)
			cancel()
			if !app.mcpListRefreshes.finished(key) {
				return
			}
		}
	})
}

func setupSubscriber[T any](
	ctx context.Context,
	wg *sync.WaitGroup,
	name string,
	subscriber func(context.Context) <-chan pubsub.Event[T],
	broker *pubsub.Broker[any],
) {
	// Subscribe synchronously, before the forwarding loop starts on
	// its own goroutine. If Subscribe ran inside that goroutine
	// instead, a publish on the upstream broker between this
	// function returning and the goroutine actually being scheduled
	// would have no registered subscriber to deliver to — Publish
	// does not queue for late subscribers, so the event would be
	// dropped for good. Subscribing here closes that window: by the
	// time setupSubscriber returns, the upstream broker already
	// has us as a subscriber.
	subCh := subscriber(ctx)
	wg.Go(func() {
		for {
			select {
			case event, ok := <-subCh:
				if !ok {
					slog.Debug("Subscription channel closed", "name", name)
					return
				}
				// NOTE: Keep tool announcements and results in the same FIFO at both hops.
				if m, ok := any(event.Payload).(message.Message); ok && event.Type != pubsub.DeletedEvent && m.HasToolParts() {
					broker.PublishReliable(ctx, pubsub.UpdatedEvent, event)
				} else {
					broker.Publish(pubsub.UpdatedEvent, event)
				}
			case <-ctx.Done():
				slog.Debug("Subscription cancelled", "name", name)
				return
			}
		}
	})
}

// NOTE: Approvals and questions need reliable delivery; other terminal events keep a timeout.
func setupSubscriberMustDeliver[T any](
	ctx context.Context,
	wg *sync.WaitGroup,
	name string,
	subscriber func(context.Context) <-chan pubsub.Event[T],
	broker *pubsub.Broker[any],
) {
	// Subscribe synchronously; see setupSubscriber for why this must
	// not happen inside the goroutine below.
	subCh := subscriber(ctx)
	wg.Go(func() {
		for {
			select {
			case event, ok := <-subCh:
				if !ok {
					slog.Debug("Subscription channel closed", "name", name)
					return
				}
				switch any(event.Payload).(type) {
				case permission.PermissionRequest, permission.PermissionNotification,
					question.Request, question.Notification:
					broker.PublishReliable(ctx, pubsub.UpdatedEvent, event)
				default:
					broker.PublishMustDeliver(ctx, pubsub.UpdatedEvent, event)
				}
			case <-ctx.Done():
				slog.Debug("Subscription cancelled", "name", name)
				return
			}
		}
	})
}

// SetClientImageSupport records that the connected client has reported
// Kitty graphics Unicode placeholder (virtual placement) support. It
// only ever transitions false -> true: once a client has proven
// support, a later report of no support (e.g. a plainer client taking
// over the same session) never revokes it, and an Info message is
// logged the first time it flips so it is visible why the built-in
// image tools became available.
func (app *App) SetClientImageSupport(supported bool) {
	if supported && app.clientImageSupport.CompareAndSwap(false, true) {
		slog.Info("Client reported image rendering support")
	}
}

// ClientImageSupported reports whether any connected client has ever
// called SetClientImageSupport(true).
func (app *App) ClientImageSupported() bool {
	return app.clientImageSupport.Load()
}

func (app *App) InitCoderAgent(ctx context.Context) error {
	return app.initCoderAgent(ctx, true, nil)
}

// InitCoderAgentNonInteractive initializes the coder agent without
// interactive-only tools (e.g. question).
func (app *App) InitCoderAgentNonInteractive(ctx context.Context) error {
	return app.initCoderAgent(ctx, false, nil)
}

func (app *App) initCoderAgent(ctx context.Context, interactive bool, runTranslation *config.TranslationPolicy) error {
	coderAgentCfg := app.config.Config().Agents[config.AgentCoder]
	if coderAgentCfg.ID == "" {
		return fmt.Errorf("coder agent configuration is missing")
	}
	coord, err := agent.NewCoordinator(ctx, agent.CoordinatorOptions{
		Config:         app.config,
		Execution:      app.execution,
		Sessions:       app.Sessions,
		Messages:       app.Messages,
		Permissions:    app.Permissions,
		Questions:      app.Questions,
		History:        app.History,
		FileTracker:    app.FileTracker,
		FileLocks:      app.fileLocks,
		LSPManager:     app.LSPManager,
		MCPClients:     app.MCPClients,
		Notify:         app.agentNotifications,
		RunComplete:    app.runCompletions,
		Skills:         app.Skills,
		Images:         app.Images,
		Maskings:       app.maskings,
		ImageSupport:   app.ClientImageSupported,
		Reload:         app.reloadForTool,
		Interactive:    interactive,
		RunTranslation: runTranslation,
		InSandbox:      app.IsInSandbox,

		NoBranchAgents: app.config.Overrides().NoBranchAgents,
	})
	app.coordinatorMu.Lock()
	app.AgentCoordinator = coord
	app.coordinatorMu.Unlock()
	if err != nil {
		slog.Error("Failed to create coder agent", "err", err)
		return err
	}
	return nil
}

// ForwardEvents delivers events until shutdown and calls abort on panic.
func (app *App) ForwardEvents(deliver func(event any), abort func()) {
	defer log.RecoverPanic("app.ForwardEvents", func() {
		slog.Info("TUI subscription panic: attempting graceful shutdown")
		abort()
	})

	app.coordinatorMu.Lock()
	if app.eventsCtx.Err() != nil {
		app.coordinatorMu.Unlock()
		return
	}
	app.tuiWG.Add(1)
	app.coordinatorMu.Unlock()
	defer app.tuiWG.Done()

	events := app.events.Subscribe(app.eventsCtx)
	if app.Worker != nil {
		if state := app.Worker.State(); state.Phase == shim.Unavailable {
			deliver(state)
		}
	}
	// NOTE: The tracker usually connects before the TUI is listening, and an
	// event nobody subscribed to is gone, so the header would stay blank
	// until the selection next moved.
	if snapshot, ok := app.editorSnapshot(); ok {
		deliver(pubsub.Event[editorcontext.Snapshot]{Type: pubsub.UpdatedEvent, Payload: snapshot})
	}
	for {
		select {
		case <-app.eventsCtx.Done():
			slog.Debug("TUI message handler shutting down")
			return
		case ev, ok := <-events:
			if !ok {
				slog.Debug("TUI message channel closed")
				return
			}
			if update, ok := ev.Payload.(pubsub.Event[editorcontext.Snapshot]); ok {
				// NOTE: A policy change may have retired the queued snapshot.
				update.Payload, _ = app.editorSnapshot()
				deliver(update)
				continue
			}
			deliver(ev.Payload)
		}
	}
}

// Shutdown performs a graceful shutdown of the application.
func (app *App) Shutdown() {
	start := time.Now()
	defer func() { slog.Debug("Shutdown took " + time.Since(start).String()) }()

	// First, cancel all agents and wait for them to finish. This must complete
	// before closing the DB so agents can finish writing their state.
	if app.AgentCoordinator != nil {
		app.AgentCoordinator.CancelAll()
	}

	if app.Worker != nil {
		if err := app.Worker.Close(); err != nil {
			slog.Error("Failed to stop execution worker", "error", err)
		}
	}

	app.stopEditor()

	// Shared shutdown context for all timeout-bounded cleanup.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Drain any debounced message updates before the DB-close cleanup
	// runs in the parallel block below. message.Service buffers
	// streaming deltas (see internal/message/message.go) and we must
	// land them while the connection is still open.
	if app.Messages != nil {
		if err := app.Messages.FlushAll(shutdownCtx); err != nil {
			slog.Error("Failed to flush pending message updates on shutdown", "error", err)
		}
	}

	// Now run remaining cleanup tasks in parallel.
	var wg sync.WaitGroup

	// Send exit event
	wg.Go(func() {
		event.AppExited()
	})

	// Kill all background shells.
	wg.Go(func() {
		shell.GetBackgroundShellManager().KillAll(shutdownCtx)
	})

	// Close herdr client to stop its background writer.
	app.herdrClient.Close()

	// Shutdown all LSP clients.
	wg.Go(func() {
		if app.LSPManager != nil {
			app.LSPManager.KillAll(shutdownCtx)
		}
	})

	// Call all cleanup functions.
	for _, cleanup := range app.cleanupFuncs {
		if cleanup != nil {
			wg.Go(func() {
				if err := cleanup(shutdownCtx); err != nil {
					slog.Error("Failed to cleanup app properly on shutdown", "error", err)
				}
			})
		}
	}
	wg.Wait()
}

// checkForUpdates checks for available updates.
func (app *App) checkForUpdates(ctx context.Context) {
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	info, err := update.Check(checkCtx, version.Version, update.Default)
	if err != nil || !info.Available() {
		return
	}
	app.events.Publish(pubsub.UpdatedEvent, UpdateAvailableMsg{
		CurrentVersion: info.Current,
		LatestVersion:  info.Latest,
		IsDevelopment:  info.IsDevelopment(),
	})
}
