package agent

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

func TestRequestCompressionFor(t *testing.T) {
	t.Parallel()

	setting := &config.RequestCompression{Encoding: config.RequestEncodingBrotli}

	tests := []struct {
		name string
		cfg  config.ProviderConfig
		want *config.RequestCompression
	}{
		{name: "unset", cfg: config.ProviderConfig{ID: "gw", Type: anthropic.Name}},
		{name: "anthropic keeps the setting", cfg: config.ProviderConfig{ID: "gw", Type: anthropic.Name, RequestCompression: setting}, want: setting},
		{name: "openai keeps the setting", cfg: config.ProviderConfig{ID: "gw", Type: openai.Name, RequestCompression: setting}, want: setting},
		{name: "google keeps the setting", cfg: config.ProviderConfig{ID: "gw", Type: google.Name, RequestCompression: setting}, want: setting},
		{name: "google-vertex keeps the setting", cfg: config.ProviderConfig{ID: "gw", Type: catwalk.TypeVertexAI, RequestCompression: setting}, want: setting},
		{name: "bedrock is ignored", cfg: config.ProviderConfig{ID: "gw", Type: bedrock.Name, RequestCompression: setting}},
		{name: "openrouter is ignored", cfg: config.ProviderConfig{ID: "gw", Type: openrouter.Name, RequestCompression: setting}},
		{name: "vercel is ignored", cfg: config.ProviderConfig{ID: "gw", Type: vercel.Name, RequestCompression: setting}},
		{name: "azure is ignored", cfg: config.ProviderConfig{ID: "gw", Type: azure.Name, RequestCompression: setting}},
		{
			name: "copilot is ignored",
			cfg:  config.ProviderConfig{ID: string(catwalk.InferenceProviderCopilot), Type: catwalk.TypeOpenAICompat, RequestCompression: setting},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, requestCompressionFor(tt.cfg))
		})
	}
}

type fakeCompressionOption struct {
	encodings []fantasy.RequestEncoding
	level     string
}

func TestRequestCompressionOptions(t *testing.T) {
	t.Parallel()

	enable := func(encodings ...fantasy.RequestEncoding) fakeCompressionOption {
		return fakeCompressionOption{encodings: encodings}
	}
	setLevel := func(encoding fantasy.RequestEncoding, level string) fakeCompressionOption {
		return fakeCompressionOption{encodings: []fantasy.RequestEncoding{encoding}, level: level}
	}

	t.Run("nil setting adds no options", func(t *testing.T) {
		t.Parallel()
		opts, err := requestCompressionOptions(nil, enable, setLevel)
		require.NoError(t, err)
		require.Empty(t, opts)
	})

	t.Run("encoding without level", func(t *testing.T) {
		t.Parallel()
		opts, err := requestCompressionOptions(&config.RequestCompression{Encoding: config.RequestEncodingGzip}, enable, setLevel)
		require.NoError(t, err)
		require.Equal(t, []fakeCompressionOption{
			{encodings: []fantasy.RequestEncoding{fantasy.RequestEncodingGzip}},
		}, opts)
	})

	t.Run("encoding with level", func(t *testing.T) {
		t.Parallel()
		opts, err := requestCompressionOptions(&config.RequestCompression{Encoding: config.RequestEncodingBrotli, Level: "6"}, enable, setLevel)
		require.NoError(t, err)
		require.Equal(t, []fakeCompressionOption{
			{encodings: []fantasy.RequestEncoding{fantasy.RequestEncodingBrotli}},
			{encodings: []fantasy.RequestEncoding{fantasy.RequestEncodingBrotli}, level: "6"},
		}, opts)
	})

	t.Run("every config encoding maps to a fantasy encoding", func(t *testing.T) {
		t.Parallel()
		for _, encoding := range []config.RequestEncoding{
			config.RequestEncodingGzip,
			config.RequestEncodingBrotli,
			config.RequestEncodingZstd,
			config.RequestEncodingDeflate,
		} {
			_, err := requestCompressionOptions(&config.RequestCompression{Encoding: encoding}, enable, setLevel)
			require.NoError(t, err, string(encoding))
		}
	})

	t.Run("unknown encoding is an error", func(t *testing.T) {
		t.Parallel()
		_, err := requestCompressionOptions(&config.RequestCompression{Encoding: "lz4"}, enable, setLevel)
		require.ErrorContains(t, err, `unknown request_compression encoding "lz4"`)
	})
}

type capturedRequest struct {
	contentEncoding string
	body            string
}

// generateAndCaptureRequest builds the provider for providerCfg, sends one
// large prompt to a local server, and returns what the server received.
// NOTE: The server answers 400 so no response parsing is involved.
func generateAndCaptureRequest(t *testing.T, providerCfg config.ProviderConfig) capturedRequest {
	t.Helper()

	received := make(chan capturedRequest, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		select {
		case received <- capturedRequest{contentEncoding: r.Header.Get("Content-Encoding"), body: string(body)}:
		default:
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	providerCfg.BaseURL = server.URL

	var prompt strings.Builder
	for i := range 200 {
		fmt.Fprintf(&prompt, "line %d: the quick brown fox jumps over the lazy dog %d times\n", i, i*7919)
	}

	coord := newModelPrefTestCoordinator(t, nil)
	provider, err := coord.models().buildProvider(providerCfg, config.ProviderModel{Model: catwalk.Model{ID: "m"}}, false, false)
	require.NoError(t, err)
	model, err := provider.LanguageModel(t.Context(), "m")
	require.NoError(t, err)
	_, _ = model.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage(prompt.String())}})

	select {
	case got := <-received:
		return got
	default:
		t.Fatal("The server received no request")
		return capturedRequest{}
	}
}

func TestBuildProviderCompressesRequestBody(t *testing.T) {
	t.Parallel()

	brotli := &config.RequestCompression{Encoding: config.RequestEncodingBrotli}
	tests := []struct {
		name         string
		providerCfg  config.ProviderConfig
		wantEncoding string
	}{
		{
			name:         "anthropic brotli",
			providerCfg:  config.ProviderConfig{ID: "gw", Type: anthropic.Name, APIKey: "k", RequestCompression: brotli},
			wantEncoding: "br",
		},
		{
			name: "anthropic gzip with level",
			providerCfg: config.ProviderConfig{
				ID: "gw", Type: anthropic.Name, APIKey: "k",
				RequestCompression: &config.RequestCompression{Encoding: config.RequestEncodingGzip, Level: "9"},
			},
			wantEncoding: "gzip",
		},
		{
			name:         "openai brotli",
			providerCfg:  config.ProviderConfig{ID: "gw", Type: openai.Name, APIKey: "k", RequestCompression: brotli},
			wantEncoding: "br",
		},
		{
			name:         "openai-compat brotli",
			providerCfg:  config.ProviderConfig{ID: "gw", Type: openaicompat.Name, APIKey: "k", RequestCompression: brotli},
			wantEncoding: "br",
		},
		{
			name:        "unset sends plaintext",
			providerCfg: config.ProviderConfig{ID: "gw", Type: anthropic.Name, APIKey: "k"},
		},
		{
			name: "copilot sends plaintext",
			providerCfg: config.ProviderConfig{
				ID: string(catwalk.InferenceProviderCopilot), Type: openaicompat.Name, APIKey: "k", RequestCompression: brotli,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := generateAndCaptureRequest(t, tt.providerCfg)
			require.Equal(t, tt.wantEncoding, got.contentEncoding)
			if tt.wantEncoding == "" {
				require.Contains(t, got.body, "line 10:")
			} else {
				require.NotContains(t, got.body, "line 10:")
			}
		})
	}
}

func TestBuildProviderRejectsInvalidRequestCompression(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		compression config.RequestCompression
	}{
		{name: "unknown encoding", compression: config.RequestCompression{Encoding: "lz4"}},
		{name: "level out of range", compression: config.RequestCompression{Encoding: config.RequestEncodingBrotli, Level: "12"}},
	}

	for _, tt := range tests {
		for _, providerType := range []catwalk.Type{anthropic.Name, openai.Name, openaicompat.Name} {
			t.Run(tt.name+" "+string(providerType), func(t *testing.T) {
				t.Parallel()

				coord := newModelPrefTestCoordinator(t, nil)
				_, err := coord.models().buildProvider(
					config.ProviderConfig{ID: "gw", Type: providerType, APIKey: "k", RequestCompression: &tt.compression},
					config.ProviderModel{Model: catwalk.Model{ID: "m"}}, false, false,
				)
				require.Error(t, err)
			})
		}
	}
}
