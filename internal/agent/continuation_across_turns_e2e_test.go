package agent

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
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
