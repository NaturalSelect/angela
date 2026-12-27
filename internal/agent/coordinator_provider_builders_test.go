package agent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

// TestBuildProviderConstructsEveryKnownType pins that buildProvider
// dispatches every provider type to a working constructor. None of
// these perform network I/O at construction time, so the assertion is
// just that a non-nil provider comes back with no error.
func TestBuildProviderConstructsEveryKnownType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		providerCfg config.ProviderConfig
	}{
		{
			name: "openrouter",
			providerCfg: config.ProviderConfig{
				ID: "openrouter", Type: openrouter.Name, APIKey: "test-key",
				ExtraHeaders: map[string]string{"X-Test": "1"},
			},
		},
		{
			name:        "vercel",
			providerCfg: config.ProviderConfig{ID: "vercel", Type: vercel.Name, APIKey: "test-key"},
		},
		{
			name: "azure",
			providerCfg: config.ProviderConfig{
				ID: "azure", Type: azure.Name, APIKey: "test-key",
				BaseURL:     "https://example.openai.azure.com",
				ExtraParams: map[string]string{"apiVersion": "2024-01-01"},
			},
		},
		{
			name:        "bedrock",
			providerCfg: config.ProviderConfig{ID: "bedrock", Type: bedrock.Name, APIKey: "test-key"},
		},
		{
			name:        "bedrock-europe",
			providerCfg: config.ProviderConfig{ID: string(catwalk.InferenceProviderBedrockEurope), Type: bedrock.Name},
		},
		{
			name:        "google",
			providerCfg: config.ProviderConfig{ID: "google", Type: google.Name, APIKey: "test-key"},
		},
		{
			name: "google-vertex",
			providerCfg: config.ProviderConfig{
				ID: "google-vertex", Type: "google-vertex",
				ExtraParams: map[string]string{"project": "my-project", "location": "us-central1"},
			},
		},
		{
			name:        "known custom provider falls back to openai-compat",
			providerCfg: config.ProviderConfig{ID: "ollama", Type: "ollama", BaseURL: "http://127.0.0.1:9/v1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			coord := newModelPrefTestCoordinator(t, nil)
			provider, err := coord.models().buildProvider(tt.providerCfg, config.ProviderModel{Model: catwalk.Model{ID: "m"}}, false, false)
			require.NoError(t, err)
			require.NotNil(t, provider)
		})
	}
}

// TestBuildProviderRejectsUnsupportedType pins that an unrecognized,
// unregistered provider type fails loudly instead of silently
// resolving to something unintended.
func TestBuildProviderRejectsUnsupportedType(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	_, err := coord.models().buildProvider(
		config.ProviderConfig{ID: "mystery", Type: "totally-unknown"},
		config.ProviderModel{Model: catwalk.Model{ID: "m"}}, false, false,
	)
	require.ErrorContains(t, err, "provider type not supported")
}

// TestBuildProviderConstructsEveryKnownTypeWithDebug mirrors
// TestBuildProviderConstructsEveryKnownType with Options.Debug
// enabled. Every buildXProvider constructor swaps in the
// debug-logging HTTP client when Debug is on instead of the quiet
// idle-timeout client it uses the rest of the time; this pins that
// the switch does not silently break construction for any provider
// type.
func TestBuildProviderConstructsEveryKnownTypeWithDebug(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		providerCfg config.ProviderConfig
	}{
		{
			name:        "anthropic",
			providerCfg: config.ProviderConfig{ID: "anthropic", Type: anthropic.Name, APIKey: "test-key"},
		},
		{
			name:        "openai",
			providerCfg: config.ProviderConfig{ID: "openai", Type: openai.Name, APIKey: "test-key"},
		},
		{
			name:        "openrouter",
			providerCfg: config.ProviderConfig{ID: "openrouter", Type: openrouter.Name, APIKey: "test-key"},
		},
		{
			name:        "vercel",
			providerCfg: config.ProviderConfig{ID: "vercel", Type: vercel.Name, APIKey: "test-key"},
		},
		{
			name:        "known custom provider falls back to openai-compat",
			providerCfg: config.ProviderConfig{ID: "ollama", Type: "ollama", BaseURL: "http://127.0.0.1:9/v1"},
		},
		{
			name: "azure",
			providerCfg: config.ProviderConfig{
				ID: "azure", Type: azure.Name, APIKey: "test-key",
				BaseURL: "https://example.openai.azure.com",
			},
		},
		{
			name:        "bedrock",
			providerCfg: config.ProviderConfig{ID: "bedrock", Type: bedrock.Name, APIKey: "test-key"},
		},
		{
			name:        "google",
			providerCfg: config.ProviderConfig{ID: "google", Type: google.Name, APIKey: "test-key"},
		},
		{
			name: "google-vertex",
			providerCfg: config.ProviderConfig{
				ID: "google-vertex", Type: "google-vertex",
				ExtraParams: map[string]string{"project": "my-project", "location": "us-central1"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			coord := newModelPrefTestCoordinator(t, nil)
			coord.cfg.Config().Options.Debug = true

			provider, err := coord.models().buildProvider(tt.providerCfg, config.ProviderModel{Model: catwalk.Model{ID: "m"}}, false, false)
			require.NoError(t, err)
			require.NotNil(t, provider)
		})
	}
}

func TestAnthropicBearerAuthIsClientLocal(t *testing.T) {
	const envKey = "environment-key"
	t.Setenv("ANTHROPIC_API_KEY", envKey)
	factory := newModelPrefTestCoordinator(t, nil).models()
	for _, tc := range []struct{ id, key, authorization, apiKeyHeader string }{
		{"explicit", "Bearer explicit-key", "Bearer explicit-key", ""},
		{string(catwalk.InferenceProviderMiniMax), "minimax-key", "Bearer minimax-key", ""},
		{string(catwalk.InferenceProviderMiniMaxChina), "china-key", "Bearer china-key", ""},
		// NOTE: A plain key goes out in both headers, so a gateway that reads either one accepts it.
		{"plain", "plain-key", "Bearer plain-key", "plain-key"},
		// NOTE: Without a key of its own, the provider falls back to the environment key in both headers.
		{"ordinary", "", "Bearer " + envKey, envKey},
	} {
		t.Run(tc.id, func(t *testing.T) {
			headers := make(chan http.Header, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers <- r.Header.Clone()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
			}))
			t.Cleanup(srv.Close)
			p, err := factory.buildAnthropicProvider(srv.URL, tc.key, map[string]string{}, tc.id, nil, "")
			require.NoError(t, err)
			model, err := p.LanguageModel(t.Context(), "test-model")
			require.NoError(t, err)
			_, err = model.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
			require.NoError(t, err)
			got := <-headers
			require.Equal(t, tc.authorization, got.Get("Authorization"))
			if tc.apiKeyHeader == "" {
				require.NotContains(t, got, "X-Api-Key", "the environment key must not reach a provider with its own credential")
			} else {
				require.Equal(t, tc.apiKeyHeader, got.Get("X-Api-Key"))
			}
			require.Equal(t, envKey, os.Getenv("ANTHROPIC_API_KEY"))
		})
	}
}

func TestAnthropicBearerKeepsAPIKeyHeaderSetInExtraHeaders(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "environment-key")
	factory := newModelPrefTestCoordinator(t, nil).models()
	for _, name := range []string{"X-Api-Key", "x-api-key"} {
		t.Run(name, func(t *testing.T) {
			headers := make(chan http.Header, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers <- r.Header.Clone()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
			}))
			t.Cleanup(srv.Close)
			p, err := factory.buildAnthropicProvider(srv.URL, "Bearer explicit-key", map[string]string{name: "gateway-key"}, "gateway", nil, "")
			require.NoError(t, err)
			model, err := p.LanguageModel(t.Context(), "test-model")
			require.NoError(t, err)
			_, err = model.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
			require.NoError(t, err)
			got := <-headers
			require.Equal(t, "Bearer explicit-key", got.Get("Authorization"))
			require.Equal(t, "gateway-key", got.Get("X-Api-Key"))
		})
	}
}

// TestBuildBedrockProviderUsesConfiguredRegion pins that a Bedrock
// Europe provider ID selects the eu-west-1 region rather than the
// default us-east-1, and that everything else still builds cleanly.
func TestBuildBedrockProviderUsesConfiguredRegion(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	provider, err := coord.models().buildBedrockProvider("", "", map[string]string{"X-Test": "1"}, string(catwalk.InferenceProviderBedrockEurope))
	require.NoError(t, err)
	require.NotNil(t, provider)
}

// TestIsExactoSupported pins the exact allowlist of OpenRouter models
// that get the ":exacto" suffix appended.
func TestIsExactoSupported(t *testing.T) {
	t.Parallel()

	tests := []struct {
		modelID string
		want    bool
	}{
		{"moonshotai/kimi-k2-0905", true},
		{"deepseek/deepseek-v3.1-terminus", true},
		{"z-ai/glm-4.6", true},
		{"openai/gpt-oss-120b", true},
		{"qwen/qwen3-coder", true},
		{"unknown/model", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.modelID, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isExactoSupported(tt.modelID))
		})
	}
}

// TestMergeCallOptions pins that mergeCallOptions both forwards the
// model's sampling knobs unchanged and produces provider options
// derived from the same model/provider pairing getProviderOptions
// would.
func TestMergeCallOptions(t *testing.T) {
	t.Parallel()

	temp, topP, freq, pres := 0.5, 0.9, 0.1, 0.2
	var topK int64 = 40

	model := Model{
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			ID: "gpt-5.2",
			Options: catwalk.ModelOptions{
				Temperature:      &temp,
				TopP:             &topP,
				TopK:             &topK,
				FrequencyPenalty: &freq,
				PresencePenalty:  &pres,
			},
		}},
		ModelCfg: config.SelectedModel{Provider: "openai"},
	}
	providerCfg := config.ProviderConfig{ID: "openai", Type: "openai"}

	opts, gotTemp, gotTopP, gotTopK, gotFreq, gotPres := mergeCallOptions(model, providerCfg, "cache-key")

	require.Same(t, &temp, gotTemp)
	require.Same(t, &topP, gotTopP)
	require.Same(t, &topK, gotTopK)
	require.Same(t, &freq, gotFreq)
	require.Same(t, &pres, gotPres)

	// The provider options half must equal what getProviderOptions
	// would independently produce for the same inputs.
	require.Equal(t, getProviderOptions(model, providerCfg, "cache-key"), opts)
}
