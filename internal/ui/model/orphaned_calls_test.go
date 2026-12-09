package model

import (
	"testing"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// assistantWithCall is an assistant message carrying one unfinished tool
// call. Whether a result for it exists elsewhere in the transcript is what
// the interruption predicate reads.
func assistantWithCall(msgID, callID string) message.Message {
	return message.Message{
		ID:        msgID,
		SessionID: "s1",
		Role:      message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: callID, Name: "bash", Input: "{}", Finished: false},
		},
	}
}

func toolResultMessage(msgID, callID string) message.Message {
	return message.Message{
		ID:        msgID,
		SessionID: "s1",
		Role:      message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: callID, Content: "ok"},
		},
	}
}

func toolItems(t *testing.T, items []chat.MessageItem) []chat.ToolMessageItem {
	t.Helper()
	var tools []chat.ToolMessageItem
	for _, item := range items {
		if tool, ok := item.(chat.ToolMessageItem); ok {
			tools = append(tools, tool)
		}
	}
	return tools
}

// Reloading a transcript whose session is not running is the restart case:
// every call still missing a result was orphaned when the process died, so
// none of them may come back spinning.
func TestBuildSessionItemsMarksOrphansWhenSessionIsIdle(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	ws.EXPECT().AgentIsSessionBusy(gomock.Any()).Return(false).AnyTimes()

	items, _ := m.buildSessionItems("s1", []message.Message{
		assistantWithCall("m1", "c1"),
		assistantWithCall("m2", "c2"),
	})

	tools := toolItems(t, items)
	require.Len(t, tools, 2)
	for _, tool := range tools {
		require.Equal(t, chat.ToolStatusCanceled, tool.Status(),
			"nothing is running, so no call can still be waiting on a result")
	}
}

// A session that really is running gets to keep exactly one message
// pending: the last assistant one. Earlier calls were answered before the
// next assistant message was written, so an earlier call without a result
// is an orphan even while a run is in flight — which is what the window
// right after "restart, then send a new prompt" looks like.
func TestBuildSessionItemsKeepsOnlyTheLastAssistantRunning(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	ws.EXPECT().AgentIsSessionBusy(gomock.Any()).Return(true).AnyTimes()

	items, _ := m.buildSessionItems("s1", []message.Message{
		assistantWithCall("m1", "c1"),
		assistantWithCall("m2", "c2"),
	})

	tools := toolItems(t, items)
	require.Len(t, tools, 2)
	require.Equal(t, chat.ToolStatusCanceled, tools[0].Status(),
		"a call left behind by an earlier turn is an orphan even mid-run")
	require.Equal(t, chat.ToolStatusRunning, tools[1].Status(),
		"the live turn's own call is genuinely pending")
}

// The probe is not free, and a transcript with
// every result in place has nothing to decide. Paying for it on every load
// would double the cost of opening a session for no answer.
func TestBuildSessionItemsSkipsTheProbeWithoutOrphans(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	// AgentIsSessionBusy is deliberately left unstubbed: a transcript
	// with no orphaned call must not probe for liveness at all.

	items, _ := m.buildSessionItems("s1", []message.Message{
		assistantWithCall("m1", "c1"),
		toolResultMessage("t1", "c1"),
	})

	tools := toolItems(t, items)
	require.Len(t, tools, 1)
	require.NotEqual(t, chat.ToolStatusCanceled, tools[0].Status(),
		"a call that reported back is not interrupted")
}

// The liveness question is asked about this session, not about the process.
// Reading the global busy cache instead would let any other session's run
// keep these orphans spinning.
func TestBuildSessionItemsAsksPerSession(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	ws.EXPECT().AgentIsSessionBusy(gomock.Any()).Return(false).Times(1)
	// A stale global cache claiming the process is busy must not leak
	// into the per-session answer.
	m.agentBusyCache.set(true)
	m.sessionBusyCache.set(true)

	items, _ := m.buildSessionItems("s1", []message.Message{
		assistantWithCall("m1", "c1"),
	})

	tools := toolItems(t, items)
	require.Len(t, tools, 1)
	require.Equal(t, chat.ToolStatusCanceled, tools[0].Status(),
		"the per-session answer wins over the process-wide cache")
}

// unfinishedSummary is a compaction summary the process died in the middle
// of writing: it has text but no finish part.
func unfinishedSummary(msgID string) message.Message {
	return message.Message{
		ID:               msgID,
		SessionID:        "s1",
		Role:             message.Assistant,
		IsSummaryMessage: true,
		Parts:            []message.ContentPart{message.TextContent{Text: "partial summary"}},
	}
}

func finishedReply(msgID string) message.Message {
	return message.Message{
		ID:        msgID,
		SessionID: "s1",
		Role:      message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: "reply"},
			message.Finish{Reason: message.FinishReasonEndTurn, Time: 1},
		},
	}
}

func animating(item chat.MessageItem) bool {
	animatable, ok := item.(chat.Animatable)
	return ok && animatable.Animating()
}

// Reloading a session whose process died during compaction must not bring
// back a "Compacting" bar with a timer that runs for as long as the session
// stays closed.
func TestBuildSessionItemsMarksUnfinishedSummaryInterruptedWhenSessionIsIdle(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	ws.EXPECT().AgentIsSessionBusy(gomock.Any()).Return(false).Times(1)

	items, _ := m.buildSessionItems("s1", []message.Message{unfinishedSummary("sum")})

	require.Len(t, items, 1)
	out := renderedItem(items[0])
	require.Contains(t, out, "Compaction interrupted")
	require.NotContains(t, out, "Compacting")
	require.False(t, animating(items[0]))
}

// A compaction that really is running keeps its progress bar.
func TestBuildSessionItemsKeepsRunningSummaryStreaming(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	ws.EXPECT().AgentIsSessionBusy(gomock.Any()).Return(true).AnyTimes()

	items, _ := m.buildSessionItems("s1", []message.Message{unfinishedSummary("sum")})

	require.Len(t, items, 1)
	out := renderedItem(items[0])
	require.Contains(t, out, "Compacting")
	require.NotContains(t, out, "interrupted")
	require.True(t, animating(items[0]))
}

// Only the last assistant message can still be streaming. A summary behind a
// later reply was left unfinished by an earlier run, even while a new run is
// in flight.
func TestBuildSessionItemsInterruptsAnEarlierUnfinishedSummaryMidRun(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	ws.EXPECT().AgentIsSessionBusy(gomock.Any()).Return(true).AnyTimes()

	items, _ := m.buildSessionItems("s1", []message.Message{
		unfinishedSummary("sum"),
		finishedReply("m2"),
	})

	require.NotEmpty(t, items)
	require.Contains(t, renderedItem(items[0]), "Compaction interrupted")
}

// A finished summary has nothing to decide, so it must not cost a liveness
// probe on every load.
func TestBuildSessionItemsSkipsTheProbeForFinishedSummaries(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	// AgentIsSessionBusy is deliberately left unstubbed.

	finished := unfinishedSummary("sum")
	finished.Parts = append(finished.Parts, message.Finish{Reason: message.FinishReasonEndTurn, Time: 1})
	items, _ := m.buildSessionItems("s1", []message.Message{finished})

	require.NotEmpty(t, items)
	require.Contains(t, renderedItem(items[0]), "Context compacted")
}

// A summary draws its own divider, so a model footer under it would put a
// second rule right below the first.
func TestBuildSessionItemsGivesASummaryNoModelFooter(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()

	finished := unfinishedSummary("sum")
	finished.Parts = append(finished.Parts, message.Finish{Reason: message.FinishReasonEndTurn, Time: 1})
	items, _ := m.buildSessionItems("s1", []message.Message{finished, finishedReply("m2")})

	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID())
	}
	require.NotContains(t, ids, chat.AssistantInfoID("sum"))
	require.Contains(t, ids, chat.AssistantInfoID("m2"), "an ordinary reply keeps its footer")
}
