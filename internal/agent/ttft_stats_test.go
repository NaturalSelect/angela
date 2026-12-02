package agent

import (
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// delayedFirstOutputThenFinish streams a keepalive, waits firstOutputDelay,
// yields output, waits tailDelay, then finishes. The keepalive comes first
// so a test can tell that only model output ends the time to first token.
func delayedFirstOutputThenFinish(firstOutputDelay, tailDelay time.Duration, output []fantasy.StreamPart, finish fantasy.FinishReason, usage fantasy.Usage) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeKeepalive}) {
			return
		}
		time.Sleep(firstOutputDelay)
		for _, part := range output {
			if !yield(part) {
				return
			}
		}
		time.Sleep(tailDelay)
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: finish, Usage: usage})
	}
}

func textOutput(text string) []fantasy.StreamPart {
	return []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextStart, ID: "1"},
		{Type: fantasy.StreamPartTypeTextDelta, ID: "1", Delta: text},
		{Type: fantasy.StreamPartTypeTextEnd, ID: "1"},
	}
}

func toolCallOutput() []fantasy.StreamPart {
	return []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeToolCall, ID: "call-1", ToolCallName: "some_tool", ToolCallInput: "{}"},
	}
}

func TestRun_RecordsTTFTForSingleStep(t *testing.T) {
	t.Parallel()

	const (
		firstOutputDelay = 25 * time.Millisecond
		tailDelay        = 40 * time.Millisecond
	)

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(delayedFirstOutputThenFinish(firstOutputDelay, tailDelay, textOutput("the answer"), fantasy.FinishReasonStop, fantasy.Usage{OutputTokens: 50}), nil)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent:     largeWindowAgent(model),
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "hello",
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2, "user prompt and the single assistant reply")

	finish := msgs[1].FinishPart()
	require.NotNil(t, finish)
	require.GreaterOrEqual(t, finish.TTFTMs, firstOutputDelay.Milliseconds(),
		"TTFT must cover the delay before the first model output, not end at the keepalive")
	require.Less(t, finish.TTFTMs, finish.GenDurationMs,
		"TTFT must end before the stream does")

	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, finish.TTFTMs, updated.TTFTTotalMs)
	require.EqualValues(t, 1, updated.TTFTStepCount)
}

func TestRun_AccumulatesTTFTAcrossStepsIncludingToolCalls(t *testing.T) {
	t.Parallel()

	const (
		delay1 = 30 * time.Millisecond
		delay2 = 15 * time.Millisecond
	)

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(delayedFirstOutputThenFinish(delay1, 0, toolCallOutput(), fantasy.FinishReasonToolCalls, fantasy.Usage{OutputTokens: 20}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(delayedFirstOutputThenFinish(delay2, 0, textOutput("all done"), fantasy.FinishReasonStop, fantasy.Usage{OutputTokens: 30}), nil),
	)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent:     largeWindowAgent(model),
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "do the thing",
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 4, "user prompt, first step's reply with a tool call, its tool result, and the second step's reply")

	firstFinish := msgs[1].FinishPart()
	require.NotNil(t, firstFinish)
	require.GreaterOrEqual(t, firstFinish.TTFTMs, delay1.Milliseconds(),
		"a tool-call-only step still records its time to first output")

	secondFinish := msgs[3].FinishPart()
	require.NotNil(t, secondFinish)
	require.GreaterOrEqual(t, secondFinish.TTFTMs, delay2.Milliseconds())

	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, firstFinish.TTFTMs+secondFinish.TTFTMs, updated.TTFTTotalMs,
		"the session total must equal the exact sum across both steps")
	require.EqualValues(t, 2, updated.TTFTStepCount)
}
