package agent

import (
	"cmp"
	"context"
	"fmt"
	"maps"

	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/imagegen"
)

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
func (c *coordinator) imageToolsAvailable(agent config.Agent, picks map[string]config.ModelSelection, depth int) (bool, string) {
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
// NOTE: Image generation cannot inherit a chat model.
func (c *coordinator) imageSelection(cfg *config.Config, picks map[string]config.ModelSelection) (config.SelectedModel, config.ProviderConfig, error) {
	agentCfg, ok := cfg.Agents[config.AgentImage]
	if !ok {
		return config.SelectedModel{}, config.ProviderConfig{}, fmt.Errorf("agent %q is not configured", config.AgentImage)
	}

	model, ok := cfg.ModelForSelection(cfg.SelectionFor(agentCfg, picks, config.ModelSelection{}))
	if !ok {
		model = config.SelectedModel{Provider: defaultImageProvider, Model: imagegen.DefaultModel}
	}

	providerCfg, err := ImageModelProvider(cfg, model.Provider)
	if err != nil {
		return config.SelectedModel{}, config.ProviderConfig{}, err
	}
	return model, providerCfg, nil
}

// NOTE: Check image provider eligibility without expanding credentials.
func ImageModelProvider(cfg *config.Config, id string) (config.ProviderConfig, error) {
	providerCfg, ok := cfg.Providers.Get(id)
	if !ok {
		return config.ProviderConfig{}, fmt.Errorf("provider %q is not configured", id)
	}
	if providerCfg.Disable {
		return config.ProviderConfig{}, fmt.Errorf("provider %q is disabled", id)
	}

	switch providerCfg.Type {
	case openai.Name, openaicompat.Name:
		// Supported: the OpenAI Images API itself, and
		// OpenAI-compatible gateways that proxy it.
	default:
		return config.ProviderConfig{}, fmt.Errorf(
			"provider %q has type %q, which does not support image generation", id, providerCfg.Type,
		)
	}

	if providerCfg.APIKey == "" {
		return config.ProviderConfig{}, fmt.Errorf("provider %q has no api_key configured", id)
	}

	return providerCfg, nil
}

// NOTE: Pin selection and masking, but resolve the endpoint, headers and
// key together on use because a reload can change the environment.
func (c *coordinator) newImageClient(picks map[string]config.ModelSelection) tools.ImageClientFactory {
	endpoints := currentSDKEndpoints()
	cfg, policy := c.cfg.ModelSnapshot()
	picks = maps.Clone(picks)
	model, original, selectionErr := c.imageSelection(cfg, picks)
	frozen := policy.EnabledFor(model)
	initial := endpoints.destination(original, model.Model, cmp.Or(original.BaseURL, endpoints.images))
	var binding modelBinding
	return func(ctx context.Context) (imagegen.Client, error) {
		if selectionErr != nil {
			return nil, selectionErr
		}

		current, currentPolicy := c.cfg.ModelSnapshot()
		providerCfg, err := ImageModelProvider(current, model.Provider)
		if err != nil {
			return nil, err
		}
		// NOTE: Read imagegen's fallback inside the snapshot check.
		endpoints := currentSDKEndpoints()
		baseURL, apiKey, err := resolveProvider(c.cfg, current, providerCfg, nil)
		if err != nil {
			return nil, fmt.Errorf("resolve image provider: %w", err)
		}

		baseURL = cmp.Or(baseURL, endpoints.images)
		dest := endpoints.destination(providerCfg, model.Model, baseURL)
		masking := frozen
		if dest != initial {
			// NOTE: A new slot may omit the old model.
			selected, _, err := c.imageSelection(current, picks)
			if err != nil || selected.Provider != model.Provider || selected.Model != model.Model {
				return nil, errModelDestinationChanged
			}
			masking = masking || currentPolicy.EnabledFor(model)
		}
		masking, err = binding.bind(dest, masking)
		if err != nil {
			return nil, err
		}

		client, err := imagegen.New(ctx, imagegen.Endpoint{
			ProviderID: providerCfg.ID,
			Model:      model.Model,
			BaseURL:    baseURL,
			APIKey:     apiKey,
			UserAgent:  userAgent,
			Headers:    providerCfg.ExtraHeaders,
			Timeout:    cfg.Tools.Image.GetTimeout(),
		})
		if err != nil || !masking {
			return client, err
		}
		return maskingImageClient{Client: client, store: c.maskings}, nil
	}
}
