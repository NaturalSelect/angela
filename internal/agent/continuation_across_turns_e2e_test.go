package agent

import (
	"strings"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
)

func TestAnthropicContinuationContinuesTheThreadAcrossUserTurns(t *testing.T) {
	t.Parallel()

	server := newFakeAnthropicServer(
		t,
		anthropicToolUseEvents("msg_1", "toolu_1", "lookup", `{}`),
		anthropicTextEvents("msg_2", "done"),
		anthropicTextEvents("msg_3", "again"),
	)
	model := config.ProviderModel{Model: catwalk.Model{ID: "m"}, Continuation: config.ContinuationHTTP}
	languageModel, ttl := anthropicLookupModel(t, server, config.ProviderConfig{}, model)

	session := newLookupSession(t, languageModel, ttl, "found")
	require.Equal(t, "done", session.run("first"))
	require.Equal(t, "again", session.run("second"))

	requests := server.recorded()
	require.Len(t, requests, 3)
	require.Equal(t, map[string]any{"type": "continue", "previous_message_id": "msg_2"}, requests[2].body["thread"])
	require.Empty(t, requests[2].body["system"])
	require.Empty(t, requests[2].body["tools"])

	messages, ok := requests[2].body["messages"].([]any)
	require.True(t, ok, "messages is %T", requests[2].body["messages"])
	require.Len(t, messages, 1, "only the new user message may follow the thread")
	require.Equal(t, "user", messages[0].(map[string]any)["role"])
}

func TestResponsesSocketContinuesAcrossCommitsAndManualSummary(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	server := newFakeResponsesSocket(t,
		responsesTextEvents("resp_first", "first answer"),
		responsesTextEvents("resp_second", "second answer"),
		responsesTextEvents("resp_summary", "<summary>adopted summary</summary>"),
		responsesTextEvents("resp_after", "done"),
	)
	coord, env := newModelPrefTestCoordinatorEnv(t, nil)
	cfg := coord.cfg.Config()
	provider, ok := cfg.Providers.Get("mock")
	require.True(t, ok)
	provider.BaseURL = server.server.URL
	provider.UseResponses = new(true)
	provider.Continuation = config.ContinuationWebSocket
	cfg.Providers.Set("mock", provider)
	sess, err := env.sessions.Create(ctx, "named session")
	require.NoError(t, err)
	git := initEnvironmentRepo(t, env.workingDir)
	run := func(text string) {
		t.Helper()
		_, err := coord.Run(ctx, sess.ID, message.QueuedPrompt{Prompt: text})
		require.NoError(t, err)
	}

	git("commit", "--allow-empty", "-m", "first snapshot")
	run("question one")
	git("commit", "--allow-empty", "-m", "second snapshot")
	run("question two")
	git("commit", "--allow-empty", "-m", "third snapshot")
	require.NoError(t, coord.Summarize(ctx, sess.ID))
	run("question three")

	frames := server.recordedBodies()
	require.Len(t, frames, 4)
	inputs := func(index int) []gjson.Result {
		return gjson.Parse(responsesEventJSON(frames[index]["input"])).Array()
	}
	first := inputs(0)
	require.GreaterOrEqual(t, len(first), 4)
	require.NotContains(t, first[0].Raw, "first snapshot")
	require.Contains(t, first[len(first)-2].Raw, "first snapshot")
	require.Contains(t, first[len(first)-3].Raw, "Today's date:")

	require.Equal(t, "resp_first", frames[1]["previous_response_id"])
	second := inputs(1)
	require.GreaterOrEqual(t, len(second), 2)
	for _, item := range second[:len(second)-1] {
		require.True(t, reminder.IsWrapped(item.Get("content.0.text").String()))
	}
	require.Contains(t, second[len(second)-2].Raw, "second snapshot")
	require.Equal(t, "question two", second[len(second)-1].Get("content.0.text").String())

	require.Equal(t, "resp_second", frames[2]["previous_response_id"])
	summary := inputs(2)
	require.Len(t, summary, 1)
	require.Contains(t, summary[0].Raw, "You are summarizing a conversation")
	require.NotContains(t, summary[0].Raw, "third snapshot")

	require.NotContains(t, frames[3], "previous_response_id")
	after := inputs(3)
	require.NotEmpty(t, after)
	require.Equal(t, first[0].Raw, after[0].Raw)
	body := responsesEventJSON(frames[3]["input"])
	require.Contains(t, body, "adopted summary")
	require.NotContains(t, body, "second snapshot")
	require.Equal(t, 1, strings.Count(body, "third snapshot"))
	require.Equal(t, 1, strings.Count(body, "Today's date:"))
	require.Contains(t, body, "question three")
}

func TestResponsesContinuationContinuesTheChainAcrossUserTurns(t *testing.T) {
	t.Parallel()

	server := newFakeResponsesServer(
		t,
		responsesToolCallEvents("resp_1", "call_1", "lookup", `{}`),
		responsesTextEvents("resp_2", "done"),
		responsesTextEvents("resp_3", "again"),
	)
	model := config.ProviderModel{
		Model:        catwalk.Model{ID: "m"},
		UseResponses: new(true),
		Continuation: config.ContinuationHTTP,
	}
	languageModel := responsesLookupModel(t, server, model)

	session := newLookupSession(t, languageModel, "", "found")
	require.Equal(t, "done", session.run("first"))
	require.Equal(t, "again", session.run("second"))

	bodies := server.recordedBodies()
	require.Len(t, bodies, 3)
	require.Equal(t, "resp_2", bodies[2]["previous_response_id"])

	input, ok := bodies[2]["input"].([]any)
	require.True(t, ok, "input is %T", bodies[2]["input"])
	require.Len(t, input, 1, "only the new user message may follow the chain")
	require.Equal(t, "user", input[0].(map[string]any)["role"])
}
