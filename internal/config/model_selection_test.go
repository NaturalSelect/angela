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
		{Provider: "p", Model: "m"},
		{Slot: "fast", Inherited: true},
		{Provider: "p", Model: "m", Inherited: true},
		{Provider: "p", Model: "m", Slot: "fast"},
	} {
		require.Error(t, ValidateAgent("scout", Agent{Model: invalid}))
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
		{`{"slot":"fast","inherited":false}`, "fast", SelectedModel{Provider: "p", Model: "m", Variant: VariantStack{"default"}}},
		{`{"slot":"fast","variant":""}`, "fast", SelectedModel{Provider: "p", Model: "m"}},
		{`{"slot":"fast","variant":[]}`, "fast", SelectedModel{Provider: "p", Model: "m"}},
		{`{"slot":"fast","variant":["a","b"]}`, "fast", SelectedModel{Provider: "p", Model: "m", Variant: VariantStack{"a", "b"}}},
		{`{"inherited":true}`, "inherited", SelectedModel{}},
		{`{"slot":"","inherited":true}`, "inherited", SelectedModel{}},
		{`{"slot":""}`, "main", SelectedModel{}},
		{`{"inherited":false}`, "main", SelectedModel{}},
		{`{"slot":"missing"}`, "missing", SelectedModel{}},
		{`{"variant":"fast"}`, "main", SelectedModel{}},
		{`{}`, "main", SelectedModel{}},
	} {
		t.Run(tt.wire, func(t *testing.T) {
			t.Parallel()
			var s ModelSelection
			require.NoError(t, json.Unmarshal([]byte(tt.wire), &s))
			require.NoError(t, ValidateAgent("scout", Agent{Model: s}))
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

func TestAgentConfigRejectsInlineModelsInEveryLayer(t *testing.T) {
	t.Parallel()
	slot := []byte(`{"agents":{"scout":{"model":{"slot":"chore"}}}}`)
	for _, source := range []string{
		`{"provider":"p","model":"m"}`, `{"provider":"p"}`, `{"model":"m"}`,
		`{"slot":"main","model":"m"}`, `{"inherited":true,"provider":"p"}`,
		`{"slot":"main","provider":""}`, `{"model":null}`, `{"Provider":"p","Model":"m"}`,
	} {
		inline := []byte(`{"agents":{"scout":{"model":` + source + `}}}`)
		for _, layers := range [][][]byte{{inline, slot}, {slot, inline}} {
			_, err := loadFromBytes(layers)
			require.ErrorContains(t, err, `agent "scout"`, source)
			require.ErrorContains(t, err, "model.slot", source)
		}
	}
}

func TestModelSelectionConfigLayers(t *testing.T) {
	t.Parallel()
	base := []byte(`{"agents":{
		"scout":{"model":{"slot":"main","variant":"old"},"description":"keep"},
		"worker":{"model":{"inherited":true,"variant":"old"}},
		"a.b":{"model":{"inherited":true,"variant":["a","b"]}},
		"helper":{"model":{"slot":"main","variant":"keep"}},
		"reviewer":{"model":{"slot":"chore","variant":"old"}}
	}}`)
	workspace := []byte(`{"agents":{
		"scout":{"model":{"inherited":true}},
		"worker":{"model":{"slot":"chore"}},
		"a.b":{"model":{"variant":["x","y"]}},
		"helper":{"model":null},
		"reviewer":{"model":{"slot":"","inherited":false,"variant":"new"}}
	}}`)
	global, err := loadFromBytes([][]byte{base})
	require.NoError(t, err)
	for _, lower := range [][]byte{base, mustMarshalConfig(global)} {
		cfg, err := loadFromBytes([][]byte{lower, workspace})
		require.NoError(t, err)
		require.Equal(t, "keep", cfg.AgentConfigs["scout"].Description)
		require.Equal(t, ModelSelection{Inherited: true}, cfg.AgentConfigs["scout"].Model)
		require.Equal(t, ModelSelection{Slot: SlotChore}, cfg.AgentConfigs["worker"].Model)
		require.Equal(t, ModelSelection{Inherited: true, Variant: variantPick("x", "y")}, cfg.AgentConfigs["a.b"].Model)
		require.Equal(t, global.AgentConfigs["helper"].Model, cfg.AgentConfigs["helper"].Model)
		require.Equal(t, ModelSelection{Slot: SlotChore, Variant: variantPick("new")}, cfg.AgentConfigs["reviewer"].Model)
	}
}

func TestModelSelectionLayerFieldCase(t *testing.T) {
	t.Parallel()
	base := []byte(`{"agents":{
		"scout":{"description":"keep","disabled_tools":["old"],"model":{"slot":"main","variant":"old"}},
		"Scout":{"model":{"inherited":true,"variant":["a","b"]}}
	}}`)
	for _, upper := range []string{
		`{"agents":{"scout":{"disabled_tools":["new"],"Model":{"Slot":"chore"}},"Scout":{"MODEL":{"Variant":"new"}}}}`,
		`{"Agents":{"scout":{"disabled_tools":["new"],"model":{"SLOT":"chore"}},"Scout":{"mOdEl":{"variant":"new"}}}}`,
		`{"Agents":{"Scout":{"model":{"slot":"ignored"}}},
		  "agents":{"scout":{"disabled_tools":["new"],"model":{"Slot":"main"},"Model":{"slot":"chore"}},
		            "Scout":{"model":{"variant":"new"}}}}`,
	} {
		cfg, err := loadFromBytes([][]byte{base, []byte(upper)})
		require.NoError(t, err)
		require.Equal(t, ModelSelection{Slot: SlotChore}, cfg.AgentConfigs["scout"].Model)
		require.Equal(t, "keep", cfg.AgentConfigs["scout"].Description)
		require.Equal(t, []string{"new"}, cfg.AgentConfigs["scout"].DisabledTools)
		require.Equal(t, ModelSelection{Inherited: true, Variant: variantPick("new")}, cfg.AgentConfigs["Scout"].Model)
	}
}

func TestAgentConfigRejectsInlineModelFieldCase(t *testing.T) {
	t.Parallel()
	slot := []byte(`{"agents":{"scout":{"model":{"slot":"chore"}}}}`)
	for _, inline := range []string{
		`{"agents":{"scout":{"Model":{"Provider":"p","Model":"m"}}}}`,
		`{"Agents":{"scout":{"model":{"PROVIDER":null}}}}`,
		`{"AGENTS":{"scout":{"MoDel":{"Slot":"main","mODEL":""}}}}`,
		`{"agents":{"scout":{"Model":{"Provider":"p"},"model":{"slot":"main"}}}}`,
		`{"Agents":{"scout":{"Model":{"Provider":"p"}}},"agents":{"scout":{"model":{"slot":"main"}}}}`,
	} {
		for _, layers := range [][][]byte{{[]byte(inline), slot}, {slot, []byte(inline)}} {
			_, err := loadFromBytes(layers)
			require.ErrorIs(t, err, errInlineAgentModel, inline)
			require.ErrorContains(t, err, `agent "scout"`, inline)
		}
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
		"explore": "---\nmodel: {slot: shared, variant: old}\n---\n",
		"compact": "---\nmodel: {variant: high}\n---\n",
	})
	cfg.AgentConfigs = map[string]Agent{
		AgentExplore: {Model: ModelSelection{Variant: variantPick()}},
		AgentCompact: {Model: ModelSelection{Slot: SlotMain}},
	}
	agents := cfg.ResolveAgents()
	require.Equal(t, ModelSelection{Slot: "shared", Variant: variantPick()}, agents[AgentExplore].Model)
	require.Equal(t, ModelSelection{Slot: SlotMain}, agents[AgentCompact].Model)
}

func TestModelSelectionSlotAndInherited(t *testing.T) {
	t.Parallel()
	cfg := activeTestConfig()
	cfg.Agents[AgentCoder] = Agent{ID: AgentCoder, Model: ModelSelection{Slot: SlotChore, Variant: variantPick("low")}}
	cfg.Agents[AgentCompact] = Agent{ID: AgentCompact, Model: ModelSelection{Inherited: true}}
	cfg.Agents[AgentTitle] = Agent{ID: AgentTitle, Model: ModelSelection{Slot: "fast"}}
	parent, ok := cfg.InstantiateAgent(AgentCoder)
	require.True(t, ok)
	inherited, ok := cfg.InstantiateAgent(AgentCompact)
	require.True(t, ok)
	require.Equal(t, SelectedModel{Provider: "openai", Model: "gpt-mini", Variant: VariantStack{"low"}}, inherited.Model)
	for _, host := range []ActiveAgent{{}, parent} {
		title, ok := cfg.InstantiateUnder(AgentTitle, host)
		require.True(t, ok)
		require.Equal(t, SelectedModel{Provider: "groq", Model: "llama"}, title.Model)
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
