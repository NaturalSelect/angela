package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
)

// newVariantTestCoordinator builds a coordinator whose coder agent runs
// a model carrying both a seeded reasoning level and a user-defined
// preset, which is the configuration the switcher has to handle.
func newVariantTestCoordinator(t *testing.T) *coordinator {
	t.Helper()
	coord := newModelPrefTestCoordinator(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"deep": {ContextWindow: ptrTo(int64(1000000)), MaxTokens: ptrTo(int64(32000))},
	})
	return coord
}

func newVariantSession(t *testing.T, coord *coordinator) string {
	t.Helper()
	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	return sess.ID
}

// TestSwitchVariantRecordsItAndLeavesTrail pins the contract: the
// session record is what later turns read, and the transcript explains
// why the model's behaviour changed without the model itself changing.
func TestSwitchVariantRecordsItAndLeavesTrail(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	sessionID := newVariantSession(t, coord)

	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))

	sess, err := coord.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)
	picked := sess.ActiveAgent.SessionModel.Variant
	require.NotNil(t, picked, "an explicit switch must record a pick")
	require.Equal(t, config.VariantStack{"deep"}, *picked)

	agentCfg, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, "small-model", agentCfg.Model.Model,
		"a variant switch moves no identity")

	msgs, err := coord.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, message.System, msgs[0].Role)
	require.Contains(t, msgs[0].Content().Text, "deep")
}

// TestSwitchVariantDrivesLaterTurns pins the whole point of recording
// it: resolution must prefer the session's choice over the agent's
// configured default, or the switch would be cosmetic.
func TestSwitchVariantDrivesLaterTurns(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	setCoderVariant(t, coord, "high")
	sessionID := newVariantSession(t, coord)

	// Before switching, the agent's configured variant applies.
	agentCfg, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, config.VariantStack{"high"}, agentCfg.Model.Variant)

	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))

	agentCfg, err = coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, config.VariantStack{"deep"}, agentCfg.Model.Variant,
		"the session's choice outranks the configured default")

	model, err := coord.models().buildModel(context.Background(), agentCfg, false)
	require.NoError(t, err)
	require.Equal(t, int64(1000000), model.CatwalkCfg.ContextWindow)
	require.Equal(t, int64(32000), model.CatwalkCfg.DefaultMaxTokens,
		"the preset actually reached the resolved model")
}

// TestSwitchVariantBackToBaseline pins that the empty name is a real
// choice. Without it a user could enter a preset but never leave one.
func TestSwitchVariantBackToBaseline(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	sessionID := newVariantSession(t, coord)

	baseline := coord.cfg.Config().GetModelForSlot(config.SlotChore)

	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))
	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, ""))

	sess, err := coord.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)
	require.Empty(t, sess.ActiveAgent.SessionModel.Variant)

	agentCfg, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	model, err := coord.models().buildModel(context.Background(), agentCfg, false)
	require.NoError(t, err)
	require.Equal(t, baseline.ContextWindow, model.CatwalkCfg.ContextWindow)
	require.Equal(t, baseline.DefaultMaxTokens, model.CatwalkCfg.DefaultMaxTokens,
		"the preset is gone, not merely overwritten by another preset")
	require.NotEqual(t, int64(32000), model.CatwalkCfg.DefaultMaxTokens)
}

// TestSwitchVariantRejectsUnknownNames pins the strict half of the
// validation rule. At the moment a user picks, an unknown name is an
// error they can see and act on; silently running the baseline instead
// would look like the switch worked.
func TestSwitchVariantRejectsUnknownNames(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	sessionID := newVariantSession(t, coord)

	require.ErrorIs(t, coord.SwitchVariant(t.Context(), sessionID, "nonexistent"),
		ErrVariantNotAvailable)

	sess, err := coord.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)
	require.Empty(t, sess.ActiveAgent.SessionModel.Variant, "a rejected switch changes nothing")

	msgs, err := coord.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	require.Empty(t, msgs, "a rejected switch leaves no trail")
}

// TestEditWithAnUnknownNameInTheStackIsRejected pins the strict half for
// stacks: one unknown name fails the whole edit, wherever it sits in the
// stack, and nothing of it lands, not even the names that do exist.
func TestEditWithAnUnknownNameInTheStackIsRejected(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	sessionID := newVariantSession(t, coord)

	stacks := [][]string{{"deep", "nonexistent"}, {"nonexistent", "deep"}}

	// Nothing was picked yet: the rejection leaves no pick behind.
	for _, names := range stacks {
		require.ErrorIs(t, editActive(t, coord, sessionID, config.ActiveAgentEdit{Variant: variantPick(names...)}),
			ErrVariantNotAvailable, "stack %v", names)
	}
	sess, err := coord.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)
	require.Nil(t, sess.ActiveAgent.SessionModel.Variant, "a rejected edit records no pick")
	msgs, err := coord.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	require.Empty(t, msgs, "a rejected edit leaves no trail")

	// A pick already in place survives the rejected edit untouched.
	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))
	before, err := coord.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)

	for _, names := range stacks {
		require.ErrorIs(t, editActive(t, coord, sessionID, config.ActiveAgentEdit{Variant: variantPick(names...)}),
			ErrVariantNotAvailable, "stack %v", names)
	}

	after, err := coord.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, before.ActiveAgent, after.ActiveAgent, "a rejected edit changes nothing")

	active, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, config.VariantStack{"deep"}, active.Model.Variant,
		"the live instance must keep the pick it had")

	msgs, err = coord.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 1, "only the first, accepted switch left a trail")
}

// TestPickedVariantStackLaterVariantWins pins that a stack picked through
// EditActiveAgent reaches the resolved model in order, the same way one
// set on the agent's config does.
func TestPickedVariantStackLaterVariantWins(t *testing.T) {
	coord := newVariantStackTestCoordinator(t)
	sessionID := newVariantSession(t, coord)

	for _, tt := range []struct {
		name      string
		stack     []string
		maxTokens int64
	}{
		{"later variant wins", []string{"wide", "tight"}, 4000},
		{"swapping the order flips the winner", []string{"tight", "wide"}, 32000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := coord.EditActiveAgent(t.Context(), sessionID,
				config.ActiveAgentEdit{Variant: variantPick(tt.stack...)})
			require.NoError(t, err)

			active, err := coord.activeAgentFor(t.Context(), sessionID)
			require.NoError(t, err)
			resolved, err := coord.resolveAgent(t.Context(), active, 0)
			require.NoError(t, err)

			require.Equal(t, config.VariantStack(tt.stack), resolved.Model.Variants,
				"the model reports the names in the order they were picked")
			require.Equal(t, tt.maxTokens, resolved.Model.CatwalkCfg.DefaultMaxTokens)
			require.Equal(t, "high", resolved.Model.CatwalkCfg.DefaultReasoningEffort,
				"a key only the stack's \"wide\" sets survives either order")
		})
	}
}

// trailTexts returns the text of every transcript line of a session, oldest
// first.
func trailTexts(t *testing.T, coord *coordinator, sessionID string) []string {
	t.Helper()
	msgs, err := coord.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	texts := make([]string, len(msgs))
	for i, msg := range msgs {
		texts[i] = msg.Content().Text
	}
	return texts
}

// TestVariantSwitchTrailWording pins the transcript line of a switch: a
// single name keeps the wording it always had, several names switch to the
// plural form and are joined with " + ".
func TestVariantSwitchTrailWording(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"deep": {MaxTokens: ptrTo(int64(32000))},
		"high": {MaxTokens: ptrTo(int64(16000))},
	})
	sessionID := newVariantSession(t, coord)

	steps := []struct {
		stack []string
		want  string
	}{
		{[]string{"deep"}, "Switched Small to the deep preset."},
		{[]string{"deep", "high"}, "Switched Small from the deep preset to deep + high."},
		{[]string{"high"}, "Switched Small from the deep + high presets to high."},
		{nil, "Switched Small back to its baseline parameters."},
		{[]string{"high", "deep"}, "Switched Small to the high + deep presets."},
	}
	var want []string
	for _, step := range steps {
		_, err := coord.EditActiveAgent(t.Context(), sessionID,
			config.ActiveAgentEdit{Variant: variantPick(step.stack...)})
		require.NoError(t, err)
		want = append(want, step.want)
		require.Equal(t, want, trailTexts(t, coord, sessionID))
	}
}

// TestVariantSwitchedText pins the wording of the trail line itself, so a
// change to the single-name form cannot hide behind the coordinator wiring.
func TestVariantSwitchedText(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		from, to config.VariantStack
		want     string
	}{
		{"single name from baseline", nil, config.VariantStack{"deep"}, "Switched Small to the deep preset."},
		{"single name to another", config.VariantStack{"deep"}, config.VariantStack{"high"}, "Switched Small from the deep preset to high."},
		{"back to baseline", config.VariantStack{"deep"}, nil, "Switched Small back to its baseline parameters."},
		{"stack from baseline", nil, config.VariantStack{"deep", "high"}, "Switched Small to the deep + high presets."},
		{"stack replacing a single name", config.VariantStack{"deep"}, config.VariantStack{"deep", "high"}, "Switched Small from the deep preset to deep + high."},
		{"single name replacing a stack", config.VariantStack{"deep", "high"}, config.VariantStack{"high"}, "Switched Small from the deep + high presets to high."},
		{"stack replacing a stack", config.VariantStack{"deep", "high"}, config.VariantStack{"high", "deep"}, "Switched Small from the deep + high presets to high + deep."},
		{"stack back to baseline", config.VariantStack{"deep", "high"}, nil, "Switched Small back to its baseline parameters."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, variantSwitchedText(tt.from, tt.to, "Small"))
		})
	}
}

// TestSwitchVariantAcceptsSeededReasoningLevels pins that a level the
// provider publishes is selectable without the user declaring it. That
// is what lets the variant selector replace the reasoning dialog.
func TestSwitchVariantAcceptsSeededReasoningLevels(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	cfg := coord.cfg.Config()
	providerCfg, ok := cfg.Providers.Get("mock")
	require.True(t, ok)
	for i, m := range providerCfg.Models {
		if m.ID == "small-model" {
			providerCfg.Models[i].CanReason = true
			providerCfg.Models[i].ReasoningLevels = []string{"low", "high"}
		}
	}
	cfg.Providers.Set("mock", providerCfg)

	sessionID := newVariantSession(t, coord)
	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "high"))

	agentCfg, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	model, err := coord.models().buildModel(context.Background(), agentCfg, false)
	require.NoError(t, err)
	require.Equal(t, "high", model.CatwalkCfg.DefaultReasoningEffort)
}

// TestSwitchVariantToTheSameOneIsANoOp pins that re-selecting the
// current preset writes no trail, so repeated cycling past it does not
// litter the transcript.
func TestSwitchVariantToTheSameOneIsANoOp(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	sessionID := newVariantSession(t, coord)

	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))
	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))

	msgs, err := coord.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
}

// TestSwitchVariantToBaselineOutranksSlotVariant pins that an
// explicit baseline pick is a hard opt-out even when the slot itself
// names a default variant: without this, a user could never actually
// reach the model's baseline parameters on such a slot, since the
// empty pick would just keep resolving to the slot's own preset.
func TestSwitchVariantToBaselineOutranksSlotVariant(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	setChoreSlotVariant(t, coord, "deep")
	sessionID := newVariantSession(t, coord)

	baseline := coord.cfg.Config().GetModelForSlot(config.SlotChore).DefaultMaxTokens

	// Before any explicit pick, the slot's own variant already
	// applies.
	agentCfg, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	model, err := coord.models().buildModel(context.Background(), agentCfg, false)
	require.NoError(t, err)
	require.Equal(t, int64(32000), model.CatwalkCfg.DefaultMaxTokens,
		"the slot's default variant must apply before any pick")

	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, ""))

	agentCfg, err = coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	model, err = coord.models().buildModel(context.Background(), agentCfg, false)
	require.NoError(t, err)
	require.Equal(t, baseline, model.CatwalkCfg.DefaultMaxTokens,
		"an explicit baseline pick must not fall back to the slot's variant")
}

func TestVariantEditReplacesUnavailableSessionModel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	coord := newVariantTestCoordinator(t)
	id := newVariantSession(t, coord)
	stale := config.ModelSelection{Provider: "mock", Model: "removed"}
	require.NoError(t, coord.sessions.UpdateActiveAgent(ctx, id, config.ActiveAgentState{Agent: config.AgentCoder, SessionModel: stale}))
	require.NoError(t, coord.SwitchVariant(ctx, id, "deep"))
	coord.active.forget(id)
	active, model, err := coord.ActiveAgent(ctx, id)
	require.NoError(t, err)
	require.Equal(t, config.ModelSelection{Variant: variantPick("deep")}, active.SessionModel)
	require.Equal(t, "small-model", model.ModelCfg.Model)
	require.Equal(t, int64(32000), model.CatwalkCfg.DefaultMaxTokens)
}

func TestStaleInheritedVariantDoesNotBlockThinkingEdit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	coord := newVariantTestCoordinator(t)
	parent, child := exploreChild(t, coord)
	asBranch(t, coord, child)
	_, err := coord.EditActiveAgent(ctx, child, config.ActiveAgentEdit{Inherit: true, Variant: variantPick("deep")})
	require.NoError(t, err)
	_, err = coord.EditActiveAgent(ctx, parent, switchModelEdit("large-model"))
	require.NoError(t, err)
	before, _, err := coord.ActiveAgent(ctx, child)
	require.NoError(t, err)
	require.Equal(t, "large-model", before.Model.Model)
	after, err := coord.EditActiveAgent(ctx, child, config.ActiveAgentEdit{ToggleThink: true})
	require.NoError(t, err)
	require.Equal(t, !before.Think, after.Think)
	require.Equal(t, before.SessionModel, after.SessionModel)
	require.ErrorIs(t, coord.SwitchVariant(ctx, child, "unknown"), ErrVariantNotAvailable)
}

func switchModelEdit(model string) config.ActiveAgentEdit {
	return config.ActiveAgentEdit{
		Model: &config.SelectedModel{Provider: "mock", Model: model},
	}
}

func TestSelectingFallbackReplacesUnavailableSessionPick(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newVariantTestCoordinator(t)
	id := newVariantSession(t, c)
	_, err := c.EditActiveAgent(ctx, id, switchModelEdit("large-model"))
	require.NoError(t, err)
	cfg := c.cfg.Config()
	original, ok := cfg.Providers.Get("mock")
	require.True(t, ok)
	limited := original
	limited.Models = nil
	for _, model := range original.Models {
		if model.ID != "large-model" {
			limited.Models = append(limited.Models, model)
		}
	}
	cfg.Providers.Set("mock", limited)
	fallback, err := c.activeAgentFor(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "small-model", fallback.Model.Model)
	_, err = c.EditActiveAgent(ctx, id, switchModelEdit("small-model"))
	require.NoError(t, err)
	cfg.Providers.Set("mock", original)
	c.active.forget(id)
	active, err := c.activeAgentFor(ctx, id)
	require.NoError(t, err)
	require.Equal(t, config.ModelSelection{Provider: "mock", Model: "small-model"}, active.SessionModel)
	require.Equal(t, "small-model", active.Model.Model)
}

func TestSameModelEditAppliesEmbeddedPreset(t *testing.T) {
	t.Parallel()
	for name, target := range map[string]string{"session": "", "tree": config.AgentCoder} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newVariantTestCoordinator(t)
			id := newVariantSession(t, c)
			edit := switchModelEdit("small-model")
			edit.ForAgent = target
			if target != "" {
				_, err := c.EditActiveAgent(t.Context(), id, edit)
				require.NoError(t, err)
			}
			edit.Model.Variant = config.VariantStack{"deep"}
			active, err := c.EditActiveAgent(t.Context(), id, edit)
			require.NoError(t, err)
			require.Equal(t, *edit.Model, active.Model)
			edit.Model.Variant = nil
			_, err = c.EditActiveAgent(t.Context(), id, edit)
			require.NoError(t, err)
			c.active.forget(id)
			active, err = c.activeAgentFor(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, config.VariantStack{"deep"}, active.Model.Variant)
			edit.Model.Variant = config.VariantStack{"missing"}
			_, err = c.EditActiveAgent(t.Context(), id, edit)
			require.ErrorIs(t, err, config.ErrAgentOverrideUnknownVariant)
		})
	}
}

func TestModelSwitchStoresTheNewModelsEmbeddedPreset(t *testing.T) {
	t.Parallel()

	coord := newVariantTestCoordinator(t)
	id := newVariantSession(t, coord)
	pickModelFor(t, coord, id, config.AgentCoder, "large-model")

	edit := switchModelEdit("small-model")
	edit.Model.Variant = config.VariantStack{"deep"}
	active, err := coord.EditActiveAgent(t.Context(), id, edit)
	require.NoError(t, err)
	require.Equal(t, *edit.Model, active.Model)

	want := config.ModelSelection{Provider: "mock", Model: "small-model", Variant: variantPick("deep")}
	edit.Model.Variant[0] = "changed-after-edit"
	cached, err := coord.activeAgentFor(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, want, cached.SessionModel)

	stored, err := coord.sessions.Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, want, stored.ActiveAgent.SessionModel)
}

// TestModelSwitchDropsStaleVariantPick pins the fix for the model
// switcher's worst failure mode: an explicit variant pick belongs to
// the model it was made on, not to the agent, so moving to a model
// that never offered it must not fail the switch or keep chasing a
// preset that no longer applies to anything.
func TestModelSwitchDropsStaleVariantPick(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	sessionID := newVariantSession(t, coord)

	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))

	// "large-model" never declared a "deep" preset. Before the fix this
	// edit failed validation outright, blocking the switch entirely.
	_, err := coord.EditActiveAgent(t.Context(), sessionID, switchModelEdit("large-model"))
	require.NoError(t, err,
		"a model switch must not fail merely because the old model's pick does not exist on the new one")

	sess, err := coord.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)
	pick := sess.ActiveAgent.SessionModel
	require.Equal(t, "large-model", pick.Model)
	require.Nil(t, pick.Variant,
		"a model switch must drop the stale pick rather than persist it")

	agentCfg, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	require.Empty(t, agentCfg.Model.Variant,
		"without a new preset, a model switch must select the baseline")
}

// TestModelSwitchDropsStaleVariantPickEvenWhenNameCoincides pins that
// the drop is unconditional: even when the new model happens to define
// a preset under the same name, a pick made for a different model must
// never carry over onto it without the user choosing it again.
func TestModelSwitchDropsStaleVariantPickEvenWhenNameCoincides(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	sessionID := newVariantSession(t, coord)

	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))

	cfg := coord.cfg.Config()
	slot, ok := cfg.ModelForSlot(config.SlotMain)
	require.True(t, ok)
	providerCfg, ok := cfg.Providers.Get(slot.Provider)
	require.True(t, ok)
	for i, m := range providerCfg.Models {
		if m.ID == "large-model" {
			providerCfg.Models[i].Variants = map[string]config.SelectedModelOverride{
				"deep": {MaxTokens: ptrTo(int64(9999))},
			}
		}
	}
	cfg.Providers.Set(slot.Provider, providerCfg)

	_, err := coord.EditActiveAgent(t.Context(), sessionID, switchModelEdit("large-model"))
	require.NoError(t, err)

	agentCfg, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	require.Empty(t, agentCfg.Model.Variant,
		"a same-named preset on the new model must not be silently inherited from the old pick")
}

func TestModelSwitchDropsTheAgentsConfiguredVariant(t *testing.T) {
	coord := newVariantTestCoordinator(t)
	setCoderVariant(t, coord, "high")
	sessionID := newVariantSession(t, coord)

	require.NoError(t, coord.SwitchVariant(t.Context(), sessionID, "deep"))

	// NOTE: Make a leaked "high" preset observable on the target model.
	cfg := coord.cfg.Config()
	slot, ok := cfg.ModelForSlot(config.SlotMain)
	require.True(t, ok)
	providerCfg, ok := cfg.Providers.Get(slot.Provider)
	require.True(t, ok)
	for i, m := range providerCfg.Models {
		if m.ID == "large-model" {
			providerCfg.Models[i].Variants = map[string]config.SelectedModelOverride{
				"high": {MaxTokens: ptrTo(int64(9999))},
			}
		}
	}
	cfg.Providers.Set(slot.Provider, providerCfg)

	_, err := coord.EditActiveAgent(t.Context(), sessionID, switchModelEdit("large-model"))
	require.NoError(t, err)

	agentCfg, err := coord.activeAgentFor(t.Context(), sessionID)
	require.NoError(t, err)
	require.Empty(t, agentCfg.Model.Variant, "the agent's configured preset belongs to its original model")
	model, err := coord.models().buildModel(t.Context(), agentCfg, false)
	require.NoError(t, err)
	require.Empty(t, model.Variants)
	require.Equal(t, cfg.GetModelForSlot(config.SlotMain).DefaultMaxTokens, model.CatwalkCfg.DefaultMaxTokens)
}
