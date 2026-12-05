package agent

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

func TestBuildProviderReusesProviderWhileInputsAreUnchanged(t *testing.T) {
	t.Parallel()

	baseProvider := func() config.ProviderConfig {
		return config.ProviderConfig{
			ID:           "gateway",
			Type:         openai.Name,
			APIKey:       "key",
			BaseURL:      "https://gateway.example/v1",
			UseResponses: new(true),
			Continuation: config.ContinuationHTTP,
		}
	}
	baseModel := func() config.ProviderModel {
		return config.ProviderModel{Model: catwalk.Model{ID: "m"}}
	}

	tests := []struct {
		name       string
		change     func(*config.ProviderConfig, *config.ProviderModel)
		wantReused bool
	}{
		{name: "nothing changes", change: func(*config.ProviderConfig, *config.ProviderModel) {}, wantReused: true},
		{
			name:       "the api key changes",
			change:     func(p *config.ProviderConfig, _ *config.ProviderModel) { p.APIKey = "other" },
			wantReused: false,
		},
		{
			name:       "the base url changes",
			change:     func(p *config.ProviderConfig, _ *config.ProviderModel) { p.BaseURL = "https://other.example/v1" },
			wantReused: false,
		},
		{
			name: "an extra header changes",
			change: func(p *config.ProviderConfig, _ *config.ProviderModel) {
				p.ExtraHeaders = map[string]string{"X-Team": "a"}
			},
			wantReused: false,
		},
		{
			name: "the provider level continuation changes",
			change: func(p *config.ProviderConfig, _ *config.ProviderModel) {
				p.Continuation = config.ContinuationWebSocket
			},
			wantReused: false,
		},
		{
			name: "the model level continuation changes",
			change: func(_ *config.ProviderConfig, m *config.ProviderModel) {
				m.Continuation = config.ContinuationWebSocket
			},
			wantReused: false,
		},
		{
			name:       "the model level use_responses changes the transport",
			change:     func(_ *config.ProviderConfig, m *config.ProviderModel) { m.UseResponses = new(false) },
			wantReused: false,
		},
		{
			name: "a field a variant can change is not an input",
			change: func(_ *config.ProviderConfig, m *config.ProviderModel) {
				m.DefaultReasoningEffort = "high"
				m.Options.Temperature = new(0.5)
			},
			wantReused: true,
		},
		{
			name: "the model list is not an input",
			change: func(p *config.ProviderConfig, _ *config.ProviderModel) {
				p.Models = []config.ProviderModel{{Model: catwalk.Model{ID: "added"}}}
			},
			wantReused: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			factory := newModelPrefTestCoordinator(t, nil).models()
			first, err := factory.buildProvider(baseProvider(), baseModel(), false, false)
			require.NoError(t, err)

			providerCfg, model := baseProvider(), baseModel()
			tt.change(&providerCfg, &model)
			second, err := factory.buildProvider(providerCfg, model, false, false)
			require.NoError(t, err)

			if tt.wantReused {
				require.Same(t, first, second)
			} else {
				require.NotSame(t, first, second)
			}
		})
	}
}

func TestBuildProviderDoesNotCacheWithoutAContinuation(t *testing.T) {
	t.Parallel()

	factory := newModelPrefTestCoordinator(t, nil).models()
	providerCfg := config.ProviderConfig{ID: "gateway", Type: openai.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP}
	model := config.ProviderModel{Model: catwalk.Model{ID: "m"}, Continuation: config.ContinuationOff}

	first, err := factory.buildProvider(providerCfg, model, false, false)
	require.NoError(t, err)
	second, err := factory.buildProvider(providerCfg, model, false, false)
	require.NoError(t, err)

	require.NotSame(t, first, second)
}

func TestBuildProviderKeepsModelsAndSubAgentsApart(t *testing.T) {
	t.Parallel()

	factory := newModelPrefTestCoordinator(t, nil).models()
	providerCfg := config.ProviderConfig{ID: "gateway", Type: openai.Name, UseResponses: new(true), Continuation: config.ContinuationHTTP}
	model := func(id string) config.ProviderModel { return config.ProviderModel{Model: catwalk.Model{ID: id}} }

	build := func(id string, isSubAgent bool) fantasy.Provider {
		provider, err := factory.buildProvider(providerCfg, model(id), false, isSubAgent)
		require.NoError(t, err)
		return provider
	}

	main := build("a", false)
	require.Same(t, main, build("a", false))
	require.NotSame(t, main, build("b", false))
	require.NotSame(t, main, build("a", true))
}

func TestBuildProviderRejectsAnUnknownContinuation(t *testing.T) {
	t.Parallel()

	factory := newModelPrefTestCoordinator(t, nil).models()
	providerCfg := config.ProviderConfig{ID: "gateway", Type: openai.Name, UseResponses: new(true), Continuation: "stored"}

	_, err := factory.buildProvider(providerCfg, config.ProviderModel{Model: catwalk.Model{ID: "m"}}, false, false)
	require.ErrorContains(t, err, `unknown continuation "stored"`)
}

func TestBuildProviderReusesAnAnthropicProviderWithMessageThreads(t *testing.T) {
	t.Parallel()

	factory := newModelPrefTestCoordinator(t, nil).models()
	providerCfg := config.ProviderConfig{ID: "claude", Type: anthropic.Name, APIKey: "key", Continuation: config.ContinuationHTTP}
	model := config.ProviderModel{Model: catwalk.Model{ID: "m"}}

	build := func(think bool) fantasy.Provider {
		provider, err := factory.buildProvider(providerCfg, model, think, false)
		require.NoError(t, err)
		return provider
	}

	first := build(false)
	require.Same(t, first, build(false))
	// NOTE: Thinking adds a beta header, and a thread cannot continue across a change of betas.
	require.NotSame(t, first, build(true))
}
