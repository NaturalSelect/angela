package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

// fakeResponsesServer answers each streamed POST to the Responses endpoint
// with the next scripted response and records every request body.
type fakeResponsesServer struct {
	server *httptest.Server

	mu      sync.Mutex
	bodies  []map[string]any
	replies [][]string
}

func newFakeResponsesServer(t *testing.T, replies ...[]string) *fakeResponsesServer {
	t.Helper()

	s := &fakeResponsesServer{replies: replies}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		index := len(s.bodies)
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range s.replies[min(index, len(s.replies)-1)] {
			var typed struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal([]byte(event), &typed)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typed.Type, event)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *fakeResponsesServer) recordedBodies() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.bodies)
}

func responsesEventJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func responsesObject(responseID string, output []any) map[string]any {
	return map[string]any{
		"id":     responseID,
		"status": "completed",
		"output": output,
		"usage":  map[string]any{"input_tokens": 3, "output_tokens": 2, "total_tokens": 5},
	}
}

func responsesCreatedEvent(responseID string) string {
	return responsesEventJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": responseID, "status": "in_progress", "output": []any{}}})
}

// responsesToolCallEvents is a complete streamed response that calls one tool.
func responsesToolCallEvents(responseID, callID, name, arguments string) []string {
	item := map[string]any{"type": "function_call", "id": "fc_" + callID, "call_id": callID, "name": name, "status": "completed", "arguments": arguments}
	return []string{
		responsesCreatedEvent(responseID),
		responsesEventJSON(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "function_call", "id": "fc_" + callID, "call_id": callID, "name": name, "status": "in_progress", "arguments": ""}}),
		responsesEventJSON(map[string]any{"type": "response.function_call_arguments.delta", "output_index": 0, "delta": arguments}),
		responsesEventJSON(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item}),
		responsesEventJSON(map[string]any{"type": "response.completed", "response": responsesObject(responseID, []any{item})}),
	}
}

// responsesTextEvents is a complete streamed text response.
func responsesTextEvents(responseID, text string) []string {
	itemID := "msg_" + responseID
	message := map[string]any{
		"type": "message", "id": itemID, "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
	}
	return []string{
		responsesCreatedEvent(responseID),
		responsesEventJSON(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "message", "id": itemID, "role": "assistant", "status": "in_progress", "content": []any{}}}),
		responsesEventJSON(map[string]any{"type": "response.output_text.delta", "item_id": itemID, "output_index": 0, "content_index": 0, "delta": text}),
		responsesEventJSON(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": message}),
		responsesEventJSON(map[string]any{"type": "response.completed", "response": responsesObject(responseID, []any{message})}),
	}
}

// runLookupTurn runs one session turn on languageModel with a lookup tool
// that answers word. It returns the final reply and how often the tool ran.
func runLookupTurn(t *testing.T, languageModel fantasy.LanguageModel, prompt, word string) (string, int) {
	t.Helper()

	return runLookupTurnWithCacheTTL(t, languageModel, "", prompt, word)
}

// runLookupTurnWithCacheTTL is runLookupTurn with the cache breakpoints of
// its requests living for ttl.
func runLookupTurnWithCacheTTL(t *testing.T, languageModel fantasy.LanguageModel, ttl anthropic.CacheTTL, prompt, word string) (string, int) {
	t.Helper()

	session := newLookupSession(t, languageModel, ttl, word)
	reply := session.run(prompt)
	return reply, int(session.lookups.Load())
}

// lookupSession is one session on a model, with a lookup tool that answers
// word, that takes several turns in a row.
type lookupSession struct {
	t         *testing.T
	agent     SessionAgent
	resolved  resolvedAgent
	sessionID string
	lookups   atomic.Int32
}

func newLookupSession(t *testing.T, languageModel fantasy.LanguageModel, ttl anthropic.CacheTTL, word string) *lookupSession {
	t.Helper()

	s := &lookupSession{t: t}
	type lookupInput struct{}
	lookup := tools.NewTool("lookup", "Returns the secret word.", func(context.Context, lookupInput, fantasy.ToolCall) tools.Result {
		s.lookups.Add(1)
		return tools.Ok(word)
	})

	env := testEnv(t)
	s.agent, s.resolved = testSessionAgent(env, languageModel, nil, "You are a test assistant.", lookup)
	s.resolved.Model.PromptCacheTTL = ttl
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	s.sessionID = sess.ID
	return s
}

// run sends prompt as the next user turn and returns the final reply.
func (s *lookupSession) run(prompt string) string {
	s.t.Helper()

	res, err := s.agent.Run(s.t.Context(), SessionAgentCall{Agent: s.resolved, SessionID: s.sessionID, Prompt: prompt})
	require.NoError(s.t, err)
	return res.Response.Content.Text()
}

// responsesLookupModel builds the model of a Responses API provider that
// talks to server, through the same builder a turn uses.
func responsesLookupModel(t *testing.T, server *fakeResponsesServer, model config.ProviderModel) fantasy.LanguageModel {
	t.Helper()

	providerCfg := config.ProviderConfig{ID: "gateway", Type: openai.Name, APIKey: "test-key", BaseURL: server.server.URL}
	provider, err := newModelPrefTestCoordinator(t, nil).models().buildProvider(providerCfg, model, false, false)
	require.NoError(t, err)
	languageModel, err := provider.LanguageModel(t.Context(), "m")
	require.NoError(t, err)
	return languageModel
}

func TestResponsesContinuationSendsOnlyNewInputWithinATurn(t *testing.T) {
	t.Parallel()

	server := newFakeResponsesServer(
		t,
		responsesToolCallEvents("resp_1", "call_1", "lookup", `{}`),
		responsesTextEvents("resp_2", "done"),
	)
	// NOTE: The setting sits on the model so the model level path is the one exercised.
	model := config.ProviderModel{
		Model:        catwalk.Model{ID: "m"},
		UseResponses: new(true),
		Continuation: config.ContinuationHTTP,
	}
	languageModel := responsesLookupModel(t, server, model)

	reply, lookups := runLookupTurn(t, languageModel, "go", "found")
	require.Equal(t, "done", reply)
	require.Equal(t, 1, lookups)

	bodies := server.recordedBodies()
	require.Len(t, bodies, 2)
	require.NotContains(t, bodies[0], "previous_response_id")
	require.Equal(t, "resp_1", bodies[1]["previous_response_id"])
	require.Equal(t, true, bodies[1]["store"])
	input, ok := bodies[1]["input"].([]any)
	require.True(t, ok, "input is %T", bodies[1]["input"])
	require.Len(t, input, 1)
	require.Equal(t, "function_call_output", input[0].(map[string]any)["type"])
}

func TestResponsesContinuationOverWebSocketAsksForAnUpgrade(t *testing.T) {
	t.Parallel()

	upgrades := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case upgrades <- r.Header.Get("Upgrade"):
		default:
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)

	providerCfg := config.ProviderConfig{
		ID: "gateway", Type: openai.Name, APIKey: "test-key", BaseURL: server.URL,
		UseResponses: new(true), Continuation: config.ContinuationWebSocket,
	}
	provider, err := newModelPrefTestCoordinator(t, nil).models().buildProvider(providerCfg, config.ProviderModel{Model: catwalk.Model{ID: "m"}}, false, false)
	require.NoError(t, err)
	languageModel, err := provider.LanguageModel(t.Context(), "m")
	require.NoError(t, err)

	_, err = languageModel.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	require.Error(t, err)

	select {
	case upgrade := <-upgrades:
		require.True(t, strings.EqualFold(upgrade, "websocket"), "Upgrade header was %q", upgrade)
	default:
		t.Fatal("The server received no request")
	}
}

func TestResponsesContinuationIsIgnoredWhereTheProviderCannotHonourIt(t *testing.T) {
	t.Parallel()

	copilotID := string(catwalk.InferenceProviderCopilot)
	tests := []struct {
		name        string
		providerCfg config.ProviderConfig
	}{
		{name: "anthropic", providerCfg: config.ProviderConfig{ID: "anthropic", Type: anthropic.Name, APIKey: "test-key"}},
		{name: "azure", providerCfg: config.ProviderConfig{ID: "azure", Type: azure.Name, APIKey: "test-key", BaseURL: "https://example.openai.azure.com"}},
		{name: "copilot", providerCfg: config.ProviderConfig{ID: copilotID, Type: openaicompat.Name, APIKey: "test-key", BaseURL: "https://copilot.example", UseResponses: new(true)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.providerCfg.Continuation = config.ContinuationWebSocket
			provider, err := newModelPrefTestCoordinator(t, nil).models().buildProvider(tt.providerCfg, config.ProviderModel{Model: catwalk.Model{ID: "m"}}, false, false)
			require.NoError(t, err)
			require.NotNil(t, provider)
		})
	}
}
