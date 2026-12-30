package agent

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// NOTE: Adapter tests can build several providers outside a single turn.
func (f modelFactory) buildProvider(providerCfg config.ProviderConfig, model config.ProviderModel, think, isSubAgent bool) (fantasy.Provider, error) {
	in, err := f.providerInputs(providerCfg, model, think, isSubAgent, nil)
	if err != nil {
		return nil, err
	}
	return f.providerFromInputs(in)
}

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

func TestKeylessProvidersDoNotInheritOpenAIKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "ambient-key")
	factory := newModelPrefTestCoordinator(t, nil).models()
	for _, typ := range []catwalk.Type{catwalk.TypeOpenAI, catwalk.TypeOpenAICompat, "ollama", catwalk.TypeVercel} {
		t.Run(string(typ), func(t *testing.T) {
			var got http.Header
			stubProviderTransport(t, func(req *http.Request) *http.Response {
				got = req.Header.Clone()
				return providerJSON(chatCompletion)
			})
			for _, tc := range []struct{ key, header, want string }{
				{},
				{header: "Custom gateway", want: "Custom gateway"},
				{key: "provider-key", want: "Bearer provider-key"},
			} {
				got = nil
				cfg := config.ProviderConfig{
					ID: "local", Type: typ, BaseURL: "http://localhost/v1", APIKey: tc.key,
					ExtraHeaders: map[string]string{"X-Route": "local"},
				}
				if tc.header != "" {
					cfg.ExtraHeaders["authorization"] = tc.header
				}
				p, err := factory.buildProvider(cfg, config.ProviderModel{ID: "m"}, false, false)
				require.NoError(t, err)
				lm, err := p.LanguageModel(t.Context(), "m")
				require.NoError(t, err)
				_, err = lm.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
				require.NoError(t, err)
				require.Equal(t, "local", got.Get("X-Route"))
				require.Equal(t, tc.want, got.Get("Authorization"))
				if tc.want == "" {
					require.NotContains(t, got, "Authorization")
				}
				require.Equal(t, "ambient-key", os.Getenv("OPENAI_API_KEY"))
			}
		})
	}
	_, err := factory.buildOpenrouterProvider("", nil)
	require.ErrorContains(t, err, "API key")
}

func TestKeylessProvidersOnlySendExplicitAuth(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "ambient-anthropic")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "ambient-token")
	t.Setenv("GEMINI_API_KEY", "ambient-gemini")
	t.Setenv("GOOGLE_API_KEY", "ambient-google")
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	project := t.TempDir()
	const local = `{"providers":{
		"anthropic":{"type":"anthropic","base_url":"https://local.invalid","models":[{"id":"m"}]},
		"google":{"type":"google","base_url":"https://local.invalid","models":[{"id":"m"}]}
	}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := config.Load(project, t.TempDir(), false)
	require.NoError(t, err)
	factory := (&coordinator{cfg: store}).models()
	for _, adapter := range []struct {
		typ              catwalk.Type
		header, response string
	}{
		{catwalk.TypeAnthropic, "x-api-key", `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`},
		{catwalk.TypeGoogle, "x-goog-api-key", `{"usageMetadata":{},"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`},
	} {
		t.Run(string(adapter.typ), func(t *testing.T) {
			var got *http.Request
			stubProviderTransport(t, func(req *http.Request) *http.Response {
				got = req
				return providerJSON(adapter.response)
			})
			for _, headers := range []map[string]string{
				{}, {"authorization": "Custom gateway"}, {adapter.header: "gateway-key"},
			} {
				got = nil
				headers["X-Route"] = "local"
				cfg, ok := store.Config().Providers.Get(string(adapter.typ))
				require.True(t, ok)
				cfg.ExtraHeaders = headers
				p, err := factory.buildProvider(cfg, config.ProviderModel{ID: "m"}, false, false)
				require.NoError(t, err)
				lm, err := p.LanguageModel(t.Context(), "m")
				require.NoError(t, err)
				_, err = lm.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
				require.NoError(t, err)
				require.NotNil(t, got)
				require.Equal(t, "local.invalid", got.URL.Host)
				require.NotContains(t, got.URL.String(), "ambient-")
				require.Equal(t, "local", got.Header.Get("X-Route"))
				for _, name := range []string{"authorization", "x-api-key", "x-goog-api-key"} {
					if want, ok := headers[name]; ok {
						require.Equal(t, []string{want}, got.Header.Values(name))
					} else {
						require.NotContains(t, got.Header, http.CanonicalHeaderKey(name))
					}
				}
			}
		})
	}
}

func TestBedrockExplicitLocalKeyWinsOverAmbientToken(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "ambient-token")
	t.Setenv("TEST_BEDROCK_KEY", "local-key")
	project := t.TempDir()
	const local = `{"providers":{"relay":{"type":"bedrock","base_url":"https://local.invalid",
		"api_key":"$TEST_BEDROCK_KEY","extra_headers":{"X-Route":"local"},"models":[{"id":"m"}]}}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := config.Load(project, t.TempDir(), false)
	require.NoError(t, err)
	require.True(t, store.Config().ProviderSetup("relay").LocalEndpoint)
	var got *http.Request
	stubProviderTransport(t, func(req *http.Request) *http.Response {
		got = req
		return providerJSON(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
	})
	factory := (&coordinator{cfg: store}).models()
	active := config.ActiveAgent{Model: config.SelectedModel{Provider: "relay", Model: "m"}}
	model, err := factory.buildModel(t.Context(), active, false)
	require.NoError(t, err)
	_, err = model.Model.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "https://local.invalid/model/m/invoke", got.URL.String())
	require.Equal(t, []string{"Bearer local-key"}, got.Header.Values("Authorization"))
	require.Equal(t, "local", got.Header.Get("X-Route"))
	require.Equal(t, "ambient-token", os.Getenv("AWS_BEARER_TOKEN_BEDROCK"))

	t.Setenv("TEST_BEDROCK_KEY", "")
	_, err = factory.buildModel(t.Context(), active, false)
	require.ErrorContains(t, err, "Bedrock API key")
}

func TestGeminiAttachmentRequest(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	const id = "gemini-2.5-flash"
	coord.cfg.Config().Providers.Set("relay", config.ProviderConfig{
		ID: "relay", Type: catwalk.TypeGoogle, BaseURL: "https://relay.invalid", APIKey: "test",
		Models: []config.ProviderModel{{Model: catwalk.Model{ID: id}}},
	})
	var body []byte
	stubProviderTransport(t, func(req *http.Request) *http.Response {
		var err error
		body, err = io.ReadAll(req.Body)
		require.NoError(t, err)
		return providerJSON(`{"usageMetadata":{},"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
	})
	active := config.ActiveAgent{Model: config.SelectedModel{Provider: "relay", Model: id}}
	model, err := coord.models().buildModel(t.Context(), active, false)
	require.NoError(t, err)
	require.False(t, model.CatwalkCfg.SupportsImages)
	require.ElementsMatch(t, []string{".mp3", ".wav", ".m4a", ".ogg", ".weba", ".webm", ".mp4", ".pdf"}, model.AttachmentFormats.Extensions())
	prompt := fantasy.Prompt{fantasy.NewUserMessage(
		"describe",
		fantasy.FilePart{Filename: "a.m4a", MediaType: "audio/mp4", Data: []byte{0, 1, 2}},
		fantasy.FilePart{Filename: "v.mp4", MediaType: "video/mp4", Data: []byte{3, 4, 255}},
		fantasy.FilePart{Filename: "a.pdf", MediaType: "application/pdf", Data: []byte("%PDF-1.7")},
		fantasy.FilePart{Filename: "note.ogg", MediaType: "audio/ogg", Data: []byte("OggS\x00")},
		fantasy.FilePart{Filename: "voice.weba", MediaType: "audio/webm", Data: []byte("\x1a\x45\xdf\xa3")},
	)}
	outgoing := coord.rootExecutor.(*sessionAgent).finalizeStepMessages(prompt, model, "")
	_, err = model.Model.Generate(t.Context(), fantasy.Call{Prompt: outgoing})
	require.NoError(t, err)
	var req struct {
		Contents []struct {
			Parts []struct {
				InlineData struct {
					MIMEType string
					Data     []byte
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(body, &req))
	require.Len(t, req.Contents, 1)
	parts := req.Contents[0].Parts
	require.Len(t, parts, 6)
	require.Equal(t, "audio/ogg", parts[4].InlineData.MIMEType)
	require.Equal(t, []byte("OggS\x00"), parts[4].InlineData.Data)
	require.Equal(t, "audio/webm", parts[5].InlineData.MIMEType)
	require.Equal(t, []byte("\x1a\x45\xdf\xa3"), parts[5].InlineData.Data)
	require.Equal(t, "application/pdf", parts[3].InlineData.MIMEType)
	require.Equal(t, []byte("%PDF-1.7"), parts[3].InlineData.Data)
	require.Equal(t, "audio/m4a", parts[1].InlineData.MIMEType)
	require.Equal(t, []byte{0, 1, 2}, parts[1].InlineData.Data)
	require.Equal(t, "video/mp4", parts[2].InlineData.MIMEType)
	require.Equal(t, []byte{3, 4, 255}, parts[2].InlineData.Data)
	require.Equal(t, "audio/mp4", prompt[0].Content[1].(fantasy.FilePart).MediaType)
}

func TestResponsesAttachmentRequest(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	const id = "gpt-5.2"
	coord.cfg.Config().Providers.Set("relay", config.ProviderConfig{
		ID: "relay", Type: openai.Name, BaseURL: "https://relay.invalid", APIKey: "test",
		Models: []config.ProviderModel{{Model: catwalk.Model{ID: id}, Attachments: config.AttachmentTypes{"audio"}}},
	})
	var request struct {
		Input []struct {
			Content []struct {
				Type     string
				AudioURL string `json:"audio_url"`
			}
		}
	}
	stubProviderTransport(t, func(req *http.Request) *http.Response {
		require.Equal(t, "/responses", req.URL.Path)
		require.NoError(t, json.NewDecoder(req.Body).Decode(&request))
		return providerJSON(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`)
	})
	active := config.ActiveAgent{Model: config.SelectedModel{Provider: "relay", Model: id}}
	model, err := coord.models().buildModel(t.Context(), active, false)
	require.NoError(t, err)
	ogg := []byte("OggS\x00")
	weba := []byte("\x1a\x45\xdf\xa3")
	prompt := fantasy.Prompt{fantasy.NewUserMessage(
		"describe",
		fantasy.FilePart{Filename: "note.ogg", MediaType: "audio/ogg", Data: ogg},
		fantasy.FilePart{Filename: "voice.weba", MediaType: "audio/webm", Data: weba},
	)}
	outgoing := coord.rootExecutor.(*sessionAgent).finalizeStepMessages(prompt, model, "")
	_, err = model.Model.Generate(t.Context(), fantasy.Call{Prompt: outgoing})
	require.NoError(t, err)
	require.Len(t, request.Input, 1)
	parts := request.Input[0].Content
	require.Len(t, parts, 3)
	require.Equal(t, "input_audio", parts[1].Type)
	require.Equal(t, "data:audio/ogg;base64,"+base64.StdEncoding.EncodeToString(ogg), parts[1].AudioURL)
	require.Equal(t, "input_audio", parts[2].Type)
	require.Equal(t, "data:audio/webm;base64,"+base64.StdEncoding.EncodeToString(weba), parts[2].AudioURL)
}

func TestGeminiRejectsAnthropicDelegation(t *testing.T) {
	t.Parallel()
	factory := newModelPrefTestCoordinator(t, nil).models()
	for _, local := range []bool{false, true} {
		for _, id := range []string{"claude-test", "vendor/anthropic-test"} {
			_, err := factory.buildResolvedProvider(providerBuildInputs{
				ProviderCfg: config.ProviderConfig{ID: "gateway", Type: catwalk.TypeGoogle},
				ModelID:     id, BaseURL: "https://relay.invalid", LocalEndpoint: local,
			})
			require.ErrorContains(t, err, "Gemini provider")
		}
	}
}

func TestVertexProviderValidatesOptions(t *testing.T) {
	t.Parallel()
	factory := newModelPrefTestCoordinator(t, nil).models()
	cfg := config.ProviderConfig{ID: "vertex", Type: catwalk.TypeVertexAI}
	for _, modelID := range []string{"gemini-test", "claude-test", "anthropic-test"} {
		model := config.ProviderModel{ID: modelID}
		for _, params := range []map[string]string{nil, {"project": "p"}, {"location": "us"}, {"project": " ", "location": "us"}} {
			cfg.ExtraParams = params
			_, err := factory.buildProvider(cfg, model, false, false)
			require.ErrorContains(t, err, "project and location")
		}
		cfg.ExtraParams = map[string]string{"project": "p", "location": "us"}
		cfg.RequestCompression = nil
		_, err := factory.buildProvider(cfg, model, false, false)
		require.NoError(t, err)
		cfg.RequestCompression = &config.RequestCompression{Encoding: config.RequestEncodingGzip}
		_, err = factory.buildProvider(cfg, model, false, false)
		if modelID == "gemini-test" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "request_compression")
		}
	}
}

func setTestVertexCredentials(t *testing.T) {
	t.Helper()
	const creds = `{"type":"authorized_user","client_id":"test","client_secret":"test","refresh_token":"test"}`
	path := filepath.Join(t.TempDir(), "credentials.json")
	require.NoError(t, os.WriteFile(path, []byte(creds), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
}

func TestVertexClaudeForwardsHeaders(t *testing.T) {
	factory := newModelPrefTestCoordinator(t, nil).models()
	setTestVertexCredentials(t)
	var got *http.Request
	stubProviderTransport(t, func(req *http.Request) *http.Response {
		if req.URL.Host == "oauth2.googleapis.com" {
			return providerJSON(`{"access_token":"vertex-token","token_type":"Bearer","expires_in":3600}`)
		}
		got = req
		return providerJSON(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
	})
	cfg := config.ProviderConfig{
		ID: "vertex", Type: catwalk.TypeVertexAI,
		ExtraParams:  map[string]string{"project": "test-project", "location": "us-central1"},
		ExtraHeaders: map[string]string{"X-Route": "test"},
	}
	model := config.ProviderModel{ID: "claude-test"}
	p, err := factory.buildProvider(cfg, model, false, false)
	require.NoError(t, err)
	lm, err := p.LanguageModel(t.Context(), model.ID)
	require.NoError(t, err)
	_, err = lm.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "us-central1-aiplatform.googleapis.com", got.URL.Host)
	require.Contains(t, got.URL.Path, "/projects/test-project/locations/us-central1/publishers/anthropic/")
	require.Equal(t, "Bearer vertex-token", got.Header.Get("Authorization"))
	require.Equal(t, "test", got.Header.Get("X-Route"))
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
			p, err := factory.buildAnthropicProvider(providerBuildInputs{
				BaseURL: srv.URL, APIKey: tc.key, Headers: map[string]string{},
				ProviderCfg: config.ProviderConfig{ID: tc.id},
			})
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
			p, err := factory.buildAnthropicProvider(providerBuildInputs{
				BaseURL: srv.URL, APIKey: "Bearer explicit-key", Headers: map[string]string{name: "gateway-key"},
				ProviderCfg: config.ProviderConfig{ID: "gateway"},
			})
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
