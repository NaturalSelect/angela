package agent

import (
	"cmp"
	"net/url"
	"os"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/anthropic"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

// NOTE: Runs only when ANGELA_TEST_ANTHROPIC_BASE_URL and ANGELA_TEST_ANTHROPIC_API_KEY name an endpoint that accepts the message-threads beta. ANGELA_TEST_ANTHROPIC_MODEL picks the model.
func liveAnthropicEndpoint(t *testing.T) (upstream *url.URL, apiKey, model string) {
	t.Helper()

	rawURL := os.Getenv("ANGELA_TEST_ANTHROPIC_BASE_URL")
	apiKey = os.Getenv("ANGELA_TEST_ANTHROPIC_API_KEY")
	if rawURL == "" || apiKey == "" {
		t.Skip("ANGELA_TEST_ANTHROPIC_BASE_URL and ANGELA_TEST_ANTHROPIC_API_KEY are not set")
	}
	// NOTE: The SDK adds /v1/messages itself, so a base URL that already ends in /v1 would be forwarded to /v1/v1/messages.
	upstream, err := url.Parse(config.NormalizeBaseURL(rawURL, catwalk.TypeAnthropic))
	require.NoError(t, err)
	return upstream, apiKey, cmp.Or(os.Getenv("ANGELA_TEST_ANTHROPIC_MODEL"), "claude-haiku-4-5")
}

func TestLiveAnthropicContinuation(t *testing.T) {
	upstream, apiKey, model := liveAnthropicEndpoint(t)

	proxy := newRecordingProxy(t, upstream)
	providerCfg := config.ProviderConfig{
		ID:           "live",
		Type:         anthropic.Name,
		APIKey:       apiKey,
		BaseURL:      proxy.url,
		Continuation: config.ContinuationHTTP,
	}
	provider, err := newModelPrefTestCoordinator(t, nil).models().buildProvider(providerCfg, config.ProviderModel{Model: catwalk.Model{ID: model}}, false, false)
	require.NoError(t, err)
	languageModel, err := provider.LanguageModel(t.Context(), model)
	require.NoError(t, err)

	reply, lookups := runLookupTurn(t, languageModel, "Call the lookup tool once, then answer with the secret word it returned and nothing else.", liveSecretWord)
	require.GreaterOrEqual(t, lookups, 1, "The model never called the tool, so the turn had only one step")
	require.Contains(t, reply, liveSecretWord)

	requireThreadFollowUpsSendOnlyNewMessages(t, proxy.postsTo("/messages"))
}

func requireThreadFollowUpsSendOnlyNewMessages(t *testing.T, posts []proxiedRequest) {
	t.Helper()

	require.GreaterOrEqual(t, len(posts), 2, "The turn should take at least two steps")
	require.Equal(t, map[string]any{"type": "create"}, posts[0].body["thread"])
	for i, post := range posts[1:] {
		thread, _ := post.body["thread"].(map[string]any)
		require.Equal(t, "continue", thread["type"], "Follow-up %d continued nothing", i+1)
		require.NotEmpty(t, thread["previous_message_id"], "Follow-up %d named no message to continue", i+1)
		require.Empty(t, post.body["system"], "Follow-up %d resent the system prompt", i+1)
		require.Empty(t, post.body["tools"], "Follow-up %d resent the tools", i+1)

		messages, ok := post.body["messages"].([]any)
		require.True(t, ok, "Follow-up %d messages is %T", i+1, post.body["messages"])
		require.NotEmpty(t, messages)
		for _, message := range messages {
			require.Equal(t, "user", message.(map[string]any)["role"], "Follow-up %d resent history", i+1)
			blocks, ok := message.(map[string]any)["content"].([]any)
			require.True(t, ok, "Follow-up %d content is %T", i+1, message.(map[string]any)["content"])
			for _, block := range blocks {
				require.Equal(t, "tool_result", block.(map[string]any)["type"], "Follow-up %d resent history", i+1)
			}
		}
	}
}
