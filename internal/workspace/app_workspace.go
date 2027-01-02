package workspace

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/NaturalSelect/angela/internal/agent"
	agenttools "github.com/NaturalSelect/angela/internal/agent/tools"
	mcptools "github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/containermcp"
	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/images"
	"github.com/NaturalSelect/angela/internal/localgit"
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
)

// AppWorkspace implements the Workspace interface by delegating
// directly to an in-process [app.App] instance.
type AppWorkspace struct {
	localgit.Repository

	app             *app.App
	store           *config.ConfigStore
	inDocker        bool
	startupWarnings []string

	// NOTE: Record the live ID before transcript readers see the row.
	shellMu sync.RWMutex

	attachMCPMu sync.Mutex
	editorMCP   config.MCPs
}

// NewAppWorkspace creates a new AppWorkspace wrapping the given app
// and config store.
func NewAppWorkspace(a *app.App, store *config.ConfigStore, startupWarnings ...string) *AppWorkspace {
	w := &AppWorkspace{
		app:             a,
		store:           store,
		inDocker:        sandbox.InDocker(),
		startupWarnings: startupWarnings,
	}
	if a != nil && a.Worker != nil {
		store.Overrides().SessionEnv.BeforeChange = func(name, value string, present bool) error {
			change := app.EnvChange{Name: name, Value: value, Remove: !present}
			return a.Worker.Control(context.Background(), "app.env", change)
		}
	}
	return w
}

func (w *AppWorkspace) StartupWarnings() []string {
	return slices.Clone(w.startupWarnings)
}

// -- Sessions --

// CreateSession creates a new session and, if the landing page ever
// edited the process-wide draft instance, carries that pick onto it —
// a model or preset chosen before this session existed must not be
// silently discarded the moment it comes into being. AgentCoordinator
// is nil only mid-onboarding, before any session can exist at all.
func (w *AppWorkspace) CreateSession(ctx context.Context, title string) (session.Session, error) {
	sess, err := w.app.Sessions.Create(ctx, title)
	if err != nil {
		return session.Session{}, err
	}
	if w.app.AgentCoordinator != nil {
		if err := w.app.AgentCoordinator.AdoptDraft(ctx, sess.ID); err != nil {
			return session.Session{}, err
		}
	}
	return sess, nil
}

func (w *AppWorkspace) GetSession(ctx context.Context, sessionID string) (session.Session, error) {
	return w.app.Sessions.Get(ctx, sessionID)
}

func (w *AppWorkspace) GetSessionTree(ctx context.Context, sessionID string) (session.Tree, error) {
	return w.app.Sessions.GetTree(ctx, sessionID)
}

func (w *AppWorkspace) ListSessions(ctx context.Context) ([]session.Session, error) {
	return w.app.Sessions.List(ctx)
}

func (w *AppWorkspace) ListSessionPage(ctx context.Context, after session.PageCursor, limit int) (session.Page, error) {
	return w.app.Sessions.ListPage(ctx, after, limit)
}

func (w *AppWorkspace) ListSessionSummaryPage(ctx context.Context, after session.PageCursor, limit int) (session.SummaryPage, error) {
	return w.app.Sessions.ListSummaryPage(ctx, after, limit)
}

func (w *AppWorkspace) RenameSession(ctx context.Context, sessionID, title string) error {
	return w.app.RenameSession(ctx, sessionID, title)
}

func (w *AppWorkspace) DeleteSession(ctx context.Context, sessionID string) error {
	return w.app.Sessions.Delete(ctx, sessionID)
}

func (w *AppWorkspace) CreateAgentToolSessionID(messageID, toolCallID string) string {
	return w.app.Sessions.CreateAgentToolSessionID(messageID, toolCallID)
}

func (w *AppWorkspace) ParseAgentToolSessionID(sessionID string) (string, string, bool) {
	return w.app.Sessions.ParseAgentToolSessionID(sessionID)
}

// SetCurrentSession reports the active session to herdr so the pane
// can persist a resumable reference. Multi-client presence tracking
// is irrelevant in single-client local mode, but herdr still needs
// to know which session is live to support agent resume.
func (w *AppWorkspace) SetCurrentSession(ctx context.Context, sessionID string) error {
	w.app.ReportCurrentSession(sessionID)
	return nil
}

// SetClientImageSupport reports that the client can render images
// (Kitty graphics protocol confirmed working) directly to the
// in-process App, so it can register the built-in image
// generation/editing tools. App.SetClientImageSupport cannot fail, so
// this always returns nil; the error return exists only to satisfy
// the Workspace interface.
func (w *AppWorkspace) SetClientImageSupport(ctx context.Context, supported bool) error {
	w.app.SetClientImageSupport(supported)
	return nil
}

// GetGeneratedImage retrieves a generated image's full-size original
// by ID from the in-process Images service.
func (w *AppWorkspace) GetGeneratedImage(ctx context.Context, id string) (images.Image, error) {
	return w.app.Images.Get(ctx, id)
}

// ListSessionImages retrieves the metadata for every image generated
// in a session, newest first, from the in-process Images service.
func (w *AppWorkspace) ListSessionImages(ctx context.Context, sessionID string) ([]images.Image, error) {
	return w.app.Images.ListBySession(ctx, sessionID)
}

// -- Messages --

func (w *AppWorkspace) ListMessages(ctx context.Context, sessionID string) ([]message.Message, error) {
	// Drain any debounced updates so the caller observes the latest
	// in-memory state. message.Service buffers streaming deltas and a
	// cold List would otherwise miss them at session-switch time.
	if err := w.app.Messages.FlushAll(ctx); err != nil {
		return nil, err
	}
	return w.app.Messages.List(ctx, sessionID)
}

func (w *AppWorkspace) ListMessagePage(ctx context.Context, sessionID, beforeMessageID string, limit int) (message.Page, error) {
	// Same flush as ListMessages, for the same reason.
	if err := w.app.Messages.FlushAll(ctx); err != nil {
		return message.Page{}, err
	}
	w.shellMu.RLock()
	defer w.shellMu.RUnlock()
	return w.app.Messages.ListPage(ctx, sessionID, beforeMessageID, limit)
}

func (w *AppWorkspace) ListMessageTail(ctx context.Context, sessionID string, limit int) (message.Page, error) {
	if err := w.app.Messages.FlushAll(ctx); err != nil {
		return message.Page{}, err
	}
	w.shellMu.RLock()
	defer w.shellMu.RUnlock()
	return w.app.Messages.ListTail(ctx, sessionID, limit)
}

func (w *AppWorkspace) ListMessagePageSince(ctx context.Context, sessionID, sinceMessageID string, limit int) ([]message.Message, string, error) {
	if err := w.app.Messages.FlushAll(ctx); err != nil {
		return nil, "", err
	}
	w.shellMu.RLock()
	defer w.shellMu.RUnlock()
	return w.app.Messages.ListSincePage(ctx, sessionID, sinceMessageID, limit)
}

func (w *AppWorkspace) ListUserMessages(ctx context.Context, sessionID string) ([]message.Message, error) {
	return w.app.Messages.ListUserMessages(ctx, sessionID)
}

func (w *AppWorkspace) ListAllUserMessages(ctx context.Context) ([]message.Message, error) {
	return w.app.Messages.ListAllUserMessages(ctx)
}

// -- Agent --

func (w *AppWorkspace) AgentRun(ctx context.Context, sessionID string, prompt message.QueuedPrompt) error {
	if w.app.AgentCoordinator == nil {
		return errors.New("agent coordinator not initialized")
	}
	_, err := w.app.AgentCoordinator.Run(ctx, sessionID, prompt)
	return err
}

// AgentBeginAccepted reserves a run so a cancel arriving before the run
// registers as active is recorded against it. It returns nil when there is
// no coordinator or the session has no executor to run on.
func (w *AppWorkspace) AgentBeginAccepted(ctx context.Context, sessionID string) *agent.AcceptedRun {
	if w.app.AgentCoordinator == nil {
		return nil
	}
	return w.app.AgentCoordinator.BeginAccepted(ctx, sessionID)
}

func (w *AppWorkspace) AgentSubmit(ctx context.Context, accept *agent.AcceptedRun, sessionID, prompt string, attachments ...message.Attachment) (<-chan agent.RunResult, error) {
	if w.app.AgentCoordinator == nil {
		return nil, errors.New("agent coordinator not initialized")
	}
	return w.app.AgentCoordinator.Submit(ctx, accept, sessionID, prompt, attachments...), nil
}

type shellMessageKey struct{}

// NOTE: The callback runs under the shell writer lock and must not block.
func WithShellMessageID(ctx context.Context, record func(string)) context.Context {
	return context.WithValue(ctx, shellMessageKey{}, record)
}

func (w *AppWorkspace) RunUserShellCommand(ctx context.Context, sessionID, command string, termWidth int, onProgress func(string), isFirstMessage bool) (ShellCommandResponse, error) {
	overrides := w.store.Overrides()
	opts := shell.RunOptions{
		Command:   command,
		Cwd:       w.store.WorkingDir(),
		TermWidth: termWidth,
		Env:       overrides.SessionEnv.Snapshot(overrides.Env),
	}

	var result shell.CaptureResult
	var err error
	if onProgress == nil {
		result, err = shell.RunAndCapturePTY(ctx, opts)
	} else {
		result, err = shell.RunAndCaptureStream(ctx, opts, onProgress)
	}
	response := ShellCommandResponse{Output: result.Output, ExitCode: result.ExitCode}
	if err != nil {
		return response, err
	}

	if err := ctx.Err(); err != nil {
		return response, err
	}
	if sessionID != "" {
		err := w.persistShellOutput(ctx, sessionID, command, result)
		switch {
		case errors.Is(err, session.ErrSessionNotFound):
			slog.Debug("Skipping shell command persistence: session no longer exists", "session_id", sessionID)
		case err != nil:
			slog.Error("Failed to persist shell command output", "error", err, "command", command)
		case isFirstMessage:
			w.app.GenerateShellTitle(sessionID, command)
		}
	}

	return response, nil
}

func (w *AppWorkspace) persistShellOutput(ctx context.Context, sessionID, command string, result shell.CaptureResult) error {
	w.shellMu.Lock()
	defer w.shellMu.Unlock()
	msg, err := w.app.Messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{message.ShellCommand{
			Command: command, Output: result.Output, ExitCode: result.ExitCode,
		}},
	})
	if record, ok := ctx.Value(shellMessageKey{}).(func(string)); ok && err == nil {
		record(msg.ID)
	}
	return err
}

func (w *AppWorkspace) AgentCancel(sessionID string) {
	if w.app.AgentCoordinator != nil {
		w.app.AgentCoordinator.Cancel(sessionID)
	}
}

func (w *AppWorkspace) AgentAbandonBranch(sessionID string) bool {
	return w.app.AgentCoordinator != nil && w.app.AgentCoordinator.AbandonBranch(sessionID)
}

func (w *AppWorkspace) AgentIsBusy() bool {
	if w.app.AgentCoordinator == nil {
		return false
	}
	return w.app.AgentCoordinator.IsBusy()
}

func (w *AppWorkspace) AgentIsSessionBusy(sessionID string) bool {
	if w.app.AgentCoordinator == nil {
		return false
	}
	return w.app.AgentCoordinator.IsSessionBusy(sessionID)
}

func (w *AppWorkspace) AgentIsSessionBranch(sessionID string) bool {
	if w.app.AgentCoordinator == nil {
		return false
	}
	return w.app.AgentCoordinator.IsSessionBranch(sessionID)
}

func (w *AppWorkspace) AgentSessionStatus(sessionID string) (bool, int) {
	if w.app.AgentCoordinator == nil {
		return false, 0
	}
	return w.app.AgentCoordinator.IsSessionBusy(sessionID),
		w.app.AgentCoordinator.BackgroundAgentsRunning(sessionID)
}

func (w *AppWorkspace) AgentSubSessions(ctx context.Context, sessionID string) ([]agenttools.SubSession, error) {
	if w.app.AgentCoordinator == nil {
		return nil, nil
	}
	return w.app.AgentCoordinator.SubSessions(ctx, sessionID)
}

func (w *AppWorkspace) AgentIsReady() bool {
	return w.app.AgentCoordinator != nil
}

func (w *AppWorkspace) AgentReadyErr() error {
	if w.app.AgentCoordinator == nil {
		return ErrAgentNotInitialized
	}
	return nil
}

func (w *AppWorkspace) AgentQueuedPrompts(sessionID string) int {
	if w.app.AgentCoordinator == nil {
		return 0
	}
	return w.app.AgentCoordinator.QueuedPrompts(sessionID)
}

func (w *AppWorkspace) AgentQueuedPromptsList(sessionID string) []message.QueuedPrompt {
	if w.app.AgentCoordinator == nil {
		return nil
	}
	return w.app.AgentCoordinator.QueuedPromptsList(sessionID)
}

func (w *AppWorkspace) AgentTakeQueuedPrompts(sessionID string) ([]message.QueuedPrompt, error) {
	if w.app.AgentCoordinator == nil {
		return nil, nil
	}
	return w.app.AgentCoordinator.TakeQueuedPrompts(sessionID), nil
}

func (w *AppWorkspace) AgentClearQueue(sessionID string) {
	if w.app.AgentCoordinator != nil {
		w.app.AgentCoordinator.ClearQueue(sessionID)
	}
}

func (w *AppWorkspace) AgentActive(ctx context.Context, sessionID string) (ActiveAgent, error) {
	if w.app.AgentCoordinator == nil {
		return ActiveAgent{}, errors.New("agent coordinator not initialized")
	}
	active, model, err := w.app.AgentCoordinator.ActiveAgent(ctx, sessionID)
	if err != nil {
		return ActiveAgent{}, err
	}
	return ActiveAgent{
		AgentID:           active.Agent.ID,
		AgentName:         active.Agent.Name,
		ModelCfg:          model.ModelCfg,
		CatwalkCfg:        model.CatwalkCfg,
		AttachmentFormats: model.AttachmentFormats,
		Think:             model.Think,
		Variants:          model.Variants,
		SessionModel:      active.SessionModel,
		AgentPicks:        active.AgentPicks,
	}, nil
}

func (w *AppWorkspace) AgentEditActive(ctx context.Context, sessionID string, edit config.ActiveAgentEdit) (ActiveAgent, error) {
	if w.app.AgentCoordinator == nil {
		return ActiveAgent{}, errors.New("agent coordinator not initialized")
	}
	if _, err := w.app.AgentCoordinator.EditActiveAgent(ctx, sessionID, edit); err != nil {
		return ActiveAgent{}, err
	}
	// Re-read rather than converting the edit's own result: only
	// AgentActive can fold the preset into the model it reports.
	return w.AgentActive(ctx, sessionID)
}

func (w *AppWorkspace) AgentSeedDraft(ctx context.Context, fromSessionID string) error {
	if w.app.AgentCoordinator == nil {
		return errors.New("agent coordinator not initialized")
	}
	return w.app.AgentCoordinator.SeedDraft(ctx, fromSessionID)
}

func (w *AppWorkspace) AgentSummarize(ctx context.Context, sessionID string) error {
	if w.app.AgentCoordinator == nil {
		return errors.New("agent coordinator not initialized")
	}
	return w.app.AgentCoordinator.Summarize(ctx, sessionID)
}

func (w *AppWorkspace) AgentRegenerateTitle(ctx context.Context, sessionID, guidance string) error {
	if w.app.AgentCoordinator == nil {
		return errors.New("agent coordinator not initialized")
	}
	return w.app.AgentCoordinator.RegenerateTitle(ctx, sessionID, guidance)
}

func (w *AppWorkspace) AgentAskSideQuestion(ctx context.Context, sessionID, question string, promptContext message.PromptContext) (message.SideExchange, error) {
	if w.app.AgentCoordinator == nil {
		return message.SideExchange{}, errors.New("agent coordinator not initialized")
	}
	return w.app.AgentCoordinator.AskSideQuestion(ctx, sessionID, question, promptContext)
}

// GenerateAgent creates an agent definition from a description.
func (w *AppWorkspace) GenerateAgent(ctx context.Context, description string) (config.Agent, string, error) {
	if w.app.AgentCoordinator == nil {
		return config.Agent{}, "", errors.New("agent coordinator not initialized")
	}
	return w.app.AgentCoordinator.GenerateAgent(ctx, description)
}

func (w *AppWorkspace) AgentGenerateCommitMessage(ctx context.Context, sessionID, diff string) (string, error) {
	if w.app.AgentCoordinator == nil {
		return "", errors.New("agent coordinator not initialized")
	}
	return w.app.AgentCoordinator.GenerateCommitMessage(ctx, sessionID, diff)
}

func (w *AppWorkspace) AgentGenerateChangeDescription(ctx context.Context, sessionID, base, head, changes string) (string, error) {
	if w.app.AgentCoordinator == nil {
		return "", errors.New("agent coordinator not initialized")
	}
	return w.app.AgentCoordinator.GenerateChangeDescription(ctx, sessionID, base, head, changes)
}

func (w *AppWorkspace) SubagentLimits() config.SubagentLimits {
	return w.store.SubagentLimits()
}

func (w *AppWorkspace) SetSubagentLimits(limits config.SubagentLimits) error {
	return w.store.SetSubagentLimits(limits)
}

func (w *AppWorkspace) TranslationPolicy() config.TranslationPolicy {
	return w.store.TranslationPolicy()
}

func (w *AppWorkspace) SetTranslationEnabled(enabled bool) error {
	return w.store.SetTranslationEnabled(enabled)
}

func (w *AppWorkspace) UpdateAgentModel(ctx context.Context) error {
	return w.app.UpdateAgentModel(ctx)
}

func (w *AppWorkspace) Reload(ctx context.Context) (string, error) {
	report, err := w.app.Reload(ctx)
	if err != nil {
		return "", err
	}
	return report.String(), nil
}

func (w *AppWorkspace) InitCoderAgent(ctx context.Context) error {
	return w.app.InitCoderAgent(ctx)
}

func (w *AppWorkspace) InitCoderAgentNonInteractive(ctx context.Context) error {
	return w.app.InitCoderAgentNonInteractive(ctx)
}

// -- Permissions --

func (w *AppWorkspace) PermissionGrant(perm permission.PermissionRequest) bool {
	return w.app.Permissions.Grant(perm)
}

func (w *AppWorkspace) PermissionGrantPersistent(perm permission.PermissionRequest) bool {
	return w.app.Permissions.GrantPersistent(perm)
}

func (w *AppWorkspace) PermissionDenyPersistent(perm permission.PermissionRequest) bool {
	return w.app.Permissions.DenyPersistent(perm)
}

func (w *AppWorkspace) PermissionDeny(perm permission.PermissionRequest) bool {
	return w.app.Permissions.Deny(perm)
}

func (w *AppWorkspace) DataMaskingPolicy() config.DataMaskingPolicy {
	return w.store.DataMaskingPolicy()
}

func (w *AppWorkspace) SetDataMaskingMode(mode config.DataMaskingMode) {
	w.store.SetDataMaskingMode(mode)
}

func (w *AppWorkspace) PermissionMode() permission.PermissionMode {
	return w.app.Permissions.Mode()
}

func (w *AppWorkspace) PermissionSetMode(mode permission.PermissionMode) {
	w.app.Permissions.SetMode(mode)
}

func (w *AppWorkspace) PermissionYoloSkipMerge() bool {
	return w.app.Permissions.YoloSkipMerge()
}

func (w *AppWorkspace) PermissionSetYoloSkipMerge(enabled bool) {
	w.app.Permissions.SetYoloSkipMerge(enabled)
}

// -- Questions --

func (w *AppWorkspace) QuestionAnswer(batchID string, responses []question.Answer) bool {
	return w.app.Questions.Answer(batchID, responses)
}

func (w *AppWorkspace) QuestionCancel(batchID string) bool {
	return w.app.Questions.Cancel(batchID)
}

// -- FileTracker --

func (w *AppWorkspace) FileTrackerRecordRead(ctx context.Context, sessionID, path string) {
	w.app.FileTracker.RecordRead(ctx, sessionID, path)
}

func (w *AppWorkspace) FileTrackerLastReadTime(ctx context.Context, sessionID, path string) time.Time {
	return w.app.FileTracker.LastReadTime(ctx, sessionID, path)
}

func (w *AppWorkspace) FileTrackerListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	return w.app.FileTracker.ListReadFiles(ctx, sessionID)
}

// -- History --

func (w *AppWorkspace) ListSessionHistory(ctx context.Context, sessionID string) ([]history.File, error) {
	return w.app.History.ListBySession(ctx, sessionID)
}

// -- Undo --

func (w *AppWorkspace) PreviewUndo(ctx context.Context, sessionID string) (undo.Preview, error) {
	release, err := w.app.Admit()
	if err != nil {
		return undo.Preview{}, err
	}
	defer release()
	return w.app.Undo.Preview(ctx, sessionID)
}

func (w *AppWorkspace) Undo(ctx context.Context, sessionID, cutMessageID string) (undo.Result, error) {
	release, err := w.app.Admit()
	if err != nil {
		return undo.Result{}, err
	}
	defer release()
	return w.app.Undo.Undo(ctx, sessionID, cutMessageID)
}

// -- Reports --

func (w *AppWorkspace) ImportReport(ctx context.Context, sessionID string, report agenttools.Report) (agenttools.ImportResult, error) {
	return w.app.ImportReport(ctx, sessionID, report)
}

// -- LSP --

func (w *AppWorkspace) LSPStart(ctx context.Context, path string) {
	if worker := w.app.Worker; worker != nil {
		_ = worker.Request(ctx, "lsp.start", path, nil)
		return
	}
	w.app.LSPManager.Start(ctx, path)
}

func (w *AppWorkspace) LSPStopAll(ctx context.Context) {
	if worker := w.app.Worker; worker != nil {
		_ = worker.Request(ctx, "lsp.stop", nil, nil)
		return
	}
	w.app.LSPManager.StopAll(ctx)
}

func (w *AppWorkspace) LSPGetStates() map[string]LSPClientInfo {
	states := app.GetLSPStates()
	result := make(map[string]LSPClientInfo, len(states))
	for k, v := range states {
		result[k] = LSPClientInfo{
			Name:            v.Name,
			State:           v.State,
			Error:           v.Error,
			DiagnosticCount: v.DiagnosticCount,
			ConnectedAt:     v.ConnectedAt,
		}
	}
	return result
}

func (w *AppWorkspace) LSPGetDiagnosticCounts(name string) lsp.DiagnosticCounts {
	if w.app.Worker != nil {
		return w.app.DiagnosticCounts(name)
	}
	state, ok := app.GetLSPState(name)
	if !ok || state.Client == nil {
		return lsp.DiagnosticCounts{}
	}
	return state.Client.GetDiagnosticCounts()
}

// -- Config (read-only) --

func (w *AppWorkspace) Config() *config.Config {
	return w.store.Config()
}

func (w *AppWorkspace) WorkingDir() string {
	return w.store.WorkingDir()
}

func (w *AppWorkspace) Resolver() config.VariableResolver {
	return w.store.Resolver()
}

// IsInDocker reports whether the current process is running inside a
// Docker (or other OCI) container, as detected at workspace creation.
func (w *AppWorkspace) IsInDocker() bool {
	return w.inDocker
}

// -- Config mutations --

func (w *AppWorkspace) ReloadFromDisk(ctx context.Context) error {
	defer w.reconcileCredentialChange(w.Config())
	return w.store.ReloadFromDisk(ctx)
}

func (w *AppWorkspace) reconcileCredentialChange(before *config.Config) {
	// NOTE: Recovery after a partial write can publish even on error.
	if w.app != nil && w.Config() != before {
		w.app.ReconcileConfig()
	}
}

func (w *AppWorkspace) UpdatePreferredModel(scope config.Scope, name config.SlotName, model config.SelectedModel) error {
	return w.store.UpdatePreferredModel(scope, name, model)
}

func (w *AppWorkspace) RecordRecentModel(scope config.Scope, name config.SlotName, model config.SelectedModel) error {
	return w.store.RecordRecentModel(scope, name, model)
}

func (w *AppWorkspace) PruneRecentModels(scope config.Scope, name config.SlotName, stale []config.SelectedModel) error {
	return w.store.PruneRecentModels(scope, name, stale)
}

func (w *AppWorkspace) UpsertProviderModel(scope config.Scope, providerID string, model config.ProviderModel) error {
	return w.store.UpsertProviderModel(scope, providerID, model)
}

func (w *AppWorkspace) SetCompactMode(scope config.Scope, enabled bool) error {
	return w.store.SetCompactMode(scope, enabled)
}

func (w *AppWorkspace) SetProviderAPIKey(scope config.Scope, providerID string, apiKey any) error {
	// NOTE: OAuth updates only the provider, not the config layers.
	switch apiKey.(type) {
	case string, config.APIKeyUpdate:
		defer w.reconcileCredentialChange(w.Config())
	}
	return w.store.SetProviderAPIKey(scope, providerID, apiKey)
}

func (w *AppWorkspace) SetConfigField(scope config.Scope, key string, value any) error {
	return w.store.SetConfigField(scope, key, value)
}

func (w *AppWorkspace) CreateCustomProvider(update config.CustomProviderUpdate) (config.ProviderConfig, error) {
	defer w.reconcileCredentialChange(w.Config())
	return w.store.CreateCustomProvider(update)
}

func (w *AppWorkspace) RemoveConfigField(scope config.Scope, key string) error {
	return w.store.RemoveConfigField(scope, key)
}

func (w *AppWorkspace) EnsureOAuthProtection() error {
	return w.store.EnsureOAuthProtection()
}

func (w *AppWorkspace) ImportCopilot(ctx context.Context) (bool, error) {
	return w.store.ImportCopilot(ctx)
}

func (w *AppWorkspace) RefreshOAuthToken(ctx context.Context, scope config.Scope, providerID string) error {
	return w.store.RefreshOAuthToken(ctx, scope, providerID)
}

// -- Project lifecycle --

func (w *AppWorkspace) workspaceWorker() *shim.Supervisor {
	if w.store == nil {
		return nil
	}
	return w.store.Execution()
}

func (w *AppWorkspace) ProjectNeedsInitialization() (bool, error) {
	if worker := w.workspaceWorker(); worker != nil {
		var needsInit bool
		err := worker.Request(context.Background(), "workspace.projectNeedsInitialization", nil, &needsInit)
		return needsInit, err
	}
	return config.ProjectNeedsInitialization(w.store)
}

func (w *AppWorkspace) MarkProjectInitialized() error {
	if worker := w.workspaceWorker(); worker != nil {
		return worker.Request(context.Background(), "workspace.markProjectInitialized", nil, nil)
	}
	return config.MarkProjectInitialized(w.store)
}

func (w *AppWorkspace) InitializePrompt() (string, error) {
	return agent.InitializePrompt(w.store)
}

func (w *AppWorkspace) ListSkills(_ context.Context) ([]skills.CatalogEntry, error) {
	active, paths, workingDir := w.app.Skills.Snapshot()
	return skills.Catalog(active, paths, workingDir), nil
}

func (w *AppWorkspace) ReadSkill(ctx context.Context, skillID string) ([]byte, skills.SkillReadResult, error) {
	active, paths, workingDir := w.app.Skills.Snapshot()
	if worker := w.workspaceWorker(); worker != nil {
		return skills.ReadContentWith(active, paths, workingDir, skillID, func(file skills.SkillFile) ([]byte, error) {
			var content []byte
			err := worker.Request(ctx, "workspace.readSkill", file, &content)
			return content, err
		})
	}
	return skills.ReadContent(active, paths, workingDir, skillID)
}

func (w *AppWorkspace) SkillStates() []*skills.SkillState {
	return w.app.Skills.States()
}

// -- MCP operations --

func (w *AppWorkspace) MCPGetStates() map[string]mcptools.ClientInfo {
	return w.app.MCPClients.GetStates()
}

func (w *AppWorkspace) MCPWaitForInit(ctx context.Context) error {
	return w.app.MCPClients.WaitForInit(ctx)
}

func (w *AppWorkspace) MCPListResources() iter.Seq2[string, []*mcptools.Resource] {
	return w.app.MCPClients.Resources()
}

func (w *AppWorkspace) ReadMCPResource(ctx context.Context, name, uri string) ([]MCPResourceContents, error) {
	contents, err := w.app.MCPClients.ReadResource(ctx, w.store, name, uri)
	if err != nil {
		return nil, err
	}
	result := make([]MCPResourceContents, len(contents))
	for i, c := range contents {
		result[i] = MCPResourceContents{
			URI:      c.URI,
			MIMEType: c.MIMEType,
			Text:     c.Text,
			Blob:     c.Blob,
		}
	}
	return result, nil
}

func (w *AppWorkspace) ListMCPPrompts(context.Context) ([]commands.MCPPrompt, error) {
	return commands.LoadMCPPrompts(w.app.MCPClients)
}

func (w *AppWorkspace) GetMCPPrompt(clientID, promptID string, args map[string]string) (string, error) {
	return commands.GetMCPPrompt(w.store, w.app.MCPClients, clientID, promptID, args)
}

func (w *AppWorkspace) EnableDockerMCP(ctx context.Context) error {
	mcpConfig, err := w.store.PrepareDockerMCPConfig()
	if err != nil {
		return err
	}

	if err := w.app.MCPClients.InitializeSingle(ctx, config.DockerMCPName, w.store); err != nil {
		disableErr := w.app.MCPClients.DisableSingle(w.store, config.DockerMCPName)
		w.store.RemoveDockerMCPInMemory()
		return fmt.Errorf("failed to start docker MCP: %w", errors.Join(err, disableErr))
	}

	if err := w.store.PersistDockerMCPConfig(mcpConfig); err != nil {
		disableErr := w.app.MCPClients.DisableSingle(w.store, config.DockerMCPName)
		w.store.RemoveDockerMCPInMemory()
		return fmt.Errorf("docker MCP started but failed to persist configuration: %w", errors.Join(err, disableErr))
	}

	return nil
}

func (w *AppWorkspace) DisableDockerMCP() error {
	if err := w.app.MCPClients.DisableSingle(w.store, config.DockerMCPName); err != nil {
		return fmt.Errorf("failed to disable docker MCP: %w", err)
	}
	return w.store.DisableDockerMCP()
}

func (w *AppWorkspace) MCPAuthenticate(ctx context.Context, server mcptools.PendingAuthServer) error {
	return w.app.MCPClients.AuthenticatePendingMCP(ctx, w.store, server)
}

func (w *AppWorkspace) MCPPendingAuth() []mcptools.PendingAuthServer {
	return w.app.MCPClients.PendingAuthMCPs(w.store)
}

func (w *AppWorkspace) MCPAuthURL(name string) string {
	return w.app.MCPClients.MCPAuthURL(name)
}

func (w *AppWorkspace) MCPEnable(ctx context.Context, name string) error {
	return w.app.MCPClients.InitializeSingle(ctx, name, w.store)
}

func (w *AppWorkspace) MCPDisable(name string) error {
	return w.app.MCPClients.DisableSingle(w.store, name)
}

// -- Sandbox --

func (w *AppWorkspace) IsInSandbox() bool {
	return w.app.IsInSandbox()
}

func (w *AppWorkspace) SandboxState() shim.State {
	if w.app.Worker != nil {
		return w.app.Worker.State()
	}
	return shim.State{Phase: shim.Ready, Status: sandbox.CurrentStatus(!w.inDocker), Switchable: w.CanEnterSandbox()}
}

func (w *AppWorkspace) ChangeSandbox(ctx context.Context, expected uint64, policy sandbox.Policy) (shim.State, error) {
	if w.app.Worker == nil {
		return w.SandboxState(), sandbox.ErrNotSupported
	}
	err := w.app.ChangeSandbox(ctx, expected, policy)
	state := w.SandboxState()
	if err == nil && state.Phase != shim.Ready {
		err = shim.ErrUnavailable
	}
	return state, err
}

func (w *AppWorkspace) CanEnterSandbox() bool {
	if w.app.Worker != nil {
		return w.app.Worker.State().Switchable
	}
	return !w.IsInSandbox() && w.app.Sandbox.IsSupportMidProcess()
}

// NOTE: Container servers the new sandbox would cut off from the engine socket
// are stopped first, so they can still remove their containers. They stay in
// the error state until the sandbox grants the socket.
func (w *AppWorkspace) EnterSandbox(ctx context.Context, cfg sandbox.Config) error {
	if w.app.Worker != nil {
		return sandbox.ErrNotSupported
	}
	if w.IsInSandbox() {
		return nil
	}
	if !w.app.Sandbox.IsSupportMidProcess() {
		return sandbox.ErrNotSupported
	}

	enter := func() error { return w.app.Sandbox.EnterSandbox(cfg) }
	if w.store == nil {
		return enter()
	}
	return sandboxEntry{
		blocker: containermcp.SandboxBlocker(cfg),
		hold:    func() func() { return containermcp.HoldSandbox(cfg) },
		stop: func(reason func(string) error) []string {
			return w.app.MCPClients.StopContainerServers(w.store, reason)
		},
		waitIdle: containermcp.WaitIdle,
		restart: func(servers []string) {
			if len(servers) > 0 {
				// NOTE: The restarted sessions must outlive this call, which Attach documents.
				w.app.MCPClients.Attach(context.WithoutCancel(ctx), w.store, servers)
			}
		},
		enter: enter,
	}.run(ctx)
}

func (w *AppWorkspace) SandboxContainerGrants() sandbox.ContainerGrants {
	return containermcp.SandboxGrants(w.store, w.store.Overrides().SandboxAllowDockerSocket)
}

// -- Environment --

func (w *AppWorkspace) SetEnv(name, value string) error {
	return w.store.UpdateEnvironment(func(session *env.Overrides) error {
		return session.Set(name, value)
	})
}

func (w *AppWorkspace) UnsetEnv(name string) error {
	return w.store.UpdateEnvironment(func(session *env.Overrides) error {
		return session.Unset(name)
	})
}

func (w *AppWorkspace) SessionEnvNames() []string {
	return w.store.Overrides().SessionEnv.Names()
}

// -- Lifecycle --

func (w *AppWorkspace) ForwardEvents(deliver func(event any), abort func()) {
	w.app.ForwardEvents(deliver, abort)
}

// NOTE: Each call gets its own subscription, and the channel closes when ctx
// ends.
func (w *AppWorkspace) Events(ctx context.Context) <-chan pubsub.Event[any] {
	return w.app.Events(ctx)
}

// NOTE: Even an empty set binds the workspace because tools are shared.
func (w *AppWorkspace) AttachMCP(ctx context.Context, servers map[string]config.MCPConfig) (<-chan struct{}, error) {
	w.attachMCPMu.Lock()
	defer w.attachMCPMu.Unlock()
	if worker := w.store.Execution(); worker != nil {
		release, err := worker.Admit()
		if err != nil {
			return nil, err
		}
		defer release()
	}

	if w.editorMCP != nil && !maps.EqualFunc(w.editorMCP, servers, mcptools.ConfigEqual) {
		return nil, fmt.Errorf("editor MCP servers differ from this workspace's session configuration; use a separate ACP connection")
	}
	for name, m := range servers {
		if existing, ok := w.store.Config().MCP[name]; ok && !mcptools.ConfigEqual(existing, m) {
			return nil, fmt.Errorf("editor MCP server %q conflicts with the workspace configuration", name)
		}
		if w.store.IsRuntimeMCP(name) && w.app.MCPClients.RunningWithDifferentConfig(name, m) {
			return nil, fmt.Errorf("editor MCP server %q is running with a different configuration", name)
		}
	}
	if w.editorMCP == nil {
		w.editorMCP = make(config.MCPs, len(servers))
		maps.Copy(w.editorMCP, servers)
	}
	if len(servers) != 0 {
		added := w.store.AddRuntimeMCP(servers)
		return w.app.MCPClients.Attach(ctx, w.store, added), nil
	}
	done := make(chan struct{})
	close(done)
	return done, nil
}

func (w *AppWorkspace) ListCustomCommands(ctx context.Context) ([]commands.CustomCommand, error) {
	if worker := w.store.Execution(); worker != nil {
		var list []commands.CustomCommand
		err := worker.Request(ctx, "app.commands", nil, &list)
		return list, err
	}
	return commands.LoadCustomCommands(w.store.Config())
}

func (w *AppWorkspace) ListCompletionFiles(ctx context.Context, depth, limit int) ([]string, error) {
	return app.ListCompletionFiles(ctx, w.store, depth, limit)
}

func (w *AppWorkspace) Shutdown() {
	w.app.Shutdown()
}

// App returns the underlying app.App instance.
func (w *AppWorkspace) App() *app.App {
	return w.app
}

// Store returns the underlying config store.
func (w *AppWorkspace) Store() *config.ConfigStore {
	return w.store
}

// Compile-time check that AppWorkspace implements Workspace.
var _ Workspace = (*AppWorkspace)(nil)
