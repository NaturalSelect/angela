package agent

import (
	"context"
	"testing"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

// setChoreVariants declares variants on the chore slot's catalog model
// entry, which newModelPrefTestCoordinator points the coder agent at.
func setChoreVariants(t *testing.T, coord *coordinator, variants map[string]config.SelectedModelOverride) {
	t.Helper()
	cfg := coord.cfg.Config()
	slot := cfg.Slots[config.SlotChore]
	providerCfg, ok := cfg.Providers.Get(slot.Provider)
	require.True(t, ok)
	for i, m := range providerCfg.Models {
		if m.ID == slot.Model {
			providerCfg.Models[i].Variants = variants
		}
	}
	cfg.Providers.Set(slot.Provider, providerCfg)
}

// setCoderVariant points the coder agent at a stack of variants. Passing
// no names leaves the agent without a configured default.
func setCoderVariant(t *testing.T, coord *coordinator, variants ...string) {
	t.Helper()
	cfg := coord.cfg.Config()
	agentCfg := cfg.Agents[config.AgentCoder]
	agentCfg.Variant = config.VariantStack(variants)
	cfg.Agents[config.AgentCoder] = agentCfg
}

func ptrTo[T any](v T) *T { return &v }

// variantPick builds the pointer an explicit variant pick carries: nil
// means never picked, while a pointer to an empty stack (no names) is the
// explicit baseline.
func variantPick(names ...string) *config.VariantStack {
	stack := config.VariantStack(names)
	return &stack
}

// TestAgentVariantReachesTheResolvedModel pins the wiring: declaring a
// variant in config does nothing unless the agent's Variant field
// actually selects it during resolution.
func TestAgentVariantReachesTheResolvedModel(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"deep": {MaxTokens: ptrTo(int64(32000)), ReasoningEffort: ptrTo("high")},
	})
	setCoderVariant(t, coord, "deep")

	model, err := coord.models().buildModel(context.Background(),
		instantiate(t, coord, config.AgentCoder), false)
	require.NoError(t, err)

	require.Equal(t, config.VariantStack{"deep"}, model.Variants)
	require.Equal(t, int64(32000), model.CatwalkCfg.DefaultMaxTokens)
	require.Equal(t, "high", model.CatwalkCfg.DefaultReasoningEffort)
	require.Equal(t, "small-model", model.ModelCfg.Model,
		"a variant keeps the model identity")
}

// newVariantStackTestCoordinator declares two variants that both set
// max_tokens, so the order of a stack decides which one wins, and gives the
// earlier one a key the later one leaves alone.
func newVariantStackTestCoordinator(t *testing.T) *coordinator {
	t.Helper()
	coord := newModelPrefTestCoordinator(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"wide":  {MaxTokens: ptrTo(int64(32000)), ReasoningEffort: ptrTo("high")},
		"tight": {MaxTokens: ptrTo(int64(4000))},
	})
	return coord
}

// TestAgentVariantStackLaterVariantWins pins the stacking rule at the
// layer that matters: a stack set on the agent's config reaches the
// resolved model in order, so the later variant overrides the earlier one
// on a key both set while the earlier one's other keys survive.
func TestAgentVariantStackLaterVariantWins(t *testing.T) {
	coord := newVariantStackTestCoordinator(t)

	setCoderVariant(t, coord, "wide", "tight")
	resolved := resolveCoder(t, coord)
	require.Equal(t, config.VariantStack{"wide", "tight"}, resolved.Model.Variants)
	require.Equal(t, int64(4000), resolved.Model.CatwalkCfg.DefaultMaxTokens,
		"the later variant must win on a key both set")
	require.Equal(t, "high", resolved.Model.CatwalkCfg.DefaultReasoningEffort,
		"a key only the earlier variant sets must survive")

	setCoderVariant(t, coord, "tight", "wide")
	swapped := resolveCoder(t, coord)
	require.Equal(t, config.VariantStack{"tight", "wide"}, swapped.Model.Variants)
	require.Equal(t, int64(32000), swapped.Model.CatwalkCfg.DefaultMaxTokens,
		"swapping the order must flip the winner")
	require.Equal(t, "high", swapped.Model.CatwalkCfg.DefaultReasoningEffort)
}

// TestUnknownNameInAgentVariantStackIsSkipped pins the loose half of the
// validation rule for stacks: one vanished name must not drop the names
// that still exist, nor fail the turn, and the model reports only what
// actually applied.
func TestUnknownNameInAgentVariantStackIsSkipped(t *testing.T) {
	coord := newVariantStackTestCoordinator(t)
	setCoderVariant(t, coord, "vanished", "tight")

	model, err := coord.models().buildModel(context.Background(),
		instantiate(t, coord, config.AgentCoder), false)
	require.NoError(t, err)
	require.Equal(t, config.VariantStack{"tight"}, model.Variants,
		"only the names that applied are reported")
	require.Equal(t, int64(4000), model.CatwalkCfg.DefaultMaxTokens)

	resolved := resolveCoder(t, coord)
	require.Equal(t, config.VariantStack{"tight"}, resolved.Model.Variants,
		"the turn must still resolve")

	// An edit that says nothing about presets must not trip over the
	// unknown name in the agent's own default either.
	sessionID := newVariantSession(t, coord)
	require.NoError(t, editActive(t, coord, sessionID, config.ActiveAgentEdit{Think: ptrTo(true)}))
}

// setChoreSlotVariant points the chore slot's own SelectedModel at a
// default variant, the fallback an agent with no Variant of its own
// picks up.
func setChoreSlotVariant(t *testing.T, coord *coordinator, variants ...string) {
	t.Helper()
	cfg := coord.cfg.Config()
	slot := cfg.Slots[config.SlotChore]
	slot.Variant = config.VariantStack(variants)
	cfg.Slots[config.SlotChore] = slot
}

// TestUnknownAgentVariantStillResolves pins the loose half of the
// validation rule at the layer that matters: a turn must survive a
// variant name that no longer exists.
func TestUnknownAgentVariantStillResolves(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	setCoderVariant(t, coord, "vanished")

	model, err := coord.models().buildModel(context.Background(),
		instantiate(t, coord, config.AgentCoder), false)
	require.NoError(t, err)

	require.Empty(t, model.Variants, "no variant was actually applied")
	require.Equal(t, "small-model", model.ModelCfg.Model)
}

// TestSlotVariantAppliesWhenAgentVariantIsUnset pins the new
// fallback: a slot's own Variant reaches the resolved model when the
// agent running on it names none of its own.
func TestSlotVariantAppliesWhenAgentVariantIsUnset(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"deep": {MaxTokens: ptrTo(int64(32000)), ReasoningEffort: ptrTo("high")},
	})
	setChoreSlotVariant(t, coord, "deep")

	model, err := coord.models().buildModel(context.Background(),
		instantiate(t, coord, config.AgentCoder), false)
	require.NoError(t, err)

	require.Equal(t, config.VariantStack{"deep"}, model.Variants)
	require.Equal(t, int64(32000), model.CatwalkCfg.DefaultMaxTokens)
	require.Equal(t, "small-model", model.ModelCfg.Model,
		"a variant keeps the model identity")
}

// TestAgentVariantOutranksSlotVariant pins the priority order: when
// both the agent and its slot name a variant, the agent's own wins.
func TestAgentVariantOutranksSlotVariant(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"deep": {MaxTokens: ptrTo(int64(32000))},
		"high": {MaxTokens: ptrTo(int64(16000))},
	})
	setChoreSlotVariant(t, coord, "deep")
	setCoderVariant(t, coord, "high")

	model, err := coord.models().buildModel(context.Background(),
		instantiate(t, coord, config.AgentCoder), false)
	require.NoError(t, err)

	require.Equal(t, config.VariantStack{"high"}, model.Variants,
		"the agent's own variant must outrank the slot's default")
	require.Equal(t, int64(16000), model.CatwalkCfg.DefaultMaxTokens)
}
