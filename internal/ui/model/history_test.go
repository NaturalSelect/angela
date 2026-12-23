package model

import (
	"strings"
	"testing"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// newHistoryTestWorkspace returns the mock equivalent of the old
// historyWorkspace fake: an empty config and permission requests never
// skipped, with any other workspace call failing the test.
func newHistoryTestWorkspace(t *testing.T) *MockWorkspace {
	t.Helper()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{}).AnyTimes()
	ws.EXPECT().PermissionMode().Return(permission.ModeManual).AnyTimes()
	return ws
}

func TestPromptHistoryIgnoresLateLoads(t *testing.T) {
	t.Parallel()
	m, ws := newMockBusyUI(t)
	ws.EXPECT().ListUserMessages(gomock.Any(), "s1").Return([]message.Message{prompt("old", 1)}, nil)
	old := m.loadPromptHistory()().(promptHistoryLoadedMsg)
	m.session = &session.Session{ID: "s2"}
	ws.EXPECT().ListUserMessages(gomock.Any(), "s2").Return([]message.Message{prompt("other", 2)}, nil)
	other := m.loadPromptHistory()().(promptHistoryLoadedMsg)
	m.session = &session.Session{ID: "s1"}
	ws.EXPECT().ListUserMessages(gomock.Any(), "s1").Return([]message.Message{prompt("prior", 3)}, nil)
	prior := m.loadPromptHistory()().(promptHistoryLoadedMsg)
	ws.EXPECT().ListUserMessages(gomock.Any(), "s1").Return([]message.Message{{
		Role: message.User, Parts: []message.ContentPart{message.ShellCommand{Command: "pwd"}},
	}}, nil)
	latest := m.loadPromptHistory()().(promptHistoryLoadedMsg)
	require.Equal(t, "s1", latest.sessionID)
	m.applyPromptHistory(latest)
	require.Equal(t, []editorText{{text: "pwd", shell: true}}, m.promptHistory.messages)
	m.promptHistory.index = 0
	m.promptHistory.draft = editorText{text: "keep"}
	for _, stale := range []promptHistoryLoadedMsg{prior, other, old, {sessionID: "s2", gen: latest.gen}} {
		m.applyPromptHistory(stale)
		require.Equal(t, []editorText{{text: "pwd", shell: true}}, m.promptHistory.messages)
		require.Equal(t, 0, m.promptHistory.index)
		require.Equal(t, "keep", m.promptHistory.draft.text)
	}
	m.session = nil
	m.loadPromptHistory()
	require.Empty(t, m.promptHistory.messages, "session history must not leak onto the landing page")
}

func TestShellHistoryRefreshKeepsNavigationAndDraft(t *testing.T) {
	t.Parallel()
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	ws.EXPECT().ListUserMessages(gomock.Any(), "s1").Return([]message.Message{
		{Role: message.User, Translation: "!literal", Parts: []message.ContentPart{message.TextContent{Text: "working"}}},
		{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "older"}}},
	}, nil)
	m.Update(m.loadPromptHistory()())
	m.enqueueShellCommand("pwd", false)
	m.setEditorText(editorText{text: "!unsent"})
	m.textarea.MoveToBegin()
	m.handleKeyPressMsg(keyMsg("up"))
	require.Equal(t, editorText{text: "!literal"}, m.currentEditorText())

	ws.EXPECT().ListUserMessages(gomock.Any(), "s1").Return([]message.Message{{
		Role: message.User, Parts: []message.ContentPart{message.ShellCommand{Command: "pwd"}},
	}}, nil)
	q := m.bangQueues["s1"]
	for _, cmd := range m.handleShellResult(shellResultMsg{SessionID: "s1", PendingID: q.pending.ID()}) {
		if cmd != nil {
			if msg, ok := cmd().(promptHistoryLoadedMsg); ok {
				m.Update(msg)
			}
		}
	}
	require.True(t, m.historyPrev())
	require.Equal(t, "older", m.textarea.Value())
	require.Equal(t, editorText{text: "!unsent"}, m.captureDraft().editorText)
	m.handleKeyPressMsg(keyMsg("esc"))
	require.Equal(t, editorText{text: "!unsent"}, m.currentEditorText())
	require.True(t, m.historyPrev())
	require.Equal(t, editorText{text: "pwd", shell: true}, m.currentEditorText())
	require.True(t, m.historyNext())
	require.Equal(t, editorText{text: "!unsent"}, m.currentEditorText())
}

func TestHistoryRecallsConsecutiveShellCommands(t *testing.T) {
	t.Parallel()

	u := newTestUI()
	u.com.Workspace = newHistoryTestWorkspace(t)
	u.promptHistory.messages = []editorText{{text: "echo one", shell: true}, {text: "echo two", shell: true}}
	u.promptHistory.index = -1

	require.True(t, u.historyPrev())
	require.True(t, u.bangMode)
	require.Equal(t, "echo one", u.textarea.Value())

	require.True(t, u.historyPrev())
	require.True(t, u.bangMode)
	require.Equal(t, "echo two", u.textarea.Value())
}

// TestHandleHistoryUpDownNavigateWithinWrappedLine guards against a
// regression where a single line long enough to soft-wrap into several
// visual rows could not be navigated with the up/down arrows: the start
// or end of any wrapped row looked identical to the true start/end of the
// input, so every press either jumped into prompt history or snapped to
// the line boundary instead of moving the cursor (and the view) one row
// at a time.
func TestHandleHistoryUpDownNavigateWithinWrappedLine(t *testing.T) {
	t.Parallel()

	u := newTestUI()
	u.com.Workspace = newHistoryTestWorkspace(t)
	u.textarea.SetWidth(20)
	u.textarea.SetValue(strings.Repeat("word ", 60))
	u.promptHistory.messages = []editorText{{text: "previous message"}}
	u.promptHistory.index = -1

	require.Greater(t, u.textarea.LineInfo().Height, 2,
		"value must wrap into several visual rows for this test to be meaningful")

	// Move to the start of the second visual row: it looks like the start
	// of the input by column offset alone, but it is not the first row.
	u.textarea.SetCursorColumn(0)
	u.textarea.CursorDown()
	secondRowStart := u.textarea.LineInfo()
	require.Equal(t, 1, secondRowStart.RowOffset)
	require.Equal(t, 0, secondRowStart.ColumnOffset)

	// Up must move the cursor into the first row, not jump to history.
	u.handleHistoryUp(keyMsg("up"))
	require.Equal(t, 0, u.textarea.LineInfo().RowOffset)
	require.Equal(t, -1, u.promptHistory.index, "history must not activate from inside a wrapped line")

	// Move to the end of the first visual row: it looks like the end of
	// the input by char offset alone, but it is not the last row.
	u.textarea.SetCursorColumn(secondRowStart.StartColumn - 1)
	require.Equal(t, 0, u.textarea.LineInfo().RowOffset)

	// Down must move the cursor into the second row, not jump to history.
	u.handleHistoryDown(keyMsg("down"))
	require.Equal(t, 1, u.textarea.LineInfo().RowOffset)
	require.Equal(t, -1, u.promptHistory.index, "history must not activate from inside a wrapped line")
}
