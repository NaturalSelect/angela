package agent

import (
	"context"
	"strconv"
	"testing"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func scheduledCalls(names ...string) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		for i, name := range names {
			if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: strconv.Itoa(i), ToolCallName: name, ToolCallInput: "{}"}) {
				return
			}
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}
}

func TestToolResultWriteFailureStopsBeforeNextStep(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "write failure")
	require.NoError(t, err)
	_, err = env.conn.ExecContext(t.Context(), `CREATE TRIGGER fail_result BEFORE INSERT ON messages
		WHEN NEW.role = 'tool' AND instr(NEW.parts, 'original output') > 0
		BEGIN SELECT RAISE(ABORT, 'rejected result'); END`)
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(scheduledCalls(toolnames.LS, toolnames.LS), nil)
	tool := tools.NewParallelTool(toolnames.LS, "query", func(context.Context, struct{}, fantasy.ToolCall) tools.Result { return tools.Ok("original output") })
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages})
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "test", Agent: resolvedAgent{Model: Model{Model: model}, Tools: []fantasy.AgentTool{tool}}})
	require.ErrorContains(t, err, "rejected result")
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var ids []string
	for _, msg := range msgs {
		for _, result := range msg.ToolResults() {
			require.True(t, result.IsError)
			ids = append(ids, result.ToolCallID)
		}
	}
	require.Equal(t, []string{"0", "1"}, ids)
}

func TestCancellationPairsReusedCallID(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "reused call id")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(scheduledCalls(toolnames.LS), nil)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(fantasy.StreamResponse(func(yield func(fantasy.StreamPart) bool) {
		if yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputStart, ID: "0", ToolCallName: toolnames.LS}) {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: context.Canceled})
		}
	}), nil)
	tool := tools.NewParallelTool(toolnames.LS, "query", func(context.Context, struct{}, fantasy.ToolCall) tools.Result { return tools.Ok("first") })
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages})
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "test", Agent: resolvedAgent{Model: Model{Model: model}, Tools: []fantasy.AgentTool{tool}}})
	require.ErrorIs(t, err, context.Canceled)
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var rs []message.ToolResult
	for _, msg := range msgs {
		rs = append(rs, msg.ToolResults()...)
	}
	require.Len(t, rs, 2)
	require.Equal(t, "first", rs[0].Content)
	require.Equal(t, rs[0].ToolCallID, rs[1].ToolCallID)
	require.True(t, rs[1].IsError)
}
