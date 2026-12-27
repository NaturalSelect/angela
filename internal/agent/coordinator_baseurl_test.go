package agent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openrouter"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

// generateWithCapturedPath drives providerCfg all the way through
// buildProvider, LanguageModel, and Generate against a local test
// server, and returns the request path the underlying SDK actually
// sent. Generate's own response is discarded: the server response is
// intentionally minimal (or an error), because only the request path
// under test matters.
func generateWithCapturedPath(t *testing.T, coord *coordinator, providerCfg config.ProviderConfig, model config.SelectedModel) string {
	t.Helper()

	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	providerCfg.BaseURL = server.URL + providerCfg.BaseURL

	coord.cfg.Config().Providers.Set(providerCfg.ID, providerCfg)
	published, ok := coord.cfg.Config().Providers.Get(providerCfg.ID)
	require.True(t, ok)

	provider, err := coord.models().buildProvider(published, config.ProviderModel{Model: catwalk.Model{ID: model.Model}}, false, false)
	require.NoError(t, err)

	lm, err := provider.LanguageModel(t.Context(), model.Model)
	require.NoError(t, err)

	_, _ = lm.Generate(t.Context(), fantasy.Call{
		Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")},
	})
	return gotPath
}

type providerTransport func(*http.Request) *http.Response

func (respond providerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	resp := respond(req)
	resp.Request = req
	return resp, nil
}

func stubProviderTransport(t *testing.T, respond providerTransport) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = respond
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func providerJSON(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

const chatCompletion = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`

func TestProviderRedirectsStayOnOrigin(t *testing.T) {
	for _, tc := range []struct {
		name           string
		debug, copilot bool
	}{
		{name: "ordinary"},
		{name: "debug", debug: true},
		{name: "copilot", copilot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord := newModelPrefTestCoordinator(t, nil)
			coord.cfg.Config().Options.Debug = tc.debug
			cfg := config.ProviderConfig{ID: "gateway", Type: catwalk.TypeAnthropic, BaseURL: "https://relay.invalid/v1", APIKey: "fixture"}
			path := "/messages"
			if tc.copilot {
				cfg.ID = string(catwalk.InferenceProviderCopilot)
				cfg.Type = catwalk.TypeOpenAICompat
				path = "/chat/completions"
			}
			var requests []string
			stubProviderTransport(t, func(req *http.Request) *http.Response {
				requests = append(requests, req.URL.String())
				if tc.copilot && len(requests) == 1 {
					require.Equal(t, "agent", req.Header.Get("X-Initiator"))
				}
				location := "/retry"
				if len(requests) == 2 {
					location = "https://other.invalid/third"
				} else if len(requests) > 2 {
					return providerJSON(chatCompletion)
				}
				return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {location}}, Body: http.NoBody}
			})
			model := config.ProviderModel{ID: "m"}
			p, err := coord.models().buildProvider(cfg, model, false, true)
			require.NoError(t, err)
			lm, err := p.LanguageModel(t.Context(), model.ID)
			require.NoError(t, err)
			_, err = lm.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
			require.Error(t, err)
			require.Equal(t, []string{cfg.BaseURL + path, "https://relay.invalid/retry"}, requests)
		})
	}
}

type providerRequests []string

func (r *providerRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	*r = append(*r, req.URL.String())
	status := http.StatusOK
	if req.Method == http.MethodPost {
		status = http.StatusBadRequest
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{}`)),
		Request:    req,
	}, nil
}

func TestProviderRejectsIgnoredEndpoints(t *testing.T) {
	t.Parallel()
	factory := newModelPrefTestCoordinator(t, nil).models()
	model := config.ProviderModel{Model: catwalk.Model{ID: "claude-test"}}
	for _, typ := range []catwalk.Type{catwalk.TypeOpenRouter, catwalk.TypeVertexAI} {
		cfg := config.ProviderConfig{ID: "test", Type: typ, BaseURL: "https://relay.invalid"}
		_, err := factory.buildProvider(cfg, model, false, false)
		require.ErrorContains(t, err, "base_url")
	}
}

func TestProviderRequestsUseVerifiedEndpoint(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	const relay = "https://relay.invalid/prefix"
	for _, tc := range []struct {
		typ                             catwalk.Type
		key, override, probe, inference string
	}{
		{catwalk.TypeOpenRouter, "fixture", openrouter.DefaultURL + "/responses", openrouter.DefaultURL + "/credits", openrouter.DefaultURL + "/chat/completions"},
		{catwalk.TypeOpenAICompat, "fixture", relay + "/responses", relay + "/models", relay + "/chat/completions"},
		{catwalk.TypeVercel, "vck_fixture", relay + "/chat/completions", "", relay + "/chat/completions"},
		{catwalk.TypeBedrock, "ABSKfixture", relay, "", relay + "/model/test-model/invoke"},
	} {
		t.Run(string(tc.typ), func(t *testing.T) {
			var requests providerRequests
			http.DefaultTransport = &requests
			catalog := catwalk.Provider{ID: catwalk.InferenceProvider(tc.typ), Type: tc.typ}
			dest, err := coord.cfg.Config().GlobalProviderDestination(catalog, tc.override)
			require.NoError(t, err)
			require.NoError(t, dest.TestKey(tc.key, config.IdentityResolver()))
			if tc.probe != "" {
				require.Equal(t, providerRequests{tc.probe}, requests)
			} else {
				require.Empty(t, requests)
			}
			requests = nil
			cfg := config.ProviderConfig{ID: dest.ID, Type: dest.Type, BaseURL: dest.BaseURL, APIKey: tc.key}
			model := config.ProviderModel{Model: catwalk.Model{ID: "test-model"}}
			provider, err := coord.models().buildProvider(cfg, model, false, false)
			require.NoError(t, err)
			lm, err := provider.LanguageModel(t.Context(), model.ID)
			require.NoError(t, err)
			_, _ = lm.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
			require.Equal(t, providerRequests{tc.inference}, requests)
		})
	}
}

// TestBuildAnthropicProviderNormalizesUserSuppliedV1 pins the exact bug
// report this fix addresses: an Anthropic-type base URL copied with a
// trailing "/v1" must not turn into "/v1/v1/messages" on the wire, since
// the Anthropic SDK already hardcodes "v1/messages" as a relative path.
func TestBuildAnthropicProviderNormalizesUserSuppliedV1(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	providerCfg := config.ProviderConfig{
		ID:      "custom-anthropic",
		Type:    catwalk.TypeAnthropic,
		BaseURL: "/v1", // appended to the httptest server URL below.
		APIKey:  "test-key",
	}
	model := config.SelectedModel{Provider: providerCfg.ID, Model: "claude-test"}

	gotPath := generateWithCapturedPath(t, coord, providerCfg, model)
	require.Equal(t, "/v1/messages", gotPath)
}

// TestBuildOpenaiCompatProviderNormalizesCopiedEndpoint pins that an
// openai-compat base URL copied straight from vendor REST docs (which
// typically show the full "/v1/chat/completions" endpoint, not just the
// base) does not get "/chat/completions" duplicated on the wire.
func TestBuildOpenaiCompatProviderNormalizesCopiedEndpoint(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	providerCfg := config.ProviderConfig{
		ID:      "custom-openai-compat",
		Type:    catwalk.TypeOpenAICompat,
		BaseURL: "/v1/chat/completions", // appended to the httptest server URL below.
		APIKey:  "test-key",
	}
	model := config.SelectedModel{Provider: providerCfg.ID, Model: "gpt-test"}

	gotPath := generateWithCapturedPath(t, coord, providerCfg, model)
	require.Equal(t, "/v1/chat/completions", gotPath)
}

// TestBuildOpenaiCompatProviderPreservesBareDomain pins that a built-in
// provider whose real endpoint sits at the domain root (like Copilot) is
// left untouched by normalization — the fix only strips accidentally
// duplicated suffixes, it never appends a missing version segment.
func TestBuildOpenaiCompatProviderPreservesBareDomain(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	providerCfg := config.ProviderConfig{
		ID:      "custom-openai-compat-bare",
		Type:    catwalk.TypeOpenAICompat,
		BaseURL: "", // the httptest server's bare URL, appended below.
		APIKey:  "test-key",
	}
	model := config.SelectedModel{Provider: providerCfg.ID, Model: "gpt-test"}

	gotPath := generateWithCapturedPath(t, coord, providerCfg, model)
	require.Equal(t, "/chat/completions", gotPath)
}
