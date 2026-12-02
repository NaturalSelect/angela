package model

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// qualifyingTTFTStepMsg builds an assistant message that qualifies for a
// TTFT reading: a Finish part with a positive TTFTMs.
func qualifyingTTFTStepMsg(id string, ttftMs int64) *message.Message {
	return &message.Message{
		ID:   id,
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: "hi"},
			message.Finish{Reason: message.FinishReasonEndTurn, TTFTMs: ttftMs},
		},
	}
}

func TestComputeTTFTDistribution(t *testing.T) {
	t.Parallel()

	t.Run("mixed qualifying and non-qualifying steps", func(t *testing.T) {
		t.Parallel()

		msgs := []*message.Message{
			{ID: "u1", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "hi"}}},
			qualifyingTTFTStepMsg("a1", 800),
			{
				ID:   "a2",
				Role: message.Assistant,
				Parts: []message.ContentPart{
					message.ToolCall{ID: "tc1", Name: "bash", Finished: true},
					message.Finish{Reason: message.FinishReasonToolUse, Time: 5},
				},
			}, // excluded: no TTFT recorded
			qualifyingTTFTStepMsg("a3", 400),
		}

		dist, ok := computeTTFTDistribution(msgs)
		require.True(t, ok)
		require.Equal(t, 3, dist.TotalSteps, "the unrecorded step still counts toward the total")
		require.Equal(t, 2, dist.QualifyingSteps)
		require.InDelta(t, 400, dist.Min, 0.0001)
		require.InDelta(t, 800, dist.Max, 0.0001)
		require.InDelta(t, 600, dist.Median, 0.0001)
		require.InDelta(t, 400, dist.P10, 0.0001)
		require.InDelta(t, 800, dist.P90, 0.0001)
	})

	t.Run("zero qualifying steps", func(t *testing.T) {
		t.Parallel()

		msgs := []*message.Message{
			{
				ID:    "a1",
				Role:  message.Assistant,
				Parts: []message.ContentPart{message.Finish{Reason: message.FinishReasonEndTurn, Time: 5}},
			},
			{
				ID:    "a2",
				Role:  message.Assistant,
				Parts: []message.ContentPart{message.TextContent{Text: "still going"}},
			}, // no Finish part yet
		}

		dist, ok := computeTTFTDistribution(msgs)
		require.False(t, ok)
		require.Equal(t, 2, dist.TotalSteps)
		require.Equal(t, 0, dist.QualifyingSteps)
	})

	t.Run("nil messages and user messages are skipped", func(t *testing.T) {
		t.Parallel()

		msgs := []*message.Message{
			nil,
			{ID: "u1", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "hi"}}},
			qualifyingTTFTStepMsg("a1", 500),
		}

		dist, ok := computeTTFTDistribution(msgs)
		require.True(t, ok)
		require.Equal(t, 1, dist.TotalSteps)
		require.Equal(t, 1, dist.QualifyingSteps)
	})

	t.Run("even number of qualifying steps averages the two middle values", func(t *testing.T) {
		t.Parallel()

		msgs := []*message.Message{
			qualifyingTTFTStepMsg("a1", 400),
			qualifyingTTFTStepMsg("a2", 100),
			qualifyingTTFTStepMsg("a3", 300),
			qualifyingTTFTStepMsg("a4", 200),
		}

		dist, ok := computeTTFTDistribution(msgs)
		require.True(t, ok)
		require.InDelta(t, 100, dist.Min, 0.0001)
		require.InDelta(t, 400, dist.Max, 0.0001)
		require.InDelta(t, 250, dist.Median, 0.0001)
	})
}

func TestFormatTTFTDistribution(t *testing.T) {
	t.Parallel()

	t.Run("renders the full distribution when ok", func(t *testing.T) {
		t.Parallel()

		dist := TTFTDistribution{QualifyingSteps: 7, TotalSteps: 19, Min: 500, P10: 600, Median: 1000, P90: 1500, Max: 2000}
		text := formatTTFTDistribution(dist, true, 3000, 4)
		require.Contains(t, text, "avg 750ms TTFT (over 4 steps)")
		require.Contains(t, text, "Based on 7 of 19 assistant steps")
		require.Contains(t, text, "steps without timing data excluded")
		require.Contains(t, text, "min:    ["+strings.Repeat("█", 5)+strings.Repeat("░", 15)+"] 500ms")
		require.Contains(t, text, "p10:    ["+strings.Repeat("█", 6)+strings.Repeat("░", 14)+"] 600ms")
		require.Contains(t, text, "median: ["+strings.Repeat("█", 10)+strings.Repeat("░", 10)+"] 1.0s")
		require.Contains(t, text, "p90:    ["+strings.Repeat("█", 15)+strings.Repeat("░", 5)+"] 1.5s")
		require.Contains(t, text, "max:    ["+strings.Repeat("█", 20)+"] 2.0s")
	})

	t.Run("reports not enough data with some steps seen", func(t *testing.T) {
		t.Parallel()

		text := formatTTFTDistribution(TTFTDistribution{TotalSteps: 5}, false, 0, 0)
		require.Contains(t, text, "avg n/a")
		require.Contains(t, text, "Not enough data yet")
		require.Contains(t, text, "0 of 5")
	})

	t.Run("reports no steps at all when the session has none yet", func(t *testing.T) {
		t.Parallel()

		text := formatTTFTDistribution(TTFTDistribution{TotalSteps: 0}, false, 0, 0)
		require.Equal(t, "avg n/a\nNo assistant steps in this session yet.", text)
	})

	t.Run("includes the average line when cumulative session data is available", func(t *testing.T) {
		t.Parallel()

		text := formatTTFTDistribution(TTFTDistribution{TotalSteps: 5}, false, 6000, 4)
		require.Contains(t, text, "avg 1.5s TTFT (over 4 steps)")
	})
}

func TestShowTTFT_NoSession(t *testing.T) {
	t.Parallel()

	m := newTestUI()
	m.session = nil
	require.Nil(t, m.showTTFT())
}

func TestShowTTFT_FetchesAndComputesDistribution(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().ListMessages(gomock.Any(), "s1").Return([]message.Message{
		*qualifyingTTFTStepMsg("a1", 800),
	}, nil)

	m := newBusyUIWithWorkspace(ws)
	m.session.TTFTTotalMs = 4200
	m.session.TTFTStepCount = 7
	cmd := m.showTTFT()
	require.NotNil(t, cmd)

	result := cmd()
	computed, ok := result.(ttftComputedMsg)
	require.True(t, ok, "expected ttftComputedMsg, got %T: %v", result, result)
	require.Equal(t, "s1", computed.sessionID)
	require.True(t, computed.ok)
	require.Equal(t, 1, computed.dist.TotalSteps)
	require.Equal(t, 1, computed.dist.QualifyingSteps)
	require.InDelta(t, 800, computed.dist.Min, 0.0001)
	require.Equal(t, int64(4200), computed.totalMs, "showTTFT must capture the session's cumulative TTFTTotalMs synchronously, before the fetch closure runs off the Update goroutine")
	require.Equal(t, int64(7), computed.stepCount, "showTTFT must capture the session's cumulative TTFTStepCount synchronously, before the fetch closure runs off the Update goroutine")
}

func TestShowTTFT_ReportsFetchError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().ListMessages(gomock.Any(), "s1").Return(nil, errors.New("boom"))

	m := newBusyUIWithWorkspace(ws)
	cmd := m.showTTFT()
	require.NotNil(t, cmd)

	result := cmd()
	info, ok := result.(util.InfoMsg)
	require.True(t, ok, "expected an error toast, got %T: %v", result, result)
	require.Equal(t, util.InfoTypeError, info.Type)
}

func TestUpdate_TTFTComputedMsg_AppendsNotice(t *testing.T) {
	t.Parallel()

	m := newBusyUIWithWorkspace(NewMockWorkspace(gomock.NewController(t)))
	_, cmd := m.Update(ttftComputedMsg{
		sessionID: "s1",
		dist:      TTFTDistribution{QualifyingSteps: 1, TotalSteps: 1, Min: 800, Median: 800, P90: 800, Max: 800},
		ok:        true,
	})
	require.Equal(t, 1, m.chat.Len())
	require.NotNil(t, cmd)
}

func TestUpdate_TTFTComputedMsg_NotEnoughData(t *testing.T) {
	t.Parallel()

	m := newBusyUIWithWorkspace(NewMockWorkspace(gomock.NewController(t)))
	m.Update(ttftComputedMsg{sessionID: "s1", dist: TTFTDistribution{TotalSteps: 3}, ok: false})
	require.Equal(t, 1, m.chat.Len())
}

func TestUpdate_TTFTComputedMsg_DropsStaleSession(t *testing.T) {
	t.Parallel()

	m := newBusyUIWithWorkspace(NewMockWorkspace(gomock.NewController(t)))
	m.Update(ttftComputedMsg{
		sessionID: "stale-session",
		dist:      TTFTDistribution{QualifyingSteps: 1, TotalSteps: 1, Min: 800, Median: 800, P90: 800, Max: 800},
		ok:        true,
	})
	require.Equal(t, 0, m.chat.Len())
}
