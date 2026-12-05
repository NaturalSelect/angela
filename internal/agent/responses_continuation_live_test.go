package agent

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/openai"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

const liveSecretWord = "tangerine-7421"

// NOTE: Runs only when ANGELA_TEST_RESPONSES_BASE_URL and ANGELA_TEST_RESPONSES_API_KEY name a real OpenAI Responses endpoint. ANGELA_TEST_RESPONSES_MODEL picks the model.
func liveResponsesEndpoint(t *testing.T) (upstream *url.URL, apiKey, model string) {
	t.Helper()

	rawURL := os.Getenv("ANGELA_TEST_RESPONSES_BASE_URL")
	apiKey = os.Getenv("ANGELA_TEST_RESPONSES_API_KEY")
	if rawURL == "" || apiKey == "" {
		t.Skip("ANGELA_TEST_RESPONSES_BASE_URL and ANGELA_TEST_RESPONSES_API_KEY are not set")
	}
	upstream, err := url.Parse(rawURL)
	require.NoError(t, err)
	return upstream, apiKey, cmp.Or(os.Getenv("ANGELA_TEST_RESPONSES_MODEL"), "gpt-5-mini")
}

type proxiedRequest struct {
	method  string
	path    string
	upgrade string
	body    map[string]any
}

// recordingProxy forwards every request to the real endpoint and remembers
// it, so a test can see what the provider sent without a WebSocket library.
// WebSocket frames pass through unseen, but each upgrade handshake is kept.
type recordingProxy struct {
	url string

	mu       sync.Mutex
	requests []proxiedRequest
}

func newRecordingProxy(t *testing.T, upstream *url.URL) *recordingProxy {
	t.Helper()

	forward := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }}
	p := &recordingProxy{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorded := proxiedRequest{method: r.Method, path: r.URL.Path, upgrade: r.Header.Get("Upgrade")}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		_ = json.Unmarshal(body, &recorded.body)

		p.mu.Lock()
		p.requests = append(p.requests, recorded)
		p.mu.Unlock()
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

func (p *recordingProxy) responsesPosts() []proxiedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()

	var posts []proxiedRequest
	for _, r := range p.requests {
		if r.method == http.MethodPost && strings.HasSuffix(r.path, "/responses") {
			posts = append(posts, r)
		}
	}
	return posts
}

func (p *recordingProxy) upgrades() []proxiedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()

	var upgrades []proxiedRequest
	for _, r := range p.requests {
		if strings.EqualFold(r.upgrade, "websocket") {
			upgrades = append(upgrades, r)
		}
	}
	return upgrades
}

func TestLiveResponsesContinuation(t *testing.T) {
	upstream, apiKey, model := liveResponsesEndpoint(t)

	for _, continuation := range []config.ResponsesContinuation{config.ResponsesContinuationHTTP, config.ResponsesContinuationWebSocket} {
		t.Run(string(continuation), func(t *testing.T) {
			proxy := newRecordingProxy(t, upstream)
			providerCfg := config.ProviderConfig{
				ID:                    "live",
				Type:                  openai.Name,
				APIKey:                apiKey,
				BaseURL:               proxy.url,
				UseResponses:          new(true),
				ResponsesContinuation: continuation,
			}
			provider, err := newModelPrefTestCoordinator(t, nil).models().buildProvider(providerCfg, config.ProviderModel{Model: catwalk.Model{ID: model}}, false, false)
			require.NoError(t, err)
			languageModel, err := provider.LanguageModel(t.Context(), model)
			require.NoError(t, err)

			reply, lookups := runLookupTurn(t, languageModel, "Call the lookup tool once, then answer with the secret word it returned and nothing else.", liveSecretWord)
			require.GreaterOrEqual(t, lookups, 1, "The model never called the tool, so the turn had only one step")
			require.Contains(t, reply, liveSecretWord)

			switch continuation {
			case config.ResponsesContinuationHTTP:
				requireHTTPFollowUpsSendOnlyNewInput(t, proxy.responsesPosts())
			case config.ResponsesContinuationWebSocket:
				require.Empty(t, proxy.responsesPosts(), "WebSocket mode must not fall back to HTTP")
				require.Len(t, proxy.upgrades(), 1, "Every step of the turn should reuse one WebSocket connection")
			}
		})
	}
}

func requireHTTPFollowUpsSendOnlyNewInput(t *testing.T, posts []proxiedRequest) {
	t.Helper()

	require.GreaterOrEqual(t, len(posts), 2, "The turn should take at least two steps")
	require.NotContains(t, posts[0].body, "previous_response_id")
	for i, post := range posts[1:] {
		require.NotEmpty(t, post.body["previous_response_id"], "Follow-up %d continued nothing", i+1)
		require.Equal(t, true, post.body["store"], "Follow-up %d did not ask the server to store the response", i+1)
		input, ok := post.body["input"].([]any)
		require.True(t, ok, "Follow-up %d input is %T", i+1, post.body["input"])
		require.NotEmpty(t, input)
		for _, item := range input {
			require.Equal(t, "function_call_output", item.(map[string]any)["type"], "Follow-up %d resent history", i+1)
		}
	}
}
