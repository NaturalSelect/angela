package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/typesafe"

	"github.com/NaturalSelect/angela/internal/config"
)

// ErrDecisionModelNotConfigured is returned by Decide when the "decision"
// slot names no model.
var ErrDecisionModelNotConfigured = errors.New("no decision model is configured")

// decisionSelection resolves the model and provider a decision call would
// use. It performs only static checks and never resolves a shell expansion
// in a credential; buildDecisionModel does that once a call is made.
//
// NOTE: A decision model cannot be replaced by a chat model, so unlike
// InstantiateAgent this never falls back to main. A slot of "inherited" is
// treated as unset, like imageSelection does.
func decisionSelection(cfg *config.Config) (config.SelectedModel, config.ProviderConfig, error) {
	agentCfg, ok := cfg.Agents[config.AgentDecision]
	if !ok || agentCfg.Slot == config.SlotInherited {
		return config.SelectedModel{}, config.ProviderConfig{}, ErrDecisionModelNotConfigured
	}
	model, ok := cfg.ModelForSlot(agentCfg.Slot)
	if !ok {
		return config.SelectedModel{}, config.ProviderConfig{}, ErrDecisionModelNotConfigured
	}

	providerCfg, ok := cfg.Providers.Get(model.Provider)
	if !ok {
		return config.SelectedModel{}, config.ProviderConfig{}, fmt.Errorf("provider %q is not configured", model.Provider)
	}
	if providerCfg.Disable {
		return config.SelectedModel{}, config.ProviderConfig{}, fmt.Errorf("provider %q is disabled", model.Provider)
	}
	return model, providerCfg, nil
}

// buildDecisionModel builds the fantasy decision model for the selection
// from decisionSelection. Only Gemini and TypeSafe providers offer one.
func (f modelFactory) buildDecisionModel(ctx context.Context, model config.SelectedModel, providerCfg config.ProviderConfig) (fantasy.DecisionModel, error) {
	apiKey, err := f.cfg.ProviderFieldResolver(providerCfg.ID, "api_key").ResolveValue(providerCfg.APIKey)
	if err != nil {
		return nil, fmt.Errorf("resolve api_key of provider %q: %w", model.Provider, err)
	}
	if apiKey == "" {
		return nil, fmt.Errorf("provider %q has no api_key configured", model.Provider)
	}
	baseURL, err := f.cfg.ProviderFieldResolver(providerCfg.ID, "base_url").ResolveValue(providerCfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("resolve base_url of provider %q: %w", model.Provider, err)
	}
	headers := maps.Clone(providerCfg.ExtraHeaders)

	var provider fantasy.Provider
	switch providerCfg.Type {
	case google.Name:
		// NOTE: Decision calls are tiny, so request_compression is not applied.
		provider, err = f.buildGoogleProvider(baseURL, apiKey, headers, nil)
	case config.ProviderTypeTypeSafe:
		opts := []typesafe.Option{
			typesafe.WithAPIKey(apiKey),
			typesafe.WithName(providerCfg.ID),
			typesafe.WithHeaders(headers),
		}
		if baseURL != "" {
			opts = append(opts, typesafe.WithBaseURL(baseURL))
		}
		provider, err = typesafe.New(opts...)
	default:
		return nil, fmt.Errorf("provider %q has type %q, which does not offer decision models", model.Provider, providerCfg.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("build provider %q: %w", model.Provider, err)
	}

	decider, ok := provider.(fantasy.DecisionModelProvider)
	if !ok {
		return nil, fmt.Errorf("provider %q does not offer decision models", model.Provider)
	}
	return decider.DecisionModel(ctx, model.Model)
}

// Decide asks the decision model in the "decision" slot the questions in
// call. It returns ErrDecisionModelNotConfigured when the slot is not
// configured, and does not retry a failed call.
func (c *coordinator) Decide(ctx context.Context, call fantasy.DecisionCall) (*fantasy.DecisionResponse, error) {
	model, providerCfg, err := decisionSelection(c.cfg.Config())
	if err != nil {
		return nil, err
	}
	factory := c.models()
	decisionModel, err := factory.buildDecisionModel(ctx, model, providerCfg)
	if err != nil {
		return nil, fmt.Errorf("build the decision model: %w", err)
	}

	if factory.policy.EnabledFor(model) {
		if err := maskDecision(ctx, c.maskings, &call); err != nil {
			return nil, err
		}
	}
	call.UserAgent = cmp.Or(call.UserAgent, userAgent)
	resp, err := decisionModel.Decide(ctx, call)
	if err != nil {
		return nil, fmt.Errorf("decide: %w", err)
	}
	return resp, nil
}
