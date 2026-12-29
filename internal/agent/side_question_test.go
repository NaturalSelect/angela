package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openrouter"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
)

// sideQuestionAgent builds the agent a side question runs on. Like a real
// turn's, its actual tools are its formal tools, so the tests prove that
// SideQuestion itself drops them.
func sideQuestionAgent(model fantasy.LanguageModel, tools ...fantasy.AgentTool) resolvedAgent {
	return resolvedAgent{
		Model:        Model{Model: model, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}},
		FormalTools:  tools,
		ActualTools:  tools,
		SystemPrompt: "side",
	}
}

func TestSideQuestionBillsProviderCostBeforeLaterFailure(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	id := seedSession(t, sa, env)
	ctx := t.Context()
	before, err := env.sessions.Get(ctx, id)
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	first := fantasy.StreamResponse(func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "1", ToolCallName: "counter", ToolCallInput: "{}"}) {
			return
		}
		yield(fantasy.StreamPart{
			Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls,
			Usage: fantasy.Usage{InputTokens: 1000, OutputTokens: 100},
			ProviderMetadata: fantasy.ProviderMetadata{
				openrouter.Name: &openrouter.ProviderMetadata{Usage: openrouter.UsageAccounting{Cost: 0.25}},
			},
		})
	})
	failure := errors.New("next step failed")
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(first, nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(nil, failure),
	)
	var runs atomic.Int32
	_, err = sa.SideQuestion(ctx, id, "what now?", "", sideQuestionAgent(model, newCountingTool("counter", &runs)), nil)
	require.ErrorIs(t, err, failure)
	after, err := env.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.InDelta(t, 0.25, after.Cost-before.Cost, 1e-9)
	require.EqualValues(t, 1000, after.UncachedInputTokens-before.UncachedInputTokens)
	require.Equal(t, before.PromptTokens, after.PromptTokens)
	require.Equal(t, before.CompletionTokens, after.CompletionTokens)
}

func TestSideQuestionBillsUsageWithoutChangingContext(t *testing.T) {
	t.Parallel()
	for _, finish := range []string{"stop", "length"} {
		t.Run(finish, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newModelPrefTestCoordinator(t, nil)
			priceMockModels(t, c)
			parent, child := exploreChild(t, c)
			createUserPrompt(t, c, child, "hello")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				// NOTE: GenOutputTokens needs nonzero time.
				time.Sleep(20 * time.Millisecond)
				writeCompletionWithUsage(w, "answer", 10, 5, finish)
			}))
			defer server.Close()
			setMockProviderBaseURL(t, c, server.URL)
			exchange, err := c.AskSideQuestion(ctx, child, "what now?", "")
			if finish == "length" {
				require.ErrorIs(t, err, ErrOutputTruncated)
				require.Empty(t, exchange.Answer.Working)
			} else {
				require.NoError(t, err)
				require.Equal(t, "answer", exchange.Answer.Working)
			}
			for _, id := range []string{child, parent} {
				sess, err := c.sessions.Get(ctx, id)
				require.NoError(t, err)
				require.InDelta(t, 0.015, sess.Cost, 1e-9)
				require.Zero(t, sess.PromptTokens)
				require.Zero(t, sess.CompletionTokens)
				if id == child {
					require.EqualValues(t, 10, sess.UncachedInputTokens)
					require.EqualValues(t, 5, sess.GenOutputTokens)
				}
			}
		})
	}
}

// TestSideQuestion_DoesNotPersist pins that a side question answers from
// the session's existing messages, and that neither the question nor the
// answer is written back to the session's message history.
func TestSideQuestion_DoesNotPersist(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	before, err := env.messages.List(t.Context(), sessID)
	require.NoError(t, err)

	sideModel := newMockLanguageModel(t)
	stream := fantasy.StreamResponse(func(yield func(fantasy.StreamPart) bool) {
		for _, part := range []fantasy.StreamPart{
			{Type: fantasy.StreamPartTypeTextStart, ID: "a"},
			{Type: fantasy.StreamPartTypeTextDelta, ID: "a", Delta: "the "},
			{Type: fantasy.StreamPartTypeTextEnd, ID: "a"},
		} {
			if !yield(part) {
				return
			}
		}
		streamOf([]string{"answer"}, fantasy.FinishReasonStop)(yield)
	})
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(stream, nil)

	answer, err := sa.SideQuestion(t.Context(), sessID, "what did we just talk about?", "", sideQuestionAgent(sideModel), nil)
	require.NoError(t, err)
	require.Equal(t, "the answer", answer)

	after, err := env.messages.List(t.Context(), sessID)
	require.NoError(t, err)
	require.Len(t, after, len(before), "a side question must not write to the session's message history")
}

// TestSideQuestion_SendsTheTurnsRequestShape pins what lets a side
// question read the cache its session's turns wrote: the turn's tool
// definitions with the breakpoint on the last one, its system prompt, and
// its message breakpoints, with the question as the last user message.
// None of the tools may run.
func TestSideQuestion_SendsTheTurnsRequestShape(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	var got fantasy.Call
	sideModel := newMockLanguageModel(t)
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			got = call
			return streamOf([]string{"the answer"}, fantasy.FinishReasonStop), nil
		})

	var runs atomic.Int32
	agent := sideQuestionAgent(sideModel, newCountingTool("counter", &runs))
	agent.SystemPromptPrefix = "PROVIDER PREFIX"

	answer, err := sa.SideQuestion(t.Context(), sessID, "what did we just talk about?", "", agent, nil)
	require.NoError(t, err)
	require.Equal(t, "the answer", answer)
	require.Zero(t, runs.Load())

	var system []string
	for _, m := range got.Prompt {
		if m.Role == fantasy.MessageRoleSystem {
			system = append(system, messageText(m))
		}
	}
	require.ElementsMatch(t, []string{"PROVIDER PREFIX", "side"}, system,
		"the system prompt and the provider prefix go out exactly as on a turn")

	require.Len(t, got.Tools, 1)
	tool, ok := got.Tools[0].(fantasy.FunctionTool)
	require.True(t, ok)
	require.Equal(t, "counter", tool.Name)
	require.Contains(t, tool.ProviderOptions, anthropic.Name,
		"the last tool carries the cache breakpoint, as it does on a turn")
	require.NotNil(t, got.ToolChoice)
	require.Equal(t, fantasy.ToolChoiceAuto, *got.ToolChoice,
		"tool_choice must match the turn's, or Anthropic drops the message cache")

	last := got.Prompt[len(got.Prompt)-1]
	require.Equal(t, fantasy.MessageRoleUser, last.Role)
	require.Contains(t, messageText(last), "what did we just talk about?")
	require.Contains(t, last.ProviderOptions, anthropic.Name,
		"the tip of the request carries a cache breakpoint")
}

// TestSideQuestion_ToolCallIsRefusedAndAnswerContinues pins that a model
// which calls a tool anyway is told in the tool result that tools are
// disabled and then answers in the next step, instead of the question
// failing.
func TestSideQuestion_ToolCallIsRefusedAndAnswerContinues(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	var calls []fantasy.Call
	sideModel := newMockLanguageModel(t)
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			calls = append(calls, call)
			return streamOfToolCall("counter"), nil
		}).Times(1)
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			calls = append(calls, call)
			return streamOf([]string{"the answer"}, fantasy.FinishReasonStop), nil
		}).Times(1)

	var runs atomic.Int32
	answer, err := sa.SideQuestion(t.Context(), sessID, "what now?", "", sideQuestionAgent(sideModel, newCountingTool("counter", &runs)), nil)
	require.NoError(t, err)
	require.Equal(t, "the answer", answer)
	require.Zero(t, runs.Load(), "the turn's tools must not run for a side question")

	require.Len(t, calls, 2)
	var refusal string
	for _, m := range calls[1].Prompt {
		for _, part := range m.Content {
			result, ok := part.(fantasy.ToolResultPart)
			if !ok {
				continue
			}
			failure, ok := result.Output.(fantasy.ToolResultOutputContentError)
			require.True(t, ok, "the refusal is returned as an error result")
			refusal = failure.Error.Error()
		}
	}
	require.Equal(t, unboundToolRefusal("counter", nil), refusal)
}

// TestSideQuestion_StopsAfterTheStepLimit pins that a model which keeps
// calling tools is cut off instead of looping, and reported as having
// given no answer.
func TestSideQuestion_StopsAfterTheStepLimit(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	sideModel := newMockLanguageModel(t)
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOfToolCall("counter"), nil).Times(inheritedPrefixMaxSteps)

	var runs atomic.Int32
	_, err := sa.SideQuestion(t.Context(), sessID, "what now?", "", sideQuestionAgent(sideModel, newCountingTool("counter", &runs)), nil)
	require.ErrorContains(t, err, "empty answer")
	require.Zero(t, runs.Load())
}

// streamOfTextThenToolCall builds a step with text followed by a tool call.
func streamOfTextThenToolCall(text, toolName string) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		for _, part := range []fantasy.StreamPart{
			{Type: fantasy.StreamPartTypeTextStart, ID: "1"},
			{Type: fantasy.StreamPartTypeTextDelta, ID: "1", Delta: text},
			{Type: fantasy.StreamPartTypeTextEnd, ID: "1"},
		} {
			if !yield(part) {
				return
			}
		}
		streamOfToolCall(toolName)(yield)
	}
}

// NOTE: The answer is the most recent step with text, not the last step.
func TestSideQuestion_KeepsTextWrittenBeforeTheLastToolOnlyStep(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	sideModel := newMockLanguageModel(t)
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOfTextThenToolCall("the partial answer", "counter"), nil).Times(1)
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOfToolCall("counter"), nil).Times(inheritedPrefixMaxSteps - 1)

	var runs atomic.Int32
	answer, err := sa.SideQuestion(t.Context(), sessID, "what now?", "", sideQuestionAgent(sideModel, newCountingTool("counter", &runs)), nil)
	require.NoError(t, err)
	require.Equal(t, "the partial answer", answer)
	require.Zero(t, runs.Load())
}

// TestSideQuestion_RunsConcurrentlyWithActiveTurn proves SideQuestion
// takes no lock and registers nowhere: it must complete while another
// turn on the same session is still blocked inside Stream, something
// Run and Summarize cannot do (they'd deadlock or return ErrSessionBusy).
func TestSideQuestion_RunsConcurrentlyWithActiveTurn(t *testing.T) {
	t.Parallel()

	turn := &gatedStreamModel{text: "main turn output", gate: make(chan struct{}), entered: make(chan struct{})}
	sa, env, resolvedModel := summarizeTestAgent(t, turn)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	mainDone := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(t.Context(), SessionAgentCall{
			Agent: resolvedAgent{
				ID:        config.AgentCoder,
				Model:     resolvedModel,
				MaxTokens: resolvedModel.CatwalkCfg.DefaultMaxTokens,
			},
			SessionID: sess.ID,
			RunID:     "run-main",
			Prompt:    "main",
		})
		mainDone <- runErr
	}()

	select {
	case <-turn.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("main run never entered Stream")
	}

	sideModel := newMockLanguageModel(t)
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"side answer"}, fantasy.FinishReasonStop), nil)

	answer, err := sa.SideQuestion(t.Context(), sess.ID, "what are we doing?", "", sideQuestionAgent(sideModel), nil)
	require.NoError(t, err, "a side question must not be refused or blocked while a turn is active")
	require.Equal(t, "side answer", answer)

	close(turn.gate)
	require.NoError(t, <-mainDone)
}

// TestSideQuestion_EmptySessionReturnsError verifies a session with no
// prior messages is rejected before ever reaching the model: there is no
// context for a side question to answer from.
func TestSideQuestion_EmptySessionReturnsError(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.SideQuestion(t.Context(), sess.ID, "anything?", "", sideQuestionAgent(newMockLanguageModel(t)), nil)
	require.ErrorContains(t, err, "no conversation context yet")
}

// TestSideQuestion_UnavailableAgentReturnsError verifies an agent that
// failed to resolve is rejected immediately, without touching the
// session store.
func TestSideQuestion_UnavailableAgentReturnsError(t *testing.T) {
	t.Parallel()

	sa, _ := summarizeGomockEnv(t)
	_, err := sa.SideQuestion(t.Context(), "does-not-exist", "hi", "", resolvedAgent{}, nil)
	require.ErrorContains(t, err, "agent unavailable")
}

// TestSideQuestion_EmptyAnswerReturnsError verifies a model that streams
// no text is reported as an error rather than silently answered with
// nothing.
func TestSideQuestion_EmptyAnswerReturnsError(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	sideModel := newMockLanguageModel(t)
	sideModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{""}, fantasy.FinishReasonStop), nil)

	_, err := sa.SideQuestion(t.Context(), sessID, "?", "", sideQuestionAgent(sideModel), nil)
	require.ErrorContains(t, err, "empty answer")
}

// TestAskSideQuestionKeysTheCacheLikeTheTurn pins that a side question
// uses the cache key the session's own turns use, so it lands on the
// cache route they wrote instead of one of its own.
func TestAskSideQuestionKeysTheCacheLikeTheTurn(t *testing.T) {
	coord, env := newModelPrefTestCoordinatorEnv(t, nil)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	var (
		gotResolved resolvedAgent
		gotOpts     fantasy.ProviderOptions
	)
	root := newMockSessionAgent(t, config.AgentCoder, nil)
	root.EXPECT().
		SideQuestion(gomock.Any(), sess.ID, "what now?", message.PromptContext(""), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, _ message.PromptContext, resolved resolvedAgent, opts fantasy.ProviderOptions) (string, error) {
			gotResolved, gotOpts = resolved, opts
			return "the answer", nil
		})
	coord.rootExecutor = root

	_, err = coord.AskSideQuestion(t.Context(), sess.ID, "what now?", "")
	require.NoError(t, err)

	providerCfg, ok := coord.cfg.Config().Providers.Get("mock")
	require.True(t, ok)
	require.Equal(t, getProviderOptions(gotResolved.Model, providerCfg, buildPromptCacheKey(sess.ID, gotResolved.ID)), gotOpts,
		"the request must use the turn's cache key to land on the turn's cache route")
	require.NotEqual(t, getProviderOptions(gotResolved.Model, providerCfg, buildPromptCacheKey(sess.ID, "side_question")), gotOpts)
}
