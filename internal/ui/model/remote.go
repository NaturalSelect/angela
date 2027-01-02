package model

import (
	"cmp"
	"reflect"
	"slices"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/anim"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
)

const remoteDraftLimit = 64 << 10

type remoteState struct {
	generation   uint64
	seq          uint64
	paused       bool
	applying     *remote.Controls
	screen       remote.Screen
	activity     string
	sessionTitle string
	turn         remote.TurnStatus
	details      remote.SessionDetails
	modelNotice  string
	feedback     remoteFeedback
	description  *remoteOperation
	editor       remote.Editor
	panel        remote.Panel
	viewport     remote.Viewport
	chat         remoteChatCache
	history      remoteHistory
}

func (m *UI) applyRemoteChange(change dialog.RemoteChanged) tea.Cmd {
	change = m.sharing.Apply(change)
	m.header.sharing = change.Link != ""
	cmd := m.hidePairing()
	if change.Err != nil {
		return cmd
	}
	m.dialog.CloseDialog(dialog.RemoteID)
	if change.Link == "" {
		return cmd
	}
	m.detailsOpen = false
	m.chat.AppendMessages(chat.NewPairingItem(m.com.Styles, change.Link, change.QR, change.Mode))
	return tea.Batch(cmd, m.chat.ScrollToBottomAndSelectLast())
}

func (m *UI) pairingVisible() bool {
	return m.sharing != nil && m.chat.MessageItem(chat.PairingItemID) != nil
}

func (m *UI) chatVisible() bool {
	return m.state == uiChat || m.state == uiLanding && m.pairingVisible()
}

func (m *UI) hidePairing() tea.Cmd {
	if !m.pairingVisible() {
		return nil
	}
	m.chat.ClearMouse()
	m.chat.RemoveMessage(chat.PairingItemID)
	if m.state == uiLanding && m.focus == uiFocusMain {
		m.focus = uiFocusEditor
		m.chat.Blur()
		return m.textarea.Focus()
	}
	if m.chat.Follow() {
		return m.chat.ScrollToBottomAndSelectLast()
	}
	return nil
}

func (m *UI) attachRemote(a remote.Attach) tea.Cmd {
	if m.com.Remote == nil || !m.com.Remote.Connected(a.Generation) {
		return nil
	}
	cmd := m.hidePairing()
	if d := m.dialog.DialogLast(); a.First && d != nil && d.ID() == dialog.RemoteID {
		cmd = tea.Batch(cmd, m.handleClose())
	}
	m.control = remoteState{generation: a.Generation, seq: m.control.seq}
	m.publishRemoteEvent(a)
	return cmd
}

func (m *UI) remotePanel() (remote.Panel, bool) {
	if m.sandboxChange != nil || m.pairingVisible() || m.state != uiChat && m.state != uiLanding {
		return remote.Panel{}, false
	}
	form, known := m.activeInline.(*dialog.QuestionForm)
	if m.activeInline != nil && !known {
		return remote.Panel{}, false
	}
	if m.dialog.HasDialogs() {
		return m.dialog.RemotePanel()
	}
	if known {
		p := dialog.RemoteQuestion(form)
		return p, p.ID != ""
	}
	if m.focus == uiFocusEditor && m.completionsOpen {
		return m.completions.RemotePanel(), true
	}
	return remote.Panel{}, true
}

func (m *UI) remoteScreen() remote.Screen {
	s := remote.Screen{
		Page: "landing", Width: m.width, Height: m.height, SessionID: m.currentSessionID(),
		Focus: "none", PermissionMode: m.permissionModeCached().String(), Sandbox: m.sandboxActive, Busy: m.isSessionBusy(),
		ModelLocked: m.viewingSubAgent(),
	}
	if active := m.activeAgent(); active != nil {
		s.SupportsImages = active.CatwalkCfg.SupportsImages
		s.AgentName = chat.RemoteActivityText(cmp.Or(active.AgentName, active.AgentID))
		s.ModelName = chat.RemoteActivityText(cmp.Or(active.CatwalkCfg.Name, active.ModelCfg.Model))
		s.ModelProvider = chat.RemoteActivityText(active.ModelCfg.Provider)
		s.ModelVariant = chat.RemoteActivityText(modelVariantCaption(active.CatwalkCfg, active.Variants))
	}
	if m.state == uiChat {
		s.Page = "chat"
	}
	switch {
	case m.dialog.HasDialogs():
		s.Focus = "dialog"
	case m.focus == uiFocusMain:
		s.Focus = "chat"
	case m.focus == uiFocusEditor && m.activeInline != nil:
		s.Focus = "question"
	case m.focus == uiFocusEditor && m.completionsOpen:
		s.Focus = "dialog"
	case m.focus == uiFocusEditor:
		s.Focus = "editor"
	}
	return s
}

func (m *UI) projectRemote(full bool, panel remote.Panel, draft string) remote.Changes {
	r := &m.control
	var delta remote.Changes
	screen := m.remoteScreen()
	delta.History = m.projectRemoteHistory(&screen)
	switchSession := screen.SessionID != r.screen.SessionID
	m.projectRemoteNotice(&delta, full, switchSession)
	if switchSession {
		r.modelNotice = ""
		r.description = nil
	}
	screen.ModelNotice = r.modelNotice
	force := full || switchSession
	delta.Activity = m.remoteActivity(force)
	delta.Turn = m.remoteTurn(m.remoteTurnMetrics(), force)
	var title string
	if m.state == uiChat && m.hasSession() {
		title = chat.RemoteActivityText(m.session.DisplayTitle(m.translation.Enabled))
	}
	if force || r.sessionTitle != title {
		r.sessionTitle = title
		delta.SessionTitle = &title
	}
	if force || m.detailsOpen || r.details.Open {
		details := m.remoteSessionDetails()
		if force || !reflect.DeepEqual(r.details, details) {
			r.details = details
			delta.Details = &details
		}
	}
	if full || r.screen != screen {
		r.screen = screen
		delta.Screen = &screen
	}
	atts := m.attachments.List()
	names, _ := chat.RemoteAttachmentNames(atts, remoteDraftLimit)
	editor := remote.Editor{
		Draft: draft, Line: m.textarea.Line(), Column: m.textarea.Column(),
		ShellMode: m.bangMode, AttachmentCount: len(atts), Attachments: names,
	}
	if full || !reflect.DeepEqual(r.editor, editor) {
		r.editor = editor
		delta.Editor = &editor
	}
	if full || !reflect.DeepEqual(r.panel, panel) {
		r.panel = panel
		delta.Panel = &panel
	}
	delta.Viewport = m.remoteViewport(force)
	return delta
}

// NOTE: Changing the screen on each tick would invalidate pending input.
func (m *UI) remoteActivity(full bool) *string {
	var activity string
	if m.state == uiChat && m.hasSession() && m.isSessionWorking() {
		activity = chat.RemoteActivityText(m.activityLabel(false))
	}
	if !full && activity == m.control.activity {
		return nil
	}
	m.control.activity = activity
	return &activity
}

func (m *UI) remoteViewport(full bool) *remote.Viewport {
	r := &m.control
	var chat *Chat
	if m.state == uiChat {
		chat = m.chat
	}
	v := r.chat.viewport(chat, full)
	old := r.viewport
	if !full && len(v.Items) == 0 && old.Follow == v.Follow && old.Selected == v.Selected && old.Offset == v.Offset && slices.Equal(old.IDs, v.IDs) {
		return nil
	}
	r.viewport = v
	r.viewport.Items = nil
	return &v
}

func (m *UI) publishRemoteEvent(msg tea.Msg) {
	r := &m.control
	c := m.com.Remote
	if !c.Connected(r.generation) {
		*r = remoteState{seq: r.seq}
		return
	}
	_, attach := msg.(remote.Attach)
	var e remote.Event
	switch msg.(type) {
	case spinner.TickMsg:
		if r.paused {
			return
		}
		e.Payload.Activity = m.remoteActivity(false)
		e.Payload.Turn = m.remoteTurnTick()
		if e.Payload.Activity == nil && e.Payload.Turn == nil {
			return
		}
		e.Kind = "result"
	case anim.StepMsg:
		if r.paused {
			return
		}
		r.chat.advanceFrame()
		r.history.advanceFrame()
		e.Payload.Viewport = m.remoteViewport(false)
		if e.Payload.Viewport == nil {
			return
		}
		e.Kind = "result"
	default:
		panel, safe := m.remotePanel()
		var draft string
		if safe {
			draft = m.textarea.Value()
			safe = len(draft) <= remoteDraftLimit
		}
		switch {
		case !safe:
			if r.paused {
				return
			}
			e.Kind = "pause"
			if attach {
				e.Kind = "snapshot"
			}
			e.Payload.Paused = true
			*r = remoteState{generation: r.generation, seq: r.seq, paused: true}
		case attach || r.paused:
			r.paused = false
			e.Kind = "snapshot"
			e.Payload = m.projectRemote(true, panel, draft)
		default:
			e.Payload = m.projectRemote(false, panel, draft)
			e.Kind, e.Payload.Input = remoteEventKind(msg)
			if e.Payload == (remote.Changes{}) && e.Kind != "paste" {
				return
			}
		}
	}
	e.Seq = r.seq
	if !attach {
		e.Seq++
	}
	if c.Publish(r.generation, e) {
		r.seq = e.Seq
	} else {
		*r = remoteState{seq: r.seq}
	}
}

func remoteEventKind(msg tea.Msg) (string, *remote.Controls) {
	switch v := msg.(type) {
	case tea.KeyPressMsg:
		return "key", keyControls(v.Key())
	case tea.KeyReleaseMsg:
		return "key_release", keyControls(v.Key())
	case tea.PasteMsg:
		return "paste", nil
	case tea.MouseClickMsg:
		return "click", mouseControls(v.Mouse())
	case tea.MouseReleaseMsg:
		return "release", mouseControls(v.Mouse())
	case tea.MouseMotionMsg:
		return "motion", mouseControls(v.Mouse())
	case common.CoalescedWheelMsg:
		return "wheel", mouseControls(v.Mouse)
	case tea.WindowSizeMsg:
		return "resize", nil
	case pubsub.Event[message.Message]:
		return "message", nil
	case pubsub.Event[session.Session], loadSessionMsg:
		return "session", nil
	case pubsub.Event[permission.PermissionRequest], pubsub.Event[permission.PermissionNotification], pubsub.Event[question.Request], pubsub.Event[question.Notification]:
		return "application", nil
	default:
		return "result", nil
	}
}
