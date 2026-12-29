// NOTE: Package acp adapts Angela to the Agent Client Protocol. It only
// translates protocol messages, on top of the Workspace abstraction.
package acp

import (
	"context"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// Workspace defines the operations the ACP front end consumes.
type Workspace interface {
	Config() *config.Config
	WorkingDir() string
	Reload(ctx context.Context) (string, error)
	Shutdown()
	// Events gives each caller its own event stream.
	Events(ctx context.Context) <-chan pubsub.Event[any]

	CreateSession(ctx context.Context, title string) (session.Session, error)
	GetSession(ctx context.Context, sessionID string) (session.Session, error)
	ListSessionSummaryPage(ctx context.Context, after session.PageCursor, limit int) (session.SummaryPage, error)
	DeleteSession(ctx context.Context, sessionID string) error
	ListMessageTail(ctx context.Context, sessionID string, limit int) (message.Page, error)
	ListMessagePageSince(ctx context.Context, sessionID, sinceMessageID string, limit int) ([]message.Message, string, error)

	InitializePrompt() (string, error)
	MarkProjectInitialized() error
	ListSkills(ctx context.Context) ([]skills.CatalogEntry, error)
	ReadSkill(ctx context.Context, skillID string) ([]byte, skills.SkillReadResult, error)
	// ListCustomCommands reads the user's and the project's command files.
	ListCustomCommands(ctx context.Context) ([]commands.CustomCommand, error)

	AgentActive(ctx context.Context, sessionID string) (workspace.ActiveAgent, error)
	AgentEditActive(ctx context.Context, sessionID string, edit config.ActiveAgentEdit) (workspace.ActiveAgent, error)
	AgentIsSessionBusy(sessionID string) bool
	AgentClearQueue(sessionID string)
	AgentCancel(sessionID string)
	AgentSummarize(ctx context.Context, sessionID string) error
	AgentRegenerateTitle(ctx context.Context, sessionID, guidance string) error
	AgentAskSideQuestion(ctx context.Context, sessionID, question string, promptContext message.PromptContext) (message.SideExchange, error)
	// AgentBeginAccepted reserves a run so an early cancellation is not lost.
	AgentBeginAccepted(ctx context.Context, sessionID string) *agent.AcceptedRun
	// NOTE: Only a successful submission takes ownership of the reservation.
	AgentSubmit(ctx context.Context, accept *agent.AcceptedRun, sessionID, prompt string, attachments ...message.Attachment) (<-chan agent.RunResult, error)

	PermissionMode() permission.PermissionMode
	PermissionSetMode(mode permission.PermissionMode)
	PermissionGrant(perm permission.PermissionRequest) bool
	PermissionGrantPersistent(perm permission.PermissionRequest) bool
	PermissionDeny(perm permission.PermissionRequest) bool
	PermissionDenyPersistent(perm permission.PermissionRequest) bool
	QuestionAnswer(batchID string, responses []question.Answer) bool
	QuestionCancel(batchID string) bool

	ListMCPPrompts(ctx context.Context) ([]commands.MCPPrompt, error)
	GetMCPPrompt(clientID, promptID string, args map[string]string) (string, error)
	// AttachMCP registers servers for this process only and starts
	// connecting them. It does not wait: the returned channel closes once
	// every attempt has settled, and the caller decides how long to wait on
	// it. ctx is the lifetime of their sessions.
	AttachMCP(ctx context.Context, servers map[string]config.MCPConfig) (<-chan struct{}, error)
}

var _ Workspace = (*workspace.AppWorkspace)(nil)
