package agent

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openrouter"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/session"
)

// pricedCompactAgent bills 10 per million input tokens and 20 per million
// output tokens, so a test can predict the cost of the usage it scripts.
func pricedCompactAgent(model *MockLanguageModel) resolvedAgent {
	return resolvedAgent{
		Model: Model{
			Model: model,
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
				ContextWindow:    200000,
				DefaultMaxTokens: 10000,
				CostPer1MIn:      10,
				CostPer1MOut:     20,
			}},
		},
		SystemPrompt: "summarize",
	}
}

func TestSummaryFailedReturnRowBillsOnce(t *testing.T) {
	t.Parallel()
	testFailedReturnRowBillsOnce(t, true)
}

func TestTurnFailedReturnRowBillsOnce(t *testing.T) {
	t.Parallel()
	testFailedReturnRowBillsOnce(t, false)
}

func testFailedReturnRowBillsOnce(t *testing.T, summary bool) {
	t.Helper()
	sa, env := summarizeGomockEnv(t)
	id := seedSession(t, sa, env)
	ctx := t.Context()
	before, err := env.sessions.Get(ctx, id)
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
		// NOTE: Fail decoding the row after the UPDATE.
		_, err := env.conn.ExecContext(ctx, `UPDATE sessions SET active_agent = '{"agent":[]}' WHERE id = ?`, id)
		if err != nil {
			return nil, err
		}
		// NOTE: GenOutputTokens requires a measurable duration.
		return delayedTextThenFinish("<summary>done</summary>", 20*time.Millisecond, fantasy.FinishReasonStop,
			fantasy.Usage{InputTokens: 1000, OutputTokens: 100}), nil
	})
	agent := pricedCompactAgent(model)
	if summary {
		err = sa.Summarize(ctx, id, agent, nil, nil)
	} else {
		_, err = sa.Run(ctx, SessionAgentCall{SessionID: id, Prompt: "continue", Agent: agent})
	}
	require.ErrorContains(t, err, "decode the active agent")
	_, err = env.conn.ExecContext(ctx, `UPDATE sessions SET active_agent = NULL WHERE id = ?`, id)
	require.NoError(t, err)
	after, err := env.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.InDelta(t, 0.012, after.Cost-before.Cost, 1e-9)
	require.EqualValues(t, 1000, after.UncachedInputTokens-before.UncachedInputTokens)
	require.EqualValues(t, 100, after.GenOutputTokens-before.GenOutputTokens)
	require.Empty(t, after.SummaryMessageID)
	require.Equal(t, before.PromptTokens, after.PromptTokens)
	require.Equal(t, before.CompletionTokens, after.CompletionTokens)
}

func TestSummarizeChargesTheAttemptsItRetried(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	compactModel := newMockLanguageModel(t)
	gomock.InOrder(
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(textThenFinish("plain prose, no tags", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 1000, OutputTokens: 100}), nil),
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(textThenFinish("still no tags", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 2000, OutputTokens: 200}), nil),
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(textThenFinish("<summary>done</summary>", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 3000, OutputTokens: 300}), nil),
	)

	require.NoError(t, sa.Summarize(t.Context(), sessID, pricedCompactAgent(compactModel), nil, nil))

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	// 6000 input tokens at 10 and 600 output tokens at 20 per million.
	require.InDelta(t, 0.072, after.Cost-before.Cost, 1e-9,
		"the cost must cover all three attempts, not only the one that was adopted")
}

func TestSummarizeChargesAttemptsWhenEveryOneIsRejected(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(textThenFinish("plain prose, no tags", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 1000, OutputTokens: 100}), nil).
		Times(summaryMaxAttempts)

	require.Error(t, sa.Summarize(t.Context(), sessID, pricedCompactAgent(compactModel), nil, nil))

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.Empty(t, after.SummaryMessageID)
	perAttempt := 1000*10/1e6 + 100*20/1e6
	require.InDelta(t, float64(summaryMaxAttempts)*perAttempt, after.Cost-before.Cost, 1e-9,
		"requests that produced no summary were still paid for")
}

func TestSummarizeChargesTheAttemptThatHitTheTokenLimit(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(textThenFinish("<summary>cut off", fantasy.FinishReasonLength, fantasy.Usage{InputTokens: 1000, OutputTokens: 100}), nil).
		Times(1)

	require.Error(t, sa.Summarize(t.Context(), sessID, pricedCompactAgent(compactModel), nil, nil))

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.InDelta(t, 0.012, after.Cost-before.Cost, 1e-9)
}

func TestSummarizeLeavesTheCostAloneWhenNothingWasUsed(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(textThenFinish("plain prose, no tags", fantasy.FinishReasonStop, fantasy.Usage{}), nil).
		Times(summaryMaxAttempts)

	require.Error(t, sa.Summarize(t.Context(), sessID, pricedCompactAgent(compactModel), nil, nil))

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.Equal(t, before.Cost, after.Cost)
}

func TestSummarizeAddsTheSummaryToTheLifetimeCounters(t *testing.T) {
	t.Parallel()

	const delay = 20 * time.Millisecond

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(delayedTextThenFinish("<summary>done</summary>", delay, fantasy.FinishReasonStop,
			fantasy.Usage{InputTokens: 1000, OutputTokens: 100, CacheReadTokens: 500, CacheCreationTokens: 200}), nil)

	require.NoError(t, sa.Summarize(t.Context(), sessID, pricedCompactAgent(compactModel), nil, nil))

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.EqualValues(t, 500, after.CacheReadTokens-before.CacheReadTokens)
	require.EqualValues(t, 200, after.CacheCreationTokens-before.CacheCreationTokens)
	require.EqualValues(t, 1000, after.UncachedInputTokens-before.UncachedInputTokens)
	require.EqualValues(t, 100, after.GenOutputTokens-before.GenOutputTokens)
	require.GreaterOrEqual(t, after.GenDurationMs-before.GenDurationMs, delay.Milliseconds(),
		"the time spent summarizing counts toward the generation rate")
}

func TestSummarizeDoesNotCountRetryBackoffAsGenerationTime(t *testing.T) {
	t.Parallel()

	const backoff = 500 * time.Millisecond

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	compactModel := newMockLanguageModel(t)
	gomock.InOrder(
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(nil, &fantasy.ProviderError{
				Title:           "Server overloaded",
				Message:         "the upstream provider is busy",
				StatusCode:      http.StatusServiceUnavailable,
				ResponseHeaders: map[string]string{"retry-after-ms": strconv.FormatInt(backoff.Milliseconds(), 10)},
			}),
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(textThenFinish("<summary>done</summary>", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 1000, OutputTokens: 100}), nil),
	)

	require.NoError(t, sa.Summarize(t.Context(), sessID, pricedCompactAgent(compactModel), nil, nil))

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.Less(t, after.GenDurationMs-before.GenDurationMs, backoff.Milliseconds()/2,
		"the wait between attempts is not generation time")
}

func TestSummarizeAddsRejectedAttemptsToTheLifetimeCountersWithoutACost(t *testing.T) {
	t.Parallel()

	const delay = 20 * time.Millisecond

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(delayedTextThenFinish("plain prose, no tags", delay, fantasy.FinishReasonStop,
			fantasy.Usage{InputTokens: 1000, OutputTokens: 100, CacheReadTokens: 500}), nil).
		Times(summaryMaxAttempts)

	// A flat-rate model bills nothing, yet its tokens were still spent.
	compact := pricedCompactAgent(compactModel)
	compact.Model.FlatRate = true
	require.Error(t, sa.Summarize(t.Context(), sessID, compact, nil, nil))

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.Equal(t, before.Cost, after.Cost)
	require.EqualValues(t, 500*summaryMaxAttempts, after.CacheReadTokens-before.CacheReadTokens)
	require.EqualValues(t, 1000*summaryMaxAttempts, after.UncachedInputTokens-before.UncachedInputTokens)
	require.EqualValues(t, 100*summaryMaxAttempts, after.GenOutputTokens-before.GenOutputTokens)
	require.GreaterOrEqual(t, after.GenDurationMs-before.GenDurationMs, summaryMaxAttempts*delay.Milliseconds())
}

func TestSummarizeBillsCompletedStepsEvenWhenTheNextStepFails(t *testing.T) {
	t.Parallel()

	const delay = 20 * time.Millisecond

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	usage := fantasy.Usage{InputTokens: 1000, OutputTokens: 100}

	var runs atomic.Int32
	compactModel := newMockLanguageModel(t)
	gomock.InOrder(
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(delayedTextThenFinish("plain prose, no tags", delay, fantasy.FinishReasonStop, usage), nil),
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(delayedToolCallThenFinish(delay, usage), nil),
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(nil, errors.New("the provider rejected the request")),
	)

	compact := sharedPrefixCompact(compactModel, newCountingTool("some_tool", &runs))
	compact.Model = pricedCompactAgent(compactModel).Model
	require.ErrorContains(t, sa.Summarize(t.Context(), sessID, compact, nil, nil), "provider rejected")

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.InDelta(t, 0.024, after.Cost-before.Cost, 1e-9)
	require.EqualValues(t, 2000, after.UncachedInputTokens-before.UncachedInputTokens)
	require.EqualValues(t, 200, after.GenOutputTokens-before.GenOutputTokens)
	require.GreaterOrEqual(t, after.GenDurationMs-before.GenDurationMs, 2*delay.Milliseconds())
	require.Empty(t, after.SummaryMessageID)
	require.Equal(t, before.PromptTokens, after.PromptTokens)
	require.Equal(t, before.CompletionTokens, after.CompletionTokens)
}

func TestAddLifetimeUsage(t *testing.T) {
	t.Parallel()

	usage := fantasy.Usage{InputTokens: 1000, OutputTokens: 100, CacheReadTokens: 500, CacheCreationTokens: 200}

	t.Run("adds every counter", func(t *testing.T) {
		t.Parallel()

		var sess session.Session
		addLifetimeUsage(&sess, usage, 2*time.Second)
		addLifetimeUsage(&sess, usage, time.Second)

		require.EqualValues(t, 1000, sess.CacheReadTokens)
		require.EqualValues(t, 400, sess.CacheCreationTokens)
		require.EqualValues(t, 2000, sess.UncachedInputTokens)
		require.EqualValues(t, 200, sess.GenOutputTokens)
		require.EqualValues(t, 3000, sess.GenDurationMs)
	})

	t.Run("leaves the generation rate alone without a duration", func(t *testing.T) {
		t.Parallel()

		var sess session.Session
		addLifetimeUsage(&sess, usage, 0)

		require.Zero(t, sess.GenOutputTokens)
		require.Zero(t, sess.GenDurationMs)
		require.EqualValues(t, 500, sess.CacheReadTokens)
	})
}

func TestSummarizeKeepsCostAddedWhileItRan(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	before, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)

	// A background agent finishing mid-compaction rolls its cost up to this
	// session while the summary is still streaming.
	const rolledUp = 0.5
	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
			require.NoError(t, env.sessions.AddCost(ctx, sessID, rolledUp))
			return textThenFinish("<summary>done</summary>", fantasy.FinishReasonStop, fantasy.Usage{InputTokens: 1000, OutputTokens: 100}), nil
		})

	require.NoError(t, sa.Summarize(t.Context(), sessID, pricedCompactAgent(compactModel), nil, nil))

	after, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.NotEmpty(t, after.SummaryMessageID)
	require.InDelta(t, rolledUp+0.012, after.Cost-before.Cost, 1e-9,
		"the saved row must keep the cost added while the summary ran")
}

func TestAddUsage(t *testing.T) {
	t.Parallel()

	got := addUsage(
		fantasy.Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3, ReasoningTokens: 4, CacheCreationTokens: 5, CacheReadTokens: 6},
		fantasy.Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30, ReasoningTokens: 40, CacheCreationTokens: 50, CacheReadTokens: 60},
	)
	require.Equal(t, fantasy.Usage{InputTokens: 11, OutputTokens: 22, TotalTokens: 33, ReasoningTokens: 44, CacheCreationTokens: 55, CacheReadTokens: 66}, got)
}

func TestAddOpenrouterCosts(t *testing.T) {
	t.Parallel()

	step := func(cost float64) fantasy.StepResult {
		return fantasy.StepResult{Response: fantasy.Response{ProviderMetadata: fantasy.ProviderMetadata{
			openrouter.Name: &openrouter.ProviderMetadata{Usage: openrouter.UsageAccounting{Cost: cost}},
		}}}
	}

	require.Nil(t, addOpenrouterCosts(nil, []fantasy.StepResult{{}}),
		"steps without a reported cost must leave the total unset so token pricing still applies")

	got := addOpenrouterCosts(nil, []fantasy.StepResult{step(0.25), {}, step(0.5)})
	require.NotNil(t, got)
	require.InDelta(t, 0.75, *got, 1e-9)

	carried := 1.0
	got = addOpenrouterCosts(&carried, []fantasy.StepResult{step(0.5)})
	require.InDelta(t, 1.5, *got, 1e-9)
	require.InDelta(t, 1.0, carried, 1e-9, "the input total must not be modified")
}
