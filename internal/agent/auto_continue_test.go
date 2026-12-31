package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/reminder"
)

// largeWindowAgent builds a resolvedAgent around model with a large
// enough context window that the compaction StopWhen condition never
// fires, isolating the turn under test from auto-summarization.
func largeWindowAgent(model fantasy.LanguageModel) resolvedAgent {
	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}
	return resolvedAgent{
		ID:        config.AgentCoder,
		Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
		MaxTokens: catwalkCfg.DefaultMaxTokens,
	}
}

// TestRun_DoesNotContinueAfterMaxTokens verifies that a turn cut off by
// the model's own output token limit ends there. The user is told to
// raise max tokens instead of the harness silently asking the model to
// carry on. The mock allows exactly one model call, so a second
// synthetic turn fails the test.
func TestRun_DoesNotContinueAfterMaxTokens(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"partial answer, got cut off"}, fantasy.FinishReasonLength), nil)

	res, err := sa.Run(t.Context(), SessionAgentCall{
		Agent:     largeWindowAgent(model),
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "hello",
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2, "user prompt and the truncated reply, with no synthetic follow-up")
	require.Equal(t, message.Assistant, msgs[1].Role)
	require.Equal(t, message.FinishReasonMaxTokens, msgs[1].FinishReason())
	require.True(t, msgs[1].IsTruncated())
	require.Contains(t, msgs[1].Content().Text, "partial answer")

	_, queued := sa.messageQueue.Get(sess.ID)
	require.False(t, queued, "a truncated turn must not queue a follow-up of its own")
}

// TestRun_TruncatedTurnPublishesTruncatedRunComplete pins that a turn cut
// off by the output token limit says so on its terminal event. The run
// returns (result, nil), so without the flag a client that only reads the
// event, such as an ACP front end, takes the cut-off text for
// a finished answer.
func TestRun_TruncatedTurnPublishesTruncatedRunComplete(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"partial answer, got cut off"}, fantasy.FinishReasonLength), nil)

	var events []notify.RunComplete
	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent:      largeWindowAgent(model),
		SessionID:  sess.ID,
		RunID:      "run-1",
		Prompt:     "hello",
		onComplete: func(result RunResult) { events = append(events, result.RunComplete) },
	})
	require.NoError(t, err)

	require.Len(t, events, 1)
	require.True(t, events[0].Truncated)
	require.Empty(t, events[0].Error)
	require.False(t, events[0].Cancelled)
	require.Contains(t, events[0].Text, "partial answer")
}

// TestRun_CompleteTurnIsNotTruncated is the control for the test above: a
// turn that ends normally must not carry the flag.
func TestRun_CompleteTurnIsNotTruncated(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"all of it"}, fantasy.FinishReasonStop), nil)

	var events []notify.RunComplete
	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent:      largeWindowAgent(model),
		SessionID:  sess.ID,
		RunID:      "run-1",
		Prompt:     "hello",
		onComplete: func(result RunResult) { events = append(events, result.RunComplete) },
	})
	require.NoError(t, err)

	require.Len(t, events, 1)
	require.False(t, events[0].Truncated)
}

// toolCallThenFinish streams a single pending tool call followed
// immediately by a finish carrying usage, so a StopWhen condition
// evaluated right after this step sees the reported usage while the
// tool call itself is left unexecuted, the same way a turn that gets
// cut off mid-tool-use by auto-compaction does.
func toolCallThenFinish(usage fantasy.Usage) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "call-1", ToolCallName: "some_tool", ToolCallInput: "{}"}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls, Usage: usage})
	}
}

// TestRun_RepeatedAutoCompactionsDoNotNestTheResumePrompt is the
// regression for a reported bug where a turn auto-compacted more than
// once while the same tool call stayed pending kept wrapping the
// "previous session was interrupted" preamble around the already
// -wrapped prompt, nesting it deeper on every compaction.
func TestRun_RepeatedAutoCompactionsDoNotNestTheResumePrompt(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	// A small context window with heavily-reported usage forces the
	// StopWhen condition to fire on the first two turns, each of
	// which leaves the tool call above pending (unexecuted).
	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil).
		Times(2)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        config.AgentCoder,
			Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		Compact:   compact,
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "hello",
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)

	var userPrompts []string
	for _, m := range msgs {
		if m.Role == message.User {
			userPrompts = append(userPrompts, m.Content().Text)
		}
	}
	require.Len(t, userPrompts, 5, "the original prompt, plus a resume reminder and a resumed prompt per compaction")
	require.Equal(t, "hello", userPrompts[0])

	var wrapped []string
	for _, p := range userPrompts {
		if strings.Contains(p, "The previous session was interrupted") {
			wrapped = append(wrapped, p)
		}
	}
	require.Len(t, wrapped, 2, "one resumed prompt per compaction")
	require.Contains(t, wrapped[0], "hello", "the resumed prompt must still carry the original request")
	require.Equal(t, wrapped[0], wrapped[1],
		"a second compaction of the same queued turn must not wrap the resume prompt again")
	require.Equal(t, 1, strings.Count(wrapped[1], "The previous session was interrupted"),
		"the wrapper text must appear exactly once no matter how many compactions the turn goes through")
}

// textThenFinish streams a single plain-text reply with an explicit
// finish reason and usage, so a StopWhen condition evaluated right
// after this step can be pushed over the compaction threshold on a
// turn with no tool calls of its own, instead of depending on
// streamOf's approximate token estimate.
func textThenFinish(text string, finish fantasy.FinishReason, usage fantasy.Usage) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "1"}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "1", Delta: text}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "1"}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: finish, Usage: usage})
	}
}

// TestRun_SubAgentSkipsSummarizeWhenAlreadyDone is the regression for a
// reported bug where a sub-agent's session happened to cross the
// compaction threshold on the very step that already produced its
// final answer (no pending tool calls). A Task/Agent tool session is
// created fresh per call and never resumed, so compacting it right
// before returning serves no purpose: this must return the answer
// directly instead of spending an extra round trip compacting a
// session that is about to be discarded.
func TestRun_SubAgentSkipsSummarizeWhenAlreadyDone(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	// A small context window with heavily-reported usage forces the
	// StopWhen condition to fire on this step, the same way a real
	// sub-agent's finished answer can happen to land right at the
	// compaction threshold.
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(textThenFinish("the answer is 42", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 900}), nil)

	// No Stream expectation is set on the compact model: if the fix
	// regresses, Summarize would call it and gomock fails the test for
	// an unexpected call.
	compactModel := newMockLanguageModel(t)
	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	res, err := sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        "task",
			Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		Compact:        compact,
		SessionID:      sess.ID,
		RunID:          "run-1",
		Prompt:         "do the thing",
		NonInteractive: true,
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2, "user prompt and the final reply, with no summary message and no resumed prompt")

	require.Equal(t, message.User, msgs[0].Role)
	require.Equal(t, "do the thing", msgs[0].Content().Text)

	require.Equal(t, message.Assistant, msgs[1].Role)
	require.Equal(t, message.FinishReasonEndTurn, msgs[1].FinishReason())
	require.Contains(t, msgs[1].Content().Text, "the answer is 42")
	require.False(t, msgs[1].IsSummaryMessage, "the returned answer must not be replaced by a compaction summary")

	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Empty(t, updated.SummaryMessageID, "a one-shot sub-agent session that already finished must not be compacted")

	_, queued := sa.messageQueue.Get(sess.ID)
	require.False(t, queued, "a finished sub-agent turn must not be requeued for a resume that will never come")
}

// TestRun_InteractiveSessionStillSummarizesWhenAlreadyDone guards the
// fix above against being too broad. Unlike a sub-agent session, an
// interactive session is reused across turns, so compacting it as
// soon as it crosses the threshold is still worthwhile even when the
// turn that crossed it produced no tool calls of its own.
func TestRun_InteractiveSessionStillSummarizesWhenAlreadyDone(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(textThenFinish("here is your answer", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 900}), nil)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil).
		Times(1)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        config.AgentCoder,
			Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		Compact:   compact,
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "hello",
	})
	require.NoError(t, err)

	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotEmpty(t, updated.SummaryMessageID, "an interactive session must still be compacted once it crosses the threshold")
}

// TestRun_SubAgentStillResumesWhenNotDone guards the same fix from the
// other direction: a sub-agent that still has a pending tool call when
// it crosses the compaction threshold has not actually finished, so it
// must still be summarized and resumed exactly like the interactive
// case.
func TestRun_SubAgentStillResumesWhenNotDone(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil).
		Times(1)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	res, err := sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        "task",
			Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		Compact:        compact,
		SessionID:      sess.ID,
		RunID:          "run-1",
		Prompt:         "do the thing",
		NonInteractive: true,
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "done", res.Response.Content.Text(),
		"the caller must receive the resumed turn's answer, not the segment cut off by compaction")

	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotEmpty(t, updated.SummaryMessageID, "a sub-agent turn interrupted mid-tool-use must still be compacted")

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var userPrompts []string
	for _, m := range msgs {
		if m.Role == message.User {
			userPrompts = append(userPrompts, m.Content().Text)
		}
	}
	require.Len(t, userPrompts, 3, "the original prompt, a resume reminder, and the resumed prompt after compaction")
	require.Contains(t, userPrompts[2], "do the thing", "the resumed prompt must still carry the original request")
}

// TestRun_ResumeAfterCompactionPublishesOneRunComplete guards the
// terminal event of a turn that crossed the compaction threshold with a
// tool call pending. The resumed turn carries the same RunID and the
// same completion hook, so it owns the terminal event. A second event
// from the outer Run would overwrite it with the pre-compaction message
// and an empty text, which is what `angela run` prints as its answer.
func TestRun_ResumeAfterCompactionPublishesOneRunComplete(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil).
		Times(1)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	var events []notify.RunComplete
	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        config.AgentCoder,
			Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		Compact:    compact,
		SessionID:  sess.ID,
		RunID:      "run-1",
		Prompt:     "do the thing",
		onComplete: func(result RunResult) { events = append(events, result.RunComplete) },
	})
	require.NoError(t, err)

	require.Len(t, events, 1, "the resumed turn owns the run's terminal event; the outer Run must not publish another")
	require.Equal(t, "run-1", events[0].RunID)
	require.Equal(t, "done", events[0].Text)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var lastAssistantID string
	for _, m := range msgs {
		if m.Role == message.Assistant {
			lastAssistantID = m.ID
		}
	}
	require.Equal(t, lastAssistantID, events[0].MessageID, "the event must describe the resumed turn's reply, not the cut-off segment")
}

// compactionAgents returns a coder agent and a compact agent sized so a
// reported input of 900 tokens crosses the compaction threshold.
func compactionAgents(model, compactModel fantasy.LanguageModel) (coder, compact resolvedAgent) {
	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	coder = resolvedAgent{
		ID:        config.AgentCoder,
		Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
		MaxTokens: catwalkCfg.DefaultMaxTokens,
	}
	compact = resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}
	return coder, compact
}

// TestRun_ResumeAfterCompactionReturnsItsOwnAnswerNotAQueuedFollowUp
// guards the result of a turn that crossed the compaction threshold
// with a tool call pending while another prompt was already queued. The
// resumed turn runs that prompt when it finishes, but the prompt has a
// caller of its own, so the original caller must get the resumed turn's
// answer. Sub-agents and `angela run` print that result as the answer.
func TestRun_ResumeAfterCompactionReturnsItsOwnAnswerNotAQueuedFollowUp(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"follow-up answer"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil).
		Times(1)

	coder, compact := compactionAgents(model, compactModel)

	// A RunID keeps the prompt out of the active turn, so it waits in the
	// queue behind the resume that compaction prepends.
	sa.enqueueCall(SessionAgentCall{
		Agent:     coder,
		SessionID: sess.ID,
		RunID:     "run-follow",
		Prompt:    "follow-up",
	})

	res, err := sa.Run(t.Context(), SessionAgentCall{
		Agent:     coder,
		Compact:   compact,
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "do the thing",
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "done", res.Response.Content.Text(),
		"the caller must get the resumed turn's answer, not the queued prompt's")
}

// TestRun_CompactionWithoutAResumeKeepsItsOwnAnswer guards the other
// half: a turn that finished its answer before compacting queued no
// resume, so the prompt the compaction then runs belongs to someone
// else, and this turn's caller still gets its own answer.
func TestRun_CompactionWithoutAResumeKeepsItsOwnAnswer(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(textThenFinish("here is your answer", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"follow-up answer"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil).
		Times(1)

	coder, compact := compactionAgents(model, compactModel)

	sa.enqueueCall(SessionAgentCall{
		Agent:     coder,
		SessionID: sess.ID,
		RunID:     "run-follow",
		Prompt:    "follow-up",
	})

	res, err := sa.Run(t.Context(), SessionAgentCall{
		Agent:     coder,
		Compact:   compact,
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "hello",
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "here is your answer", res.Response.Content.Text(),
		"the queued prompt has a caller of its own; this turn must keep its answer")
}

// TestRun_ResumeAfterCompactionSendsOneFinishedNotification guards the
// desktop notification of a turn that crossed the compaction threshold
// with a tool call pending. The resumed turn sends it when the work is
// really done; a second one from the outer Run would announce a turn
// that had only been cut short.
func TestRun_ResumeAfterCompactionSendsOneFinishedNotification(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	notifications := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(notifications.Shutdown)
	sa.notify = notifications
	events := notifications.Subscribe(t.Context())

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil).
		Times(1)

	coder, compact := compactionAgents(model, compactModel)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent:     coder,
		Compact:   compact,
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "do the thing",
	})
	require.NoError(t, err)

	// Run publishes synchronously, so everything it sent is buffered.
	var finished int
	for {
		select {
		case ev := <-events:
			if ev.Payload.Type == notify.TypeAgentFinished {
				finished++
			}
			continue
		default:
		}
		break
	}
	require.Equal(t, 1, finished, "only the resumed turn announces that the work is done")
}

// pendingToolCallThenMaxTokens streams a tool call whose input starts
// but never receives its closing event before the step hits the
// output token limit, the same way Anthropic ends a stream when
// max_tokens is reached while a tool_use block is still being
// generated.
func pendingToolCallThenMaxTokens(usage fantasy.Usage) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputStart, ID: "call-truncated", ToolCallName: "some_tool"}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta, ID: "call-truncated", Delta: `{"arg": "partial`}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonLength, Usage: usage})
	}
}

func TestRun_AutoCompactionDoesNotResumeTruncatedTool(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(pendingToolCallThenMaxTokens(fantasy.Usage{InputTokens: 900}), nil)
	compact := newMockLanguageModel(t)
	compact.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>done</summary>"}, fantasy.FinishReasonStop), nil)
	agent := largeWindowAgent(model)
	agent.Model.CatwalkCfg.ContextWindow = 1000
	res, err := sa.Run(t.Context(), SessionAgentCall{
		Agent: agent, Compact: pricedCompactAgent(compact), SessionID: sess.ID, Prompt: "hello",
	})
	require.NoError(t, err)
	require.True(t, OutputTruncated(res))
	require.Zero(t, sa.QueuedPrompts(sess.ID))
}

// TestRun_FinalizesToolCallTruncatedByMaxTokens is the regression for a
// bug where a tool call whose arguments were still streaming when the
// model hit its output token limit never fired the provider's
// tool-call-finished event. The call stayed unfinished forever: its
// card was stuck pending in the UI, and the next request would have
// carried a tool_use with no matching tool_result.
func TestRun_FinalizesToolCallTruncatedByMaxTokens(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(pendingToolCallThenMaxTokens(fantasy.Usage{}), nil)

	res, err := sa.Run(t.Context(), SessionAgentCall{
		Agent:     largeWindowAgent(model),
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "hello",
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 3, "user prompt, truncated reply, synthetic error result, and no automatic follow-up")

	require.Equal(t, message.User, msgs[0].Role)

	require.Equal(t, message.Assistant, msgs[1].Role)
	require.Equal(t, message.FinishReasonMaxTokens, msgs[1].FinishReason())
	toolCalls := msgs[1].ToolCalls()
	require.Len(t, toolCalls, 1)
	require.True(t, toolCalls[0].Finished, "the truncated tool call must be finalized instead of staying pending forever")

	require.Equal(t, message.Tool, msgs[2].Role)
	var foundResult, resultIsError bool
	for _, tr := range msgs[2].ToolResults() {
		if tr.ToolCallID == toolCalls[0].ID {
			foundResult = true
			resultIsError = tr.IsError
		}
	}
	require.True(t, foundResult, "a synthetic tool_result must exist so the next turn isn't sent with a dangling tool_use")
	require.True(t, resultIsError)

	_, queued := sa.messageQueue.Get(sess.ID)
	require.False(t, queued, "a truncated turn must not queue a follow-up of its own")
}

// TestRun_ResumeAfterCompactionUsesLatestFoldedMessage is the
// regression for a reported bug: a follow-up message queued while a
// turn is busy can be folded into that same turn once it reaches its
// next step (see drainQueueForStep's fold in PrepareStep), landing in
// the persisted transcript as a real user message instead of sitting
// in the queue. If that same turn is then interrupted by
// auto-compaction mid-tool-use, the wrapped resume prompt used to
// always quote call.Prompt — the turn's very first message — even
// though the folded-in message is the user's actual latest request.
func TestRun_ResumeAfterCompactionUsesLatestFoldedMessage(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	// Queued before the turn even starts, so drainQueueForStep folds it
	// into the very first step — the same way a message sent while an
	// earlier step of this turn was still streaming would land there.
	sa.enqueueCall(SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "actually, focus on the auth bug instead",
	})

	model := newMockLanguageModel(t)
	gomock.InOrder(
		// The only step of the original turn: high usage trips
		// auto-compaction immediately, leaving this tool call pending
		// (never executed) and interrupting the turn.
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		// The turn resumed after compaction.
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	snapshot := reminder.TurnEnvironment{Date: "12/31/2026", Git: reminder.GitHead{Branch: "main"}}
	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:              config.AgentCoder,
			Model:           Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens:       catwalkCfg.DefaultMaxTokens,
			readEnvironment: func(context.Context) reminder.TurnEnvironment { return snapshot },
		},
		Compact:   compact,
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "seed task",
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var userPrompts []string
	for _, m := range msgs {
		if m.Role == message.User {
			userPrompts = append(userPrompts, m.Content().Text)
		}
	}

	initial, _ := snapshot.AppendTo(nil, reminder.TurnEnvironment{})
	for _, notice := range initial {
		require.Equal(t, 2, strings.Count(strings.Join(userPrompts, "\n"), notice), "one snapshot before compaction and one on resume")
	}
	var resumed string
	for _, p := range userPrompts {
		if strings.Contains(p, "The previous session was interrupted") {
			resumed = p
		}
	}
	require.NotEmpty(t, resumed, "the interrupted turn must resume with a wrapped prompt")
	require.Contains(t, resumed, "actually, focus on the auth bug instead",
		"the resumed prompt must carry the message folded into the turn, which is the user's actual latest request")
	require.NotContains(t, resumed, "`seed task`",
		"the resumed prompt must not still quote the turn's original message once a later one was folded into the same turn")
}

// TestRun_ResumeAfterCompactionUsesLatestFoldedAttachments pins that the
// resumed turn's attachments come from the same message as its quoted
// prompt. Quoting the folded-in message's text while still attaching
// the turn's original message's files showed the user a latest message
// that did not match its attachment.
func TestRun_ResumeAfterCompactionUsesLatestFoldedAttachments(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	sa.enqueueCall(SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "actually, use this screenshot instead",
		Attachments: []message.Attachment{
			{FileName: "folded.png", FilePath: "folded.png", MimeType: "image/png", Content: []byte("folded-png")},
		},
	})

	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        config.AgentCoder,
			Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		Compact:   compact,
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "seed task",
		Attachments: []message.Attachment{
			{FileName: "seed.png", FilePath: "seed.png", MimeType: "image/png", Content: []byte("seed-png")},
		},
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)

	var resumed *message.Message
	for i := range msgs {
		if msgs[i].Role == message.User && strings.Contains(msgs[i].Content().Text, "The previous session was interrupted") {
			resumed = &msgs[i]
		}
	}
	require.NotNil(t, resumed, "the interrupted turn must resume with a wrapped prompt")
	require.Contains(t, resumed.Content().Text, "actually, use this screenshot instead")

	attachments := resumed.BinaryContent()
	require.Len(t, attachments, 1)
	require.Equal(t, "folded.png", attachments[0].Path,
		"the resumed message must carry the folded-in message's attachment, not the original turn's")
}

// TestRun_ResumeAfterCompactionQuotesPlaceholderForAttachmentOnlyFold
// pins that a folded-in message carrying only attachments resumes with
// the same placeholder prompt a fresh attachment-only turn uses, rather
// than quoting an empty request.
func TestRun_ResumeAfterCompactionQuotesPlaceholderForAttachmentOnlyFold(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	sa.enqueueCall(SessionAgentCall{
		SessionID: sess.ID,
		Attachments: []message.Attachment{
			{FileName: "folded.png", FilePath: "folded.png", MimeType: "image/png", Content: []byte("folded-png")},
		},
	})

	model := newMockLanguageModel(t)
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        config.AgentCoder,
			Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		Compact:   compact,
		SessionID: sess.ID,
		RunID:     "run-1",
		Prompt:    "seed task",
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)

	var resumed *message.Message
	for i := range msgs {
		if msgs[i].Role == message.User && strings.Contains(msgs[i].Content().Text, "The previous session was interrupted") {
			resumed = &msgs[i]
		}
	}
	require.NotNil(t, resumed, "the interrupted turn must resume with a wrapped prompt")
	require.Contains(t, resumed.Content().Text, "`"+attachmentOnlyPrompt+"`")
	require.NotContains(t, resumed.Content().Text, "``", "the resumed prompt must not quote an empty request")
	require.Len(t, resumed.BinaryContent(), 1)
}

func TestRecordingCompactionAndResume(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model, compact := newMockLanguageModel(t), newMockLanguageModel(t)
	running := recordingAgent(model)
	running.Model.CatwalkCfg.ContextWindow = 1000
	running.Model.CatwalkCfg.DefaultMaxTokens = 500
	running.MaxTokens = 500
	var summary, resumed fantasy.Prompt
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		compact.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c fantasy.Call) (fantasy.StreamResponse, error) {
			summary = c.Prompt
			return streamOf([]string{"<summary>summary</summary>"}, fantasy.FinishReasonStop), nil
		}),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c fantasy.Call) (fantasy.StreamResponse, error) {
			resumed = c.Prompt
			return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
		}),
	)
	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent: running, Compact: largeWindowAgent(compact), SessionID: sess.ID,
		Attachments: []message.Attachment{recordingFixture()},
		Resolve: func(_ context.Context, call SessionAgentCall) (SessionAgentCall, error) {
			call.Agent.MaxRecordingBytes = 1
			return call, nil
		},
	})
	require.NoError(t, err)
	require.Empty(t, userFiles(summary))
	require.Contains(t, userTexts(summary), "[recording omitted: memo.m4a]")
	files := userFiles(resumed)
	require.Len(t, files, 1)
	require.Equal(t, recordingFixture().Content, files[0].Data)
	require.Equal(t, "audio/m4a", files[0].MediaType)
}

// TestRun_EscPopDuringSummarizeKeepsResume pins the fix for the queue
// visibility bug: while auto-summarize is in flight, the internal
// resume-after-summarize entry it queued ahead of itself must be
// invisible to the user-facing queue accessors, and taking back a user
// prompt queued behind it (the way Esc does) must leave the internal
// entry alone so the interrupted turn still resumes once summarize
// completes.
func TestRun_EscPopDuringSummarizeKeepsResume(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	gomock.InOrder(
		// The only step of the original turn: high usage trips
		// auto-compaction immediately, leaving this tool call pending.
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil),
		// The turn resumed after compaction.
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil),
	)

	compactModel := &gatedStreamModel{
		text:    "<summary>summary</summary>",
		gate:    make(chan struct{}),
		entered: make(chan struct{}),
	}

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	mainDone := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(t.Context(), SessionAgentCall{
			Agent: resolvedAgent{
				ID:        config.AgentCoder,
				Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
				MaxTokens: catwalkCfg.DefaultMaxTokens,
			},
			Compact:   compact,
			SessionID: sess.ID,
			RunID:     "run-1",
			Prompt:    "seed task",
		})
		mainDone <- runErr
	}()

	select {
	case <-compactModel.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("summarize never entered Stream")
	}

	// While summarize is in flight, the internal resume entry it
	// enqueued ahead of itself must be invisible to the user-facing
	// queue accessors.
	require.Zero(t, sa.QueuedPrompts(sess.ID), "the internal resume entry must not surface as a queued prompt")
	require.Nil(t, sa.QueuedPromptsList(sess.ID))

	// Queue a user follow-up behind the busy session, exactly like a
	// prompt typed while the auto-triggered summarize is running.
	res, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "user follow-up",
	})
	require.NoError(t, err)
	require.Nil(t, res, "a busy-session follow-up must enqueue and return (nil, nil)")
	require.Equal(t, 1, sa.QueuedPrompts(sess.ID))

	// Esc: take the user prompt back. The internal entry must stay so
	// summarize still resumes the interrupted turn once it completes.
	taken := sa.TakeQueuedPrompts(sess.ID)
	require.Len(t, taken, 1)
	require.Equal(t, "user follow-up", taken[0].Prompt)
	require.Zero(t, sa.QueuedPrompts(sess.ID))

	close(compactModel.gate)
	require.NoError(t, <-mainDone)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var resumed bool
	for _, m := range msgs {
		if m.Role != message.User {
			continue
		}
		text := m.Content().Text
		if strings.Contains(text, "The previous session was interrupted") {
			resumed = true
		}
		require.NotEqual(t, "user follow-up", text,
			"the taken-back prompt must not still run as its own turn")
	}
	require.True(t, resumed, "the interrupted turn must still resume once the taken-back prompt is gone")
}

// TestRun_CancelDuringSummarizeEmitsOneRunComplete pins two fixes at
// once: cancelling while auto-summarize is in flight must cancel
// Summarize itself (not just leave it running unattended), and the
// originating turn's RunID must receive exactly one terminal
// RunComplete — not one from the cancel's queue drop and a second from
// the outer Run's own defer, and not a resumed turn running after all.
func TestRun_CancelDuringSummarizeEmitsOneRunComplete(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	broker := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(broker.Shutdown)

	titles := &coordinator{sessions: env.sessions, cfg: config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{},
	})}
	sa := NewSessionAgent(SessionAgentOptions{
		IsYolo:        true,
		Sessions:      env.sessions,
		Messages:      env.messages,
		RunComplete:   broker,
		GenerateTitle: titles.generateSessionTitle,
	}).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	events := broker.Subscribe(subCtx)

	model := newMockLanguageModel(t)
	// A single Stream call: high usage trips auto-compaction
	// immediately, leaving this tool call pending. No second
	// expectation — a resumed turn must never run once summarize is
	// cancelled.
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil)

	compactModel := &gatedStreamModel{
		text:    "<summary>summary</summary>",
		gate:    make(chan struct{}),
		entered: make(chan struct{}),
	}

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	mainDone := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(t.Context(), SessionAgentCall{
			Agent: resolvedAgent{
				ID:        config.AgentCoder,
				Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
				MaxTokens: catwalkCfg.DefaultMaxTokens,
			},
			Compact:   compact,
			SessionID: sess.ID,
			RunID:     "run-1",
			Prompt:    "seed task",
		})
		mainDone <- runErr
	}()

	select {
	case <-compactModel.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("summarize never entered Stream")
	}

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)
	require.True(t, msgs[len(msgs)-1].IsSummaryMessage)

	// The second esc press: cancel while summarize is still running.
	// This cancels Summarize's own genCtx, which unblocks compactModel
	// via its ctx.Done() branch instead of the gate.
	sa.Cancel(sess.ID)

	var runErr error
	select {
	case runErr = <-mainDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Run never returned after Cancel")
	}
	require.ErrorIs(t, runErr, context.Canceled)
	msgs, err = env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)
	for _, msg := range msgs {
		require.False(t, msg.IsSummaryMessage, "the cancelled summary must be deleted from the transcript")
	}

	require.Zero(t, sa.QueuedPrompts(sess.ID))
	_, queued := sa.messageQueue.Get(sess.ID)
	require.False(t, queued, "the internal resume entry must not survive a cancelled summarize")

	var got []notify.RunComplete
	deadline := time.After(300 * time.Millisecond)
collect:
	for {
		select {
		case ev := <-events:
			got = append(got, ev.Payload)
		case <-deadline:
			break collect
		}
	}
	require.Len(t, got, 1, "run-1 must publish exactly one terminal RunComplete, not two")
	require.Equal(t, "run-1", got[0].RunID)
	require.True(t, got[0].Cancelled)
}

// TestRun_SummarizeFailureDropsResumeKeepsUserPrompts pins that when
// auto-summarize itself fails (as opposed to being cancelled), the
// internal resume entry is dropped rather than left to fire as a stray
// turn later, while any real user prompts queued behind the failed
// summarize are left for the caller (the UI) to take back with their
// content intact.
func TestRun_SummarizeFailureDropsResumeKeepsUserPrompts(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	model := newMockLanguageModel(t)
	// A single Stream call: high usage trips auto-compaction
	// immediately, leaving this tool call pending. No second
	// expectation — a resumed turn must never run once summarize fails.
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(toolCallThenFinish(fantasy.Usage{InputTokens: 900}), nil)

	// The compact model ignores the compact prompt and replies in
	// plain prose, never wrapped in <summary> tags — Summarize rejects
	// this as a failure (see TestSummarizeRejectsOutputMissingSummaryTags).
	compactModel := &gatedStreamModel{
		text:    "the model just kept doing the task instead of summarizing",
		gate:    make(chan struct{}),
		entered: make(chan struct{}),
	}

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 1000, DefaultMaxTokens: 500}}
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: catwalkCfg},
		SystemPrompt: "summarize",
	}

	mainDone := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(t.Context(), SessionAgentCall{
			Agent: resolvedAgent{
				ID:        config.AgentCoder,
				Model:     Model{Model: model, CatwalkCfg: catwalkCfg},
				MaxTokens: catwalkCfg.DefaultMaxTokens,
			},
			Compact:   compact,
			SessionID: sess.ID,
			RunID:     "run-1",
			Prompt:    "seed task",
		})
		mainDone <- runErr
	}()

	select {
	case <-compactModel.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("summarize never entered Stream")
	}

	// A real user prompt queued behind the about-to-fail summarize.
	res, err := sa.Run(context.Background(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "queued while summarize was failing",
	})
	require.NoError(t, err)
	require.Nil(t, res)
	require.Equal(t, 1, sa.QueuedPrompts(sess.ID))

	close(compactModel.gate)

	var runErr error
	select {
	case runErr = <-mainDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Run never returned")
	}
	require.Error(t, runErr, "a summarize that fails to produce a valid summary must surface as an error from Run")

	// The internal resume entry must be gone, but the real user prompt
	// must still be there, intact, for the caller to take back.
	taken := sa.TakeQueuedPrompts(sess.ID)
	require.Len(t, taken, 1)
	require.Equal(t, "queued while summarize was failing", taken[0].Prompt)

	remaining, ok := sa.messageQueue.Get(sess.ID)
	require.False(t, ok || len(remaining) > 0, "nothing must be left queued once the user prompt is taken")

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	for _, m := range msgs {
		if m.Role == message.User {
			require.NotContains(t, m.Content().Text, "The previous session was interrupted",
				"a failed summarize must never resume the interrupted turn")
		}
	}
}
