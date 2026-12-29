package dialog

import (
	"context"
	"image"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// SessionsID is the identifier for the session selector dialog.
const SessionsID = "session"

type sessionsMode uint8

// Possible modes a session item can be in
const (
	sessionsModeNormal sessionsMode = iota
	sessionsModeDeleting
	sessionsModeUpdating
)

// SessionEditor lists and edits sessions and reports whether an agent is using
// them.
type SessionEditor interface {
	ListSessionPage(ctx context.Context, after session.PageCursor, limit int) (session.Page, error)
	DeleteSession(ctx context.Context, sessionID string) error
	RenameSession(ctx context.Context, sessionID, title string) error
	AgentIsReady() bool
	AgentIsSessionBusy(sessionID string) bool
}

// SessionsPageSize is how many sessions the dialog reads at a time.
const SessionsPageSize = 50

// sessionsPreloadMargin is how close the selection may come to the end of the
// loaded sessions before the next page is read.
const sessionsPreloadMargin = 10

// SessionsPageMsg carries the page of sessions that was read after the cursor
// After, off the Update goroutine.
type SessionsPageMsg struct {
	titleRevision uint64
	After         session.PageCursor
	Page          session.Page
	Err           error
}

// Session is a session selector dialog.
type Session struct {
	com             *common.Common
	editor          SessionEditor
	help            help.Model
	list            *list.FilterableList
	input           textinput.Model
	listRect        image.Rectangle
	sessions        []session.Session
	showTranslation bool

	// next is where the page after the loaded sessions starts.
	next        session.PageCursor
	hasMore     bool
	loadingPage bool

	sessionsMode sessionsMode
	targetID     string       // Fixed for the duration of a delete or rename.
	renameItem   *SessionItem // Holds the draft even when rows are replaced.

	frame   *Frame
	metrics FrameMetrics

	keyMap struct {
		Select        key.Binding
		Next          key.Binding
		Previous      key.Binding
		UpDown        key.Binding
		Delete        key.Binding
		Rename        key.Binding
		ConfirmRename key.Binding
		CancelRename  key.Binding
		ConfirmDelete key.Binding
		CancelDelete  key.Binding
		Close         key.Binding
	}
}

var _ Dialog = (*Session)(nil)

// NewSessions creates a new Session dialog listing the sessions of the first
// page, opened on the one matching selectedSessionID. The caller reads the
// page so that construction never touches the database; the dialog reads the
// following pages itself as they are needed.
func NewSessions(com *common.Common, editor SessionEditor, selectedSessionID string, first session.Page, showTranslation bool) *Session {
	s := new(Session)
	s.sessionsMode = sessionsModeNormal
	s.com = com
	s.editor = editor
	s.frame = NewFrame(com.Styles, FrameSpec{
		Title:     "Sessions",
		MaxWidth:  defaultDialogMaxWidth,
		MaxHeight: defaultDialogHeight,
	})
	s.showTranslation = showTranslation
	s.sessions = first.Sessions
	s.next = first.Next
	s.hasMore = first.HasMore

	help := help.New()
	help.Styles = com.Styles.DialogHelpStyles()

	s.help = help
	s.list = list.NewFilterableList(sessionItems(com.Styles, sessionsModeNormal, showTranslation, first.Sessions...)...)
	s.list.Focus()
	s.selectSession(selectedSessionID)

	s.input = textinput.New()
	s.input.SetVirtualCursor(false)
	s.input.Placeholder = "Enter session name"
	s.input.SetStyles(com.Styles.TextInput)
	s.input.Focus()

	s.keyMap.Select = key.NewBinding(
		key.WithKeys("enter", "tab", "ctrl+y"),
		key.WithHelp("enter", "choose"),
	)
	s.keyMap.Next = key.NewBinding(
		key.WithKeys("down", "ctrl+n"),
		key.WithHelp("↓", "next item"),
	)
	s.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "ctrl+p"),
		key.WithHelp("↑", "previous item"),
	)
	s.keyMap.UpDown = key.NewBinding(
		key.WithKeys("up", "down"),
		key.WithHelp("↑↓", "choose"),
	)
	s.keyMap.Delete = key.NewBinding(
		key.WithKeys("ctrl+x"),
		key.WithHelp("ctrl+x", "delete"),
	)
	s.keyMap.Rename = key.NewBinding(
		key.WithKeys("ctrl+r"),
		key.WithHelp("ctrl+r", "rename"),
	)
	s.keyMap.ConfirmRename = key.NewBinding(
		key.WithKeys("enter"),
		key.WithHelp("enter", "confirm"),
	)
	s.keyMap.CancelRename = key.NewBinding(
		key.WithKeys("esc"),
		key.WithHelp("esc", "cancel"),
	)
	s.keyMap.ConfirmDelete = key.NewBinding(
		key.WithKeys("y"),
		key.WithHelp("y", "delete"),
	)
	s.keyMap.CancelDelete = key.NewBinding(
		key.WithKeys("n", "esc"),
		key.WithHelp("n", "cancel"),
	)
	s.keyMap.Close = CloseKey

	return s
}

// ID implements Dialog.
func (s *Session) ID() string {
	return SessionsID
}

// HandleMsg implements Dialog.
func (s *Session) HandleMsg(msg tea.Msg) Action {
	if !s.syncTarget() {
		return nil
	}
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch s.sessionsMode {
		case sessionsModeDeleting:
			switch {
			case key.Matches(msg, s.keyMap.ConfirmDelete):
				id := s.targetID
				s.removeSession(id)
				s.endEdit()
				return ActionCmd{s.deleteSessionCmd(id)}
			case key.Matches(msg, s.keyMap.CancelDelete):
				s.endEdit()
			}
		case sessionsModeUpdating:
			switch {
			case key.Matches(msg, s.keyMap.ConfirmRename):
				return s.confirmRenameSession()
			case key.Matches(msg, s.keyMap.CancelRename):
				s.endEdit()
			default:
				return s.handleInput(msg)
			}
		default:
			switch {
			case key.Matches(msg, s.keyMap.Close):
				return ActionClose{}
			case key.Matches(msg, s.keyMap.Rename):
				return s.beginEdit(sessionsModeUpdating)
			case key.Matches(msg, s.keyMap.Delete):
				return s.beginEdit(sessionsModeDeleting)
			case key.Matches(msg, s.keyMap.Previous):
				s.list.Focus()
				if s.list.IsSelectedFirst() {
					s.list.SelectLast()
				} else {
					s.list.SelectPrev()
				}
				s.list.ScrollToSelected()
				return s.loadMoreAction()
			case key.Matches(msg, s.keyMap.Next):
				s.list.Focus()
				switch {
				case !s.list.IsSelectedLast():
					s.list.SelectNext()
				case !s.hasMore:
					s.list.SelectFirst()
				}
				s.list.ScrollToSelected()
				return s.loadMoreAction()
			case key.Matches(msg, s.keyMap.Select):
				if item := s.selectedSessionItem(); item != nil {
					return ActionSelectSession{item.Session}
				}
			default:
				return s.handleInput(msg)
			}
		}
	case tea.PasteMsg:
		return s.handleInput(msg)
	case tea.MouseClickMsg:
		if s.sessionsMode != sessionsModeNormal || msg.Button != tea.MouseLeft || s.list.Len() == 0 {
			return nil
		}
		if !image.Pt(msg.X, msg.Y).In(s.listRect) {
			return nil
		}
		idx, _ := s.list.ItemIndexAtPosition(msg.X-s.listRect.Min.X, msg.Y-s.listRect.Min.Y)
		if item, ok := s.list.ItemAt(idx).(*SessionItem); ok {
			s.list.SetSelected(idx)
			return ActionSelectSession{item.Session}
		}
	}
	return nil
}

func (s *Session) handleInput(msg tea.Msg) Action {
	switch s.sessionsMode {
	case sessionsModeNormal:
		cmd := updatePickerFilter(&s.input, s.list, msg)
		return ActionCmd{tea.Batch(cmd, s.maybeLoadNextPage())}
	case sessionsModeUpdating:
		return s.renameItem.HandleInput(msg)
	}
	return nil
}

// Cursor returns the cursor position relative to the dialog.
func (s *Session) Cursor() *tea.Cursor {
	cur := s.input.Cursor()
	if cur != nil {
		// textinput.Cursor() offsets X by rune count, not display width;
		// correct for double-width runes (CJK).
		value := []rune(s.input.Value())
		n := s.input.Position()
		cur.X += lipgloss.Width(string(value[:n])) - n
	}
	return InputCursor(s.com.Styles, cur)
}

// Draw implements [Dialog].
func (s *Session) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := s.com.Styles
	s.metrics = s.frame.Measure(area)
	s.input.SetWidth(s.frame.InputTextWidth(s.input, s.metrics.ContentWidth))

	// NOTE: Position the editor and draw using the same filtered order.
	rows := s.list.FilteredItems()
	s.list.List.SetItems(rows...)
	if !s.syncTarget() {
		rows = s.list.FilteredItems()
	}
	listHeight, listTotalHeight, listWidth := s.frame.SizeList(s.list, s.metrics)
	applyInfoColumnVisibility(rows, listWidth, sessionInfoMaxPercent)
	if listTotalHeight <= listHeight {
		s.list.ScrollToTop()
	} else {
		s.list.ScrollToSelected()
	}

	var cur *tea.Cursor
	rc := s.frame.Context(s.metrics)
	switch s.sessionsMode {
	case sessionsModeDeleting:
		rc.TitleStyle = t.Dialog.Sessions.DeletingTitle
		rc.TitleGradientFromColor = t.Dialog.Sessions.DeletingTitleGradientFromColor
		rc.TitleGradientToColor = t.Dialog.Sessions.DeletingTitleGradientToColor
		rc.ViewStyle = t.Dialog.Sessions.DeletingView
		rc.AddPart(t.Dialog.Sessions.DeletingMessage.Render("Delete this session?"))
	case sessionsModeUpdating:
		rc.TitleStyle = t.Dialog.Sessions.RenamingingTitle
		rc.TitleGradientFromColor = t.Dialog.Sessions.RenamingTitleGradientFromColor
		rc.TitleGradientToColor = t.Dialog.Sessions.RenamingTitleGradientToColor
		rc.ViewStyle = t.Dialog.Sessions.RenamingView
		rc.AddPart(t.Dialog.Sessions.RenamingingMessage.Render("Rename this session?"))
	default:
		inputView := t.Dialog.InputPrompt.Render(s.input.View())
		cur = s.Cursor()
		rc.AddPart(inputView)
	}
	listView := t.Dialog.List.Height(s.list.Height()).Render(s.list.List.Render())
	listView = s.frame.JoinScrollbar(listView, listHeight, listTotalHeight, listHeight, s.list.Offset())
	rc.AddPart(listView)
	rc.Help = s.frame.RenderHelp(&s.help, s, s.metrics.ContentWidth)

	view := rc.Render()
	x := rc.ViewStyle.GetBorderLeftSize() + rc.ViewStyle.GetPaddingLeft() +
		rc.ViewStyle.GetMarginLeft() + t.Dialog.List.GetMarginLeft()
	y := rc.ViewStyle.GetBorderTopSize() + rc.ViewStyle.GetPaddingTop() + rc.ViewStyle.GetMarginTop() +
		rc.TitleStyle.GetVerticalFrameSize() + titleContentHeight + lipgloss.Height(rc.Parts[0]) + t.Dialog.List.GetMarginTop()
	vw, vh := lipgloss.Size(view)
	center := common.CenterRect(area, min(vw, area.Dx()), min(vh, area.Dy()))
	s.listRect = image.Rect(x, y, x+listWidth, y+listHeight).Add(center.Min).Intersect(center)
	if s.sessionsMode == sessionsModeUpdating && listHeight > 0 {
		cur = s.renameItem.Cursor()
		if cur != nil {
			cur.X += x + t.Dialog.Sessions.RenamingingItemFocused.GetPaddingLeft()
			cur.Y += y + s.list.Selected() - s.list.OffsetIndex()
		}
	}
	return s.frame.Draw(scr, area, view, cur)
}

func (s *Session) selectedSessionItem() *SessionItem {
	item, _ := s.list.SelectedItem().(*SessionItem)
	return item
}

func (s *Session) sessionIndex(id string) int {
	if item := s.selectedSessionItem(); item != nil && item.ID() == id {
		return s.list.Selected()
	}
	for i := range s.list.Len() {
		if item, ok := s.list.ItemAt(i).(*SessionItem); ok && item.ID() == id {
			return i
		}
	}
	return -1
}

func (s *Session) selectSession(id string) {
	if idx := s.sessionIndex(id); idx >= 0 {
		s.list.SetSelected(idx)
	} else {
		s.list.SelectFirst()
		s.list.ScrollToTop()
	}
}

func (s *Session) beginEdit(mode sessionsMode) Action {
	item := s.selectedSessionItem()
	if item == nil || item.ID() == "" {
		return nil
	}
	if mode == sessionsModeDeleting && s.editor.AgentIsReady() && s.editor.AgentIsSessionBusy(item.ID()) {
		return ActionCmd{util.ReportWarn("Agent is busy, please wait...")}
	}
	s.targetID = item.ID()
	s.sessionsMode = mode
	s.rebuildRows()
	s.syncTarget()
	return nil
}

func (s *Session) endEdit() {
	id := s.targetID
	s.targetID = ""
	s.renameItem = nil
	s.sessionsMode = sessionsModeNormal
	s.rebuildRows()
	s.selectSession(id)
}

func (s *Session) rebuildRows() {
	s.list.SetItems(sessionItems(s.com.Styles, s.sessionsMode, s.showTranslation, s.sessions...)...)
	// NOTE: A remote snapshot can precede the next render.
	s.list.SetFilter(s.input.Value())
}

// NOTE: The target must still be both loaded and visible.
func (s *Session) targetIndex() int {
	if s.targetID == "" {
		return -1
	}
	for i := range s.sessions {
		if s.sessions[i].ID == s.targetID {
			return s.sessionIndex(s.targetID)
		}
	}
	return -1
}

func (s *Session) syncTarget() bool {
	if s.sessionsMode == sessionsModeNormal {
		return true
	}
	idx := s.targetIndex()
	if idx < 0 {
		s.endEdit()
		return false
	}
	s.list.SetSelected(idx)
	item := s.selectedSessionItem()
	if s.sessionsMode == sessionsModeUpdating && item != s.renameItem {
		if s.renameItem != nil {
			item.updateTitleInput = s.renameItem.updateTitleInput
			item.sessionsMode = sessionsModeUpdating
			item.Bump()
		}
		s.renameItem = item
	}
	return true
}

func (s *Session) UpdateTitle(updated session.Session) {
	for i := range s.sessions {
		row := &s.sessions[i]
		if row.ID != updated.ID || row.TitleText() == updated.TitleText() {
			continue
		}
		*row = updated
		// NOTE: Refiltering could hide the current draft. endEdit rebuilds it.
		if s.sessionsMode == sessionsModeUpdating {
			return
		}
		var selected string
		if item := s.selectedSessionItem(); item != nil {
			selected = item.ID()
		}
		s.rebuildRows()
		s.selectSession(selected)
		s.syncTarget()
		return
	}
}

func (s *Session) removeSession(id string) {
	var newSessions []session.Session
	for _, sess := range s.sessions {
		if sess.ID == id {
			continue
		}
		newSessions = append(newSessions, sess)
	}
	s.sessions = newSessions
}

func (s *Session) deleteSessionCmd(id string) tea.Cmd {
	return func() tea.Msg {
		err := s.editor.DeleteSession(context.TODO(), id)
		if err != nil {
			return util.NewErrorMsg(err)
		}
		return nil
	}
}

func (s *Session) confirmRenameSession() Action {
	defer s.endEdit()
	id := s.targetID
	newTitle := strings.TrimSpace(s.renameItem.InputValue())
	if newTitle == "" {
		return nil
	}
	// NOTE: Only the session update confirms the write succeeded.
	return ActionCmd{s.renameSessionCmd(id, newTitle)}
}

func (s *Session) renameSessionCmd(id, title string) tea.Cmd {
	// NOTE: Bubble Tea can start the commands in any order.
	slot := s.com.SessionRenames.Reserve(id)
	editor := s.editor
	return func() tea.Msg {
		ctx := slot.Wait(context.Background())
		defer slot.Release()
		err := editor.RenameSession(ctx, id, title)
		if err != nil {
			return util.NewErrorMsg(err)
		}
		return nil
	}
}

// loadMoreAction reads the next page when the selection calls for it.
func (s *Session) loadMoreAction() Action {
	if cmd := s.maybeLoadNextPage(); cmd != nil {
		return ActionCmd{cmd}
	}
	return nil
}

// maybeLoadNextPage reads the next page when the selection nears the end of
// the loaded sessions. A filter searches every session, so it reads on until
// none are left.
func (s *Session) maybeLoadNextPage() tea.Cmd {
	if s.input.Value() != "" || s.list.Selected() >= len(s.sessions)-sessionsPreloadMargin {
		return s.loadNextPageCmd()
	}
	return nil
}

// loadNextPageCmd reads the page after the loaded sessions, unless one is
// already being read or none is left.
func (s *Session) loadNextPageCmd() tea.Cmd {
	if !s.hasMore || s.loadingPage {
		return nil
	}
	s.loadingPage = true
	after := s.next
	titleRevision := s.com.SessionTitles.Revision()
	return func() tea.Msg {
		page, err := s.editor.ListSessionPage(context.TODO(), after, SessionsPageSize)
		return SessionsPageMsg{titleRevision: titleRevision, After: after, Page: page, Err: err}
	}
}

// AppendPage adds a page read by [Session.loadNextPageCmd] to the list. It
// returns the command that reads the page after it, if one is due.
func (s *Session) AppendPage(msg SessionsPageMsg) tea.Cmd {
	if !s.loadingPage || msg.After != s.next {
		return nil
	}
	s.loadingPage = false
	if msg.Err != nil {
		return util.ReportWarn("Could not load more sessions: " + msg.Err.Error())
	}
	s.com.SessionTitles.ApplyPageSince(msg.titleRevision, msg.Page)
	s.sessions = append(s.sessions, msg.Page.Sessions...)
	s.next = msg.Page.Next
	s.hasMore = msg.Page.HasMore
	s.list.AppendItems(sessionItems(s.com.Styles, s.sessionsMode, s.showTranslation, msg.Page.Sessions...)...)
	if s.sessionsMode != sessionsModeNormal {
		s.syncTarget()
	} else if s.list.Selected() < 0 && s.list.SelectFirst() {
		// NOTE: An empty result can leave the scroll offset at -1.
		s.list.ScrollToTop()
	}
	return s.maybeLoadNextPage()
}

// ShortHelp implements [help.KeyMap].
func (s *Session) ShortHelp() []key.Binding {
	switch s.sessionsMode {
	case sessionsModeDeleting:
		return []key.Binding{
			s.keyMap.ConfirmDelete,
			s.keyMap.CancelDelete,
		}
	case sessionsModeUpdating:
		return []key.Binding{
			s.keyMap.ConfirmRename,
			s.keyMap.CancelRename,
		}
	default:
		return []key.Binding{
			s.keyMap.UpDown,
			s.keyMap.Rename,
			s.keyMap.Delete,
			s.keyMap.Select,
			s.keyMap.Close,
		}
	}
}

// FullHelp implements [help.KeyMap].
func (s *Session) FullHelp() [][]key.Binding {
	m := [][]key.Binding{}
	slice := []key.Binding{
		s.keyMap.UpDown,
		s.keyMap.Rename,
		s.keyMap.Delete,
		s.keyMap.Select,
		s.keyMap.Close,
	}

	switch s.sessionsMode {
	case sessionsModeDeleting:
		slice = []key.Binding{
			s.keyMap.ConfirmDelete,
			s.keyMap.CancelDelete,
		}
	case sessionsModeUpdating:
		slice = []key.Binding{
			s.keyMap.ConfirmRename,
			s.keyMap.CancelRename,
		}
	}
	for i := 0; i < len(slice); i += 4 {
		end := min(i+4, len(slice))
		m = append(m, slice[i:end])
	}
	return m
}
