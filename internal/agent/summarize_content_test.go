package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

// streamOf builds a fantasy.StreamResponse that yields chunks as many
// small text deltas, the way a real SSE response arrives, then finishes
// with the given reason.
func streamOf(chunks []string, finish fantasy.FinishReason) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "1"}) {
			return
		}
		for _, c := range chunks {
			if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "1", Delta: c}) {
				return
			}
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "1"}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: finish})
	}
}

// newMockLanguageModel builds a gomock LanguageModel with Provider/Model
// stubbed for any number of calls, so a test only needs to script Stream.
func newMockLanguageModel(t *testing.T) *MockLanguageModel {
	t.Helper()

	m := NewMockLanguageModel(gomock.NewController(t))
	m.EXPECT().Provider().Return("fake").AnyTimes()
	m.EXPECT().Model().Return("fake-model").AnyTimes()
	return m
}

// summarizeGomockEnv wires a sessionAgent against a real (temp-dir SQLite)
// session/message store, so a test can inspect what actually got
// persisted after Summarize returns.
func summarizeGomockEnv(t *testing.T) (*sessionAgent, fakeEnv) {
	t.Helper()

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

	return sa, env
}

// seedSession creates a session with one prior message: Summarize returns
// early on an empty session, before it ever claims one.
func seedSession(t *testing.T, sa *sessionAgent, env fakeEnv) string {
	t.Helper()

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	seedModel := newMockLanguageModel(t)
	seedModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"hello"}, fantasy.FinishReasonStop), nil)

	catwalkCfg := config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}
	_, err = sa.Run(t.Context(), SessionAgentCall{
		Agent: resolvedAgent{
			ID:        config.AgentCoder,
			Model:     Model{Model: seedModel, CatwalkCfg: catwalkCfg},
			MaxTokens: catwalkCfg.DefaultMaxTokens,
		},
		SessionID: sess.ID,
		RunID:     "run-seed",
		Prompt:    "seed",
	})
	require.NoError(t, err)
	return sess.ID
}

// longMultiSectionSummary builds a summary shaped like the real compact
// prompt output (see internal/agent/templates/summary.md): wrapped in
// <summary> tags, with numbered "## N. ..." sections split into
// hundreds of small chunks so a test exercises the debounce/coalescing
// write path realistically.
func longMultiSectionSummary() (chunks []string, want string) {
	var sections []string
	sections = append(sections, "## 1. Primary Request and Intent\n")
	for i := range 200 {
		sections = append(sections, fmt.Sprintf("word%d ", i))
	}
	sections = append(sections, "\n## 2. Key Technical Concepts\n")
	for i := range 200 {
		sections = append(sections, fmt.Sprintf("term%d ", i))
	}
	sections = append(sections, "\n## 3. Files and Code Sections\n")
	for i := range 200 {
		sections = append(sections, fmt.Sprintf("file%d.go ", i))
	}
	sections = append(sections, "\n## 4. Errors and Fixes\nnone.\n")
	chunks = append([]string{summaryTagOpen}, sections...)
	chunks = append(chunks, summaryTagClose)
	return chunks, strings.TrimSpace(strings.Join(sections, ""))
}

// TestSummarizePreservesFullContentOnCleanFinish reproduces the "compact
// output gets truncated mid-section" report with a model that streams a
// long, multi-section summary across hundreds of small deltas and
// finishes with a clean FinishReasonStop — never hitting an output token
// limit. It proves the debounce/coalescing message-write path in
// internal/message does not drop a trailing chunk, independently of the
// FinishReasonLength guard added to Summarize.
func TestSummarizePreservesFullContentOnCleanFinish(t *testing.T) {
	t.Parallel()

	chunks, want := longMultiSectionSummary()
	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf(chunks, fantasy.FinishReasonStop), nil)

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}},
		SystemPrompt: "summarize",
	}
	require.NoError(t, sa.Summarize(t.Context(), sessID, compact, nil, nil))

	updated, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.NotEmpty(t, updated.SummaryMessageID)

	summaryMsg, err := env.messages.Get(t.Context(), updated.SummaryMessageID)
	require.NoError(t, err)
	require.Equal(t, want, summaryMsg.Content().Text,
		"the persisted summary must contain every streamed chunk, not just a prefix")
	require.Contains(t, summaryMsg.Content().Text, "## 3. Files and Code Sections")
	require.Contains(t, summaryMsg.Content().Text, "## 4. Errors and Fixes",
		"the section after the one the report says got cut must have survived")
}

// TestSummarizeRejectsOutputThatHitTheTokenLimit is the regression for the
// actual root cause: fantasy's Anthropic provider defaults MaxTokens to
// 4096 when the caller sets no explicit cap (providers/anthropic/anthropic.go),
// and Summarize used to send no cap at all, and always recorded
// FinishReasonEndTurn regardless of what the provider actually reported.
// A summary cut off by the token limit was therefore accepted as
// SummaryMessageID, silently discarding every message before it. A model
// that stops with FinishReasonLength must now fail the summarize call
// instead of being adopted as the session's memory.
func TestSummarizeRejectsOutputThatHitTheTokenLimit(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	truncated := []string{
		"## 1. Primary Request and Intent\n",
		"the user asked for ",
		"X and then the model ran out of output budget before finishing",
	}
	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf(truncated, fantasy.FinishReasonLength), nil)

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 4096}}},
		SystemPrompt: "summarize",
		MaxTokens:    4096,
	}
	err := sa.Summarize(t.Context(), sessID, compact, nil, nil)
	require.Error(t, err, "a summary truncated by the token limit must not be accepted")

	updated, getErr := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, getErr)
	require.Empty(t, updated.SummaryMessageID,
		"a truncated summary must never become the session's SummaryMessageID — that would discard everything before it")
}

// TestSummarizeSendsAnExplicitOutputCap pins that Summarize always tells
// the provider how much room it has, instead of relying on a
// provider-specific hardcoded default. gomock's strict argument
// verification (via a Do callback) fails the test if MaxOutputTokens
// arrives unset.
func TestSummarizeSendsAnExplicitOutputCap(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	var gotMaxTokens *int64
	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			gotMaxTokens = call.MaxOutputTokens
			return streamOf([]string{"<summary>a short summary</summary>"}, fantasy.FinishReasonStop), nil
		})

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 9000}}},
		SystemPrompt: "summarize",
		MaxTokens:    9000,
	}
	require.NoError(t, sa.Summarize(t.Context(), sessID, compact, nil, nil))

	require.NotNil(t, gotMaxTokens, "Summarize must set an explicit output cap rather than leaving the provider default")
	require.EqualValues(t, 9000, *gotMaxTokens)
}

// TestSummarizeRejectsOutputMissingSummaryTags is the regression for a
// second, distinct failure mode from the token-limit one above: a
// model can ignore the compact prompt entirely and just keep doing the
// task in plain prose, still finishing with a clean FinishReasonStop.
// Nothing about the finish reason distinguishes that from an actual
// summary, so Summarize must inspect the content itself for the
// <summary> wrapper it demanded and refuse to adopt anything else as
// SummaryMessageID.
func TestSummarizeRejectsOutputMissingSummaryTags(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{
			"The article content was fetched successfully. ",
			"Now adding it to the mcp configuration in angela.json.",
		}, fantasy.FinishReasonStop), nil).Times(summaryMaxAttempts)

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}},
		SystemPrompt: "summarize",
	}
	err := sa.Summarize(t.Context(), sessID, compact, nil, nil)
	require.Error(t, err, "output that was never wrapped in <summary> tags must not be accepted as a summary")

	updated, getErr := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, getErr)
	require.Empty(t, updated.SummaryMessageID,
		"a rejected summary must never become the session's SummaryMessageID — that would discard everything before it")
}

// TestSummarizeRetriesWhenSummaryTagsAreMissing pins that a response
// without the <summary> wrapper is asked for again instead of failing
// the compaction outright, and that the rejected text does not leak
// into the summary that is finally adopted.
func TestSummarizeRetriesWhenSummaryTagsAreMissing(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	compactModel := newMockLanguageModel(t)
	gomock.InOrder(
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"rambling plain prose, no tags"}, fantasy.FinishReasonStop), nil),
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"<summary> \n\t </summary>"}, fantasy.FinishReasonStop), nil),
		compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
			Return(streamOf([]string{"<summary>", "the real summary", "</summary>"}, fantasy.FinishReasonStop), nil),
	)

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}},
		SystemPrompt: "summarize",
	}
	require.NoError(t, sa.Summarize(t.Context(), sessID, compact, nil, nil))

	updated, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	require.NotEmpty(t, updated.SummaryMessageID)
	summaryMsg, err := env.messages.Get(t.Context(), updated.SummaryMessageID)
	require.NoError(t, err)
	require.Equal(t, "the real summary", summaryMsg.Content().Text,
		"text from the rejected attempt must not be concatenated onto the retried summary")
	require.Equal(t, message.FinishReasonEndTurn, summaryMsg.FinishReason())
}

// TestSummarizeDoesNotRetryTokenLimit pins that a summary cut off by the
// output cap is not asked for again: the same prompt would hit the same
// cap, so a retry only burns more tokens before reporting the failure.
func TestSummarizeDoesNotRetryTokenLimit(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{"<summary>cut off"}, fantasy.FinishReasonLength), nil).Times(1)

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 4096}}},
		SystemPrompt: "summarize",
		MaxTokens:    4096,
	}
	require.Error(t, sa.Summarize(t.Context(), sessID, compact, nil, nil))
}

// TestRejectedSummaryIsExcludedFromModelContext pins that the text of a
// summary attempt the session never adopted stays out of the history
// sent to the model. The failed message is kept in the store so the UI
// can show its error, but without this filter it is replayed as an
// ordinary assistant turn on every later request.
func TestRejectedSummaryIsExcludedFromModelContext(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	const junk = "Claude Opus 4.6 is no longer available. Please switch to Claude Opus 5.5."
	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{junk}, fantasy.FinishReasonStop), nil).Times(summaryMaxAttempts)

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}},
		SystemPrompt: "summarize",
	}
	require.Error(t, sa.Summarize(t.Context(), sessID, compact, nil, nil))

	stored, err := env.messages.List(t.Context(), sessID)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(stored, func(m message.Message) bool {
		return m.IsSummaryMessage && m.Content().Text == junk
	}), "the rejected attempt must stay stored so the UI can show its error")

	sess, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	msgs, err := getSessionMessages(t.Context(), sa.messages, sess)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)
	for _, m := range msgs {
		require.False(t, m.IsSummaryMessage, "an unadopted summary message must not be part of the model context")
		require.NotContains(t, m.Content().Text, junk)
	}
}

// TestGetSessionMessagesStartsAtTheAdoptedSummary pins that the model
// context begins at the session's summary, relabelled as a user message,
// and carries nothing from before it.
func TestGetSessionMessagesStartsAtTheAdoptedSummary(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	add := func(role message.MessageRole, text string, isSummary bool) message.Message {
		t.Helper()
		msg, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
			Role:             role,
			Parts:            []message.ContentPart{message.TextContent{Text: text}},
			IsSummaryMessage: isSummary,
		})
		require.NoError(t, err)
		return msg
	}
	add(message.User, "old question", false)
	add(message.Assistant, "old answer", false)
	summary := add(message.Assistant, "the summary", true)
	add(message.User, "new question", false)
	add(message.Assistant, "new answer", false)

	sess.SummaryMessageID = summary.ID
	sess, err = env.sessions.Save(t.Context(), sess)
	require.NoError(t, err)

	msgs, err := getSessionMessages(t.Context(), sa.messages, sess)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.Equal(t, "the summary", msgs[0].Content().Text)
	require.Equal(t, message.User, msgs[0].Role)
	require.Equal(t, "new question", msgs[1].Content().Text)
	require.Equal(t, "new answer", msgs[2].Content().Text)
}

// TestGetSessionMessagesKeepsEverythingWhenTheSummaryIsGone pins the
// fallback for a session pointing at a summary that no longer exists: the
// whole transcript is the context, not an empty one.
func TestGetSessionMessagesKeepsEverythingWhenTheSummaryIsGone(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	for _, text := range []string{"one", "two"} {
		_, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
			Role:  message.User,
			Parts: []message.ContentPart{message.TextContent{Text: text}},
		})
		require.NoError(t, err)
	}

	sess.SummaryMessageID = "no-such-message"
	sess, err = env.sessions.Save(t.Context(), sess)
	require.NoError(t, err)

	msgs, err := getSessionMessages(t.Context(), sa.messages, sess)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Equal(t, "one", msgs[0].Content().Text)
	require.Equal(t, "two", msgs[1].Content().Text)
}

// TestSummarizeExtractsContentBetweenSummaryTags pins that a compliant
// answer has its wrapper tags (and anything a model added outside
// them) stripped before being persisted: the tags are a detection
// sentinel for Summarize, not part of the conversation memory the
// resumed turn, or a later compaction, should see.
func TestSummarizeExtractsContentBetweenSummaryTags(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		Return(streamOf([]string{
			"Sure, here it is.\n", summaryTagOpen, "\nAn exact `<summary>...",
			"</summary>` example.\n", "Next steps.\n", summaryTagClose, "\nHope that helps!",
		}, fantasy.FinishReasonStop), nil)

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}},
		SystemPrompt: "summarize",
	}
	require.NoError(t, sa.Summarize(t.Context(), sessID, compact, nil, nil))

	updated, err := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, err)
	summaryMsg, err := env.messages.Get(t.Context(), updated.SummaryMessageID)
	require.NoError(t, err)
	require.Equal(t, "An exact `<summary>...</summary>` example.\nNext steps.", summaryMsg.Content().Text,
		"only the content between the tags must survive, not any preamble or trailing chatter around them")
}

func TestExtractSummaryTagUsesLastClose(t *testing.T) {
	t.Parallel()

	for _, body := range []string{
		"Style the `<summary>` element.\nNext steps.",
		"Move `</summary>` to the end.\nNext steps.",
		"first</summary> and <summary>second",
	} {
		got, ok := extractSummaryTag("before<summary>\n" + body + "\n</summary>after")
		require.True(t, ok)
		require.Equal(t, body, got)
	}
	for _, text := range []string{"missing</summary>", "<summary>missing", "</summary>before<summary>", "<summary></summary>", "<summary>  </summary>"} {
		_, ok := extractSummaryTag(text)
		require.False(t, ok, text)
	}
}

// TestSummarizeCarriesRunningBackgroundAgentsIntoThePrompt pins the wiring
// between the summarize call and the session's running background agents:
// the model writing the summary must be told which agent ids are still
// out, or the resumed assistant cannot match their notices to its requests.
func TestSummarizeCarriesRunningBackgroundAgentsIntoThePrompt(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)
	asked := ""
	sa.runningBackgroundAgents = func(sessionID string) []backgroundAgentInfo {
		asked = sessionID
		return []backgroundAgentInfo{{ID: "agent-7", AgentType: "explore", Task: "Map the auth flow"}}
	}

	var gotPrompt string
	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			for _, m := range call.Prompt {
				if m.Role == fantasy.MessageRoleSystem {
					continue
				}
				for _, part := range m.Content {
					if text, ok := part.(fantasy.TextPart); ok {
						gotPrompt += text.Text + "\n"
					}
				}
			}
			return streamOf([]string{"<summary>ok</summary>"}, fantasy.FinishReasonStop), nil
		})

	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}},
		SystemPrompt: "summarize",
	}
	require.NoError(t, sa.Summarize(t.Context(), sessID, compact, nil, nil))

	require.Equal(t, sessID, asked, "the agents asked for are those of the session being summarized")
	require.Contains(t, gotPrompt, "## Running Background Agents")
	require.Contains(t, gotPrompt, "agent-7")
}

// TestSummarizeAppendsSummaryTagInstructionForAnyCompactAgent pins that
// the <summary> requirement is enforced by Summarize itself, not left
// to summary.md alone: a host agent's CompactAgent can point at any
// agent ID, built-in or custom, whose own system prompt knows nothing
// about the sentinel. Both the instruction and the rejection must
// still apply to it.
func TestSummarizeAppendsSummaryTagInstructionForAnyCompactAgent(t *testing.T) {
	t.Parallel()

	sa, env := summarizeGomockEnv(t)
	sessID := seedSession(t, sa, env)

	var gotSystemPrompt string
	compactModel := newMockLanguageModel(t)
	compactModel.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			for _, m := range call.Prompt {
				if m.Role != fantasy.MessageRoleSystem {
					continue
				}
				for _, part := range m.Content {
					if text, ok := part.(fantasy.TextPart); ok {
						gotSystemPrompt += text.Text
					}
				}
			}
			// This agent ignores the instruction and just keeps
			// doing the task instead of summarizing it.
			return streamOf([]string{"done installing the thing, no summary here"}, fantasy.FinishReasonStop), nil
		}).Times(summaryMaxAttempts)

	// A custom compact agent unrelated to the built-in summary.md
	// template, standing in for a host agent whose CompactAgent points
	// at some other agent ID entirely.
	compact := resolvedAgent{
		Model:        Model{Model: compactModel, CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}}},
		SystemPrompt: "You are a pirate. Translate everything into pirate speak.",
	}
	err := sa.Summarize(t.Context(), sessID, compact, nil, nil)
	require.Error(t, err, "a custom compact agent's output must be held to the same <summary> requirement")

	require.Contains(t, gotSystemPrompt, "You are a pirate.",
		"the custom agent's own system prompt must still be sent")
	require.Contains(t, gotSystemPrompt, summaryTagOpen,
		"Summarize must append the <summary> requirement regardless of which agent supplies the base system prompt")

	updated, getErr := env.sessions.Get(t.Context(), sessID)
	require.NoError(t, getErr)
	require.Empty(t, updated.SummaryMessageID)
}
