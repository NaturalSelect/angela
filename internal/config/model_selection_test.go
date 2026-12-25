package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestModelSelectionSources(t *testing.T) {
	t.Parallel()
	for _, invalid := range []ModelSelection{
		{Provider: "p"},
		{Model: "m"},
		{Slot: "fast", Inherited: true},
		{Provider: "p", Model: "m", Inherited: true},
		{Provider: "p", Model: "m", Slot: "fast"},
	} {
		require.Error(t, invalid.validate())
	}

	cfg := Config{Slots: map[SlotName]SlotDefinition{
		"fast": {Provider: "p", Model: "m", Variant: variantPick("default")},
	}}
	for _, tt := range []struct {
		wire  string
		label string
		want  SelectedModel
	}{
		{`{"slot":"fast"}`, "fast", SelectedModel{Provider: "p", Model: "m", Variant: VariantStack{"default"}}},
		{`{"slot":"fast","variant":""}`, "fast", SelectedModel{Provider: "p", Model: "m"}},
		{`{"slot":"fast","variant":[]}`, "fast", SelectedModel{Provider: "p", Model: "m"}},
		{`{"provider":"p","model":"direct","variant":["a","b"]}`, "p/direct", SelectedModel{Provider: "p", Model: "direct", Variant: VariantStack{"a", "b"}}},
		{`{"inherited":true}`, "inherited", SelectedModel{}},
		{`{"slot":"missing"}`, "missing", SelectedModel{}},
		{`{"variant":"fast"}`, "main", SelectedModel{}},
		{`{}`, "main", SelectedModel{}},
	} {
		t.Run(tt.wire, func(t *testing.T) {
			t.Parallel()
			var s ModelSelection
			require.NoError(t, json.Unmarshal([]byte(tt.wire), &s))
			require.NoError(t, s.validate())
			require.Equal(t, tt.label, s.String())
			got, ok := cfg.ModelForSelection(s)
			require.Equal(t, !tt.want.IsZero(), ok)
			require.Equal(t, tt.want, got)

			encoded, err := json.Marshal(s)
			require.NoError(t, err)
			var fromJSON, fromYAML ModelSelection
			require.NoError(t, json.Unmarshal(encoded, &fromJSON))
			require.Equal(t, s, fromJSON)
			encoded, err = yaml.Marshal(s)
			require.NoError(t, err)
			require.NoError(t, yaml.Unmarshal(encoded, &fromYAML))
			require.Equal(t, s, fromYAML)
		})
	}
}

func TestModelSelectionConfigLayers(t *testing.T) {
	t.Parallel()
	base := []byte(`{"agents":{
		"scout":{"model":{"slot":"main","variant":"old"},"description":"keep"},
		"worker":{"model":{"provider":"p","model":"m","variant":"old"}},
		"a.b":{"model":{"inherited":true,"variant":["a","b"]}},
		"helper":{"model":{"slot":"main","variant":"keep"}}
	}}`)
	workspace := []byte(`{"agents":{
		"scout":{"model":{"provider":"p","model":"m"}},
		"worker":{"model":{"slot":"chore"}},
		"a.b":{"model":{"variant":["x","y"]}},
		"helper":{"model":null}
	}}`)
	global, err := loadFromBytes([][]byte{base})
	require.NoError(t, err)
	for _, lower := range [][]byte{base, mustMarshalConfig(global)} {
		cfg, err := loadFromBytes([][]byte{lower, workspace})
		require.NoError(t, err)
		require.Equal(t, "keep", cfg.AgentConfigs["scout"].Description)
		require.Equal(t, ModelSelection{Provider: "p", Model: "m"}, cfg.AgentConfigs["scout"].Model)
		require.Equal(t, ModelSelection{Slot: SlotChore}, cfg.AgentConfigs["worker"].Model)
		require.Equal(t, ModelSelection{Inherited: true, Variant: variantPick("x", "y")}, cfg.AgentConfigs["a.b"].Model)
		require.Equal(t, global.AgentConfigs["helper"].Model, cfg.AgentConfigs["helper"].Model)
	}
}

func TestModelSelectionRejectsUnknownAndRetiredFields(t *testing.T) {
	t.Parallel()
	_, err := loadFromBytes([][]byte{[]byte(`{"agents":{"scout":{"model":{"slto":"main"}}}}`)})
	require.ErrorContains(t, err, `agent "scout": invalid model`)
	cfg, err := loadFromBytes([][]byte{[]byte(`{"agents":{
		"old":{"slot":"chore","description":"ignored"},
		"mixed":{"variant":"old","model":{"slot":"main"}},
		"new":{"model":{"slot":"chore"}}
	}}`)})
	require.NoError(t, err)
	require.NotContains(t, cfg.AgentConfigs, "old")
	require.NotContains(t, cfg.AgentConfigs, "mixed")
	require.Equal(t, SlotChore, cfg.AgentConfigs["new"].Model.Slot)
}

func TestModelSelectionMarkdownAndConfig(t *testing.T) {
	t.Parallel()
	cfg := newAgentTestConfig(t, map[string]string{
		"explore": "---\nmodel: {provider: p, model: m, variant: old}\n---\n",
		"compact": "---\nmodel: {variant: high}\n---\n",
	})
	cfg.AgentConfigs = map[string]Agent{
		AgentExplore: {Model: ModelSelection{Variant: variantPick()}},
		AgentCompact: {Model: ModelSelection{Slot: SlotMain}},
	}
	agents := cfg.ResolveAgents()
	require.Equal(t, ModelSelection{Provider: "p", Model: "m", Variant: variantPick()}, agents[AgentExplore].Model)
	require.Equal(t, ModelSelection{Slot: SlotMain}, agents[AgentCompact].Model)
}

func TestModelSelectionDirectAndInherited(t *testing.T) {
	t.Parallel()
	cfg := activeTestConfig()
	cfg.Agents[AgentCoder] = Agent{ID: AgentCoder, Model: ModelSelection{Provider: "openai", Model: "gpt-mini", Variant: variantPick("low")}}
	cfg.Agents[AgentCompact] = Agent{ID: AgentCompact, Model: ModelSelection{Inherited: true}}
	cfg.Agents[AgentTitle] = Agent{ID: AgentTitle, Model: ModelSelection{Provider: "p", Model: "direct"}}
	parent, ok := cfg.InstantiateAgent(AgentCoder)
	require.True(t, ok)
	inherited, ok := cfg.InstantiateAgent(AgentCompact)
	require.True(t, ok)
	require.Equal(t, SelectedModel{Provider: "openai", Model: "gpt-mini", Variant: VariantStack{"low"}}, inherited.Model)
	for _, host := range []ActiveAgent{{}, parent} {
		title, ok := cfg.InstantiateUnder(AgentTitle, host)
		require.True(t, ok)
		require.Equal(t, SelectedModel{Provider: "p", Model: "direct"}, title.Model)
	}
}

func TestModelSelectionSlotPicksFollowReload(t *testing.T) {
	t.Parallel()
	cfg := activeTestConfig()
	state := ActiveAgentState{Agent: "coder", AgentPicks: map[string]ModelSelection{"coder": {Slot: "fast"}}, SessionModel: ModelSelection{Variant: variantPick("custom")}}
	active, ok := cfg.Restore(state)
	require.True(t, ok)
	require.Equal(t, SelectedModel{Provider: "groq", Model: "llama", Variant: VariantStack{"custom"}}, active.Model)
	cfg.Slots["fast"] = SlotDefinition{Alias: SlotChore}
	reloaded, ok := cfg.Restore(active.State())
	require.True(t, ok)
	require.Equal(t, SelectedModel{Provider: "openai", Model: "gpt-mini", Variant: VariantStack{"custom"}}, reloaded.Model)
	require.Equal(t, state, reloaded.State())
}

func TestModelSelectionReplacesSourceAndItsPresets(t *testing.T) {
	t.Parallel()
	base := ModelSelection{Slot: SlotChore, Variant: variantPick("a", "b")}
	for _, next := range []ModelSelection{
		{Slot: SlotChore}, {Provider: "p", Model: "m"}, {Inherited: true},
	} {
		require.Equal(t, next, base.overlaidBy(next))
	}
	require.Equal(t, base, base.overlaidBy(ModelSelection{}))
	require.Equal(t, ModelSelection{Slot: SlotChore, Variant: variantPick()}, base.overlaidBy(ModelSelection{Variant: variantPick()}))
}
