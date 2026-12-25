package model

import (
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// newDurationUI is a UI whose config can name a model, which the end-of-turn
// footer needs to render.
func newDurationUI(t *testing.T) *UI {
	t.Helper()

	ws := NewMockWorkspace(gomock.NewController(t))
	cfg := &config.Config{Providers: csync.NewMap[string, config.ProviderConfig]()}
	ws.EXPECT().Config().Return(cfg).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	return newBusyUIWithWorkspace(ws)
}

func endOfTurnReply(id string, createdAt, finishedAt int64) message.Message {
	return message.Message{
		ID:        id,
		SessionID: "s1",
		Role:      message.Assistant,
		CreatedAt: createdAt,
		Parts: []message.ContentPart{
			message.TextContent{Text: "done"},
			message.Finish{Reason: message.FinishReasonEndTurn, Time: finishedAt},
		},
	}
}

func prompt(id string, createdAt int64) message.Message {
	return message.Message{
		ID:        id,
		SessionID: "s1",
		Role:      message.User,
		CreatedAt: createdAt,
		Parts:     []message.ContentPart{message.TextContent{Text: "go"}},
	}
}

func TestChatShowTranslationAppliesToAllPages(t *testing.T) {
	t.Parallel()
	m := newTestUI()
	m.chat.SetSize(90, 25)
	m.chat.SetShowTranslation(true)
	p := prompt("prompt", 1)
	p.Translation = "开始"
	reply := endOfTurnReply("reply", 2, 3)
	reply.Translation = "完成"
	older := prompt("older", 0)
	older.Parts = []message.ContentPart{message.TextContent{Text: "previous"}}
	older.Translation = "上一条"
	m.chat.SetMessages(chat.NewUserMessageItem(m.com.Styles, &p, nil))
	m.chat.AppendMessages(chat.NewAssistantMessageItem(m.com.Styles, &reply))
	m.chat.PrependMessages(chat.NewUserMessageItem(m.com.Styles, &older, nil))
	m.chat.ScrollToBottom()

	for _, show := range []bool{true, false, true} {
		m.chat.SetShowTranslation(show)
		require.Equal(t, show, m.chat.ShowTranslation())
		view := ansi.Strip(m.chat.list.Render())
		for _, msg := range []*message.Message{&p, &reply, &older} {
			item := m.chat.MessageItem(msg.ID)
			require.Contains(t, view, msg.DisplayText(show))
			require.NotContains(t, view, msg.DisplayText(!show))
			require.Contains(t, ansi.Strip(item.RawRender(90)), msg.DisplayText(show))
			require.Equal(t, msg.DisplayText(show), chat.RemoteItem(item, 1024).Text)

			// NOTE: Inspect OSC 52 without changing the clipboard.
			handled, cmd := item.(chat.KeyEventHandler).HandleKeyEvent(tea.KeyPressMsg{Code: 'y', Text: "y"})
			require.True(t, handled)
			require.NotNil(t, cmd)
			seq := sequencedCmds(cmd())
			require.NotEmpty(t, seq)
			require.Equal(t, tea.SetClipboard(msg.DisplayText(show))(), seq[0]())
		}
	}
}

func TestUpdateSessionMessageRefreshesTranslation(t *testing.T) {
	t.Parallel()
	m := newDurationUI(t)
	m.chat.SetSize(90, 25)
	m.chat.SetShowTranslation(true)
	for _, msg := range []message.Message{prompt("prompt", 1), endOfTurnReply("reply", 2, 3)} {
		m.appendSessionMessage(msg)
		item := m.chat.MessageItem(msg.ID)
		require.Contains(t, renderedItem(item), msg.Content().Text)
		msg.Translation = "新译文"
		m.updateSessionMessage(msg)
		require.Same(t, item, m.chat.MessageItem(msg.ID))
		require.Contains(t, renderedItem(item), msg.Translation)
		require.NotContains(t, renderedItem(item), msg.Content().Text)

		m.chat.SetShowTranslation(false)
		msg.Translation = "更新后的译文"
		m.updateSessionMessage(msg)
		require.Contains(t, renderedItem(item), msg.Content().Text)
		m.chat.SetShowTranslation(true)
		require.Contains(t, renderedItem(item), msg.Translation)
	}
}

func TestLateTranslationOnlyUpdatesVisibleReply(t *testing.T) {
	t.Parallel()
	m := newDurationUI(t)
	m.chat.SetSize(90, 25)
	m.chat.SetShowTranslation(true)
	reply := endOfTurnReply("reply", 2, 3)
	m.appendSessionMessage(reply)
	old := reply.Clone()
	old.Translation = "完成"
	old.Parts = append(old.Parts, message.ToolCall{ID: "old-tool", Name: "Read"})
	ev := pubsub.Event[message.Message]{Type: message.TranslationEvent, Payload: old}
	m.handleMessageEvent(ev)
	require.Contains(t, renderedItem(m.chat.MessageItem(reply.ID)), old.Translation)
	require.Nil(t, m.chat.MessageItem("old-tool"))
	require.Nil(t, m.activeTool)
	m.chat.RemoveMessageWithToolCalls(reply.ID)
	m.handleMessageEvent(ev)
	require.Nil(t, m.chat.MessageItem(reply.ID))
	require.Nil(t, m.chat.MessageItem(chat.AssistantInfoID(reply.ID)))
	require.Nil(t, m.chat.MessageItem("old-tool"))
}

func translationEvent(id, text string) pubsub.Event[message.Message] {
	return pubsub.Event[message.Message]{
		Type:    message.TranslationEvent,
		Payload: message.Message{SessionID: "s1", ID: id, Role: message.Assistant, Translation: text},
	}
}

func TestPromptTranslationDuringTranscriptLoad(t *testing.T) {
	t.Parallel()
	m := newDurationUI(t)
	warmCaches(m, false)
	ws := m.com.Workspace.(*MockWorkspace)
	prompt := message.Message{ID: "prompt", SessionID: "s1", Role: message.User}
	prompt.SetContent("Bonjour")
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "", transcriptPageSize).
		Return(message.Page{Messages: []message.Message{prompt}}, nil)
	page := m.loadSessionMessagesCmd("s1")()
	updated := prompt.Clone()
	updated.SetContent("Hello")
	updated.Translation = "Bonjour"
	m.Update(pubsub.Event[message.Message]{Type: pubsub.UpdatedEvent, Payload: updated})
	m.Update(page)
	item := m.chat.MessageItem(prompt.ID)
	require.NotNil(t, item)
	require.Contains(t, renderedItem(item), "Hello")
	m.chat.SetShowTranslation(true)
	require.Contains(t, renderedItem(item), "Bonjour")
}

func TestTranslationDuringTranscriptLoad(t *testing.T) {
	t.Parallel()
	m := newDurationUI(t)
	warmCaches(m, false)
	ws := m.com.Workspace.(*MockWorkspace)
	reply := endOfTurnReply("reply", 2, 3)
	other := endOfTurnReply("other", 4, 5)
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "", transcriptPageSize).
		Return(message.Page{Messages: []message.Message{reply, other}}, nil).Times(3)
	stale := m.loadSessionMessagesCmd("s1")()
	m.Update(translationEvent(other.ID, "superseded"))
	page := m.loadSessionMessagesCmd("s1")()
	m.Update(translationEvent(reply.ID, "first"))
	m.Update(stale)
	m.Update(translationEvent(reply.ID, "最新译文"))
	foreign := translationEvent(reply.ID, "foreign")
	foreign.Payload.SessionID = "s2"
	m.Update(foreign)
	m.Update(translationEvent("missing", "not on this page"))
	require.Zero(t, m.chat.Len())
	m.Update(page)
	require.Nil(t, m.chat.MessageItem("missing"))
	require.Contains(t, renderedItem(m.chat.MessageItem(reply.ID)), "done")
	m.chat.SetShowTranslation(true)
	require.Contains(t, renderedItem(m.chat.MessageItem(reply.ID)), "最新译文")
	require.Contains(t, renderedItem(m.chat.MessageItem(other.ID)), "done")

	// NOTE: A reload can also replace an existing item.
	page = m.loadSessionMessagesCmd("s1")()
	m.Update(translationEvent(reply.ID, "又一译文"))
	require.Contains(t, renderedItem(m.chat.MessageItem(reply.ID)), "又一译文")
	m.Update(page)
	require.Contains(t, renderedItem(m.chat.MessageItem(reply.ID)), "又一译文")
}

func TestShellTranscriptInterleavings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		persisted   bool
		resultFirst bool
	}{
		{"read before insert, result after reload", false, false},
		{"read before insert, result before reload", false, true},
		{"read after insert, result after reload", true, false},
		{"read after insert, result before reload", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, ws := newMockBusyUI(t)
			warmCaches(m, false)
			m.enqueueShellCommand("pwd", false)
			q := m.bangQueues["s1"]
			defer q.cancel()
			live := q.pending
			result := shellResultMsg{SessionID: "s1", PendingID: live.ID(), Command: "pwd", Output: "here"}
			// NOTE: Identical commands and outputs may belong to different runs.
			row := message.Message{ID: "prior", Role: message.User, SessionID: "s1", Parts: []message.ContentPart{
				message.ShellCommand{Command: "pwd", Output: "here"},
			}}
			page := message.Page{Messages: []message.Message{row}}
			row.ID = "current"
			if tc.persisted {
				q.persisted(row.ID)
				page.Messages = append(page.Messages, row)
			}
			snapshot := snapshotOfShell(t, m, ws, page.Messages...)
			if !tc.persisted {
				q.persisted(row.ID)
			}
			m.appendSessionMessage(row)
			if tc.resultFirst {
				m.Update(result)
			}
			m.Update(snapshot)
			require.Equal(t, 2, m.chat.Len())
			require.Same(t, live, m.chat.list.ItemAt(1))
			m.Update(result)
			m.Update(snapshotOfShell(t, m, ws, page.Messages[0], row))
			require.Equal(t, 2, m.chat.Len())
			require.True(t, live.Finished())
			require.Contains(t, m.chat.list.ItemAt(1).Render(80), "here")
			require.Nil(t, m.loadingTranscript)
		})
	}
}

func snapshotOfShell(t *testing.T, m *UI, ws *MockWorkspace, rows ...message.Message) sessionMessagesMsg {
	t.Helper()
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "", transcriptPageSize).Return(message.Page{Messages: rows}, nil)
	return m.loadSessionMessagesCmd("s1")().(sessionMessagesMsg)
}

func TestShellMultipleResultsSurviveOverlappingReads(t *testing.T) {
	t.Parallel()
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	old := snapshotOfShell(t, m, ws)
	m.enqueueShellCommand("pwd", false)
	m.enqueueShellCommand("pwd", false)
	q := m.bangQueues["s1"]
	first := q.pending
	q.persisted("one")
	m.Update(shellResultMsg{SessionID: "s1", PendingID: first.ID(), Output: "one"})
	second := q.pending
	q.persisted("two")
	newer := snapshotOfShell(t, m, ws, prompt("latest", 42), message.Message{ID: "one", Role: message.User, Parts: []message.ContentPart{
		message.ShellCommand{Command: "pwd", Output: "one"},
	}})
	m.Update(newer)
	require.Equal(t, 3, m.chat.Len())
	m.Update(shellResultMsg{SessionID: "s1", PendingID: second.ID(), Output: "two"})
	m.Update(old)
	require.NotNil(t, m.chat.MessageItem("latest"))
	require.Equal(t, 3, m.chat.Len())
	require.Same(t, first, m.chat.list.ItemAt(1))
	require.Same(t, second, m.chat.list.ItemAt(2))
	require.Nil(t, m.loadingTranscript)
}

func TestTranscriptFailureOnlyEndsItsOwnLoad(t *testing.T) {
	t.Parallel()
	m, ws := newMockBusyUI(t)
	m.showSessionLoading()
	failure := errors.New("could not read transcript")
	ws.EXPECT().ListMessagePage(gomock.Any(), "s1", "", transcriptPageSize).Return(message.Page{}, failure).Times(2)
	old := m.loadSessionMessagesCmd("s1")().(sessionMessagesMsg)
	latest := m.loadSessionMessagesCmd("s1")().(sessionMessagesMsg)
	require.Empty(t, m.handleSessionMessages(old))
	require.Same(t, latest.transcriptRead, m.loadingTranscript)
	require.Equal(t, sessionLoadingInfo, m.status.msg)
	cmds := m.handleSessionMessages(latest)
	require.Nil(t, m.loadingTranscript)
	require.True(t, m.status.msg.IsEmpty())
	require.Len(t, cmds, 1)
	require.Equal(t, util.NewErrorMsg(failure), cmds[0]())
}

func footerOf(t *testing.T, items []chat.MessageItem, messageID string) string {
	t.Helper()
	for _, item := range items {
		if item.ID() == chat.AssistantInfoID(messageID) {
			return ansi.Strip(item.Render(80))
		}
	}
	require.Failf(t, "no footer", "message %s has no end-of-turn footer", messageID)
	return ""
}

// A page can start in the middle of a turn, so its first message says
// nothing about when the user asked. The duration runs from the prompt the
// page was handed.
func TestBuildTranscriptItemsTimesAMidTurnPageFromItsPrompt(t *testing.T) {
	t.Parallel()
	m := newDurationUI(t)

	items, lastPrompt, _ := m.buildTranscriptItems("s1",
		[]message.Message{endOfTurnReply("a1", 150, 160)}, 100, false, nil)

	require.Contains(t, footerOf(t, items, "a1"), "in 1m0s")
	require.EqualValues(t, 100, lastPrompt, "the live timer starts from the same prompt")
}

func TestBuildTranscriptItemsTimesEachTurnFromItsOwnPrompt(t *testing.T) {
	t.Parallel()
	m := newDurationUI(t)

	items, lastPrompt, _ := m.buildTranscriptItems("s1", []message.Message{
		endOfTurnReply("a1", 150, 160),
		prompt("u2", 200),
		endOfTurnReply("a2", 220, 230),
	}, 100, false, nil)

	require.Contains(t, footerOf(t, items, "a1"), "in 1m0s", "the turn the page starts in is timed from the carried prompt")
	require.Contains(t, footerOf(t, items, "a2"), "in 30s", "a prompt on the page restarts the clock")
	require.EqualValues(t, 200, lastPrompt)
}

// With no prompt to carry, the first message is the best start there is.
func TestBuildTranscriptItemsFallsBackToTheFirstMessage(t *testing.T) {
	t.Parallel()
	m := newDurationUI(t)

	items, lastPrompt, _ := m.buildTranscriptItems("s1",
		[]message.Message{endOfTurnReply("a1", 150, 160)}, 0, false, nil)

	require.Contains(t, footerOf(t, items, "a1"), "in 10s")
	require.EqualValues(t, 150, lastPrompt)
}
