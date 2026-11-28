package model

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/workspace"
	"github.com/stretchr/testify/require"
)

func variantCycleModel(levels ...string) config.ProviderModel {
	return config.ProviderModel{
		Model: catwalk.Model{ReasoningLevels: levels},
		Variants: map[string]config.SelectedModelOverride{
			"deep": {Think: new(true)},
			"fast": {Think: new(false)},
		},
	}
}

func TestNextVariantStack(t *testing.T) {
	t.Parallel()

	withLevels := variantCycleModel("low", "high")
	noLevels := variantCycleModel()

	tests := []struct {
		name  string
		model config.ProviderModel
		stack config.VariantStack
		want  config.VariantStack
	}{
		{"the first press from the baseline picks the first level", withLevels, nil, config.VariantStack{"low"}},
		{"the next press moves up a level", withLevels, config.VariantStack{"low"}, config.VariantStack{"high"}},
		{"past the last level it clears the level", withLevels, config.VariantStack{"high"}, nil},
		{"other variants survive a level change", withLevels, config.VariantStack{"deep", "low"}, config.VariantStack{"deep", "high"}},
		{"other variants survive clearing the level", withLevels, config.VariantStack{"deep", "high"}, config.VariantStack{"deep"}},
		{"a level is added after the other variants", withLevels, config.VariantStack{"deep"}, config.VariantStack{"deep", "low"}},
		{"the new level moves to the end of the stack", withLevels, config.VariantStack{"low", "deep"}, config.VariantStack{"deep", "high"}},
		{"without levels it steps through single variants", noLevels, nil, config.VariantStack{"deep"}},
		{"without levels the next variant replaces the last", noLevels, config.VariantStack{"deep"}, config.VariantStack{"fast"}},
		{"without levels it wraps to the baseline", noLevels, config.VariantStack{"fast"}, nil},
		{"without levels a combination restarts from the first", noLevels, config.VariantStack{"deep", "fast"}, config.VariantStack{"deep"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := nextVariantStack(tt.model, tt.stack)
			require.Equal(t, tt.want.Normalize(), got.Normalize())
		})
	}
}

// ctrl+e must not throw away the variants the user stacked on purpose.
func TestCycleVariantKeepsTheOtherVariantsOfTheStack(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	m.session = nil
	m.agentActive = workspace.ActiveAgent{
		AgentID:    "coder",
		CatwalkCfg: variantCycleModel("low", "high"),
		Variants:   config.VariantStack{"deep", "high"},
	}
	warmCaches(m, false)

	active := workspace.ActiveAgent{AgentID: "coder"}
	var edits []recordedEdit
	stubAgentEditActive(ws, &active, &edits)

	cmd := m.cycleVariant()
	require.NotNil(t, cmd)
	infoText(t, cmd())

	require.Len(t, edits, 1)
	require.NotNil(t, edits[0].edit.Variant)
	require.Equal(t, config.VariantStack{"deep"}, *edits[0].edit.Variant)
}
