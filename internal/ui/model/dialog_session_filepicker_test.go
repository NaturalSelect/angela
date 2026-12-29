package model

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// openSessions runs the session listing the way the Bubble Tea runtime
// would: the opener's command reads the sessions, and its message is
// delivered back to Update, which opens the dialog.
func openSessions(t *testing.T, m *UI) {
	t.Helper()

	cmd := m.openSessionsDialog()
	require.NotNil(t, cmd)
	msg := cmd()
	require.IsType(t, sessionsListedMsg{}, msg)
	m.Update(msg)
}

// sessionsDlgThreeSessions opens the Sessions dialog on top of a
// three-session workspace, with the currently active session ("s1")
// as the first / already-selected item.
func sessionsDlgThreeSessions(t *testing.T) *UI {
	t.Helper()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	sessions := []session.Session{
		{ID: "s1", Title: "One"},
		{ID: "s2", Title: "Two"},
		{ID: "s3", Title: "Three"},
	}
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: sessions}, nil)

	openSessions(t, m)
	return m
}

// ---------------------------------------------------------------------
// Sessions dialog: open guards / errors
// ---------------------------------------------------------------------

func TestSessionsDialog_OpenListSessionsErrorReportsAndDoesNotOpen(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	boom := errors.New("list sessions failed: disk error")
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{}, boom)

	cmd := m.openSessionsDialog()
	require.NotNil(t, cmd)
	msg, ok := cmd().(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeError, msg.Type)
	require.Contains(t, msg.Msg, "list sessions failed: disk error")
	require.False(t, m.dialog.ContainsDialog(dialog.SessionsID))
}

func TestSessionsDialog_OpenEmptyListSucceedsAndSelectIsSafe(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{}, nil)

	openSessions(t, m)
	require.True(t, m.dialog.ContainsDialog(dialog.SessionsID))

	require.NotPanics(t, func() {
		action := m.dialog.Update(keyMsg("enter"))
		require.Nil(t, action, "selecting with zero sessions must not fabricate a selection")
	})
}

func TestSessionsDialog_ReopenBringsToFrontNotDuplicated(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	// Exactly once: the second open must short-circuit on
	// ContainsDialog before ever calling ListSessionPage again.
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "One"}}}, nil)

	openSessions(t, m)
	require.Nil(t, m.openSessionsDialog())
	require.True(t, m.dialog.ContainsDialog(dialog.SessionsID))

	m.dialog.CloseDialog(dialog.SessionsID)
	require.False(t, m.dialog.ContainsDialog(dialog.SessionsID),
		"a lingering duplicate would still be open after a single close")
}

// ---------------------------------------------------------------------
// Sessions dialog: delete flow
// ---------------------------------------------------------------------

func TestSessionsDialog_DeleteGatedWhenSessionBusy(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "One"}}}, nil)
	ws.EXPECT().AgentIsReady().Return(true)
	ws.EXPECT().AgentIsSessionBusy("s1").Return(true)
	// Deliberately no DeleteSession expectation: gomock fails the test
	// if the busy gate does not stop the delete.

	openSessions(t, m)
	action := m.dialog.Update(ctrlKey('x'))
	ac, ok := action.(dialog.ActionCmd)
	require.True(t, ok)
	msg, ok := ac.Cmd().(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeWarn, msg.Type)
	require.Contains(t, msg.Msg, "busy")
}

func TestSessionsDialog_DeleteNotBusyThenConfirmDeletesSession(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		agentReady bool
	}{
		{"agent not ready short-circuits the busy check", false},
		{"agent ready but this session is idle", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			ws := NewMockWorkspace(ctrl)
			m := newDialogUI(t, ws)
			ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "One"}}}, nil)
			ws.EXPECT().AgentIsReady().Return(tt.agentReady)
			if tt.agentReady {
				ws.EXPECT().AgentIsSessionBusy("s1").Return(false)
			}
			ws.EXPECT().DeleteSession(gomock.Any(), "s1").Return(nil)

			openSessions(t, m)
			require.Nil(t, m.dialog.Update(ctrlKey('x')), "entering delete-confirm mode returns no action")

			action := m.dialog.Update(keyMsg("y"))
			ac, ok := action.(dialog.ActionCmd)
			require.True(t, ok)
			require.Nil(t, ac.Cmd())
		})
	}
}

func TestSessionsDialog_DeleteConfirmWorkspaceErrorSurfaces(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "One"}}}, nil)
	ws.EXPECT().AgentIsReady().Return(false)
	boom := errors.New("delete failed: locked")
	ws.EXPECT().DeleteSession(gomock.Any(), "s1").Return(boom)

	openSessions(t, m)
	m.dialog.Update(ctrlKey('x'))
	action := m.dialog.Update(keyMsg("y"))
	ac, ok := action.(dialog.ActionCmd)
	require.True(t, ok)
	msg, ok := ac.Cmd().(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeError, msg.Type)
	require.Contains(t, msg.Msg, "delete failed: locked")
}

func TestSessionsDialog_DeleteCancelReturnsToNormalModeAndSelectStillWorks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		cancelKey string
	}{
		{"cancel with n", "n"},
		{"cancel with esc", "esc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			ws := NewMockWorkspace(ctrl)
			m := newDialogUI(t, ws)
			ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "One"}}}, nil)
			ws.EXPECT().AgentIsReady().Return(false)
			// No DeleteSession expectation: cancelling must never call it.

			openSessions(t, m)
			m.dialog.Update(ctrlKey('x'))
			require.Nil(t, m.dialog.Update(keyMsg(tt.cancelKey)))

			action := m.dialog.Update(keyMsg("enter"))
			sel, ok := action.(dialog.ActionSelectSession)
			require.True(t, ok)
			require.Equal(t, "s1", sel.Session.ID)
		})
	}
}

// ---------------------------------------------------------------------
// Sessions dialog: rename flow
// ---------------------------------------------------------------------

func TestSessionsDialog_RenameEmptyTitleIsNoOp(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "One"}}}, nil)

	openSessions(t, m)
	m.dialog.Update(ctrlKey('r'))
	require.Nil(t, m.dialog.Update(keyMsg("enter")))
}

func TestSessionsDialog_RenameWhitespaceOnlyIsNoOp(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "One"}}}, nil)

	openSessions(t, m)
	m.dialog.Update(ctrlKey('r'))
	m.dialog.Update(keyMsg("   "))
	require.Nil(t, m.dialog.Update(keyMsg("enter")))
}

func TestSessionsDialog_RenameConfirmSavesTrimmedTitle(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "Old"}}}, nil)
	ws.EXPECT().RenameSession(gomock.Any(), "s1", "New Title").Return(nil)

	openSessions(t, m)
	m.dialog.Update(ctrlKey('r'))
	m.dialog.Update(keyMsg("  New Title  "))
	action := m.dialog.Update(keyMsg("enter"))
	ac, ok := action.(dialog.ActionCmd)
	require.True(t, ok)
	require.Nil(t, ac.Cmd())
}

func TestSessionsDialog_RenameInSubmissionOrder(t *testing.T) {
	t.Parallel()
	ws := NewMockWorkspace(gomock.NewController(t))
	m := newDialogUI(t, ws)
	synctest.Test(t, func(t *testing.T) {
		submit := func(id, title string) tea.Cmd {
			t.Helper()
			m.Update(sessionsListedMsg{page: session.Page{Sessions: []session.Session{{ID: id, Title: "Old"}}}})
			m.dialog.Update(ctrlKey('r'))
			m.dialog.Update(tea.PasteMsg{Content: title})
			action := m.dialog.Update(keyMsg("enter")).(dialog.ActionCmd)
			m.dialog.CloseDialog(dialog.SessionsID)
			return action.Cmd
		}

		first := submit("rename-target", "First")
		second := submit("rename-target", "Second")
		other := submit("rename-other", "Other")
		resume := make(chan struct{})
		ws.EXPECT().RenameSession(gomock.Any(), "rename-target", "First").DoAndReturn(func(context.Context, string, string) error {
			<-resume
			return errors.New("rename failed")
		})
		ws.EXPECT().RenameSession(gomock.Any(), "rename-target", "Second").Return(nil)
		ws.EXPECT().RenameSession(gomock.Any(), "rename-other", "Other").Return(nil)

		// NOTE: After a reopen, Bubble Tea can start the second command first.
		later := make(chan tea.Msg, 1)
		go func() { later <- second() }()
		synctest.Wait()
		require.Empty(t, later, "the later command overtook the first")
		earlier := make(chan tea.Msg, 1)
		go func() { earlier <- first() }()
		synctest.Wait()
		require.Empty(t, later, "the first rename is still translating")
		require.Nil(t, other(), "another session must not wait")
		close(resume)
		require.IsType(t, util.InfoMsg{}, <-earlier)
		require.Nil(t, <-later, "an error must release the next rename")
	})
}

func TestSessionsDialog_RenameAndRegenerationInSubmissionOrder(t *testing.T) {
	t.Parallel()
	ws := NewMockWorkspace(gomock.NewController(t))
	m := newDialogUI(t, ws)
	synctest.Test(t, func(t *testing.T) {
		m.Update(sessionsListedMsg{page: session.Page{Sessions: []session.Session{{ID: "s1", Title: "Old"}}}})
		m.dialog.Update(ctrlKey('r'))
		m.dialog.Update(tea.PasteMsg{Content: "First"})
		rename := m.dialog.Update(keyMsg("enter")).(dialog.ActionCmd)
		m.dialog.CloseDialog(dialog.SessionsID)
		regenerate := m.generateSessionTitle("s1", "Second")
		gomock.InOrder(
			ws.EXPECT().RenameSession(gomock.Any(), "s1", "First").Return(nil),
			ws.EXPECT().AgentRegenerateTitle(gomock.Any(), "s1", "Second").Return(nil),
		)
		done := make(chan struct{})
		go func() {
			defer close(done)
			drain(regenerate)
		}()
		synctest.Wait()
		require.Nil(t, rename.Cmd())
		<-done
	})
}

func TestSessionsDialog_UpdatesDuringAndAfterReopen(t *testing.T) {
	t.Parallel()
	ws := NewMockWorkspace(gomock.NewController(t))
	m := newDialogUI(t, ws)
	m.translation.Enabled = true
	old := session.Session{ID: "inactive", Title: "Old", TitleTranslation: "旧标题"}
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{old}}, nil)
	update := func(title, translation string) {
		m.Update(pubsub.Event[session.Session]{Type: pubsub.UpdatedEvent, Payload: session.Session{ID: old.ID, Title: title, TitleTranslation: translation}})
	}
	// NOTE: The load and update can share a clock tick on Windows.
	synctest.Test(t, func(*testing.T) {
		page := m.openSessionsDialog()()
		update("New", "新标题")
		m.Update(page)
	})
	d := m.dialog.Dialog(dialog.SessionsID)
	panel, ok := dialog.RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, "新标题", panel.Options[0].Label)
	m.dialog.Update(tea.PasteMsg{Content: "新"})
	update("Login", "登录")
	panel, ok = dialog.RemotePanel(d)
	require.True(t, ok)
	require.Empty(t, panel.Options)
	m.dialog.Update(keyMsg("backspace"))
	m.dialog.Update(tea.PasteMsg{Content: "登录"})
	panel, ok = dialog.RemotePanel(d)
	require.True(t, ok)
	require.Len(t, panel.Options, 1)
	require.Equal(t, "登录", panel.Options[0].Label)
}

func TestSessionsDialog_TitleChangesDuringPagination(t *testing.T) {
	t.Parallel()
	ws := NewMockWorkspace(gomock.NewController(t))
	m := newDialogUI(t, ws)
	synctest.Test(t, func(t *testing.T) {
		first := session.Page{
			Sessions: []session.Session{{ID: "first", Title: "First"}},
			Next:     session.PageCursor{ID: "first"},
			HasMore:  true,
		}
		next := session.Page{Sessions: []session.Session{{ID: "second", Title: "Second"}, {ID: "third", Title: "Third"}}}
		ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(first, nil)
		ws.EXPECT().ListSessionPage(gomock.Any(), first.Next, dialog.SessionsPageSize).Return(next, nil)
		openSessions(t, m)

		m.Update(pubsub.Event[session.Session]{Type: pubsub.UpdatedEvent, Payload: session.Session{ID: "second", Title: "Before"}})
		load := m.dialog.Update(keyMsg("down")).(dialog.ActionCmd)
		m.Update(pubsub.Event[session.Session]{Type: pubsub.UpdatedEvent, Payload: session.Session{ID: "third", Title: "After"}})
		m.Update(load.Cmd())

		panel, ok := dialog.RemotePanel(m.dialog.Dialog(dialog.SessionsID))
		require.True(t, ok)
		require.Len(t, panel.Options, 3)
		require.Equal(t, "Second", panel.Options[1].Label)
		require.Equal(t, "After", panel.Options[2].Label)
	})
}

func TestSessionsDialog_RenameConfirmWorkspaceErrorSurfaces(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	old := session.Session{ID: "s1", Title: "Old", TitleTranslation: "旧标题", TitleWorkingLanguage: "English"}
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{old}}, nil)
	boom := errors.New("rename failed: conflict")
	ws.EXPECT().RenameSession(gomock.Any(), "s1", "Renamed").Return(boom)

	openSessions(t, m)
	m.dialog.Update(ctrlKey('r'))
	m.dialog.Update(keyMsg("Renamed"))
	action := m.dialog.Update(keyMsg("enter"))
	ac, ok := action.(dialog.ActionCmd)
	require.True(t, ok)
	msg, ok := ac.Cmd().(util.InfoMsg)
	require.True(t, ok)
	require.Equal(t, util.InfoTypeError, msg.Type)
	require.Contains(t, msg.Msg, "rename failed: conflict")
	require.Equal(t, old, m.dialog.Update(keyMsg("enter")).(dialog.ActionSelectSession).Session)
}

func TestSessionsDialog_RenameCancelDiscardsInput(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().ListSessionPage(gomock.Any(), session.PageCursor{}, dialog.SessionsPageSize).Return(session.Page{Sessions: []session.Session{{ID: "s1", Title: "One"}}}, nil)

	openSessions(t, m)
	m.dialog.Update(ctrlKey('r'))
	m.dialog.Update(keyMsg("abc"))
	require.Nil(t, m.dialog.Update(keyMsg("esc")))

	action := m.dialog.Update(keyMsg("enter"))
	sel, ok := action.(dialog.ActionSelectSession)
	require.True(t, ok)
	require.Equal(t, "One", sel.Session.Title,
		"the discarded edit must never have touched the underlying session")
}

// ---------------------------------------------------------------------
// Sessions dialog: navigation / filter
// ---------------------------------------------------------------------

func TestSessionsDialog_NavigationWrapsAcrossSessions(t *testing.T) {
	t.Parallel()

	t.Run("previous from first wraps to last", func(t *testing.T) {
		t.Parallel()
		m := sessionsDlgThreeSessions(t)
		m.dialog.Update(keyMsg("up"))
		action := m.dialog.Update(keyMsg("enter"))
		sel, ok := action.(dialog.ActionSelectSession)
		require.True(t, ok)
		require.Equal(t, "s3", sel.Session.ID)
	})

	t.Run("next three times wraps back to first", func(t *testing.T) {
		t.Parallel()
		m := sessionsDlgThreeSessions(t)
		m.dialog.Update(keyMsg("down"))
		m.dialog.Update(keyMsg("down"))
		m.dialog.Update(keyMsg("down"))
		action := m.dialog.Update(keyMsg("enter"))
		sel, ok := action.(dialog.ActionSelectSession)
		require.True(t, ok)
		require.Equal(t, "s1", sel.Session.ID)
	})
}

func TestSessionsDialog_FilterAdversarialInputDoesNotPanic(t *testing.T) {
	t.Parallel()

	adversarial := []string{
		"", " ", "\t\n", "(a)[b].*\\c+", "日本語🎉テスト", stringsRepeat("x", 500),
	}
	for _, s := range adversarial {
		t.Run(truncateForName(s), func(t *testing.T) {
			t.Parallel()
			m := sessionsDlgThreeSessions(t)
			require.NotPanics(t, func() {
				if s != "" {
					m.dialog.Update(keyMsg(s))
				}
				m.dialog.Update(keyMsg("enter"))
			})
		})
	}
}

// ---------------------------------------------------------------------
// FilePicker dialog
// ---------------------------------------------------------------------

func TestFilePickerDialog_OpenSucceedsAndInitializes(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().WorkingDir().Return(t.TempDir())

	cmd := m.openFilesDialog()
	require.True(t, m.dialog.ContainsDialog(dialog.FilePickerID))
	if cmd != nil {
		require.NotPanics(t, func() { cmd() })
	}
}

func TestFilePickerDialog_ReopenBringsToFrontNotDuplicated(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	// Exactly once: the second open must short-circuit before
	// constructing (and re-querying WorkingDir for) a new picker.
	ws.EXPECT().WorkingDir().Return(t.TempDir())

	m.openFilesDialog()
	m.openFilesDialog()
	require.True(t, m.dialog.ContainsDialog(dialog.FilePickerID))

	m.dialog.CloseDialog(dialog.FilePickerID)
	require.False(t, m.dialog.ContainsDialog(dialog.FilePickerID),
		"a lingering duplicate would still be open after a single close")
}

func TestFilePickerDialog_CloseKeyReturnsActionClose(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().WorkingDir().Return(t.TempDir())
	m.openFilesDialog()

	action := m.dialog.Update(keyMsg("esc"))
	require.Equal(t, dialog.ActionClose{}, action)
}

func TestFilePickerDialog_AltEscAlsoCloses(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().WorkingDir().Return(t.TempDir())
	m.openFilesDialog()

	action := m.dialog.Update(tea.KeyPressMsg{Code: tea.KeyEscape, Mod: tea.ModAlt})
	require.Equal(t, dialog.ActionClose{}, action)
}

func TestFilePickerDialog_SetImageCapabilitiesNilIsSafe(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	ws.EXPECT().WorkingDir().Return(t.TempDir())

	fp, _ := dialog.NewFilePicker(m.com, m.com.Workspace, m.attachmentExtensions())
	require.NotPanics(t, func() { fp.SetImageCapabilities(nil) })
}

func TestFilePickerDialog_WorkingDirFallsBackToOSGetwdWhenWorkspaceEmpty(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	// Called twice: once by NewFilePicker's own constructor, once by
	// the direct call below exercising the same wrapper method.
	ws.EXPECT().WorkingDir().Return("").Times(2)

	fp, _ := dialog.NewFilePicker(m.com, m.com.Workspace, m.attachmentExtensions())
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, cwd, fp.WorkingDir())
}

func TestFilePickerDialog_WorkingDirUsesWorkspaceDirWhenSet(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	m := newDialogUI(t, ws)
	dir := t.TempDir()
	ws.EXPECT().WorkingDir().Return(dir).Times(2)

	fp, _ := dialog.NewFilePicker(m.com, m.com.Workspace, m.attachmentExtensions())
	require.Equal(t, dir, fp.WorkingDir())
}
