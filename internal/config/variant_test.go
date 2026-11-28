package config

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"
)

// TestVariantOverridesOnlyTheKeysItNames pins the shallow-merge rule
// that makes variants worth having: a preset states its differences,
// not a whole model config. If unnamed keys did not survive, every
// variant would have to restate the baseline and the N+M saving over
// separate model configs would vanish.
func TestVariantOverridesOnlyTheKeysItNames(t *testing.T) {
	t.Parallel()

	base := ProviderModel{
		Model: catwalk.Model{
			ID:                     "claude-opus-4",
			DefaultReasoningEffort: "medium",
			DefaultMaxTokens:       8000,
			Options: catwalk.ModelOptions{
				Temperature:     new(0.7),
				TopP:            new(0.9),
				ProviderOptions: map[string]any{"beta": "on", "cache": "yes"},
			},
		},
		Think: true,
		Variants: map[string]SelectedModelOverride{
			"deep": {
				ReasoningEffort: new("high"),
				MaxTokens:       new(int64(32000)),
				ProviderOptions: map[string]any{"beta": "off"},
			},
		},
	}

	got, applied := base.WithVariants(VariantStack{"deep"})
	require.Equal(t, VariantStack{"deep"}, applied)

	// Named keys are overridden.
	require.Equal(t, "high", got.DefaultReasoningEffort)
	require.Equal(t, int64(32000), got.DefaultMaxTokens)
	require.Equal(t, "off", got.Options.ProviderOptions["beta"])

	// Unnamed keys survive from the baseline.
	require.True(t, got.Think, "think was not named by the variant")
	require.Equal(t, new(0.7), got.Options.Temperature)
	require.Equal(t, new(0.9), got.Options.TopP)
	require.Equal(t, "yes", got.Options.ProviderOptions["cache"],
		"provider options merge per key, they do not replace the map")

	// The identity is not a variant's to change.
	require.Equal(t, "claude-opus-4", got.ID)

	// The baseline itself is untouched, so the next turn resolves clean.
	require.Equal(t, "medium", base.DefaultReasoningEffort)
	require.Equal(t, int64(8000), base.DefaultMaxTokens)
	require.Equal(t, "on", base.Options.ProviderOptions["beta"])
}

// TestVariantCanTurnOffWhatTheBaselineTurnedOn pins why the override
// fields are pointers: a "quick" preset over a thinking baseline has to
// be able to say false, which an unset bool cannot express.
func TestVariantCanTurnOffWhatTheBaselineTurnedOn(t *testing.T) {
	t.Parallel()

	base := ProviderModel{
		Model: catwalk.Model{DefaultMaxTokens: 8000},
		Think: true,
		Variants: map[string]SelectedModelOverride{
			"quick": {Think: new(false)},
		},
	}

	got, applied := base.WithVariants(VariantStack{"quick"})
	require.Equal(t, VariantStack{"quick"}, applied)
	require.False(t, got.Think)
	require.Equal(t, int64(8000), got.DefaultMaxTokens, "max tokens was not named")
}

// TestUnknownVariantDegradesToTheBaseline pins the loose half of
// "strict on switch, loose at resolve": a variant that a provider
// dropped from its catalog mid-session must not brick the turn.
func TestUnknownVariantDegradesToTheBaseline(t *testing.T) {
	t.Parallel()

	base := ProviderModel{Model: catwalk.Model{DefaultReasoningEffort: "medium"}}

	for _, stack := range []VariantStack{nil, {"nonexistent"}} {
		got, applied := base.WithVariants(stack)
		require.Empty(t, applied, "no overlay applies for %v", stack)
		require.Equal(t, base, got)
	}
}

// TestReasoningLevelsSeedVariants pins the abstraction the provider
// catalog buys us: the user picks "high", not reasoning_effort=high.
func TestReasoningLevelsSeedVariants(t *testing.T) {
	t.Parallel()

	base := ProviderModel{
		Model: catwalk.Model{
			ID:                     "claude-opus-4",
			CanReason:              true,
			ReasoningLevels:        []string{"low", "medium", "high"},
			DefaultReasoningEffort: "medium",
		},
		Think: true,
	}

	got, applied := base.WithVariants(VariantStack{"high"})
	require.Equal(t, VariantStack{"high"}, applied)
	require.Equal(t, "high", got.DefaultReasoningEffort)
	require.True(t, got.Think, "seeding touches reasoning effort only")

	require.Equal(t, []string{"low", "medium", "high"}, base.VariantNames())
}

// TestUserVariantShadowsASeededLevel pins precedence. A user who names
// a variant after a reasoning level meant to redefine that level, not
// to add a second entry under the same name.
func TestUserVariantShadowsASeededLevel(t *testing.T) {
	t.Parallel()

	base := ProviderModel{
		Model: catwalk.Model{ReasoningLevels: []string{"low", "high"}},
		Variants: map[string]SelectedModelOverride{
			"high":  {ReasoningEffort: new("high"), MaxTokens: new(int64(64000))},
			"cheap": {MaxTokens: new(int64(1000))},
		},
	}

	got, applied := base.WithVariants(VariantStack{"high"})
	require.Equal(t, VariantStack{"high"}, applied)
	require.Equal(t, int64(64000), got.DefaultMaxTokens,
		"the user definition won, not the seeded one")

	require.Equal(t, []string{"low", "high", "cheap"}, base.VariantNames(),
		"a shadowed level keeps its catalog position and is listed once")
}
