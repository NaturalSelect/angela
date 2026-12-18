package agent

import (
	"context"
	"fmt"
	"log/slog"

	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/imagegen"
)

// defaultImageProvider is the provider ID imageSelection falls back to
// when the image agent's slot has no model configured.
const defaultImageProvider = "openai"

// imageToolsAvailable reports whether the built-in ImageGenerate and
// ImageEdit tools should be added to an agent's tool list. It is the
// single gate buildTools consults for both tools together, so every
// precondition they need to actually work is decided here instead of
// surfacing later as a runtime tool failure. The second return value
// is a short, human-readable reason suitable for a debug log; it is
// set regardless of the boolean outcome.
//
// options.enable_image_tools (or --enable-image-tools) is tri-state.
// Unset requires the client to have reported Kitty graphics support,
// true skips only that requirement so the tools work in any terminal
// (without an inline preview), and false turns the tools off.
//
// picks is the session tree's per-agent model-pick table, which is how a
// model chosen with Switch Agent Model for the image agent reaches here.
func (c *coordinator) imageToolsAvailable(agent config.Agent, picks map[string]config.AgentModelPick, depth int) (bool, string) {
	if depth != 0 {
		return false, "image tools are only available to the primary agent, not a dispatched sub-agent"
	}
	if !c.interactive {
		return false, "image tools require an interactive session"
	}
	enabled := c.cfg.ImageToolsEnabled()
	if enabled != nil && !*enabled {
		return false, "image tools are disabled by configuration"
	}
	if enabled == nil && (c.imageSupport == nil || !c.imageSupport()) {
		return false, "client has not reported image rendering support (terminal must support Kitty graphics Unicode placeholders, or set options.enable_image_tools to true)"
	}
	if c.images == nil {
		return false, "no image storage service is configured"
	}
	if _, _, err := c.imageSelection(c.cfg.Config(), picks); err != nil {
		return false, fmt.Sprintf("no usable image model provider is configured: %s", err)
	}
	return true, fmt.Sprintf("image tools available for agent %q", agent.ID)
}

// imageSelection resolves the model and provider the built-in image
// tools would use. It performs only static, cheap checks and never
// resolves a $VAR/$(cmd) shell expansion in a credential — that is
// deferred to newImageClient, which runs only once a tool is actually
// invoked. An error return means the image tools have nothing usable
// to call and must stay unregistered.
//
// The image agent's slot is never resolved through InstantiateAgent:
// imageToolsAvailable is only ever consulted for the primary agent
// (depth 0), which has no dispatcher to inherit a model from, and
// inheriting whatever chat model the coder happens to run would make
// little sense for image generation anyway. A slot of "inherited" is
// therefore treated the same as an unset one, falling straight to the
// default image model.
//
// A model the session tree picked for the image agent outranks both,
// the same way a pick outranks the slot of any other agent. A pick that
// no longer resolves is skipped, so a removed provider cannot strip the
// tools from a session that still has a working default.
func (c *coordinator) imageSelection(cfg *config.Config, picks map[string]config.AgentModelPick) (config.SelectedModel, config.ProviderConfig, error) {
	agentCfg, ok := cfg.Agents[config.AgentImage]
	if !ok {
		return config.SelectedModel{}, config.ProviderConfig{}, fmt.Errorf("agent %q is not configured", config.AgentImage)
	}

	model, ok := config.SelectedModel{}, false
	if agentCfg.Slot != config.SlotInherited {
		model, ok = cfg.ModelForSlot(agentCfg.Slot)
	}
	if !ok {
		model = config.SelectedModel{Provider: defaultImageProvider, Model: imagegen.DefaultModel}
	}

	if pick := picks[config.AgentImage].Model; pick.Provider != "" && pick.Model != "" {
		if err := cfg.ValidateAgentModelOverride(config.AgentImage, pick); err != nil {
			slog.Warn("Ignoring an image model pick that no longer resolves", "error", err)
		} else {
			model = pick
		}
	}

	providerCfg, ok := cfg.Providers.Get(model.Provider)
	if !ok {
		return config.SelectedModel{}, config.ProviderConfig{}, fmt.Errorf("provider %q is not configured", model.Provider)
	}
	if providerCfg.Disable {
		return config.SelectedModel{}, config.ProviderConfig{}, fmt.Errorf("provider %q is disabled", model.Provider)
	}

	switch providerCfg.Type {
	case openai.Name, openaicompat.Name:
		// Supported: the OpenAI Images API itself, and
		// OpenAI-compatible gateways that proxy it.
	default:
		return config.SelectedModel{}, config.ProviderConfig{}, fmt.Errorf(
			"provider %q has type %q, which does not support image generation", model.Provider, providerCfg.Type,
		)
	}

	if providerCfg.APIKey == "" {
		return config.SelectedModel{}, config.ProviderConfig{}, fmt.Errorf("provider %q has no api_key configured", model.Provider)
	}

	return model, providerCfg, nil
}

// newImageClient returns the tools.ImageClientFactory passed to the
// built-in image tools. The factory re-resolves imageSelection on every
// call instead of caching it, which keeps it cheap, self-contained, and
// safe to invoke concurrently. Only there, immediately before a tool
// actually runs, are the provider's api_key and base_url resolved
// through the shell-expansion-aware resolver — the same mechanism
// buildProvider uses to build a real LLM client.
//
// picks is fixed when the turn's tools are built, so a pick made while
// the turn streams applies from the next turn, like any other agent's.
func (c *coordinator) newImageClient(picks map[string]config.AgentModelPick) tools.ImageClientFactory {
	policy := c.cfg.DataMaskingPolicy()
	return func(ctx context.Context) (imagegen.Client, error) {
		model, providerCfg, err := c.imageSelection(c.cfg.Config(), picks)
		if err != nil {
			return nil, err
		}

		apiKey, _ := c.cfg.ProviderFieldResolver(providerCfg.ID, "api_key").ResolveValue(providerCfg.APIKey)
		baseURL, _ := c.cfg.ProviderFieldResolver(providerCfg.ID, "base_url").ResolveValue(providerCfg.BaseURL)

		client, err := imagegen.New(ctx, imagegen.Endpoint{
			ProviderID: providerCfg.ID,
			Model:      model.Model,
			BaseURL:    baseURL,
			APIKey:     apiKey,
			UserAgent:  userAgent,
			Headers:    providerCfg.ExtraHeaders,
			Timeout:    c.cfg.Config().Tools.Image.GetTimeout(),
		})
		if err != nil || !policy.EnabledFor(model) {
			return client, err
		}
		return maskingImageClient{Client: client, store: c.maskings}, nil
	}
}
