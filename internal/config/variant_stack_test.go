package config

import (
	"encoding/json"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestVariantStackJSONRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		wire  string
		stack VariantStack
		again string
	}{
		{name: "empty string", wire: `""`, stack: nil, again: `""`},
		{name: "single name", wire: `"a"`, stack: VariantStack{"a"}, again: `"a"`},
		{name: "array", wire: `["a","b"]`, stack: VariantStack{"a", "b"}, again: `["a","b"]`},
		{name: "array of one writes a string", wire: `["a"]`, stack: VariantStack{"a"}, again: `"a"`},
		{name: "null", wire: `null`, stack: nil, again: `""`},
		{name: "repeat keeps the last place", wire: `["a","b","a"]`, stack: VariantStack{"b", "a"}, again: `["b","a"]`},
		{name: "empty names dropped", wire: `["a","","b"]`, stack: VariantStack{"a", "b"}, again: `["a","b"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got VariantStack
			require.NoError(t, json.Unmarshal([]byte(tt.wire), &got))
			require.Equal(t, tt.stack, got)

			out, err := json.Marshal(got)
			require.NoError(t, err)
			require.JSONEq(t, tt.again, string(out))
		})
	}
}

func TestVariantStackRejectsOtherJSONShapes(t *testing.T) {
	t.Parallel()

	for _, wire := range []string{`1`, `{"a":1}`, `[1]`, `true`} {
		var got VariantStack
		require.Error(t, json.Unmarshal([]byte(wire), &got), wire)
	}
}

func TestVariantStackYAMLRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		wire  string
		stack VariantStack
	}{
		{name: "empty string", wire: `variant: ""`, stack: nil},
		{name: "single name", wire: `variant: a`, stack: VariantStack{"a"}},
		{name: "array", wire: "variant:\n  - a\n  - b", stack: VariantStack{"a", "b"}},
		{name: "repeat keeps the last place", wire: "variant: [a, b, a]", stack: VariantStack{"b", "a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got struct {
				Variant VariantStack `yaml:"variant"`
			}
			require.NoError(t, yaml.Unmarshal([]byte(tt.wire), &got))
			require.Equal(t, tt.stack, got.Variant)

			out, err := yaml.Marshal(got)
			require.NoError(t, err)
			var again struct {
				Variant VariantStack `yaml:"variant"`
			}
			require.NoError(t, yaml.Unmarshal(out, &again))
			require.Equal(t, tt.stack, again.Variant)
		})
	}
}

// TestVariantStackPointerKeepsTheDifferenceBetweenNoPickAndBaseline pins
// the contract the session layer relies on: nil means never picked and
// a pointer to an empty stack means the user backed out to the baseline.
func TestVariantStackPointerKeepsTheDifferenceBetweenNoPickAndBaseline(t *testing.T) {
	t.Parallel()

	type holder struct {
		Variant *VariantStack `json:"variant,omitempty"`
	}

	var absent holder
	require.NoError(t, json.Unmarshal([]byte(`{}`), &absent))
	require.Nil(t, absent.Variant)

	var baseline holder
	require.NoError(t, json.Unmarshal([]byte(`{"variant":""}`), &baseline))
	require.NotNil(t, baseline.Variant)
	require.Empty(t, *baseline.Variant)

	out, err := json.Marshal(baseline)
	require.NoError(t, err)
	require.JSONEq(t, `{"variant":""}`, string(out))

	out, err = json.Marshal(absent)
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(out))
}

func TestVariantStackCloneSharesNothing(t *testing.T) {
	t.Parallel()

	stack := VariantStack{"a", "b"}
	clone := stack.Clone()
	clone[0] = "z"
	require.Equal(t, VariantStack{"a", "b"}, stack)
	require.Nil(t, VariantStack{}.Clone())
}

func variantPick(names ...string) *VariantStack {
	stack := VariantStack(names)
	return &stack
}

func stackingModel() ProviderModel {
	return ProviderModel{
		Model: catwalk.Model{
			DefaultMaxTokens: 8000,
			ReasoningLevels:  []string{"low", "high"},
		},
		Think: true,
		Variants: map[string]SelectedModelOverride{
			"deep": {Think: new(true), MaxTokens: new(int64(32000))},
			"fast": {Think: new(false), Temperature: new(0.0)},
			"mcp":  {AnthropicBeta: &AnthropicBeta{Enable: []string{"mcp-client"}}},
		},
	}
}

// TestStackedVariantsLetTheLaterOneWin pins the conflict rule: no
// variant is exclusive, the order decides.
func TestStackedVariantsLetTheLaterOneWin(t *testing.T) {
	t.Parallel()

	model := stackingModel()

	got, applied := model.WithVariants(VariantStack{"deep", "fast"})
	require.Equal(t, VariantStack{"deep", "fast"}, applied)
	require.False(t, got.Think, "fast comes later and turns thinking off")
	require.Equal(t, int64(32000), got.DefaultMaxTokens, "deep's other keys survive")
	require.Equal(t, new(0.0), got.Options.Temperature)

	got, _ = model.WithVariants(VariantStack{"fast", "deep"})
	require.True(t, got.Think, "swapping the order swaps the winner")
	require.Equal(t, int64(32000), got.DefaultMaxTokens)
	require.Equal(t, new(0.0), got.Options.Temperature, "fast's other keys survive")

	require.True(t, model.Think, "the baseline is untouched")
	require.Equal(t, int64(8000), model.DefaultMaxTokens)
}

func TestStackedVariantsOverrideContextWindow(t *testing.T) {
	t.Parallel()

	var model ProviderModel
	require.NoError(t, json.Unmarshal([]byte(`{
		"context_window": 200000,
		"max_tokens": 8192,
		"variants": {
			"short": {"context_window": 64000},
			"long": {"context_window": 1000000},
			"unknown": {"context_window": 0},
			"fast": {"think": false}
		}
	}`), &model))

	stack := VariantStack{"short", "long", "fast"}
	got, _ := model.WithVariants(stack)
	require.Equal(t, int64(1000000), got.ContextWindow)
	require.Equal(t, int64(8192), got.DefaultMaxTokens)
	require.Equal(t, int64(200000), model.ContextWindow)

	layers := model.ExplainVariants(stack)
	require.Len(t, layers, 3)
	require.Equal(t, []VariantSetting{
		{Key: VariantKeyContextWindow, Value: "64000", OverriddenBy: "long"},
	}, layers[0].Settings)

	got, _ = model.WithVariants(VariantStack{"unknown"})
	require.Zero(t, got.ContextWindow)
}

func TestStackedVariantsKeepDisjointKeys(t *testing.T) {
	t.Parallel()

	got, applied := stackingModel().WithVariants(VariantStack{"high", "deep", "mcp"})
	require.Equal(t, VariantStack{"high", "deep", "mcp"}, applied)
	require.Equal(t, "high", got.DefaultReasoningEffort)
	require.Equal(t, int64(32000), got.DefaultMaxTokens)
	require.Equal(t, []string{"mcp-client"}, got.AnthropicBeta.GetEnable())
}

func TestStackedVariantsSkipUnknownNames(t *testing.T) {
	t.Parallel()

	got, applied := stackingModel().WithVariants(VariantStack{"ghost", "deep", "gone"})
	require.Equal(t, VariantStack{"deep"}, applied)
	require.Equal(t, int64(32000), got.DefaultMaxTokens)
}

func TestExplainVariantsMarksOverriddenSettings(t *testing.T) {
	t.Parallel()

	layers := stackingModel().ExplainVariants(VariantStack{"deep", "ghost", "fast"})
	require.Len(t, layers, 2, "an unknown name has no layer")

	require.Equal(t, "deep", layers[0].Name)
	require.Equal(t, []VariantSetting{
		{Key: VariantKeyThink, Value: "true", OverriddenBy: "fast"},
		{Key: VariantKeyMaxTokens, Value: "32000"},
	}, layers[0].Settings)

	require.Equal(t, "fast", layers[1].Name)
	require.Equal(t, []VariantSetting{
		{Key: VariantKeyThink, Value: "false"},
		{Key: VariantKeyTemperature, Value: "0"},
	}, layers[1].Settings)
}

func TestExplainVariantsFollowsTheStackOrder(t *testing.T) {
	t.Parallel()

	layers := stackingModel().ExplainVariants(VariantStack{"fast", "deep"})
	require.Equal(t, "deep", layers[0].Settings[0].OverriddenBy, "fast now sits below deep and loses think")
}

func TestDescribeVariantListsEveryKindOfSetting(t *testing.T) {
	t.Parallel()

	model := ProviderModel{
		Variants: map[string]SelectedModelOverride{
			"all": {
				ReasoningEffort:  new("high"),
				TopK:             new(int64(40)),
				ProviderOptions:  map[string]any{"b": 2, "a": "x"},
				AnthropicBeta:    &AnthropicBeta{Enable: []string{"on", "both"}, Disable: []string{"off", "both"}},
				FrequencyPenalty: new(0.5),
			},
		},
	}

	require.Equal(t, []VariantSetting{
		{Key: VariantKeyReasoningEffort, Value: "high"},
		{Key: VariantKeyTopK, Value: "40"},
		{Key: VariantKeyFrequencyPenalty, Value: "0.5"},
		{Key: VariantKeyProviderOptionsPrefix + "a", Value: "x"},
		{Key: VariantKeyProviderOptionsPrefix + "b", Value: "2"},
		{Key: VariantKeyAnthropicBetaPrefix + "on", Value: "+"},
		{Key: VariantKeyAnthropicBetaPrefix + "off", Value: "-"},
		{Key: VariantKeyAnthropicBetaPrefix + "both", Value: "-"},
	}, model.DescribeVariant("all"))
	require.Nil(t, model.DescribeVariant("ghost"))
}
