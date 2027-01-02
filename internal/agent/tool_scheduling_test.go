package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func scheduledCalls(names ...string) fantasy.StreamResponse {
	calls := make([]fantasy.ToolCall, len(names))
	for i, name := range names {
		calls[i] = fantasy.ToolCall{Name: name, Input: "{}"}
	}
	return executionCalls(calls...)
}

func executionCalls(calls ...fantasy.ToolCall) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		for i, call := range calls {
			if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: strconv.Itoa(i), ToolCallName: call.Name, ToolCallInput: call.Input}) {
				return
			}
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}
}

func awaitScheduling[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("tool scheduling stalled")
		var zero T
		return zero
	}
}

func TestCancelDuringToolBillsCompletedStreamsOnce(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "cancel during tool")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(delayedToolCallThenFinish(20*time.Millisecond, fantasy.Usage{InputTokens: 500, OutputTokens: 50}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(delayedToolCallThenFinish(20*time.Millisecond, fantasy.Usage{InputTokens: 1000, OutputTokens: 100}), nil),
	)
	var runs atomic.Int32
	tool := tools.NewParallelTool("some_tool", "query", func(context.Context, struct{}, fantasy.ToolCall) tools.Result {
		if runs.Add(1) == 2 {
			sa.Cancel(sess.ID)
		}
		return tools.Ok("done")
	})
	agent := pricedCompactAgent(model)
	agent.FormalTools = []fantasy.AgentTool{tool}
	agent.ActualTools = agent.FormalTools
	_, err = sa.Run(ctx, SessionAgentCall{SessionID: sess.ID, Prompt: "test", Agent: agent})
	require.ErrorIs(t, err, context.Canceled)
	require.EqualValues(t, 2, runs.Load())
	stored, err := env.sessions.Get(ctx, sess.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.018, stored.Cost, 1e-9)
	require.EqualValues(t, 1500, stored.UncachedInputTokens)
	require.EqualValues(t, 150, stored.GenOutputTokens)
	require.EqualValues(t, 500, stored.PromptTokens)
	require.EqualValues(t, 50, stored.CompletionTokens)
}

func TestStepWriteFailurePreservesFinishedReply(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "step failure")
	require.NoError(t, err)
	_, err = env.conn.ExecContext(t.Context(), `CREATE TRIGGER fail_step BEFORE UPDATE OF gen_output_tokens ON sessions
		BEGIN SELECT RAISE(ABORT, 'rejected step'); END`)
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(textThenFinish("saved", fantasy.FinishReasonStop, fantasy.Usage{OutputTokens: 7}), nil)
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages})
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "test", Agent: resolvedAgent{Model: Model{Model: model}}})
	require.ErrorContains(t, err, "rejected step")
	reply, err := env.messages.GetLastAssistantMessage(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "saved", reply.Content().Text)
	require.NotNil(t, reply.FinishPart())
	require.Equal(t, message.FinishReasonEndTurn, reply.FinishPart().Reason)
	require.EqualValues(t, 7, reply.FinishPart().OutputTokens)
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
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "test", Agent: resolvedAgent{Model: Model{Model: model}, FormalTools: []fantasy.AgentTool{tool}, ActualTools: []fantasy.AgentTool{tool}}})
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

func TestJobOutputRequiresSavedResult(t *testing.T) {
	t.Parallel()
	c := newGateTestCoordinator(t, true)
	connectExecution(t, c, c.cfg)
	palette := executionPalette(t, c, c.cfg.Config().Agents[config.AgentCoder])
	for _, tc := range []struct {
		name string
		tool fantasy.AgentTool
	}{
		{"direct", tools.NewJobOutputTool()},
		{"worker", executionTool(t, palette, toolnames.JobOutput)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			env := testEnv(t)
			sess, err := env.sessions.Create(ctx, "job output")
			require.NoError(t, err)
			manager := shell.GetBackgroundShellManager()
			job, err := manager.Start(ctx, sess.ID, t.TempDir(), nil, "echo retained", "")
			require.NoError(t, err)
			t.Cleanup(func() { manager.Kill(job.ID, sess.ID) })
			input, err := json.Marshal(tools.JobOutputParams{ShellID: job.ID, Wait: true})
			require.NoError(t, err)
			call := fantasy.ToolCall{Name: toolnames.JobOutput, Input: string(input)}
			model := newMockLanguageModel(t)
			agent, resolved := testSessionAgent(env, model, nil, "", tc.tool)
			turn := SessionAgentCall{SessionID: sess.ID, Agent: resolved, Prompt: "get output"}
			_, err = env.conn.ExecContext(ctx, `CREATE TRIGGER fail_output BEFORE INSERT ON messages
				WHEN NEW.role = 'tool' AND instr(NEW.parts, 'retained') > 0
				BEGIN SELECT RAISE(ABORT, 'rejected output'); END`)
			require.NoError(t, err)
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(executionCalls(call), nil)
			_, err = agent.Run(ctx, turn)
			require.ErrorContains(t, err, "rejected output")
			_, pending := manager.Get(job.ID, sess.ID)
			require.True(t, pending, "failed persistence must not consume the output")

			_, err = env.conn.ExecContext(ctx, `DROP TRIGGER fail_output`)
			require.NoError(t, err)
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(executionCalls(call), nil)
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil)
			_, err = agent.Run(ctx, turn)
			require.NoError(t, err)
			_, pending = manager.Get(job.ID, sess.ID)
			require.False(t, pending)
			msgs, err := env.messages.List(ctx, sess.ID)
			require.NoError(t, err)
			var saved []string
			for _, msg := range msgs {
				for _, result := range msg.ToolResults() {
					if !result.IsError {
						saved = append(saved, result.Content)
					}
				}
			}
			require.Equal(t, []string{"Status: completed\n\nretained\n"}, saved)
		})
	}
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
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "test", Agent: resolvedAgent{Model: Model{Model: model}, FormalTools: []fantasy.AgentTool{tool}, ActualTools: []fantasy.AgentTool{tool}}})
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

func TestDecoratedToolScheduling(t *testing.T) {
	t.Parallel()
	const p, s = toolnames.LS, toolnames.Git
	for _, tc := range []struct {
		name   string
		limit  int
		cancel bool
	}{
		{"overlap, ordered prefix and barrier", 2, false},
		{"limit one", 1, false},
		{"cancel before remaining calls", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			names := []string{p, p, p, s, p}
			if tc.cancel {
				names = []string{p, p, p, p, s, p}
			}
			env := testEnv(t)
			sess, err := env.sessions.Create(t.Context(), "scheduling")
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			gates := make([]chan struct{}, len(names))
			for i := range gates {
				gates[i] = make(chan struct{})
			}
			var active atomic.Int32
			var overLimit atomic.Bool
			started := make(chan int, len(names))
			run := func(ctx context.Context, _ struct{}, call fantasy.ToolCall) tools.Result {
				i, err := strconv.Atoi(call.ID)
				if err != nil {
					return tools.FailErr("invalid call id", err)
				}
				n := active.Add(1)
				defer active.Add(-1)
				if int(n) > tc.limit {
					overLimit.Store(true)
				}
				started <- i
				select {
				case <-ctx.Done():
				case <-gates[i]:
				}
				return tools.Ok(call.ID)
			}
			c := &coordinator{
				permissions: env.permissions,
				cfg:         config.NewTestStore(&config.Config{Options: &config.Options{DataDirectory: t.TempDir()}}),
			}
			ts := c.wrapTools([]fantasy.AgentTool{
				tools.NewParallelTool(p, "parallel", run),
				tools.NewTool(s, "barrier", run),
			}, newRunner(t, "true"), nil)
			require.True(t, ts[0].Info().Parallel)
			require.False(t, ts[1].Info().Parallel)
			model := newMockLanguageModel(t)
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(scheduledCalls(names...), nil)
			if !tc.cancel {
				model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil)
			}
			sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages})
			resolved := resolvedAgent{ID: config.AgentCoder, FormalTools: ts, ActualTools: ts, Model: Model{Model: model}, MaxParallelToolCalls: tc.limit}
			events := env.messages.Subscribe(ctx)
			finished := make(chan error, 1)
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				_, err := sa.Run(ctx, SessionAgentCall{Agent: resolved, SessionID: sess.ID, Prompt: "test"})
				finished <- err
			}()
			defer func() {
				cancel()
				awaitScheduling(t, joined)
			}()
			results := func() (rs []message.ToolResult) {
				msgs, err := env.messages.List(t.Context(), sess.ID)
				require.NoError(t, err)
				for _, m := range msgs {
					rs = append(rs, m.ToolResults()...)
				}
				return rs
			}
			if tc.limit == 1 {
				for i := range names {
					require.Equal(t, i, awaitScheduling(t, started))
					require.Len(t, results(), i)
					close(gates[i])
				}
			} else {
				require.ElementsMatch(t, []int{0, 1}, []int{awaitScheduling(t, started), awaitScheduling(t, started)})
				close(gates[1])
				require.Equal(t, 2, awaitScheduling(t, started))
				require.Empty(t, results(), "result 1 must wait for result 0")
				if tc.cancel {
					cancel()
				} else {
					close(gates[0])
					for i := 0; i < 2; {
						ev := awaitScheduling(t, events)
						for _, r := range ev.Payload.ToolResults() {
							require.Equal(t, strconv.Itoa(i), r.ToolCallID)
							i++
						}
					}
					close(gates[2])
					for i := 3; i < len(names); i++ {
						require.Equal(t, i, awaitScheduling(t, started))
						require.Len(t, results(), i, "a barrier separates both adjacent batches")
						close(gates[i])
					}
				}
			}
			err = awaitScheduling(t, finished)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, started)
			require.False(t, overLimit.Load())
			rs := results()
			require.Len(t, rs, len(names))
			for i, r := range rs {
				require.Equal(t, strconv.Itoa(i), r.ToolCallID)
				if tc.cancel && i != 1 {
					require.True(t, r.IsError)
					require.Contains(t, r.Content, context.Canceled.Error())
				} else {
					require.False(t, r.IsError)
					require.Equal(t, r.ToolCallID, r.Content)
				}
			}
		})
	}
}
