package dialog

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	mcptools "github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/images"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/profiling"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// ActionClose is a message to close the current dialog.
type ActionClose struct{}

// ActionQuit is a message to quit the application.
type ActionQuit = tea.QuitMsg

// ActionOpenDialog is a message to open a dialog.
type ActionOpenDialog struct {
	DialogID string
}

// ActionSelectSession is a message indicating a session has been selected.
type ActionSelectSession struct {
	Session session.Session
}

// ActionEnterSubSession is a message asking to drill into a sub-session of
// the session in view. Unlike [ActionSelectSession] it keeps the breadcrumb
// stack, so the user can climb back out the way they came in.
type ActionEnterSubSession struct {
	SessionID string
}

// ActionStopSubSession is a message asking to stop the agent running in a
// sub-session of the session in view, whether it runs in the foreground or
// in the background.
type ActionStopSubSession struct {
	SessionID string
}

// ActionAbortSubSession is a message asking to abort the branch agent that
// is waiting for the user in a sub-session of the session in view.
type ActionAbortSubSession struct {
	SessionID string
}

// ActionSelectModel is a message indicating a model has been selected.
type ActionSelectModel struct {
	Provider       catwalk.Provider
	Model          config.SelectedModel
	ModelType      config.SlotName
	ReAuthenticate bool
}

type ActionReAuthenticated struct{}

type ActionSelectInheritedModel struct {
	AgentID string
}

// ActionConfigureModel is emitted once the user has settled the
// parameters a freshly picked model runs with. Catwalk is the entry to
// register under the provider: a model missing from that list does not
// survive a config reload, so it is written alongside the selection.
type ActionConfigureModel struct {
	Provider  catwalk.Provider
	Model     config.SelectedModel
	Catwalk   config.ProviderModel
	ModelType config.SlotName
}

// ActionSelectProvider is emitted when the user picks a provider, which
// during onboarding precedes both authentication and model selection.
// Configured reports whether the provider already holds credentials, so
// the caller can skip straight to the model list.
type ActionSelectProvider struct {
	Provider       catwalk.Provider
	Configured     bool
	ReAuthenticate bool
}

// ActionAddCustomProvider is emitted when the user picks the trailing
// "add custom provider" row instead of a catalog entry. Catalog is the
// list already fetched by the providers dialog, handed along so the
// custom provider form can check for ID collisions without repeating a
// catalog fetch on the Update goroutine.
type ActionAddCustomProvider struct {
	Catalog []catwalk.Provider
}

// ActionSelectAgent is emitted when the user picks the primary agent
// the session should run on.
type ActionSelectAgent struct {
	AgentID string
}

// ActionSelectAgentModelTarget is emitted when the user picks which
// agent to override in the "Switch Agent Model" flow.
type ActionSelectAgentModelTarget struct {
	AgentID string
}

// ActionSelectAgentModel is emitted when the user picks a model for
// the agent chosen in the "Switch Agent Model" flow.
type ActionSelectAgentModel struct {
	AgentID  string
	Provider catwalk.Provider
	Model    config.SelectedModel
}

// ActionSelectAgentModelVariant is emitted when the user confirms the
// parameter presets for the agent+model chosen in the "Switch Agent
// Model" flow. An empty stack selects the model's baseline.
type ActionSelectAgentModelVariant struct {
	AgentID  string
	Model    config.SelectedModel
	Variants config.VariantStack
}

// ActionClearSessionModel drops the current session's own model, preset
// and thinking pick, so it follows the layers below it again.
type ActionClearSessionModel struct{}

// ActionClearAgentModels drops every per-agent pick the current session
// tree holds, returning every agent to its configured model.
type ActionClearAgentModels struct{}

// Messages for commands
type (
	ActionNewSession        struct{}
	ActionToggleHelp        struct{}
	ActionToggleCompactMode struct{}
	ActionToggleDetails     struct{}
	ActionShowTodos         struct{}
	// ActionShowTPS reports the current session's tokens/sec
	// distribution across its qualifying assistant steps.
	ActionShowTPS struct{}
	// ActionShowCache reports the current session's cache-hit-rate
	// distribution across its qualifying assistant steps.
	ActionShowCache struct{}
	// ActionShowTreeUsage reports the token usage of every session in the
	// tree the current session belongs to.
	ActionShowTreeUsage struct{}
	// ActionShowTTFT reports the current session's time-to-first-token
	// distribution across its qualifying assistant steps.
	ActionShowTTFT            struct{}
	ActionSuspend             struct{}
	ActionToggleThinking      struct{}
	ActionExternalEditor      struct{}
	ActionCyclePermissionMode struct{}
	ActionEditSubagentLimits  struct{}
	ActionSetSubagentLimits   struct {
		Depth int
		Max   int
	}
	ActionSelectDataMasking struct {
		Mode config.DataMaskingMode
	}
	ActionToggleNotifications     struct{}
	ActionSelectNotificationStyle struct {
		Style string
	}
	ActionToggleTransparentBackground struct{}
	ActionToggleSummaryDisplay        struct{}
	ActionToggleTranslation           struct{}
	ActionInitializeProject           struct{}
	ActionSummarize                   struct {
		SessionID string
	}
	// ActionReload asks for config, skills and MCP servers to be re-read
	// from disk.
	ActionReload struct{}
	// ActionGenerateTitle asks for the session to be titled again from
	// the prompt that opened it, for when the automatic attempt failed.
	// Asked is false when the user picked the command from the palette
	// and has not been offered a Guidance yet, so the caller should ask.
	// Guidance may stay empty once Asked is set.
	ActionGenerateTitle struct {
		SessionID string
		Guidance  string
		Asked     bool
	}
	// ActionExportSession asks for the session's transcript to be
	// rendered to a Markdown file on disk.
	ActionExportSession struct {
		SessionID string
	}
	// ActionAskSideQuestion asks a one-off question from a session's
	// existing context, concurrently with any turn already running
	// on it, without adding the question or its answer to the
	// session's message history. An empty Question means the user
	// picked the command from the palette but has not typed the
	// question yet, so the caller should prompt for it.
	ActionAskSideQuestion struct {
		SessionID string
		Question  string
	}
	// ActionExportImage asks for a generated image's full-size original to be
	// written to disk. An empty ImageID means the user picked the command from
	// the palette but has not entered one yet.
	ActionExportImage struct {
		ImageID string
		Output  string
	}
	// ActionSelectExportImage is emitted when the user picks an image
	// from the "Export Image" picker dialog. WorkingDir is passed
	// through unchanged so the next step can default the output path
	// without the picker doing any IO itself.
	ActionSelectExportImage struct {
		Image      images.Image
		WorkingDir string
	}
	// ActionOpenImage asks for a generated image's full-size original to be
	// shown in VS Code. An empty ImageID means the user picked the command
	// from the palette but has not chosen an image yet.
	ActionOpenImage struct {
		ImageID string
	}
	// ActionExportReport asks for an agent report to be written to disk as
	// Markdown. A zero Report means the user picked the command from the
	// palette but has not chosen one yet. The report travels in the action
	// because it was already loaded to fill the picker.
	ActionExportReport struct {
		Report tools.Report
		Output string
	}
	// ActionSelectExportReport is emitted when the user picks a report from
	// the "Export Report" picker dialog. WorkingDir is passed through
	// unchanged so the next step can default the output path without the
	// picker doing any IO itself.
	ActionSelectExportReport struct {
		Report     tools.Report
		WorkingDir string
	}
	// ActionOpenReport asks for an agent report to be shown: in VS Code
	// when the TUI runs in its terminal, in a Viewer dialog otherwise. A
	// zero Report means the user picked the command from the palette but
	// has not chosen one yet. The report travels in the action because it
	// was already loaded to fill the picker.
	ActionOpenReport struct {
		Report tools.Report
	}
	// ActionImportReport asks for an agent report to be read from a file
	// into the current session. An empty Path means the user picked the
	// command from the palette but has not entered one yet.
	ActionImportReport struct {
		Path string
	}
	// ActionExportProfile asks for a runtime profile of this process to be
	// written to disk. A zero Profile means the user picked the command from
	// the palette but has not chosen one yet. Seconds only applies to timed
	// profiles, and the profile travels in the action because the picker
	// already chose it.
	ActionExportProfile struct {
		Profile profiling.Profile
		Output  string
		Seconds int
	}
	// ActionSelectExportProfile is emitted when the user picks a profile from
	// the "Export Profile" picker dialog. WorkingDir is passed through
	// unchanged so the next step can default the output path without the
	// picker doing any IO itself.
	ActionSelectExportProfile struct {
		Profile    profiling.Profile
		WorkingDir string
	}
	// ActionCommit generates a commit message from the workspace's
	// currently staged changes and commits them with a sign-off in
	// one step, without adding anything to the session's message
	// history.
	ActionCommit struct {
		SessionID string
	}
	// ActionDescribe asks for a description of the changes Head made
	// relative to Base, shown without touching the repository. An empty
	// Base means the user picked the command from the palette but has not
	// entered the branches yet; an empty Head means the checked out
	// commit.
	ActionDescribe struct {
		SessionID string
		Base      string
		Head      string
	}
	// ActionUndo asks for a preview of undoing sessionID's last turn,
	// to be shown in a confirmation dialog before anything is reverted.
	ActionUndo struct {
		SessionID string
	}
	// ActionUndoConfirmed is emitted once the user approves an undo
	// preview. CutMessageID pins it to the turn that preview described,
	// so a session that moved on in the meantime is refused rather than
	// undoing whatever turn happens to be last now.
	ActionUndoConfirmed struct {
		SessionID    string
		CutMessageID string
	}
	// ActionAbortBranch abandons a branch session without merging and
	// returns to the conversation it was forked from.
	ActionAbortBranch struct {
		SessionID string
	}
	// ActionGoToParent switches the view to the session in view's parent,
	// without ending or otherwise touching it — the non-destructive
	// counterpart to ActionAbortBranch.
	ActionGoToParent struct{}
	// ActionScrollToTop scrolls the chat view to the earliest message.
	ActionScrollToTop struct{}
	// ActionScrollToBottom scrolls the chat view to the latest message.
	ActionScrollToBottom struct{}
	// ActionScrollToLatestUser scrolls the chat view to the most recent
	// user message.
	ActionScrollToLatestUser struct{}
	// ActionSelectVariants is a message indicating the user confirmed a
	// stack of model variants, bottom first. An empty stack selects the
	// model's baseline.
	ActionSelectVariants struct {
		Variants config.VariantStack
	}
	// ActionOpenStackVariants asks the UI to open the stacking dialog the
	// variant picker built, on top of that picker.
	ActionOpenStackVariants struct {
		Dialog *StackVariants
	}
	ActionPermissionResponse struct {
		Permission permission.PermissionRequest
		Action     PermissionAction
	}
	// ActionRunCustomCommand is a message to run a custom command.
	ActionRunCustomCommand struct {
		Content   string
		Arguments []commands.Argument
		Args      map[string]string // Actual argument values
		Skill     *skills.Skill     // Set when this is a skill command
	}
	// ActionAttachSkill is sent when a skill is selected from the commands
	// dialog to be attached to the conversation as a markdown attachment.
	ActionAttachSkill struct {
		ID   string
		Name string
	}
	// ActionRunMCPPrompt is a message to run a custom command.
	ActionRunMCPPrompt struct {
		Title       string
		Description string
		PromptID    string
		ClientID    string
		Arguments   []commands.Argument
		Args        map[string]string // Actual argument values
	}
	// ActionEnableDockerMCP is a message to enable Docker MCP.
	ActionEnableDockerMCP struct{}
	// ActionDisableDockerMCP is a message to disable Docker MCP.
	ActionDisableDockerMCP struct{}
	// ActionEnableYoloSkipMerge lets yolo mode go back to skipping the
	// merge tool's approval prompt.
	ActionEnableYoloSkipMerge struct{}
	// ActionDisableYoloSkipMerge makes yolo mode always ask before
	// merging a branch back into its parent conversation.
	ActionDisableYoloSkipMerge struct{}
	// ActionToggleMCPServer requests a runtime-only (not persisted to
	// config) enable or disable of a configured MCP server. The
	// direction is decided by the server's current state, not carried
	// on the message.
	ActionToggleMCPServer struct {
		Name string
	}
)

// ActionEnterSandbox is emitted once the user confirms the sandbox
// configuration dialog. The UI applies cfg's restrictions and then
// switches permissions to yolo mode, since the sandbox already enforces
// the boundaries yolo mode would otherwise skip past.
type ActionEnterSandbox struct {
	Config sandbox.Config
}

// Messages for MCP OAuth authentication dialog.
type (
	// ActionMCPAuthStarted is sent when the user approves authentication
	// for an MCP server. The UI should initiate the actual auth flow
	// using the provided context, which the dialog will cancel if the
	// user closes it.
	ActionMCPAuthStarted struct {
		Server mcptools.PendingAuthServer
		Ctx    context.Context
		target *MCPAuth
	}

	// ActionMCPAuthComplete is sent when MCP authentication succeeds.
	ActionMCPAuthComplete struct {
		Attempt *ActionMCPAuthStarted
	}

	// ActionMCPAuthErrored is sent when MCP authentication fails.
	ActionMCPAuthErrored struct {
		Attempt *ActionMCPAuthStarted
		Error   error
	}
)

// Messages for API key input dialog.
type (
	ActionChangeAPIKeyState struct {
		State APIKeyInputState
	}
)

// Messages for the custom provider dialog.
type (
	ActionChangeCustomProviderState struct {
		State CustomProviderState
	}
)

// Messages for OAuth2 device flow dialog.
type (
	// ActionInitiateOAuth is sent when the device auth is initiated
	// successfully.
	ActionInitiateOAuth struct {
		DeviceCode      string
		UserCode        string
		ExpiresIn       int
		VerificationURL string
		Interval        int
	}

	// ActionCompleteOAuth is sent when the device flow completes successfully.
	ActionCompleteOAuth struct {
		Token *oauth.Token
	}

	// ActionOAuthErrored is sent when the device flow encounters an error.
	ActionOAuthErrored struct {
		Error error
	}
)

// ActionCmd represents an action that carries a [tea.Cmd] to be passed to the
// Bubble Tea program loop.
type ActionCmd struct {
	Cmd tea.Cmd
}

// ActionFilePickerSelected is a message indicating a file has been selected in
// the file picker dialog.
type ActionFilePickerSelected struct {
	Path string
}

// Cmd returns a command that reads the file at path and sends a
// [message.Attachement] to the program.
func (a ActionFilePickerSelected) Cmd() tea.Cmd {
	path := a.Path
	if path == "" {
		return nil
	}
	return func() tea.Msg {
		isFileLarge, err := common.IsFileTooBig(path, common.MaxAttachmentSize)
		if err != nil {
			return util.InfoMsg{
				Type: util.InfoTypeError,
				Msg:  fmt.Sprintf("unable to read the image: %v", err),
			}
		}
		if isFileLarge {
			return util.InfoMsg{
				Type: util.InfoTypeError,
				Msg:  "file too large, max 5MB",
			}
		}

		content, err := os.ReadFile(path)
		if err != nil {
			return util.InfoMsg{
				Type: util.InfoTypeError,
				Msg:  fmt.Sprintf("unable to read the image: %v", err),
			}
		}

		mimeBufferSize := min(512, len(content))
		mimeType := http.DetectContentType(content[:mimeBufferSize])
		fileName := filepath.Base(path)

		return message.Attachment{
			FilePath: path,
			FileName: fileName,
			MimeType: mimeType,
			Content:  content,
		}
	}
}
