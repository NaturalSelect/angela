package agent

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

func TestPromptCacheTTLFor(t *testing.T) {
	t.Parallel()

	model := func(ttl config.PromptCacheTTL) config.ProviderModel {
		return config.ProviderModel{Model: catwalk.Model{ID: "m"}, PromptCacheTTL: ttl}
	}
	tests := []struct {
		name     string
		provider config.ProviderConfig
		model    config.ProviderModel
		want     anthropic.CacheTTL
		wantErr  string
	}{
		{
			name:     "nothing set keeps the API default",
			provider: config.ProviderConfig{Type: anthropic.Name},
			model:    model(""),
		},
		{
			name:     "provider level one hour reaches a model that sets nothing",
			provider: config.ProviderConfig{Type: anthropic.Name, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
			want:     anthropic.CacheTTL1h,
		},
		{
			name:     "model level five minutes turns off the provider setting",
			provider: config.ProviderConfig{Type: anthropic.Name, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(config.PromptCacheTTL5m),
		},
		{
			name:     "model level one hour needs no provider setting",
			provider: config.ProviderConfig{Type: anthropic.Name},
			model:    model(config.PromptCacheTTL1h),
			want:     anthropic.CacheTTL1h,
		},
		{
			name:     "bedrock supports one hour",
			provider: config.ProviderConfig{Type: catwalk.TypeBedrock, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
			want:     anthropic.CacheTTL1h,
		},
		{
			name:     "google-vertex supports one hour",
			provider: config.ProviderConfig{Type: catwalk.TypeVertexAI, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
			want:     anthropic.CacheTTL1h,
		},
		{
			name:     "openrouter supports one hour",
			provider: config.ProviderConfig{Type: catwalk.TypeOpenRouter, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
			want:     anthropic.CacheTTL1h,
		},
		{
			name:     "vercel supports one hour",
			provider: config.ProviderConfig{Type: catwalk.TypeVercel, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
			want:     anthropic.CacheTTL1h,
		},
		{
			name:     "openai ignores the setting",
			provider: config.ProviderConfig{Type: catwalk.TypeOpenAI, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
		},
		{
			name:     "openai-compat ignores the setting",
			provider: config.ProviderConfig{Type: catwalk.TypeOpenAICompat, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
		},
		{
			name:     "google ignores the setting",
			provider: config.ProviderConfig{Type: catwalk.TypeGoogle, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
		},
		{
			name:     "azure ignores the setting",
			provider: config.ProviderConfig{Type: catwalk.TypeAzure, PromptCacheTTL: config.PromptCacheTTL1h},
			model:    model(""),
		},
		{
			name:     "an unknown value is an error",
			provider: config.ProviderConfig{Type: anthropic.Name, PromptCacheTTL: "2h"},
			model:    model(""),
			wantErr:  `unknown prompt_cache_ttl "2h"`,
		},
		{
			name:     "an unknown value is an error even where the setting is ignored",
			provider: config.ProviderConfig{Type: catwalk.TypeOpenAI},
			model:    model("2h"),
			wantErr:  `unknown prompt_cache_ttl "2h"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := promptCacheTTLFor(tt.provider, tt.model)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestUsageCostPricesOneHourCacheWrites(t *testing.T) {
	t.Parallel()

	rates := config.ProviderModel{Model: catwalk.Model{
		CostPer1MIn:        3,
		CostPer1MOut:       15,
		CostPer1MInCached:  3.75,
		CostPer1MOutCached: 0.3,
	}}
	usage := fantasy.Usage{
		InputTokens:         1_000_000,
		OutputTokens:        1_000_000,
		CacheCreationTokens: 1_000_000,
		CacheReadTokens:     1_000_000,
	}

	fiveMinutes := Model{CatwalkCfg: rates}
	require.InDelta(t, 3.75+0.3+3+15, fiveMinutes.usageCost(usage), 1e-9)

	oneHour := Model{CatwalkCfg: rates, PromptCacheTTL: anthropic.CacheTTL1h}
	require.InDelta(t, 2*3+0.3+3+15, oneHour.usageCost(usage), 1e-9)
}

func TestBuildModelResolvesPromptCacheTTL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		provider config.PromptCacheTTL
		want     anthropic.CacheTTL
		wantErr  string
	}{
		{name: "unset", want: ""},
		{name: "one hour", provider: config.PromptCacheTTL1h, want: anthropic.CacheTTL1h},
		{name: "unknown value", provider: "2h", wantErr: `unknown prompt_cache_ttl "2h"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			coord := newModelPrefTestCoordinator(t, nil)
			providerCfg, ok := coord.cfg.Config().Providers.Get("mock")
			require.True(t, ok)
			providerCfg.Type = anthropic.Name
			providerCfg.PromptCacheTTL = tt.provider
			coord.cfg.Config().Providers.Set("mock", providerCfg)

			model, err := coord.models().buildModel(t.Context(), instantiate(t, coord, config.AgentCoder), false)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, model.PromptCacheTTL)
		})
	}
}
