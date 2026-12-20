package model

import (
	"errors"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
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
