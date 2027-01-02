package model

import (
	"context"
	"slices"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"

	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/event"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	fimage "github.com/NaturalSelect/angela/internal/ui/image"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// openDialog opens a dialog by its ID.
func (m *UI) openDialog(id string) tea.Cmd {
	var cmds []tea.Cmd
	switch id {
	case dialog.RemoteID:
		if m.com.Remote == nil {
			return nil
		}
		if m.dialog.ContainsDialog(id) {
			m.dialog.BringToFront(id)
			return nil
		}
		if m.sharing == nil {
			m.sharing = dialog.NewRemote(m.com)
		}
		m.dialog.OpenDialog(m.sharing)
	case dialog.SessionsID:
		if cmd := m.openSessionsDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.SubSessionsID:
		if cmd := m.openSubSessionsDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.ModelsID:
		if cmd := m.openModelsDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.CommandsID:
		if cmd := m.openCommandsDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.VariantsID:
		if cmd := m.openVariantsDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.AgentsID:
		if cmd := m.openAgentsDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.AgentModelAgentsID:
		if cmd := m.openAgentModelTargetDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.DataMaskingID:
		if m.dialog.ContainsDialog(id) {
			m.dialog.BringToFront(id)
		} else {
			m.dialog.OpenDialog(dialog.NewDataMasking(m.com, m.com.Workspace.DataMaskingPolicy().Mode))
		}
	case dialog.NotificationsID:
		if cmd := m.openNotificationsDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.FilePickerID:
		if cmd := m.openFilesDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.QuitID:
		if cmd := m.openQuitDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.SandboxID:
		if cmd := m.openSandboxDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.SetEnvID:
		if cmd := m.openSetEnvDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case dialog.MCPServersID:
		if cmd := m.openMCPServersDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	default:
		// Unknown dialog
		break
	}
	return tea.Batch(cmds...)
}

// openQuitDialog opens the quit confirmation dialog.
func (m *UI) openQuitDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.QuitID) {
		// Bring to front
		m.dialog.BringToFront(dialog.QuitID)
		return nil
	}

	quitDialog := dialog.NewQuit(m.com)
	m.dialog.OpenDialog(quitDialog)
	return nil
}

type sandboxLoadedMsg struct {
	target *dialog.Sandbox
	state  shim.State
	grants sandbox.ContainerGrants
}

// NOTE: Session creation, dispatch and shell queues can outlive the
// session currently on screen. Recheck at confirmation.
func (m *UI) sandboxChangeBlocker() string {
	if m.sandboxChange != nil {
		return "Wait for the current sandbox change to finish."
	}
	if len(m.pendingSessionInputs) > 0 || len(m.pendingDispatches) > 0 || len(m.bangQueues) > 0 || m.promptQueue > 0 {
		return "Wait for pending prompts and shell commands to finish before changing the sandbox."
	}
	return ""
}

// Open the private overlay immediately, before probing the worker and host
// sockets off-thread. A late reply cannot populate a reopened dialog.
func (m *UI) openSandboxDialog() tea.Cmd {
	ws := m.com.Workspace
	if m.control.applying != nil || !ws.CanEnterSandbox() {
		return nil
	}
	if m.dialog.ContainsDialog(dialog.SandboxID) {
		// Bring to front
		m.dialog.BringToFront(dialog.SandboxID)
		return nil
	}

	if reason := m.sandboxChangeBlocker(); reason != "" {
		return util.ReportWarn(reason)
	}
	d := dialog.NewSandbox(m.com)
	m.dialog.OpenDialog(d)
	return func() tea.Msg {
		return sandboxLoadedMsg{target: d, state: ws.SandboxState(), grants: ws.SandboxContainerGrants()}
	}
}

// openSetEnvDialog opens the dialog for setting environment variables on
// the running process.
func (m *UI) openSetEnvDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.SetEnvID) {
		// Bring to front
		m.dialog.BringToFront(dialog.SetEnvID)
		return nil
	}

	m.dialog.OpenDialog(dialog.NewSetEnv(m.com, m.com.Workspace))
	return nil
}

// openModelsDialog opens the models dialog across every provider.
func (m *UI) openModelsDialog() tea.Cmd {
	return m.openModelsDialogFor("")
}

// openModelsDialogFor opens the models dialog, optionally narrowed to a
// single provider. Onboarding narrows it because the provider is already
// settled by then; ctrl+l does not, because switching provider is the
// whole point of that path.
func (m *UI) openModelsDialogFor(restrictTo catwalk.InferenceProvider) tea.Cmd {
	if m.dialog.ContainsDialog(dialog.ModelsID) {
		// Bring to front
		m.dialog.BringToFront(dialog.ModelsID)
		return nil
	}

	isOnboarding := m.state == uiOnboarding
	modelsDialog := dialog.NewModels(m.com, m.com.Workspace, isOnboarding, m.activeAgent())
	if restrictTo != "" {
		modelsDialog.RestrictToProvider(restrictTo)
	}

	m.dialog.OpenDialog(modelsDialog)

	return modelsDialog.InitialCmd()
}

// openProvidersDialog opens the provider selection dialog, the first
// step of onboarding.
func (m *UI) openProvidersDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.ProvidersID) {
		m.dialog.BringToFront(dialog.ProvidersID)
		return nil
	}

	providersDialog := dialog.NewProviders(m.com, m.state == uiOnboarding)
	m.dialog.OpenDialog(providersDialog)

	return providersDialog.InitialCmd()
}

// openCommandsDialog opens the commands dialog.
func (m *UI) openCommandsDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.CommandsID) {
		// Bring to front
		m.dialog.BringToFront(dialog.CommandsID)
		return nil
	}

	var sessionID string
	hasSession := m.session != nil
	if hasSession {
		sessionID = m.session.ID
	}
	hasTodos := hasSession && hasIncompleteTodos(m.session.Todos)
	hasQueue := m.promptQueue > 0

	commands, err := dialog.NewCommands(m.com, m.com.Workspace, dialog.CommandsSpec{
		SessionID:          sessionID,
		HasSession:         hasSession,
		HasTodos:           hasTodos,
		HasQueue:           hasQueue,
		InBranch:           m.viewingBranch(),
		HasParent:          m.hasParentSession(),
		InVSCode:           m.inVSCode(),
		Active:             m.activeAgent(),
		Masking:            m.com.Workspace.DataMaskingPolicy(),
		TranslationEnabled: m.translation.Enabled,
		CustomCommands:     m.customCommands,
		MCPPrompts:         m.mcpPrompts,
	})
	if err != nil {
		return util.ReportError(err)
	}

	m.dialog.OpenDialog(commands)

	return commands.InitialCmd()
}

// openAgentsDialog opens the primary-agent picker. With no session
// yet, a pick lands on the config-level default a new session starts
// on — the same way the variants dialog previews a preset before a
// session exists to scope it to.
func (m *UI) openAgentsDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.AgentsID) {
		m.dialog.BringToFront(dialog.AgentsID)
		return nil
	}
	active := m.activeAgent()
	if active == nil {
		return util.ReportWarn("The agent is still starting up.")
	}

	agentsDialog, err := dialog.NewAgents(m.com, active.AgentID)
	if err != nil {
		return util.ReportError(err)
	}

	m.dialog.OpenDialog(agentsDialog)
	return nil
}

// openAgentModelTargetDialog opens the agent picker for the "Switch
// Agent Model" command: the first step of pinning some agent — any
// configured agent, not just the one driving this session — to a
// model+variant for the rest of this process. Unlike openAgentsDialog
// it does not require a known active agent: overriding another
// agent's model has nothing to do with what this session currently
// runs, so there is no reason to make it wait on that probe.
func (m *UI) openAgentModelTargetDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.AgentModelAgentsID) {
		m.dialog.BringToFront(dialog.AgentModelAgentsID)
		return nil
	}
	currentAgent := ""
	if active := m.activeAgent(); active != nil {
		currentAgent = active.AgentID
	}

	agentsDialog, err := dialog.NewAgentModelTarget(m.com, currentAgent)
	if err != nil {
		return util.ReportError(err)
	}

	m.dialog.OpenDialog(agentsDialog)
	return nil
}

// openNotificationsDialog opens the notification style picker dialog.
func (m *UI) openNotificationsDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.NotificationsID) {
		m.dialog.BringToFront(dialog.NotificationsID)
		return nil
	}

	notificationsDialog := dialog.NewNotifications(m.com)
	m.dialog.OpenDialog(notificationsDialog)
	return nil
}

var sessionsListingInfo = pendingInfo("Loading sessions")

// sessionsListedMsg carries the first page of sessions read off the Update
// goroutine, so the sessions dialog can be opened once it arrives.
type sessionsListedMsg struct {
	titleRevision uint64
	page          session.Page
}

// openSessionsDialog opens the sessions dialog. If the dialog is already open,
// it brings it to the front. Otherwise, it reads the most recent sessions off
// the Update goroutine and opens the dialog once they arrive.
func (m *UI) openSessionsDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.SessionsID) {
		// Bring to front
		m.dialog.BringToFront(dialog.SessionsID)
		return nil
	}

	ws := m.com.Workspace
	titleRevision := m.com.SessionTitles.Revision()
	notice := m.startRemoteNotice(sessionsListingInfo.Msg)
	return tea.Batch(m.showPending(sessionsListingInfo), func() tea.Msg {
		page, err := ws.ListSessionPage(context.Background(), session.PageCursor{}, dialog.SessionsPageSize)
		if err != nil {
			return notice.failed(err, "Could not list sessions. Check the host.")
		}
		return notice.result(sessionsListedMsg{titleRevision: titleRevision, page: page}, "", "")
	})
}

// openSubSessionsDialog opens the picker for the sub-sessions of the session
// in view. The children are read off the Update goroutine; a session that has
// dispatched none gets a notice instead of an empty dialog once they arrive.
func (m *UI) openSubSessionsDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.SubSessionsID) {
		m.dialog.BringToFront(dialog.SubSessionsID)
		return nil
	}
	if m.session == nil {
		return nil
	}
	return tea.Batch(m.showPending(subSessionsListingInfo), m.loadSubSessionsCmd(m.session.ID))
}

// openFilesDialog opens the file picker dialog.
func (m *UI) openFilesDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.FilePickerID) {
		// Bring to front
		m.dialog.BringToFront(dialog.FilePickerID)
		return nil
	}

	filePicker, cmd := dialog.NewFilePicker(m.com, m.com.Workspace, m.attachmentExtensions())
	if filePicker == nil {
		return nil
	}
	filePicker.SetImageCapabilities(&m.caps)
	m.dialog.OpenDialog(filePicker)
	event.FilePickerOpened()

	return cmd
}

// openPermissionsDialog opens the permissions dialog for a permission request.
func (m *UI) openPermissionsDialog(perm permission.PermissionRequest) tea.Cmd {
	// Close any existing permissions dialog first.
	m.dialog.CloseDialog(dialog.PermissionsID)

	// Get diff mode from config.
	var opts []dialog.PermissionsOption
	if diffMode := m.com.Config().Options.TUI.DiffMode; diffMode != "" {
		opts = append(opts, dialog.WithDiffMode(diffMode == "split"))
	}

	permDialog := dialog.NewPermissions(m.com, m.com.Workspace, perm, opts...)
	m.dialog.OpenDialogWithGrace(permDialog)
	return permDialog.InitialCmd()
}

// queuePermissionRequest shows perm immediately if no permission
// dialog is currently open, or queues it otherwise. Concurrent
// sub-agents can each raise a request; none may be silently replaced
// and lost while the user is still looking at an earlier one.
func (m *UI) queuePermissionRequest(perm permission.PermissionRequest) tea.Cmd {
	if m.dialog.ContainsDialog(dialog.PermissionsID) {
		m.pendingPermissions = append(m.pendingPermissions, perm)
		return nil
	}
	return m.openPermissionsDialog(perm)
}

// nextPermissionRequest opens the next queued permission request, if
// any, once the current one has been answered or otherwise dismissed.
func (m *UI) nextPermissionRequest() tea.Cmd {
	for len(m.pendingPermissions) > 0 {
		next := m.pendingPermissions[0]
		m.pendingPermissions = slices.Delete(m.pendingPermissions, 0, 1)
		if !next.Resolved() {
			return m.openPermissionsDialog(next)
		}
	}
	return nil
}

// openBatchFormDialog activates a tabbed multi-question form in
// the editor area. Single questions render without tabs or confirm.
func (m *UI) openBatchFormDialog(batch question.Request) {
	if m.activeInline != nil {
		m.pendingQuestions = append(m.pendingQuestions, batch)
		return
	}

	form := dialog.NewQuestionForm(m.com.Styles, batch)
	form.OnAnswer = func(responses []question.Answer) {
		m.com.Workspace.QuestionAnswer(batch.ID, responses)
	}
	form.OnCancel = func() {
		m.com.Workspace.QuestionCancel(batch.ID)
	}
	m.activeInline = form
	m.textarea.Blur()
	m.focus = uiFocusEditor
	m.activeInline.SetFocused(true)
	m.updateLayoutAndSize()
}

func (m *UI) handleQuestionNotification(n question.Notification) {
	m.pendingQuestions = slices.DeleteFunc(m.pendingQuestions, func(r question.Request) bool { return r.ID == n.BatchID })
	if form, ok := m.activeInline.(*dialog.QuestionForm); ok && form.BatchID == n.BatchID {
		m.finishInlineEditor()
	}
}

func (m *UI) finishInlineEditor() {
	m.activeInline = nil
	for len(m.pendingQuestions) > 0 {
		next := m.pendingQuestions[0]
		m.pendingQuestions = slices.Delete(m.pendingQuestions, 0, 1)
		if !next.Resolved() {
			m.openBatchFormDialog(next)
			return
		}
	}
	m.textarea.Focus()
	m.updateLayoutAndSize()
}

// editorContentWidth returns the content width available to the
// editor area for the current state. It depends only on terminal
// width and layout (not on editor height), so it can be computed
// before the editor's height is known. This is the single source
// of truth for the inline editor width used by both layout sizing
// and Height() queries.
func (m *UI) editorContentWidth() int {
	return m.width - 2*appMarginX // appRect horizontal margins
}

// shouldCollapseQuestion reports whether a question form should render
// in its collapsed one-line view. This is true only when the form is
// unfocused and would consume more than half the terminal height.
func (m *UI) shouldCollapseQuestion(qf *dialog.QuestionForm) bool {
	return m.focus != uiFocusEditor && m.height > 0 && qf.Height(m.editorContentWidth()) > m.height*2/5
}

func (m *UI) openCommandArguments(title, description string, args []commands.Argument, action dialog.Action) {
	m.dialog.CloseFrontDialog()
	form := dialog.NewArguments(m.com, title, description, args, action)
	form.ShareCommandArguments = m.control.applying != nil
	m.dialog.OpenDialog(form)
}

// handleRunCustomCommand handles dialog.ActionRunCustomCommand.
func (m *UI) handleRunCustomCommand(msg dialog.ActionRunCustomCommand) tea.Cmd {
	if len(msg.Arguments) > 0 && msg.Args == nil {
		m.openCommandArguments("Custom Command Arguments", "", msg.Arguments, msg)
		return nil
	}
	content := msg.Content
	if msg.Args != nil {
		content = substituteArgs(content, msg.Args)
	}
	// If this is a skill command, format it using the skill's FormatInvocation method
	if msg.Skill != nil {
		content = msg.Skill.FormatInvocation()
	}
	cmd := m.submitMessage(message.QueuedPrompt{Prompt: content, Generated: true, Context: m.promptContext()})
	m.dialog.CloseFrontDialog()
	return cmd
}

// handlePermissionResponse handles dialog.ActionPermissionResponse.
func (m *UI) handlePermissionResponse(msg dialog.ActionPermissionResponse) tea.Cmd {
	var cmds []tea.Cmd
	m.dialog.CloseDialog(dialog.PermissionsID)
	switch msg.Action {
	case dialog.PermissionAllow:
		m.com.Workspace.PermissionGrant(msg.Permission)
	case dialog.PermissionAllowForSession:
		m.com.Workspace.PermissionGrantPersistent(msg.Permission)
	case dialog.PermissionDeny:
		m.com.Workspace.PermissionDeny(msg.Permission)
	}
	if cmd := m.nextPermissionRequest(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

// handleSelectNotificationStyle handles dialog.ActionSelectNotificationStyle.
func (m *UI) handleSelectNotificationStyle(msg dialog.ActionSelectNotificationStyle) tea.Cmd {
	var cmds []tea.Cmd
	cfg := m.com.Config()
	if cfg != nil && cfg.Options != nil {
		cfg.Options.Notifications = msg.Style
		if err := m.com.Workspace.SetConfigField(config.ScopeGlobal, "options.notifications", msg.Style); err != nil {
			notice := m.remoteSettingNotice("error", "Could not save the notification style on the host.")
			cmds = append(cmds, util.ReportError(err), notice)
		} else {
			text := "Notifications set to: " + msg.Style
			cmds = append(cmds, util.ReportInfo(text), m.remoteSettingNotice("success", text))
		}
		// Reinitialize notification backend with new style.
		m.notifyBackend = selectNotificationBackend(m.caps, cfg)
	}
	m.dialog.CloseDialog(dialog.NotificationsID)
	return tea.Batch(cmds...)
}

// handleClose handles dialog.ActionClose.
func (m *UI) handleClose() tea.Cmd {
	var cmds []tea.Cmd
	if m.state == uiOnboarding {
		if cmd := m.closeOnboardingDialog(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		return tea.Batch(cmds...)
	}

	// NOTE: The deferred reset runs after the batch below is built, exactly
	// as it did when this code sat inline in handleDialogMsg.
	if m.dialog.ContainsDialog(dialog.FilePickerID) {
		defer fimage.ResetCache()
	}

	m.dialog.CloseFrontDialog()

	if m.focus == uiFocusEditor {
		cmds = append(cmds, m.textarea.Focus())
	}
	return tea.Batch(cmds...)
}
