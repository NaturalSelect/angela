package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSpeedChatCompletions(t *testing.T) {
	t.Parallel()
	for _, providerType := range []catwalk.Type{openai.Name, openaicompat.Name} {
		t.Run(string(providerType), func(t *testing.T) {
			t.Parallel()
			coord := newModelPrefTestCoordinator(t, nil)
			var body []byte
			server := commitCompletionServer(t, "done", &body)
			t.Cleanup(server.Close)
			provider := config.ProviderConfig{
				ID: "gateway", Type: providerType, BaseURL: server.URL, APIKey: "test",
				Speed: config.SpeedFast, UseResponses: new(false),
				ExtraBody:       map[string]any{"service_tier": "native", "extension": true},
				ProviderOptions: map[string]any{"service_tier": "native", "extra_body": map[string]any{"service_tier": "native"}},
			}
			for _, tc := range []struct {
				speed config.Speed
				tier  string
			}{
				{"", "priority"},
				{config.SpeedStandard, "default"},
				{config.SpeedUltrafast, "ultrafast"},
				{config.SpeedFlex, "flex"},
				{config.SpeedAuto, ""},
			} {
				model := config.ProviderModel{Model: catwalk.Model{ID: "m"}, Speed: tc.speed}
				p, err := coord.models().buildProvider(provider, model, false, false)
				require.NoError(t, err)
				lm, err := p.LanguageModel(t.Context(), model.ID)
				require.NoError(t, err)
				stream, err := lm.Stream(t.Context(), fantasy.Call{
					Prompt:          fantasy.Prompt{fantasy.NewUserMessage("hi")},
					ProviderOptions: getProviderOptions(Model{CatwalkCfg: model}, provider, "cache-key"),
				})
				require.NoError(t, err)
				for range stream {
				}
				tier := gjson.GetBytes(body, "service_tier")
				require.Equal(t, tc.tier != "", tier.Exists())
				require.Equal(t, tc.tier, tier.String())
				require.Equal(t, "cache-key", gjson.GetBytes(body, "prompt_cache_key").String())
				if providerType == openaicompat.Name {
					require.True(t, gjson.GetBytes(body, "extension").Bool())
				}
			}
			require.Equal(t, "native", provider.ExtraBody["service_tier"])
			require.Equal(t, "native", extraBodyOf(provider.ProviderOptions)["service_tier"])
			provider.Speed = ""
			require.Nil(t, speedOnlyOptions(provider, config.ProviderModel{}))
			options := getProviderOptions(Model{}, provider, "")
			if providerType == openaicompat.Name {
				require.Equal(t, "native", options[openaicompat.Name].(*openaicompat.ProviderOptions).ExtraBody["service_tier"])
			} else {
				require.Equal(t, "native", *options[openai.Name].(*openai.ProviderOptions).ServiceTier)
			}
		})
	}
}

func TestSpeedUnsupportedRoutes(t *testing.T) {
	t.Parallel()
	model := config.ProviderModel{Model: catwalk.Model{ID: "qwen3.7-max"}, Speed: config.SpeedFast}
	for _, provider := range []config.ProviderConfig{
		{ID: string(catwalk.InferenceProviderOpenCodeZen), Type: openaicompat.Name},
		{Type: catwalk.TypeAzure},
		{Type: catwalk.TypeBedrock},
	} {
		require.Nil(t, speedOnlyOptions(provider, model))
		require.Equal(t, requestSpeed{}, speedFor(provider, model))
	}
}

func TestSpeedAnthropic(t *testing.T) {
	t.Parallel()
	const beta = "fast-mode-2026-02-01"
	for _, tc := range []struct {
		name              string
		speed             config.Speed
		native, want      string
		disable, wantBeta bool
	}{
		{"native", "", "fast", "fast", false, true},
		{"fast", config.SpeedFast, "standard", "fast", false, true},
		{"disabled beta", config.SpeedFast, "standard", "fast", true, false},
		{"standard", config.SpeedStandard, "fast", "standard", false, false},
		{"auto", config.SpeedAuto, "fast", "", false, false},
		{"unsupported ultrafast", config.SpeedUltrafast, "fast", "", false, false},
		{"unsupported flex", config.SpeedFlex, "fast", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, requests := anthropicRecordingServer(t)
			body := map[string]any{"speed": tc.native, "service_tier": "standard_only"}
			provider := config.ProviderConfig{ID: "gateway", ProviderOptions: map[string]any{"extra_body": body}}
			if tc.disable {
				provider.AnthropicBeta = &config.AnthropicBeta{Disable: []string{beta}}
			}
			streamAnthropicOnce(t, server, provider, config.ProviderModel{Model: catwalk.Model{ID: "claude"}, Speed: tc.speed}, false)
			got := requests()
			require.Len(t, got, 1)
			mode := gjson.Get(got[0].body, "speed")
			require.Equal(t, tc.want != "", mode.Exists())
			require.Equal(t, tc.want, mode.String())
			require.Equal(t, "standard_only", gjson.Get(got[0].body, "service_tier").String())
			if tc.wantBeta {
				require.Contains(t, got[0].betas, beta)
			} else {
				require.NotContains(t, got[0].betas, beta)
			}
			require.Equal(t, tc.native, body["speed"])
		})
	}
}

func TestSpeedInternalAgents(t *testing.T) {
	t.Parallel()
	for _, id := range []string{config.AgentCommit, config.AgentDescribe, config.AgentTranslate, config.AgentTitle, config.AgentGenerateAgent} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			var body map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusBadRequest)
			}))
			t.Cleanup(server.Close)
			coord := newModelPrefTestCoordinator(t, nil)
			setMockProviderBaseURL(t, coord, server.URL)
			setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
				"quick": {Speed: new(config.SpeedFast), ProviderOptions: map[string]any{"reasoning_effort": "high", "prompt_cache_key": "should-not-send"}},
			})
			agent := coord.cfg.Config().Agents[id]
			agent.Model = config.ModelSelection{Slot: config.SlotChore, Variant: variantPick("quick")}
			coord.cfg.Config().Agents[id] = agent
			var err error
			switch id {
			case config.AgentCommit:
				_, err = coord.GenerateCommitMessage(t.Context(), "", "diff")
			case config.AgentDescribe:
				_, err = coord.GenerateChangeDescription(t.Context(), "", "main", "feature", "diff")
			case config.AgentTranslate:
				tr, _ := coord.newTranslator()
				_, err = tr.translateText(t.Context(), translationRequest{}, "text")
			case config.AgentTitle:
				input := titleInput{text: "question"}
				_, err = coord.requestSessionTitle(t.Context(), "", input.forModel, "")
			case config.AgentGenerateAgent:
				_, _, err = coord.GenerateAgent(t.Context(), "helper")
			}
			server.Close()
			require.Error(t, err)
			require.Equal(t, "priority", body["service_tier"], "%v", err)
			require.NotContains(t, body, "reasoning_effort")
			require.NotContains(t, body, "prompt_cache_key")
		})
	}
}
