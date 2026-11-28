package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestActiveAgentStateRoundTripsAVariantStack pins that a stack of
// several names survives a restart, that a stack of one still reads as
// the bare string older rows hold, and that a row written before
// stacking existed reads back unchanged.
func TestActiveAgentStateRoundTripsAVariantStack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		pick  *VariantStack
		wire  string
		again *VariantStack
	}{
		{name: "two names", pick: variantPick("a", "b"), wire: `"variant":["a","b"]`, again: variantPick("a", "b")},
		{name: "one name", pick: variantPick("a"), wire: `"variant":"a"`, again: variantPick("a")},
		{name: "explicit baseline", pick: variantPick(), wire: `"variant":""`, again: variantPick()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			written, err := json.Marshal(ActiveAgentState{
				Agent:        "reviewer",
				SessionModel: AgentModelPick{Variant: tt.pick},
			})
			require.NoError(t, err)
			require.JSONEq(t, `{"agent":"reviewer","session_model":{`+tt.wire+`}}`, string(written))

			var state ActiveAgentState
			require.NoError(t, json.Unmarshal(written, &state))
			require.Equal(t, tt.again, state.SessionModel.Variant)
		})
	}

	t.Run("row from before stacking", func(t *testing.T) {
		t.Parallel()

		var state ActiveAgentState
		row := `{"agent":"reviewer","session_model":{"variant":"high"},"agent_picks":{"scout":{"variant":""}}}`
		require.NoError(t, json.Unmarshal([]byte(row), &state))
		require.Equal(t, variantPick("high"), state.SessionModel.Variant)
		require.Equal(t, variantPick(), state.AgentPicks["scout"].Variant)
	})
}

// TestASlotStackIsTheDefaultAndAnAgentStackReplacesItWhole pins the
// layer rule: layers replace each other and never concatenate.
func TestASlotStackIsTheDefaultAndAnAgentStackReplacesItWhole(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	slot := cfg.Slots[SlotMain]
	slot.Variant = VariantStack{"careful", "other"}
	cfg.Slots[SlotMain] = slot

	active, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	require.Equal(t, VariantStack{"careful", "other"}, active.EffectiveVariants())

	agent := cfg.Agents["coder"]
	agent.Variant = VariantStack{"custom"}
	cfg.Agents["coder"] = agent

	active, ok = cfg.InstantiateAgent("coder")
	require.True(t, ok)
	require.Equal(t, VariantStack{"custom"}, active.EffectiveVariants(), "the agent's stack does not add to the slot's")
}

func TestAnExplicitEmptyPickOutranksAnAgentStack(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	agent := cfg.Agents["coder"]
	agent.Variant = VariantStack{"careful", "custom"}
	cfg.Agents["coder"] = agent

	active, ok := cfg.Restore(ActiveAgentState{
		Agent:        "coder",
		SessionModel: AgentModelPick{Variant: variantPick()},
	})
	require.True(t, ok)
	require.Empty(t, active.EffectiveVariants())
	require.Equal(t, VariantStack{"careful", "custom"}, active.Agent.Variant, "the config itself is untouched")
}

func TestASessionStackOutranksTheSlotStack(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	slot := cfg.Slots[SlotMain]
	slot.Variant = VariantStack{"careful"}
	cfg.Slots[SlotMain] = slot

	active, ok := cfg.Restore(ActiveAgentState{
		Agent:        "coder",
		SessionModel: AgentModelPick{Variant: variantPick("custom", "careful")},
	})
	require.True(t, ok)
	require.Equal(t, VariantStack{"custom", "careful"}, active.EffectiveVariants())
}

func TestAnAgentPickIsZeroOnlyWhenItNamesNothing(t *testing.T) {
	t.Parallel()

	require.True(t, AgentModelPick{}.IsZero())
	require.False(t, AgentModelPick{Variant: variantPick()}.IsZero(), "an empty stack is a pick of the baseline")
	require.False(t, AgentModelPick{Model: SelectedModel{Provider: "p", Model: "m"}}.IsZero())
	require.False(t, AgentModelPick{Model: SelectedModel{Variant: VariantStack{"a"}}}.IsZero())
}
