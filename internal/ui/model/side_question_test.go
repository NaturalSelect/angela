package model

import (
	"errors"
	"image"
	"strings"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/editorcontext"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

func completedSideQuestion(m *UI) *chat.SideQuestionItem {
	item := chat.NewPendingSideQuestionItem(m.com.Styles, "why?")
	item.Complete(message.SideExchange{
		Question: message.BilingualText{Working: "why?", Communication: "为什么？"},
		Answer:   message.BilingualText{Working: "because", Communication: "因为"},
	})
	return item
}

func TestSideQuestionDialogResize(t *testing.T) {
	t.Parallel()

	m := newHandleDialogUI(t, NewMockWorkspace(gomock.NewController(t)))
	m.handleDialogMsg(dialog.ActionAskSideQuestion{SessionID: "current"})
	form := m.dialog.DialogLast()
	const question = "Why does the editor keep the old selection after switching files"
	form.HandleMsg(tea.PasteMsg{Content: question + "?"})
	form.HandleMsg(tea.KeyPressMsg{Code: tea.KeyLeft})

	for _, tc := range []struct {
		width, height int
		visible       string
	}{
		{80, 12, question},
		{40, 12, "switching files"},
		{100, 10, question},
		{160, 24, question},
	} {
		scr := uv.NewScreenBuffer(tc.width, tc.height)
		cur := m.dialog.Draw(scr, scr.Bounds())
		view := ansi.Strip(scr.Render())
		require.NotNil(t, cur)
		require.Contains(t, view, "Side Question")
		require.Contains(t, view, "╯")
		require.True(t, image.Pt(cur.X, cur.Y).In(scr.Bounds()))
		require.Contains(t, strings.Split(view, "\n")[cur.Y], tc.visible+"?", "%dx%d\n%s", tc.width, tc.height, view)
		require.Equal(t, "?", scr.CellAt(cur.X, cur.Y).Content)
	}
	form.HandleMsg(tea.PasteMsg{Content: " in VS Code"})
	want := question + " in VS Code?"
	require.Equal(t, dialog.ActionAskSideQuestion{SessionID: "current", Question: want}, form.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
}

func TestSideQuestionHeaderClick(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		button     tea.MouseButton
		beforeTick func(*UI, *chat.SideQuestionItem)
		folds      bool
	}{
		{name: "left", button: tea.MouseLeft, folds: true},
		{name: "right", button: tea.MouseRight},
		{name: "middle", button: tea.MouseMiddle},
		{name: "keyboard navigation", button: tea.MouseLeft, beforeTick: func(m *UI, _ *chat.SideQuestionItem) {
			m.Update(tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift})
		}},
		{name: "replacement at same index", button: tea.MouseLeft, beforeTick: func(m *UI, second *chat.SideQuestionItem) {
			m.chat.SetMessages(second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m, _ := newMockBusyUI(t)
				warmCaches(m, false)
				first, second := completedSideQuestion(m), completedSideQuestion(m)
				m.chat.SetMessages(first, second)
				m.updateLayoutAndSize()
				row, col := visiblePosition(t, m, "why?")
				click := tea.MouseClickMsg{X: m.layout.main.Min.X + col, Y: m.layout.main.Min.Y + row, Button: tc.button}
				_, cmd := m.Update(click)
				m.Update(tea.MouseReleaseMsg(click))
				if tc.button == tea.MouseLeft {
					require.NotNil(t, cmd)
					require.Same(t, first, m.chat.SelectedItem())
				}
				if tc.beforeTick != nil {
					tc.beforeTick(m, second)
					require.Same(t, second, m.chat.SelectedItem())
				}
				if cmd != nil {
					msg := cmd()
					require.IsType(t, DelayedClickMsg{}, msg)
					m.Update(msg)
				}
				if tc.folds {
					require.NotContains(t, renderedItem(first), "because")
				} else {
					require.Contains(t, renderedItem(first), "because")
				}
				require.Contains(t, renderedItem(second), "because")
			})
		})
	}
}

func TestSideQuestionCopyCodeBlocks(t *testing.T) {
	t.Parallel()

	m := newTestUI()
	m.width = 60
	question := "How do I print the value from this function and then run it from the command line?"
	code := "func main() {\n\tprintln(42)\n}"
	item := chat.NewPendingSideQuestionItem(m.com.Styles, question)
	item.Complete(message.SideExchange{
		Question: message.BilingualText{Working: question},
		Answer: message.BilingualText{
			Working:       "Try this:\n\n```go\n" + code + "\n```\n\n```sh\ngo run .\n```",
			Communication: "```sh\ngo run main.go\n```",
		},
	})
	m.chat.SetMessages(item)
	m.updateLayoutAndSize()
	m.chat.Focus()

	checkCopy := func(cmd tea.Cmd, want string) {
		t.Helper()
		require.NotNil(t, cmd)
		batch, ok := cmd().(tea.BatchMsg)
		require.True(t, ok)
		require.NotEmpty(t, batch)
		seq := sequencedCmds(batch[0]())
		require.NotEmpty(t, seq)
		require.Equal(t, tea.SetClipboard(want)(), seq[0]())
	}

	row, col := visiblePosition(t, m, "Copy 2")
	// NOTE: Selecting text renders the item without its left bar.
	item.RawRender(m.chat.list.Width())
	handled, cmd := m.chat.HandleMouseDown(col, row)
	require.True(t, handled)
	require.False(t, m.chat.mouseDown)
	checkCopy(cmd, "go run .")
	visiblePosition(t, m, "Copied")
	visiblePosition(t, m, "Copy 1")
	m.chat.ExpireCodeBlockCopied(chat.CodeBlockCopiedExpiredMsg{ItemID: item.ID(), Seq: 1})
	visiblePosition(t, m, "Copy 2")

	first := tea.KeyPressMsg{Code: '1', Text: "1"}
	handled, cmd = m.chat.HandleKeyMsg(first)
	require.True(t, handled)
	checkCopy(cmd, code)
	m.chat.ToggleExpandedSelectedItem()
	handled, cmd = m.chat.HandleKeyMsg(first)
	require.False(t, handled)
	require.Nil(t, cmd)

	m.chat.SetShowTranslation(true)
	m.chat.ToggleExpandedSelectedItem()
	visiblePosition(t, m, "Copy 1")
	handled, cmd = m.chat.HandleKeyMsg(first)
	require.True(t, handled)
	checkCopy(cmd, "go run main.go")
}

func TestSideQuestionCopyVisibleText(t *testing.T) {
	t.Parallel()

	m := newTestUI()
	item := completedSideQuestion(m)
	m.chat.SetMessages(item)
	m.chat.SelectFirst()
	m.chat.Focus()
	checkCopy := func(key rune, want string) {
		t.Helper()
		handled, cmd := m.chat.HandleKeyMsg(tea.KeyPressMsg{Code: key, Text: string(key)})
		require.True(t, handled)
		require.NotNil(t, cmd)
		// NOTE: Inspect OSC 52 without writing to the system clipboard.
		seq := sequencedCmds(cmd())
		require.NotEmpty(t, seq)
		require.Equal(t, tea.SetClipboard(want)(), seq[0]())
	}
	checkCopy('c', "? why?\nbecause")
	m.chat.ToggleExpandedSelectedItem()
	checkCopy('y', "? why?")
	m.chat.SetShowTranslation(true)
	checkCopy('c', "? 为什么？")
	m.chat.ToggleExpandedSelectedItem()
	checkCopy('y', "? 为什么？\n因为")
}

// drainForSideQuestionAnswered runs cmd and everything it batches (the
// scroll/animation start cmds askSideQuestion also returns), returning the
// sideQuestionAnsweredMsg produced by the async fetch.
func drainForSideQuestionAnswered(t *testing.T, cmd tea.Cmd) sideQuestionAnsweredMsg {
	t.Helper()

	var found *sideQuestionAnsweredMsg
	var walk func(tea.Cmd)
	walk = func(c tea.Cmd) {
		if c == nil {
			return
		}
		switch m := c().(type) {
		case sideQuestionAnsweredMsg:
			found = &m
		case tea.BatchMsg:
			for _, sub := range m {
				walk(sub)
			}
		}
	}
	walk(cmd)
	require.NotNil(t, found, "expected a sideQuestionAnsweredMsg somewhere in the batch")
	return *found
}

func TestAskSideQuestion_CapturesEditorContextAtSubmission(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	m.vscode = editorcontext.Snapshot{
		Connected: true, ActiveFile: "current.go", RecentFiles: []string{"previous.go"},
		Selection: &editorcontext.Selection{StartLine: 3, EndLine: 4, Text: "selected code"},
	}
	snapshot := message.PromptContext(m.vscode.Notice())
	require.NotEmpty(t, snapshot)
	ws.EXPECT().AgentAskSideQuestion(gomock.Any(), "s1", "explain this", snapshot)
	local := m.askSideQuestion("s1", "explain this")
	m.vscode.Selection.Text = "different code"
	m.vscode.RecentFiles[0] = "different.go"
	drainForSideQuestionAnswered(t, local)

	m.control.applying = &remote.Controls{}
	ws.EXPECT().AgentAskSideQuestion(gomock.Any(), "s1", "remote question", message.PromptContext(""))
	cmd := m.askSideQuestion("s1", "remote question")
	m.control.applying = nil
	drainForSideQuestionAnswered(t, cmd)
}

// TestAskSideQuestion_CompletesChatItemOnSuccess verifies that
// askSideQuestion appends a pending chat item without touching the
// main-turn busy state, and that feeding its answer back through Update
// completes that same item in place.
func TestAskSideQuestion_CompletesChatItemOnSuccess(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().AgentAskSideQuestion(gomock.Any(), "s1", "what now?", message.PromptContext("")).Return(message.SideExchange{Question: message.BilingualText{Working: "what now?"}, Answer: message.BilingualText{Working: "the answer"}}, nil)

	m := newBusyUIWithWorkspace(ws)
	busyBefore := m.isAgentBusy()

	cmd := m.askSideQuestion("s1", "what now?")
	require.False(t, m.dialog.HasDialogs(), "askSideQuestion must not open any dialog")
	require.Equal(t, busyBefore, m.isAgentBusy(), "a side question must not affect the main-turn busy state")

	answered := drainForSideQuestionAnswered(t, cmd)
	require.NoError(t, answered.err)
	require.Equal(t, "the answer", answered.exchange.Answer.Working)

	m.Update(answered)

	item, ok := m.chat.MessageItem(answered.pendingID).(*chat.SideQuestionItem)
	require.True(t, ok, "expected the pending item to still be a *chat.SideQuestionItem")
	require.True(t, item.Finished())
	require.Contains(t, ansi.Strip(item.Render(80)), "the answer")
}

// TestAskSideQuestion_FailsChatItemOnError verifies a failed fetch is
// shown on the same chat item instead of a toast, since the item is
// still there to show it on.
func TestAskSideQuestion_FailsChatItemOnError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().AgentAskSideQuestion(gomock.Any(), "s1", "what now?", message.PromptContext("")).Return(message.SideExchange{}, errors.New("boom"))

	m := newBusyUIWithWorkspace(ws)

	cmd := m.askSideQuestion("s1", "what now?")
	answered := drainForSideQuestionAnswered(t, cmd)
	require.Error(t, answered.err)

	m.Update(answered)

	item, ok := m.chat.MessageItem(answered.pendingID).(*chat.SideQuestionItem)
	require.True(t, ok)
	require.True(t, item.Finished())
	require.Contains(t, ansi.Strip(item.Render(80)), "boom")
}

// TestUpdate_SideQuestionAnswered_MissingItemReportsError verifies that
// when the pending chat item is gone by the time the answer arrives (for
// example the session was switched while the fetch was in flight) and the
// fetch failed, the error is still surfaced as a toast instead of being
// silently dropped.
func TestUpdate_SideQuestionAnswered_MissingItemReportsError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return((*config.Config)(nil)).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()

	m := newBusyUIWithWorkspace(ws)
	_, cmd := m.Update(sideQuestionAnsweredMsg{pendingID: "does-not-exist", sessionID: "s1", err: errors.New("boom")})

	require.NotNil(t, cmd)
	require.True(t, containsErrorInfoMsg(cmd()), "the error must be reported as a toast")
}

// containsErrorInfoMsg reports whether msg is an error util.InfoMsg, or a
// tea.BatchMsg containing one, since Update batches side effects together
// with whatever else ran during the same message.
func containsErrorInfoMsg(msg tea.Msg) bool {
	switch m := msg.(type) {
	case util.InfoMsg:
		return m.Type == util.InfoTypeError
	case tea.BatchMsg:
		for _, sub := range m {
			if sub != nil && containsErrorInfoMsg(sub()) {
				return true
			}
		}
	}
	return false
}
