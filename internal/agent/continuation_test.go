package agent

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

func TestContinuationFor(t *testing.T) {
	t.Parallel()

	copilotID := string(catwalk.InferenceProviderCopilot)
	tests := []struct {
		name     string
		provider config.ProviderConfig
		model    config.ProviderModel
		want     config.Continuation
	}{
		{
			name:     "provider level setting reaches a model that sets nothing",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     config.ContinuationHTTP,
		},
		{
			name:     "model level setting overrides the provider",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, Continuation: config.ContinuationWebSocket},
			want:     config.ContinuationWebSocket,
		},
		{
			name:     "model level off turns off the provider setting",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), Continuation: config.ContinuationWebSocket},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, Continuation: config.ContinuationOff},
			want:     "",
		},
		{
			name:     "nothing set",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true)},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "openai model that talks chat completions is skipped",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, UseResponses: new(false)},
			want:     "",
		},
		{
			name:     "openai-compat with use_responses",
			provider: config.ProviderConfig{ID: "gateway", Type: openaicompat.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     config.ContinuationHTTP,
		},
		{
			name:     "openai-compat without use_responses talks chat completions",
			provider: config.ProviderConfig{ID: "gateway", Type: openaicompat.Name, Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "known custom provider with use_responses",
			provider: config.ProviderConfig{ID: "proxy", Type: "litellm", UseResponses: new(true)},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, Continuation: config.ContinuationWebSocket},
			want:     config.ContinuationWebSocket,
		},
		{
			name:     "anthropic continues over http",
			provider: config.ProviderConfig{Type: anthropic.Name, Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     config.ContinuationHTTP,
		},
		{
			name:     "anthropic model level setting turns it on",
			provider: config.ProviderConfig{Type: anthropic.Name},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, Continuation: config.ContinuationHTTP},
			want:     config.ContinuationHTTP,
		},
		{
			name:     "anthropic model level off turns off the provider setting",
			provider: config.ProviderConfig{Type: anthropic.Name, Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, Continuation: config.ContinuationOff},
			want:     "",
		},
		{
			name:     "anthropic has no WebSocket continuation",
			provider: config.ProviderConfig{Type: anthropic.Name, Continuation: config.ContinuationWebSocket},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "an unknown value on anthropic is passed on for the option mapping to reject",
			provider: config.ProviderConfig{Type: anthropic.Name, Continuation: "stored"},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "stored",
		},
		{
			name:     "azure is not supported",
			provider: config.ProviderConfig{Type: azure.Name, Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "copilot is not supported",
			provider: config.ProviderConfig{ID: copilotID, Type: openaicompat.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "an unknown value is passed on for the option mapping to reject",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), Continuation: "stored"},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "stored",
		},
		{
			name: "openai with store off keeps the full history",
			provider: config.ProviderConfig{
				Type: openai.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP,
				ProviderOptions: map[string]any{"store": false},
			},
			model: config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:  "",
		},
		{
			name: "openai-compat with store off keeps the full history",
			provider: config.ProviderConfig{
				ID: "gateway", Type: openaicompat.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP,
				ProviderOptions: map[string]any{"store": false},
			},
			model: config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:  "",
		},
		{
			name:     "a known custom provider honors store off set on the model",
			provider: config.ProviderConfig{ID: "proxy", Type: "litellm", UseResponses: new(true), Continuation: config.ContinuationHTTP},
			model: config.ProviderModel{Model: catwalk.Model{
				ID:      "m",
				Options: catwalk.ModelOptions{ProviderOptions: map[string]any{"store": false}},
			}},
			want: "",
		},
		{
			name: "store on keeps http continuation",
			provider: config.ProviderConfig{
				ID: "gateway", Type: openaicompat.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP,
				ProviderOptions: map[string]any{"store": true},
			},
			model: config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:  config.ContinuationHTTP,
		},
		{
			name: "websocket continues with store off",
			provider: config.ProviderConfig{
				ID: "gateway", Type: openaicompat.Name, UseResponses: new(true), Continuation: config.ContinuationWebSocket,
				ProviderOptions: map[string]any{"store": false},
			},
			model: config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:  config.ContinuationWebSocket,
		},
		{
			name: "store off does not touch anthropic message threads",
			provider: config.ProviderConfig{
				Type: anthropic.Name, Continuation: config.ContinuationHTTP,
				ProviderOptions: map[string]any{"store": false},
			},
			model: config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:  config.ContinuationHTTP,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, continuationFor(tt.provider, tt.model))
		})
	}
}

func TestContinuationOptions(t *testing.T) {
	t.Parallel()

	overHTTP := func() string { return "http" }
	overWebSocket := func() string { return "websocket" }

	opts, err := continuationOptions("", overHTTP, overWebSocket)
	require.NoError(t, err)
	require.Empty(t, opts)

	opts, err = continuationOptions(config.ContinuationHTTP, overHTTP, overWebSocket)
	require.NoError(t, err)
	require.Equal(t, []string{"http"}, opts)

	opts, err = continuationOptions(config.ContinuationWebSocket, overHTTP, overWebSocket)
	require.NoError(t, err)
	require.Equal(t, []string{"websocket"}, opts)

	opts, err = continuationOptions(config.ContinuationHTTP, overHTTP, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"http"}, opts)

	_, err = continuationOptions(config.ContinuationWebSocket, overHTTP, nil)
	require.ErrorContains(t, err, `continuation "websocket" is not supported by this provider`)

	_, err = continuationOptions("stored", overHTTP, overWebSocket)
	require.ErrorContains(t, err, `unknown continuation "stored"`)
}
