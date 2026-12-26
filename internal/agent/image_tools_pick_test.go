package agent

import (
	"testing"

	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/imagegen"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// newImagePickCoordinator extends newImageReadyCoordinator with an openai
// provider whose catalog lists a second image model, which is what lets
// a Switch Agent Model pick for the image agent validate.
func newImagePickCoordinator(t *testing.T) *coordinator {
	t.Helper()

	coord := newImageReadyCoordinator(t)
	coord.cfg.Config().Providers.Set("openai", config.ProviderConfig{
		ID:     "openai",
		Type:   openai.Name,
		APIKey: "test-key",
		Models: []config.ProviderModel{{ID: "gpt-image-2"}},
	})
	return coord
}

func imagePick(model string) map[string]config.ModelSelection {
	return map[string]config.ModelSelection{
		config.AgentImage: {Provider: "openai", Model: model},
	}
}

// TestImageSelectionFollowsAgentModelPick pins that a model chosen with
// Switch Agent Model for the image agent outranks the slot and the
// built-in default, like a pick does for every other agent.
func TestImageSelectionFollowsAgentModelPick(t *testing.T) {
	coord := newImagePickCoordinator(t)

	model, _, err := coord.imageSelection(coord.cfg.Config(), imagePick("gpt-image-2"))
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "openai", Model: "gpt-image-2"}, model)
}

func TestImageModelPickRejectsUnusableProvidersWithoutLosingTreePick(t *testing.T) {
	t.Parallel()

	coord := newImagePickCoordinator(t)
	cfg := coord.cfg.Config()
	id := newVariantSession(t, coord)
	gateway, _ := cfg.Providers.Get(defaultImageProvider)
	gateway.ID, gateway.Type = "gateway", openaicompat.Name
	cfg.Providers.Set(gateway.ID, gateway)
	pick := func(provider string) error {
		_, err := coord.EditActiveAgent(t.Context(), id, config.ActiveAgentEdit{
			ForAgent: config.AgentImage,
			Model:    &config.SelectedModel{Provider: provider, Model: "gpt-image-2"},
		})
		return err
	}
	require.NoError(t, pick(gateway.ID))

	unsupported := gateway
	unsupported.ID, unsupported.Type = "claude", anthropic.Name
	cfg.Providers.Set(unsupported.ID, unsupported)
	require.ErrorContains(t, pick(unsupported.ID), "does not support image generation")
	keyless := gateway
	keyless.ID, keyless.APIKey = "keyless", ""
	cfg.Providers.Set(keyless.ID, keyless)
	require.ErrorContains(t, pick(keyless.ID), "no api_key configured")

	stored, err := coord.sessions.Get(t.Context(), id)
	require.NoError(t, err)
	active, err := coord.activeAgentFor(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, stored.ActiveAgent.AgentPicks, active.AgentPicks)
	model, _, err := coord.imageSelection(cfg, active.AgentPicks)
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: gateway.ID, Model: "gpt-image-2"}, model)

	active, err = coord.EditActiveAgent(t.Context(), id, config.ActiveAgentEdit{ForAgent: config.AgentImage, Inherit: true})
	require.NoError(t, err)
	require.True(t, active.AgentPicks[config.AgentImage].Inherited)
	model, _, err = coord.imageSelection(cfg, active.AgentPicks)
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: defaultImageProvider, Model: imagegen.DefaultModel}, model)
}

func TestImageSelectionInheritedPickUsesDefault(t *testing.T) {
	coord := newImagePickCoordinator(t)
	cfg := coord.cfg.Config()
	cfg.Slots[config.SlotImage] = config.SlotDefinition{Provider: "openai", Model: "custom-image-model"}
	picks := map[string]config.ModelSelection{config.AgentImage: {Inherited: true}}
	model, _, err := coord.imageSelection(cfg, picks)
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: defaultImageProvider, Model: imagegen.DefaultModel}, model)
}

// TestImageSelectionSkipsAPickThatNoLongerResolves pins that a pick whose
// model left the catalog falls back to the configured model instead of
// stripping the image tools from the session.
func TestImageSelectionSkipsAPickThatNoLongerResolves(t *testing.T) {
	coord := newImagePickCoordinator(t)

	cfg := coord.cfg.Config()
	cfg.Slots[config.SlotImage] = config.SlotDefinition{Provider: "openai", Model: "custom-image-model"}
	model, _, err := coord.imageSelection(cfg, imagePick("gone-model"))
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "openai", Model: "custom-image-model"}, model)
}

func TestImageSelectionPresetOnlyPickKeepsConfiguredModel(t *testing.T) {
	coord := newImagePickCoordinator(t)
	cfg := coord.cfg.Config()
	cfg.Slots[config.SlotImage] = config.SlotDefinition{Provider: "openai", Model: "custom-image-model"}
	picks := map[string]config.ModelSelection{config.AgentImage: {Variant: variantPick("high")}}

	model, _, err := coord.imageSelection(cfg, picks)
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "openai", Model: "custom-image-model", Variant: config.VariantStack{"high"}}, model)
}

// TestImageToolsUseTheModelPickedForTheTree pins the whole path a user
// takes: the pick lives on the host instance buildTools receives, and
// the factory handed to the tools builds a client for the picked model.
func TestImageToolsUseTheModelPickedForTheTree(t *testing.T) {
	coord := newImagePickCoordinator(t)
	agentCfg := coord.cfg.Config().Agents[config.AgentCoder]

	host := config.ActiveAgent{Agent: agentCfg, AgentPicks: imagePick("gpt-image-2")}
	toolList, err := coord.buildTools(agentCfg, host, "", 0)
	require.NoError(t, err)

	var names []string
	for _, tool := range toolList {
		names = append(names, tool.Info().Name)
	}
	require.Contains(t, names, toolnames.ImageGenerate)
	require.Contains(t, names, toolnames.ImageEdit)

	factory := coord.newImageClient(host.AgentPicks)
	client, err := factory(t.Context())
	require.NoError(t, err)
	require.Equal(t, "gpt-image-2", client.Model())

	fallback, err := coord.newImageClient(nil)(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, "gpt-image-2", fallback.Model(),
		"without a pick the client must keep using the configured model")
}
