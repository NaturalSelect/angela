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

func TestResponsesContinuationFor(t *testing.T) {
	t.Parallel()

	copilotID := string(catwalk.InferenceProviderCopilot)
	tests := []struct {
		name     string
		provider config.ProviderConfig
		model    config.ProviderModel
		want     config.ResponsesContinuation
	}{
		{
			name:     "provider level setting reaches a model that sets nothing",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), ResponsesContinuation: config.ResponsesContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     config.ResponsesContinuationHTTP,
		},
		{
			name:     "model level setting overrides the provider",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), ResponsesContinuation: config.ResponsesContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, ResponsesContinuation: config.ResponsesContinuationWebSocket},
			want:     config.ResponsesContinuationWebSocket,
		},
		{
			name:     "model level off turns off the provider setting",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), ResponsesContinuation: config.ResponsesContinuationWebSocket},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, ResponsesContinuation: config.ResponsesContinuationOff},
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
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), ResponsesContinuation: config.ResponsesContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, UseResponses: new(false)},
			want:     "",
		},
		{
			name:     "openai-compat with use_responses",
			provider: config.ProviderConfig{ID: "gateway", Type: openaicompat.Name, UseResponses: new(true), ResponsesContinuation: config.ResponsesContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     config.ResponsesContinuationHTTP,
		},
		{
			name:     "openai-compat without use_responses talks chat completions",
			provider: config.ProviderConfig{ID: "gateway", Type: openaicompat.Name, ResponsesContinuation: config.ResponsesContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "known custom provider with use_responses",
			provider: config.ProviderConfig{ID: "proxy", Type: "litellm", UseResponses: new(true)},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, ResponsesContinuation: config.ResponsesContinuationWebSocket},
			want:     config.ResponsesContinuationWebSocket,
		},
		{
			name:     "anthropic has no Responses API",
			provider: config.ProviderConfig{Type: anthropic.Name, ResponsesContinuation: config.ResponsesContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "azure is not supported",
			provider: config.ProviderConfig{Type: azure.Name, ResponsesContinuation: config.ResponsesContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "copilot is not supported",
			provider: config.ProviderConfig{ID: copilotID, Type: openaicompat.Name, UseResponses: new(true), ResponsesContinuation: config.ResponsesContinuationHTTP},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "",
		},
		{
			name:     "an unknown value is passed on for the option mapping to reject",
			provider: config.ProviderConfig{Type: openai.Name, UseResponses: new(true), ResponsesContinuation: "stored"},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     "stored",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, responsesContinuationFor(tt.provider, tt.model))
		})
	}
}

func TestResponsesContinuationOptions(t *testing.T) {
	t.Parallel()

	overHTTP := func() string { return "http" }
	overWebSocket := func() string { return "websocket" }

	opts, err := responsesContinuationOptions("", overHTTP, overWebSocket)
	require.NoError(t, err)
	require.Empty(t, opts)

	opts, err = responsesContinuationOptions(config.ResponsesContinuationHTTP, overHTTP, overWebSocket)
	require.NoError(t, err)
	require.Equal(t, []string{"http"}, opts)

	opts, err = responsesContinuationOptions(config.ResponsesContinuationWebSocket, overHTTP, overWebSocket)
	require.NoError(t, err)
	require.Equal(t, []string{"websocket"}, opts)

	_, err = responsesContinuationOptions("stored", overHTTP, overWebSocket)
	require.ErrorContains(t, err, `unknown responses_continuation "stored"`)
}
