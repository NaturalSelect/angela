package agent

import (
	"context"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
)

func TestTurnEnvironmentFollowsStoredHistory(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	ctx := t.Context()
	sess, err := e.env.sessions.Create(ctx, "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	var sent []string
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
		sent = userTexts(call.Prompt)
		return streamOf([]string{"ok"}, fantasy.FinishReasonStop), nil
	}).Times(5)

	initial := reminder.TurnEnvironment{Date: "12/31/2026", Git: reminder.GitHead{Branch: "main", Commit: strings.Repeat("a", 40)}}
	current := initial
	agent := largeWindowAgent(model)
	agent.readEnvironment = func(context.Context) reminder.TurnEnvironment { return current }
	run := func(sa SessionAgent, prompt string) {
		t.Helper()
		_, err := sa.Run(ctx, SessionAgentCall{SessionID: sess.ID, Agent: agent, Prompt: prompt})
		require.NoError(t, err)
		require.Equal(t, e.userTexts(t, sess.ID), sent)
	}
	run(e.sa, "first")
	want, _ := initial.AppendTo(nil, reminder.TurnEnvironment{})
	want = append(want, "first")
	require.Equal(t, want, sent)

	resumed, _ := testSessionAgent(e.env, model, nil, "")
	run(resumed, "second")
	want = append(want, "second")
	require.Equal(t, want, sent)
	before, err := e.env.messages.List(ctx, sess.ID)
	require.NoError(t, err)

	current.Date = "1/1/2027"
	current.Git.Branch = "topic"
	withChanges, _ := current.AppendTo(want, initial)
	_, err = resumed.SideQuestion(ctx, sess.ID, "aside", "", agent, nil)
	require.NoError(t, err)
	require.Equal(t, want, e.userTexts(t, sess.ID))
	require.Equal(t, append(withChanges, sideQuestionInstructions+"\n\naside"), sent)
	run(resumed, "third")
	require.Equal(t, append(withChanges, "third"), sent)

	msgs, err := e.env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	_, err = e.env.messages.DeleteFrom(ctx, sess.ID, msgs[len(before)].ID)
	require.NoError(t, err)
	run(resumed, "retry")
	require.Equal(t, append(withChanges, "retry"), sent)
}

func TestRun_PromptContextFollowsVisibleHistory(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	var sent []string
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
		sent = userTexts(call.Prompt)
		return streamOf([]string{"ok"}, fantasy.FinishReasonStop), nil
	}).Times(3)

	text := reminder.EditorNotice(reminder.EditorContext{ActiveFile: "a.go"})
	call := SessionAgentCall{Agent: largeWindowAgent(model), SessionID: sess.ID, Prompt: "one", PromptContext: message.PromptContext(text)}
	_, err = e.sa.Run(t.Context(), call)
	require.NoError(t, err)
	call.Prompt = "two"
	_, err = e.sa.Run(t.Context(), call)
	require.NoError(t, err)
	require.Equal(t, []string{reminder.Wrap(text), "one", "two"}, sent)
	require.Equal(t, sent, e.userTexts(t, sess.ID))

	summary, err := e.env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role:             message.Assistant,
		Parts:            []message.ContentPart{message.TextContent{Text: "the summary"}},
		IsSummaryMessage: true,
	})
	require.NoError(t, err)
	sess.SummaryMessageID = summary.ID
	_, err = e.env.sessions.Save(t.Context(), sess)
	require.NoError(t, err)
	call.Prompt = "after"
	_, err = e.sa.Run(t.Context(), call)
	require.NoError(t, err)
	require.Contains(t, sent, reminder.Wrap(text))
	require.NotContains(t, sent, "one")
}

func TestSideQuestion_PromptContextIsRequestOnly(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	ctx := t.Context()
	sess, err := e.env.sessions.Create(ctx, "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	var sent []string
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
		sent = userTexts(call.Prompt)
		return streamOf([]string{"ok"}, fantasy.FinishReasonStop), nil
	}).Times(4)

	previous := reminder.EditorNotice(reminder.EditorContext{ActiveFile: "previous.go"})
	current := reminder.EditorNotice(reminder.EditorContext{
		ActiveFile: "current.go",
		Selection:  &reminder.EditorSelection{StartLine: 3, EndLine: 3, Text: "selected code"},
	})
	_, err = e.sa.Run(ctx, SessionAgentCall{Agent: largeWindowAgent(model), SessionID: sess.ID, Prompt: "start", PromptContext: message.PromptContext(previous)})
	require.NoError(t, err)
	history := e.userTexts(t, sess.ID)
	require.Equal(t, []string{reminder.Wrap(previous), "start"}, history)

	for _, snapshot := range []string{current, previous, ""} {
		_, err = e.sa.SideQuestion(ctx, sess.ID, "explain this", message.PromptContext(snapshot), sideQuestionAgent(model), nil)
		require.NoError(t, err)
		want := history
		if snapshot == current {
			want = append(want, reminder.Wrap(current))
		}
		require.Equal(t, append(want, sideQuestionInstructions+"\n\nexplain this"), sent)
		require.Equal(t, history, e.userTexts(t, sess.ID))
	}
}

func TestRun_InternalTurnsDoNotRepeatPromptContext(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		call SessionAgentCall
	}{
		{"wake", SessionAgentCall{noticeWake: true}},
		{"continuation", SessionAgentCall{Prompt: "continue", internal: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newNoticeAgentEnv(t)
			sess, err := e.env.sessions.Create(t.Context(), "session")
			require.NoError(t, err)
			if tc.call.noticeWake {
				e.inbox.Post(sess.ID, "<agent-notification>one</agent-notification>")
			}
			model := newMockLanguageModel(t)
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOf([]string{"ok"}, fantasy.FinishReasonStop), nil)
			call := tc.call
			call.SessionID, call.Agent, call.PromptContext = sess.ID, largeWindowAgent(model), "old context"
			reads := 0
			call.Agent.readEnvironment = func(context.Context) reminder.TurnEnvironment {
				reads++
				return reminder.TurnEnvironment{Date: "12/31/2026"}
			}
			_, err = e.sa.Run(t.Context(), call)
			require.NoError(t, err)
			if tc.call.noticeWake {
				require.Zero(t, reads)
			} else {
				require.Equal(t, 1, reads)
			}
			require.NotContains(t, e.userTexts(t, sess.ID), reminder.Wrap("old context"))
		})
	}
}

func TestRun_FoldedPromptsKeepTheirOwnContext(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	var sent []string
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
			for _, input := range []SessionAgentCall{
				{Prompt: "same", PromptContext: "A"},
				{Prompt: "changed", PromptContext: "B"},
				{Prompt: "no context"},
				{Prompt: "still B", PromptContext: "B"},
				{Prompt: "back", PromptContext: "A"},
			} {
				input.SessionID = sess.ID
				_, err := e.sa.Run(t.Context(), input)
				require.NoError(t, err)
			}
			return toolCallStream("call-1"), nil
		}),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			sent = userTexts(call.Prompt)
			return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
		}),
	)
	agent := largeWindowAgent(model)
	reads := 0
	agent.readEnvironment = func(context.Context) reminder.TurnEnvironment {
		reads++
		if reads == 1 {
			return reminder.TurnEnvironment{Date: "12/31/2026"}
		}
		return reminder.TurnEnvironment{Date: "1/1/2027"}
	}
	agent.FormalTools = []fantasy.AgentTool{tools.NewTool("some_tool", "does nothing", func(context.Context, struct{}, fantasy.ToolCall) tools.Result {
		return tools.Ok("tool done")
	})}
	agent.ActualTools = agent.FormalTools
	_, err = e.sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "go", PromptContext: "A"})
	require.NoError(t, err)

	require.Equal(t, 2, reads)
	want := []string{
		reminder.Wrap("Today's date: 12/31/2026"), reminder.Wrap("A"), "go", reminder.Wrap(foldedPromptStatement),
		reminder.Wrap("Today's date: 1/1/2027"), "same",
		reminder.Wrap("B"), "changed", "no context", "still B", reminder.Wrap("A"), "back",
	}
	require.Equal(t, want, sent)
	require.Equal(t, want, e.userTexts(t, sess.ID))
}

func TestRun_QueuedTurnKeepsSubmittedContext(t *testing.T) {
	t.Parallel()

	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	agent := largeWindowAgent(model)
	date := "12/31/2026"
	agent.readEnvironment = func(context.Context) reminder.TurnEnvironment { return reminder.TurnEnvironment{Date: date} }
	var sent []string
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
			_, err := e.sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: agent, RunID: "next", Prompt: "follow-up", PromptContext: "queued"})
			require.NoError(t, err)
			date = "1/1/2027"
			return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
		}),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			sent = userTexts(call.Prompt)
			return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
		}),
	)
	_, err = e.sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: agent, Prompt: "go"})
	require.NoError(t, err)
	want := []string{reminder.Wrap("Today's date: 12/31/2026"), "go", reminder.Wrap("Today's date: 1/1/2027"), reminder.Wrap("queued"), "follow-up"}
	require.Equal(t, want, sent)
	require.Equal(t, want, e.userTexts(t, sess.ID))
}
