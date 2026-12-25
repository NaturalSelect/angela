package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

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
				SessionModel: ModelSelection{Variant: tt.pick},
			})
			require.NoError(t, err)
			require.JSONEq(t, `{"agent":"reviewer","session_selection":{`+tt.wire+`}}`, string(written))

			var state ActiveAgentState
			require.NoError(t, json.Unmarshal(written, &state))
			require.Equal(t, tt.again, state.SessionModel.Variant)
		})
	}

	t.Run("single preset and explicit baseline", func(t *testing.T) {
		t.Parallel()

		var state ActiveAgentState
		row := `{"agent":"reviewer","session_selection":{"variant":"high"},"agent_selections":{"scout":{"variant":""}}}`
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
	slot.Variant = variantPick("careful", "other")
	cfg.Slots[SlotMain] = slot

	active, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	require.Equal(t, VariantStack{"careful", "other"}, active.Model.Variant)

	agent := cfg.Agents["coder"]
	agent.Model.Variant = variantPick("custom")
	cfg.Agents["coder"] = agent

	active, ok = cfg.InstantiateAgent("coder")
	require.True(t, ok)
	require.Equal(t, VariantStack{"custom"}, active.Model.Variant, "the agent's stack does not add to the slot's")
}

func TestAnExplicitEmptyPickOutranksAnAgentStack(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	agent := cfg.Agents["coder"]
	agent.Model.Variant = variantPick("careful", "custom")
	cfg.Agents["coder"] = agent

	active, ok := cfg.Restore(ActiveAgentState{
		Agent:        "coder",
		SessionModel: ModelSelection{Variant: variantPick()},
	})
	require.True(t, ok)
	require.Empty(t, active.Model.Variant)
	require.Equal(t, variantPick("careful", "custom"), active.Agent.Model.Variant, "the config itself is untouched")
}

func TestASessionStackOutranksTheSlotStack(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	slot := cfg.Slots[SlotMain]
	slot.Variant = variantPick("careful")
	cfg.Slots[SlotMain] = slot

	active, ok := cfg.Restore(ActiveAgentState{
		Agent:        "coder",
		SessionModel: ModelSelection{Variant: variantPick("custom", "careful")},
	})
	require.True(t, ok)
	require.Equal(t, VariantStack{"custom", "careful"}, active.Model.Variant)
}

func TestAnAgentPickIsZeroOnlyWhenItNamesNothing(t *testing.T) {
	t.Parallel()

	require.True(t, ModelSelection{}.IsZero())
	require.False(t, ModelSelection{Variant: variantPick()}.IsZero(), "an empty stack is a pick of the baseline")
	require.False(t, ModelSelection{Provider: "p", Model: "m"}.IsZero())
	require.False(t, ModelSelection{Slot: SlotMain}.IsZero())
	require.False(t, ModelSelection{Inherited: true}.IsZero())
}
