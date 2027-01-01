// Package workspace provides a local AppWorkspace and the Workspace
// interface consumed by the TUI.
package workspace

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/NaturalSelect/angela/internal/agent"
	agenttools "github.com/NaturalSelect/angela/internal/agent/tools"
	mcptools "github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/images"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/undo"
)

// ErrAgentNotInitialized means the workspace exists but its coder agent has
// not been configured/initialized (e.g. no model set).
// Workspace.AgentReadyErr returns it.
var ErrAgentNotInitialized = errors.New("coder agent is not initialized")

// ShellCommandResponse is the result of a shell command the user ran
// directly, outside the model's tool loop.
type ShellCommandResponse struct {
	Output   string
	ExitCode int
}

// LSPClientInfo holds information about an LSP client's state. This is
// the frontend-facing type; implementations translate from the
// underlying app representation.
type LSPClientInfo struct {
	Name            string
	State           lsp.ServerState
	Error           error
	DiagnosticCount int
	ConnectedAt     time.Time
}

// LSPEventType represents the type of LSP event.
type LSPEventType string

const (
	LSPEventStateChanged       LSPEventType = "state_changed"
	LSPEventDiagnosticsChanged LSPEventType = "diagnostics_changed"
)

// LSPEvent represents an LSP event forwarded to the TUI.
type LSPEvent struct {
	Type            LSPEventType
	Name            string
	State           lsp.ServerState
	Error           error
	DiagnosticCount int
}

// ActiveAgent is what a session is currently running, as the UI needs to
// display it: the agent it belongs to, and the model resolved from that
// agent with the session's preset already folded in. SessionModel is the
// session's own pick, the nearest layer of the model stack. AgentPicks is
// the per-agent pick table its session tree shares, keyed by agent.
type ActiveAgent struct {
	AgentID           string
	AgentName         string
	CatwalkCfg        config.ProviderModel
	AttachmentFormats agent.AttachmentFormats
	ModelCfg          config.SelectedModel
	Think             bool
	Variants          config.VariantStack
	SessionModel      config.ModelSelection
	AgentPicks        map[string]config.ModelSelection
}

// Workspace defines the operations the TUI consumes.
type Workspace interface {
	// Sessions
	CreateSession(ctx context.Context, title string) (session.Session, error)
	GetSession(ctx context.Context, sessionID string) (session.Session, error)
	// GetSessionTree returns the whole tree sessionID belongs to, rooted
	// at its top-level session.
	GetSessionTree(ctx context.Context, sessionID string) (session.Tree, error)
	ListSessionPage(ctx context.Context, after session.PageCursor, limit int) (session.Page, error)
	RenameSession(ctx context.Context, sessionID, title string) error
	DeleteSession(ctx context.Context, sessionID string) error
	CreateAgentToolSessionID(messageID, toolCallID string) string
	ParseAgentToolSessionID(sessionID string) (messageID string, toolCallID string, ok bool)
	// SetCurrentSession reports the session this client is currently
	// viewing. Empty sessionID clears the entry (e.g. landing screen).
	// Only herdr reporting reads it.
	SetCurrentSession(ctx context.Context, sessionID string) error
	// SetClientImageSupport reports that this client can render
	// images (Kitty graphics protocol confirmed working), so the
	// backend can register the built-in image generation/editing
	// tools. This is a one-way, workspace-wide flag: once any client
	// has reported support it stays enabled for the workspace, unlike
	// SetCurrentSession there is no per-client bookkeeping.
	SetClientImageSupport(ctx context.Context, supported bool) error
	// GetGeneratedImage retrieves a generated image's full-size
	// original by ID, for the "Export Image" command. It returns
	// images.ErrNotFound if no image with that ID exists.
	GetGeneratedImage(ctx context.Context, id string) (images.Image, error)
	// ListSessionImages retrieves the metadata for every image
	// generated in a session, newest first, so the "Export Image"
	// command can offer a picker. The returned images have no Data.
	ListSessionImages(ctx context.Context, sessionID string) ([]images.Image, error)

	// Messages
	ListMessages(ctx context.Context, sessionID string) ([]message.Message, error)
	// ListMessagePage reads up to limit messages that come before
	// beforeMessageID, oldest first. An empty beforeMessageID reads the
	// end of the session. See message.Service.ListPage for the cursor
	// rules.
	ListMessagePage(ctx context.Context, sessionID, beforeMessageID string, limit int) (message.Page, error)
	ListUserMessages(ctx context.Context, sessionID string) ([]message.Message, error)
	ListAllUserMessages(ctx context.Context) ([]message.Message, error)

	// NOTE: Only built-in commands dispatched from the local terminal may
	// use the host repository. Remote and agent execution stay on the worker.
	StagedDiff(ctx context.Context) (string, error)
	CommitStaged(ctx context.Context, message string) error
	BranchChanges(ctx context.Context, base, head string) (string, error)

	// Agent
	AgentRun(ctx context.Context, sessionID string, prompt message.QueuedPrompt) error
	AgentRunShellCommand(ctx context.Context, sessionID, command string, termWidth int, onProgress func(string), isFirstMessage bool) (ShellCommandResponse, error)
	// AgentCancel interrupts a running turn. On a conversation suspended
	// waiting on one or more branches it reaches through and interrupts
	// those too, since the parent has nothing running of its own. It
	// never gives up a branch outright, whether named directly or
	// reached through its parent.
	AgentCancel(sessionID string)
	// AgentAbandonBranch gives a branch up whether or not a turn is
	// running on it, releasing the parent call suspended on it. This is
	// the only call that ever abandons a branch outright.
	AgentAbandonBranch(sessionID string) bool
	AgentIsBusy() bool
	AgentIsSessionBusy(sessionID string) bool
	// AgentIsSessionBranch reports whether the process running the
	// agent still has a parent tool call suspended on this session.
	// Branch liveness lives in that process's memory, so a session
	// configured to run a branch-mode agent is not a live branch once
	// the process holding its suspended call is gone.
	AgentIsSessionBranch(sessionID string) bool
	// AgentSessionStatus reports whether a session has a turn running
	// and how many background agents are running in it or in any
	// session below it. They outlive the turn that launched them, so a
	// session with a count above zero is still working even when busy
	// is false. Both come from one probe.
	AgentSessionStatus(sessionID string) (busy bool, backgroundAgents int)
	// AgentSubSessions lists the direct children of a session in dispatch
	// order, including those an earlier process dispatched, which come
	// back as ended. Unlike the probes above it reports a failure rather
	// than hiding it as an empty answer.
	AgentSubSessions(ctx context.Context, sessionID string) ([]agenttools.SubSession, error)
	AgentIsReady() bool
	// AgentReadyErr reports nil when the coder agent is ready to accept
	// work, or ErrAgentNotInitialized when the agent isn't set up. It
	// lets the UI show an actionable message instead of "agent offline".
	AgentReadyErr() error
	AgentQueuedPromptsList(sessionID string) []message.QueuedPrompt
	// AgentTakeQueuedPrompts atomically removes and returns every
	// user-queued prompt for sessionID, complete with attachment
	// bytes. Unlike AgentQueuedPromptsList, the result is meant to be
	// restored elsewhere (e.g. an editor draft) rather than merely
	// previewed. A non-nil error means the take did not complete, so the
	// caller must not assume the queue is empty.
	AgentTakeQueuedPrompts(sessionID string) ([]message.QueuedPrompt, error)
	AgentClearQueue(sessionID string)
	AgentSummarize(ctx context.Context, sessionID string) error
	// AgentRegenerateTitle names a session again from the prompt that
	// opened it. A non-blank guidance tells the title agent what the
	// title should focus on or how it should read. A failure leaves the
	// current title in place, and a session that is busy is refused.
	AgentRegenerateTitle(ctx context.Context, sessionID, guidance string) error
	// AgentAskSideQuestion answers a one-off question from a
	// session's existing context, concurrently with any turn
	// already running on it, without adding the question or its
	// answer to the session's message history.
	AgentAskSideQuestion(ctx context.Context, sessionID, question string, promptContext message.PromptContext) (message.SideExchange, error)
	// AgentGenerateCommitMessage writes a commit message describing
	// diff (expected to be the output of `git diff --cached`) using a
	// tool-free internal agent, without reading or writing the
	// session's message history.
	AgentGenerateCommitMessage(ctx context.Context, sessionID, diff string) (string, error)
	// AgentGenerateChangeDescription writes a description of what head
	// changed relative to base from changes (the commit subjects,
	// diffstat and diff of `git diff base...head`) using a tool-free
	// internal agent, without reading or writing the session's message
	// history.
	AgentGenerateChangeDescription(ctx context.Context, sessionID, base, head, changes string) (string, error)
	SubagentLimits() config.SubagentLimits
	SetSubagentLimits(limits config.SubagentLimits) error
	TranslationPolicy() config.TranslationPolicy
	// SetTranslationEnabled overrides translation for this workspace only.
	SetTranslationEnabled(enabled bool) error

	// AgentActive reports what a session is running, with its
	// parameter preset already folded into the model. An empty
	// sessionID answers with the configured default, which is what the
	// landing screen shows before any session exists.
	AgentActive(ctx context.Context, sessionID string) (ActiveAgent, error)
	// AgentEditActive changes the agent instance a session runs: its
	// agent, model, preset or thinking flag, in any combination, and
	// answers with the instance the session ends up on so a relative
	// change reports the value it actually reached.
	AgentEditActive(ctx context.Context, sessionID string, edit config.ActiveAgentEdit) (ActiveAgent, error)
	// AgentSeedDraft carries the model picks of fromSessionID's session
	// tree over to the next session started in this process, which is
	// what makes Switch Model and Switch Agent Model survive a new
	// session.
	AgentSeedDraft(ctx context.Context, fromSessionID string) error
	UpdateAgentModel(ctx context.Context) error
	// Reload re-reads config, skills and MCP servers from disk and returns a
	// human-readable summary of what changed. A config that fails to load
	// aborts the reload and leaves everything as it was.
	Reload(ctx context.Context) (string, error)
	InitCoderAgent(ctx context.Context) error

	// Permissions
	//
	// PermissionGrant, PermissionGrantPersistent, and PermissionDeny
	// return true if the call resolved the pending request and false if
	// it had already been resolved by another subscriber (or is no
	// longer pending). A false return is not an error; the modal can
	// still close locally because the resolution will arrive via the
	// PermissionNotification event stream regardless of which client
	// won the race.
	PermissionGrant(perm permission.PermissionRequest) bool
	PermissionGrantPersistent(perm permission.PermissionRequest) bool
	PermissionDeny(perm permission.PermissionRequest) bool
	DataMaskingPolicy() config.DataMaskingPolicy
	SetDataMaskingMode(mode config.DataMaskingMode)
	// PermissionMode reports the current permission mode.
	PermissionMode() permission.PermissionMode
	// PermissionSetMode changes the current permission mode.
	PermissionSetMode(mode permission.PermissionMode)
	// PermissionYoloSkipMerge reports whether yolo mode is currently
	// allowed to skip the merge tool's approval prompt.
	PermissionYoloSkipMerge() bool
	// PermissionSetYoloSkipMerge changes whether yolo mode skips the
	// merge tool's approval prompt.
	PermissionSetYoloSkipMerge(enabled bool)

	// Questions
	//
	// QuestionAnswer resolves the pending question with responses.
	QuestionAnswer(batchID string, responses []question.Answer) bool

	// QuestionCancel cancels the pending question.
	QuestionCancel(batchID string) bool

	// FileTracker
	FileTrackerRecordRead(ctx context.Context, sessionID, path string)
	FileTrackerLastReadTime(ctx context.Context, sessionID, path string) time.Time
	FileTrackerListReadFiles(ctx context.Context, sessionID string) ([]string, error)

	// History
	ListSessionHistory(ctx context.Context, sessionID string) ([]history.File, error)

	// Undo
	//
	// PreviewUndo reports what undoing sessionID's last turn would do,
	// without doing it. Undo performs it: cutMessageID must be the
	// CutMessageID a prior PreviewUndo for the same session returned,
	// and Undo fails with a stale-session error if the session no
	// longer agrees the turn starts there.
	PreviewUndo(ctx context.Context, sessionID string) (undo.Preview, error)
	Undo(ctx context.Context, sessionID, cutMessageID string) (undo.Result, error)

	// Reports
	//
	// ImportReport stores a report read from disk in sessionID so the
	// agent's LoadReport tool can return it. The result's report carries
	// the id LoadReport takes, which differs from the id the report came
	// with when that id already names another report. See
	// tools.ImportReport.
	ImportReport(ctx context.Context, sessionID string, report agenttools.Report) (agenttools.ImportResult, error)

	// LSP
	LSPStart(ctx context.Context, path string)
	LSPStopAll(ctx context.Context)
	LSPGetStates() map[string]LSPClientInfo
	LSPGetDiagnosticCounts(name string) lsp.DiagnosticCounts

	// Config (read-only data)
	Config() *config.Config
	// NOTE: Startup warnings are a snapshot, not a read from disk.
	StartupWarnings() []string
	WorkingDir() string
	Resolver() config.VariableResolver

	// Config mutations
	ReloadFromDisk(ctx context.Context) error
	UpdatePreferredModel(scope config.Scope, name config.SlotName, model config.SelectedModel) error
	// RecordRecentModel adds a model to the recent-models list without
	// changing which model is selected. Picking a model for a session
	// still belongs in that session's "recently used" list.
	RecordRecentModel(scope config.Scope, name config.SlotName, model config.SelectedModel) error
	// PruneRecentModels drops recent-model entries that no longer
	// resolve. It names the entries to remove rather than the list to
	// keep, so a pick recorded while the caller was deciding survives.
	PruneRecentModels(scope config.Scope, name config.SlotName, stale []config.SelectedModel) error
	// UpsertProviderModel records a model under a provider's model
	// list, replacing an entry with the same ID. A model absent from
	// that list does not survive a config reload, so a hand-typed one
	// has to be registered before it can be selected.
	UpsertProviderModel(scope config.Scope, providerID string, model config.ProviderModel) error
	SetCompactMode(scope config.Scope, enabled bool) error
	SetProviderAPIKey(scope config.Scope, providerID string, apiKey any) error
	SetConfigField(scope config.Scope, key string, value any) error
	CreateCustomProvider(update config.CustomProviderUpdate) (config.ProviderConfig, error)
	RemoveConfigField(scope config.Scope, key string) error
	EnsureOAuthProtection() error
	ImportCopilot(ctx context.Context) (bool, error)

	// Project lifecycle
	ProjectNeedsInitialization() (bool, error)
	MarkProjectInitialized() error
	InitializePrompt() (string, error)
	ListCustomCommands(ctx context.Context) ([]commands.CustomCommand, error)
	ListCompletionFiles(ctx context.Context, depth, limit int) ([]string, error)
	ListSkills(ctx context.Context) ([]skills.CatalogEntry, error)
	ReadSkill(ctx context.Context, skillID string) ([]byte, skills.SkillReadResult, error)
	// SkillStates returns the latest discovery result, so a client can show
	// it before the first reload event.
	SkillStates() []*skills.SkillState

	// MCP operations
	MCPGetStates() map[string]mcptools.ClientInfo
	MCPWaitForInit(ctx context.Context) error
	MCPListResources() iter.Seq2[string, []*mcptools.Resource]
	ReadMCPResource(ctx context.Context, name, uri string) ([]MCPResourceContents, error)
	ListMCPPrompts(ctx context.Context) ([]commands.MCPPrompt, error)
	GetMCPPrompt(clientID, promptID string, args map[string]string) (string, error)
	EnableDockerMCP(ctx context.Context) error
	DisableDockerMCP() error
	MCPAuthenticate(ctx context.Context, server mcptools.PendingAuthServer) error
	MCPPendingAuth() []mcptools.PendingAuthServer
	MCPAuthURL(name string) string
	// MCPEnable starts a configured MCP server at runtime without
	// persisting the change; it reverts to its configured state on
	// the next restart.
	MCPEnable(ctx context.Context, name string) error
	// MCPDisable stops a configured MCP server at runtime without
	// persisting the change; it reverts to its configured state on
	// the next restart.
	MCPDisable(name string) error

	// Sandbox operations
	IsInSandbox() bool
	CanEnterSandbox() bool
	SandboxState() shim.State
	ChangeSandbox(ctx context.Context, expectedGeneration uint64, policy sandbox.Policy) (shim.State, error)
	EnterSandbox(ctx context.Context, cfg sandbox.Config) error
	// SandboxContainerGrants returns the Docker/Podman daemon sockets the
	// sandbox could open up. Sockets are only granted when
	// --sandbox-allow-docker-socket is passed; otherwise they are listed as
	// optional for the user to pick.
	SandboxContainerGrants() sandbox.ContainerGrants

	// Environment operations. Variables set here live in the process
	// environment, so the commands the process starts afterwards inherit
	// them. Nothing is persisted, and processes that are already running
	// keep the environment they started with.
	SetEnv(name, value string) error
	// UnsetEnv puts a variable set with SetEnv back to what it held
	// before, or removes it if it did not exist.
	UnsetEnv(name string) error
	// SessionEnvNames returns the names set with SetEnv, sorted.
	SessionEnvNames() []string
}

// MCPResourceContents holds the contents of an MCP resource.
type MCPResourceContents struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mime_type,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     []byte `json:"blob,omitempty"`
}
