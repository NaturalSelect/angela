package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLoadFromBytesReplacesVariantAcrossLayers pins that a layer's
// variant stack replaces the one below it whole. The generic merge
// concatenates arrays and fails when one layer writes a string and
// another an array, and either would make a layered config unloadable
// or run a stack nobody wrote.
func TestLoadFromBytesReplacesVariantAcrossLayers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		layers []string
		agent  VariantStack
		slot   VariantStack
	}{
		{
			name: "string below array",
			layers: []string{
				`{"agents":{"scout":{"model":{"variant":"high"}}},"slots":{"main":{"variant":"high"}}}`,
				`{"agents":{"scout":{"model":{"variant":["deep","fast"]}}},"slots":{"main":{"variant":["deep","fast"]}}}`,
			},
			agent: VariantStack{"deep", "fast"},
			slot:  VariantStack{"deep", "fast"},
		},
		{
			name: "array below string",
			layers: []string{
				`{"agents":{"scout":{"model":{"variant":["deep","fast"]}}},"slots":{"main":{"variant":["deep","fast"]}}}`,
				`{"agents":{"scout":{"model":{"variant":"high"}}},"slots":{"main":{"variant":"high"}}}`,
			},
			agent: VariantStack{"high"},
			slot:  VariantStack{"high"},
		},
		{
			name: "two arrays do not concatenate",
			layers: []string{
				`{"agents":{"scout":{"model":{"variant":["a","b"]}}},"slots":{"main":{"variant":["a","b"]}}}`,
				`{"agents":{"scout":{"model":{"variant":["c"]}}},"slots":{"main":{"variant":["c","d"]}}}`,
			},
			agent: VariantStack{"c"},
			slot:  VariantStack{"c", "d"},
		},
		{
			name: "a layer that says nothing keeps the one below",
			layers: []string{
				`{"agents":{"scout":{"model":{"variant":["a","b"]}}},"slots":{"main":{"variant":["a","b"]}}}`,
				`{"agents":{"scout":{"description":"x"}},"slots":{"main":{"model":"m"}}}`,
			},
			agent: VariantStack{"a", "b"},
			slot:  VariantStack{"a", "b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			layers := make([][]byte, len(tt.layers))
			for i, layer := range tt.layers {
				layers[i] = []byte(layer)
			}

			cfg, err := loadFromBytes(layers)
			require.NoError(t, err)
			require.Equal(t, &tt.agent, cfg.AgentConfigs["scout"].Model.Variant)
			require.Equal(t, &tt.slot, cfg.Slots[SlotMain].Variant)
		})
	}
}

func TestLoadFromBytesKeepsOtherSlotFieldsWhenStrippingVariant(t *testing.T) {
	t.Parallel()

	cfg, err := loadFromBytes([][]byte{
		[]byte(`{"slots":{"main":{"provider":"p","model":"m","variant":"high"}}}`),
		[]byte(`{"slots":{"main":{"variant":["a","b"]}}}`),
	})
	require.NoError(t, err)
	require.Equal(t, SlotDefinition{Provider: "p", Model: "m", Variant: variantPick("a", "b")}, cfg.Slots[SlotMain])
}

func TestLoadFromBytesReadsAVariantStackFromASingleLayer(t *testing.T) {
	t.Parallel()

	cfg, err := loadFromBytes([][]byte{
		[]byte(`{"agents":{"a.b":{"model":{"variant":["x","y"]}}},"slots":{"chore":{"variant":"z"}}}`),
	})
	require.NoError(t, err)
	require.Equal(t, variantPick("x", "y"), cfg.AgentConfigs["a.b"].Model.Variant, "an agent ID with a dot addresses its own key")
	require.Equal(t, variantPick("z"), cfg.Slots[SlotChore].Variant)
}

func TestLoadFromBytesRejectsAMalformedVariant(t *testing.T) {
	t.Parallel()

	_, err := loadFromBytes([][]byte{
		[]byte(`{"agents":{"scout":{"model":{"variant":{"not":"valid"}}}}}`),
	})
	require.ErrorContains(t, err, "variant")

	_, err = loadFromBytes([][]byte{
		[]byte(`{"slots":{"main":{"variant":3}}}`),
	})
	require.ErrorContains(t, err, "variant")
}
