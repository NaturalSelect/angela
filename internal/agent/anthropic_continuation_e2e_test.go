package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

const anthropicThreadBeta = "message-threads-2026-08-12"

type anthropicStreamEvent struct{ event, data string }

type anthropicRequestRecord struct {
	body  map[string]any
	betas []string
}

// fakeAnthropicServer answers each POST to the messages endpoint with the
// next scripted stream and records every request.
type fakeAnthropicServer struct {
	server *httptest.Server

	mu       sync.Mutex
	requests []anthropicRequestRecord
	replies  [][]anthropicStreamEvent
}

func newFakeAnthropicServer(t *testing.T, replies ...[]anthropicStreamEvent) *fakeAnthropicServer {
	t.Helper()

	s := &fakeAnthropicServer{replies: replies}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var betas []string
		for _, value := range r.Header.Values("anthropic-beta") {
			for part := range strings.SplitSeq(value, ",") {
				betas = append(betas, strings.TrimSpace(part))
			}
		}
		s.mu.Lock()
		index := len(s.requests)
		s.requests = append(s.requests, anthropicRequestRecord{body: body, betas: betas})
		s.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range s.replies[min(index, len(s.replies)-1)] {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.event, e.data)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *fakeAnthropicServer) recorded() []anthropicRequestRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func anthropicEvent(event string, data map[string]any) anthropicStreamEvent {
	encoded, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	return anthropicStreamEvent{event: event, data: string(encoded)}
}

// anthropicMessageEvents is a complete streamed message with one content
// block, which opens as block and fills in through delta.
func anthropicMessageEvents(messageID, stopReason string, block, delta map[string]any) []anthropicStreamEvent {
	message := map[string]any{
		"id": messageID, "type": "message", "role": "assistant", "model": "m",
		"content": []any{}, "stop_reason": nil,
		"usage": map[string]any{"input_tokens": 3, "output_tokens": 1},
	}
	return []anthropicStreamEvent{
		anthropicEvent("message_start", map[string]any{"type": "message_start", "message": message}),
		anthropicEvent("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": block}),
		anthropicEvent("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": delta}),
		anthropicEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
		anthropicEvent("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 2},
		}),
		anthropicEvent("message_stop", map[string]any{"type": "message_stop"}),
	}
}

// anthropicToolUseEvents is a streamed message that calls one tool.
func anthropicToolUseEvents(messageID, toolUseID, name, input string) []anthropicStreamEvent {
	return anthropicMessageEvents(
		messageID, "tool_use",
		map[string]any{"type": "tool_use", "id": toolUseID, "name": name, "input": map[string]any{}},
		map[string]any{"type": "input_json_delta", "partial_json": input},
	)
}

// anthropicTextEvents is a streamed text message.
func anthropicTextEvents(messageID, text string) []anthropicStreamEvent {
	return anthropicMessageEvents(
		messageID, "end_turn",
		map[string]any{"type": "text", "text": ""},
		map[string]any{"type": "text_delta", "text": text},
	)
}

// anthropicLookupModel builds the model of an Anthropic provider that talks
// to server, through the same builder a turn uses, and the cache TTL the
// model resolves to.
func anthropicLookupModel(t *testing.T, server *fakeAnthropicServer, providerCfg config.ProviderConfig, model config.ProviderModel) (fantasy.LanguageModel, anthropic.CacheTTL) {
	t.Helper()

	providerCfg.ID, providerCfg.Type = "gateway", anthropic.Name
	providerCfg.APIKey, providerCfg.BaseURL = "test-key", server.server.URL

	provider, err := newModelPrefTestCoordinator(t, nil).models().buildProvider(providerCfg, model, false, false)
	require.NoError(t, err)
	languageModel, err := provider.LanguageModel(t.Context(), "m")
	require.NoError(t, err)
	ttl, err := promptCacheTTLFor(providerCfg, model)
	require.NoError(t, err)
	return languageModel, ttl
}

// runAnthropicLookupTurn runs one lookup turn against a fake server that
// calls the tool once and then answers "done", and returns the server.
func runAnthropicLookupTurn(t *testing.T, providerCfg config.ProviderConfig, model config.ProviderModel) *fakeAnthropicServer {
	t.Helper()

	server := newFakeAnthropicServer(
		t,
		anthropicToolUseEvents("msg_1", "toolu_1", "lookup", `{}`),
		anthropicTextEvents("msg_2", "done"),
	)
	languageModel, ttl := anthropicLookupModel(t, server, providerCfg, model)

	reply, lookups := runLookupTurnWithCacheTTL(t, languageModel, ttl, "go", "found")
	require.Equal(t, "done", reply)
	require.Equal(t, 1, lookups)
	return server
}

func TestAnthropicContinuationSendsOnlyNewMessagesWithinATurn(t *testing.T) {
	t.Parallel()

	// NOTE: The setting sits on the model so the model level path is the one exercised.
	model := config.ProviderModel{Model: catwalk.Model{ID: "m"}, Continuation: config.ContinuationHTTP}
	requests := runAnthropicLookupTurn(t, config.ProviderConfig{}, model).recorded()

	require.Len(t, requests, 2)
	for _, request := range requests {
		require.Contains(t, request.betas, anthropicThreadBeta)
	}
	require.Equal(t, map[string]any{"type": "create"}, requests[0].body["thread"])
	require.Equal(t, map[string]any{"type": "continue", "previous_message_id": "msg_1"}, requests[1].body["thread"])
	require.Empty(t, requests[1].body["system"])
	require.Empty(t, requests[1].body["tools"])

	messages, ok := requests[1].body["messages"].([]any)
	require.True(t, ok, "messages is %T", requests[1].body["messages"])
	require.Len(t, messages, 1)
	follow := messages[0].(map[string]any)
	require.Equal(t, "user", follow["role"])
	blocks, ok := follow["content"].([]any)
	require.True(t, ok, "content is %T", follow["content"])
	require.Len(t, blocks, 1)
	require.Equal(t, "tool_result", blocks[0].(map[string]any)["type"])
}

func TestAnthropicWithoutContinuationSendsTheFullHistory(t *testing.T) {
	t.Parallel()

	model := config.ProviderModel{Model: catwalk.Model{ID: "m"}}
	requests := runAnthropicLookupTurn(t, config.ProviderConfig{}, model).recorded()

	require.Len(t, requests, 2)
	for _, request := range requests {
		require.NotContains(t, request.body, "thread")
		require.NotContains(t, request.betas, anthropicThreadBeta)
	}
	require.NotEmpty(t, requests[1].body["system"])
	require.NotEmpty(t, requests[1].body["tools"])
	messages, ok := requests[1].body["messages"].([]any)
	require.True(t, ok, "messages is %T", requests[1].body["messages"])
	require.Greater(t, len(messages), 1)
}
