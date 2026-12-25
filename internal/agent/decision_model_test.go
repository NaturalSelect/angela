package agent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/typesafe"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

// setDecisionSlot points the decision slot at a provider the test registers,
// so each case starts from the same hermetic coordinator.
func setDecisionSlot(coord *coordinator, providerCfg config.ProviderConfig, model string) {
	coord.cfg.Config().Providers.Set(providerCfg.ID, providerCfg)
	coord.cfg.Config().Slots[config.SlotDecision] = config.SlotDefinition{Provider: providerCfg.ID, Model: model}
}

func allowDenyAskCall() fantasy.DecisionCall {
	return fantasy.DecisionCall{
		Input: []fantasy.MessagePart{fantasy.TextPart{Text: "Tool: Bash\nCommand: go test ./..."}},
		Questions: map[string]fantasy.Question{
			"verdict": fantasy.ChoiceQuestion{
				Instructions: fantasy.String("May this call run without asking?"),
				Options:      []fantasy.ChoiceOption{{Name: "allow"}, {Name: "deny"}, {Name: "ask"}},
			},
		},
	}
}

func TestProviderTypeTypeSafeMatchesFantasy(t *testing.T) {
	t.Parallel()

	require.Equal(t, typesafe.Name, string(config.ProviderTypeTypeSafe))
}

func TestDecisionSelectionIsNotConfiguredWithoutASlot(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)

	_, _, err := decisionSelection(coord.cfg.Config())
	require.ErrorIs(t, err, ErrDecisionModelNotConfigured)
}

func TestDecisionSelectionTreatsInheritedAsNotConfigured(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	setDecisionSlot(coord, config.ProviderConfig{ID: "ts", Type: config.ProviderTypeTypeSafe, APIKey: "k"}, "jev-latest")
	agentCfg := coord.cfg.Config().Agents[config.AgentDecision]
	agentCfg.Model = config.ModelSelection{Inherited: true}
	coord.cfg.Config().Agents[config.AgentDecision] = agentCfg

	_, _, err := decisionSelection(coord.cfg.Config())
	require.ErrorIs(t, err, ErrDecisionModelNotConfigured)
}

func TestDecisionSelectionReportsAnUnusableProvider(t *testing.T) {
	t.Parallel()

	t.Run("unknown provider", func(t *testing.T) {
		t.Parallel()

		coord := newModelPrefTestCoordinator(t, nil)
		coord.cfg.Config().Slots[config.SlotDecision] = config.SlotDefinition{Provider: "missing", Model: "m"}

		_, _, err := decisionSelection(coord.cfg.Config())
		require.ErrorContains(t, err, `provider "missing" is not configured`)
		require.NotErrorIs(t, err, ErrDecisionModelNotConfigured)
	})

	t.Run("disabled provider", func(t *testing.T) {
		t.Parallel()

		coord := newModelPrefTestCoordinator(t, nil)
		setDecisionSlot(coord, config.ProviderConfig{ID: "ts", Type: config.ProviderTypeTypeSafe, APIKey: "k", Disable: true}, "jev-latest")

		_, _, err := decisionSelection(coord.cfg.Config())
		require.ErrorContains(t, err, `provider "ts" is disabled`)
		require.NotErrorIs(t, err, ErrDecisionModelNotConfigured)
	})
}

func TestDecisionSelectionReturnsTheConfiguredModel(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	setDecisionSlot(coord, config.ProviderConfig{ID: "ts", Type: config.ProviderTypeTypeSafe, APIKey: "k"}, "jev-latest")

	model, providerCfg, err := decisionSelection(coord.cfg.Config())
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "ts", Model: "jev-latest"}, model)
	require.Equal(t, "ts", providerCfg.ID)
}

func TestDecisionSelectionUsesCustomSlot(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	cfg := coord.cfg.Config()
	cfg.Providers.Set("ts", config.ProviderConfig{ID: "ts", Type: config.ProviderTypeTypeSafe})
	agent := cfg.Agents[config.AgentDecision]
	cfg.Slots["judge"] = config.SlotDefinition{Provider: "ts", Model: "jev-latest"}
	agent.Model = config.ModelSelection{Slot: "judge"}
	cfg.Agents[config.AgentDecision] = agent

	model, provider, err := decisionSelection(cfg)
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "ts", Model: "jev-latest"}, model)
	require.Equal(t, "ts", provider.ID)
}

func TestBuildDecisionModel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		providerCfg  config.ProviderConfig
		model        string
		wantErr      string
		wantModel    string
		wantProvider string
	}{
		{
			name:         "typesafe",
			providerCfg:  config.ProviderConfig{ID: "ts", Type: config.ProviderTypeTypeSafe, APIKey: "k"},
			model:        "jev-latest",
			wantModel:    "jev-latest",
			wantProvider: "ts",
		},
		{
			name:         "typesafe falls back to the provider's default model",
			providerCfg:  config.ProviderConfig{ID: "ts", Type: config.ProviderTypeTypeSafe, APIKey: "k"},
			wantModel:    typesafe.DefaultModel,
			wantProvider: "ts",
		},
		{
			name:        "gemini",
			providerCfg: config.ProviderConfig{ID: "gem", Type: google.Name, APIKey: "k", BaseURL: "https://generativelanguage.googleapis.com"},
			model:       google.DefaultDecisionModel,
			wantModel:   google.DefaultDecisionModel,
		},
		{
			name:        "provider without a decision model",
			providerCfg: config.ProviderConfig{ID: "oa", Type: openai.Name, APIKey: "k", BaseURL: "https://api.openai.com/v1"},
			model:       "gpt-5",
			wantErr:     `provider "oa" has type "openai", which does not offer decision models`,
		},
		{
			name:        "missing api key",
			providerCfg: config.ProviderConfig{ID: "ts", Type: config.ProviderTypeTypeSafe},
			model:       "jev-latest",
			wantErr:     `provider "ts" has no api_key configured`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			coord := newModelPrefTestCoordinator(t, nil)
			selected := config.SelectedModel{Provider: tt.providerCfg.ID, Model: tt.model}

			got, err := coord.models().buildDecisionModel(t.Context(), selected, tt.providerCfg)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantModel, got.Model())
			if tt.wantProvider != "" {
				require.Equal(t, tt.wantProvider, got.Provider())
			}
		})
	}
}

func TestDecideDoesNotFallBackWhenNotConfigured(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setMockProviderBaseURL(t, coord, server.URL)

	resp, err := coord.Decide(t.Context(), allowDenyAskCall())
	require.Nil(t, resp)
	require.ErrorIs(t, err, ErrDecisionModelNotConfigured)
	require.Zero(t, requests.Load(), "the main and chore models must not be asked in its place")
}

func TestDecideAsksTheConfiguredModel(t *testing.T) {
	t.Parallel()

	type capturedRequest struct{ authorization, userAgent, body string }
	captured := make(chan capturedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		captured <- capturedRequest{
			authorization: r.Header.Get("Authorization"),
			userAgent:     r.Header.Get("User-Agent"),
			body:          string(body),
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "jev-latest",
			"usage": {"input_tokens": 3, "output_tokens": 1},
			"answers": {"verdict": {"type": "choice", "choice": "allow", "confidence": 0.9,
				"probabilities": {"allow": 0.9, "deny": 0.05, "ask": 0.05}}}
		}`))
	}))
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setDecisionSlot(coord, config.ProviderConfig{
		ID: "ts", Type: config.ProviderTypeTypeSafe, APIKey: "test-key", BaseURL: server.URL,
	}, "jev-latest")

	resp, err := coord.Decide(t.Context(), allowDenyAskCall())
	require.NoError(t, err)

	choice, ok := resp.Choice("verdict")
	require.True(t, ok)
	require.Equal(t, "allow", choice.Choice)
	got := <-captured
	require.Equal(t, "Bearer test-key", got.authorization)
	require.True(t, strings.HasPrefix(got.userAgent, "Angela/"), "got user agent %q", got.userAgent)
	require.Contains(t, got.body, "go test ./...")
}

func TestDecideReturnsProviderErrors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	coord := newModelPrefTestCoordinator(t, nil)
	setDecisionSlot(coord, config.ProviderConfig{
		ID: "ts", Type: config.ProviderTypeTypeSafe, APIKey: "bad-key", BaseURL: server.URL,
	}, "jev-latest")

	resp, err := coord.Decide(t.Context(), allowDenyAskCall())
	require.Nil(t, resp)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrDecisionModelNotConfigured)
}
