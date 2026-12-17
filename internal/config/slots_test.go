package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSlotAliasReloadSwitchesSharedAgents(t *testing.T) {
	dir, workspace := t.TempDir(), t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_CACHE_DIR", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	resetProviderState()
	t.Cleanup(resetProviderState)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(twoProviderConfig("openai", "gpt-4")), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"), []byte(`{
		"slots": {"shared": {"alias": "route"}},
		"agents": {"explore": {"slot": "shared"}, "general": {"slot": "shared"}}
	}`), 0o600))
	writeRoute := func(route string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), []byte(`{
			"slots": {
				"route": `+route+`,
				"other": {"provider": "anthropic", "model": "claude-3"}
			}
		}`), 0o600))
	}
	writeRoute(`{"alias":"other"}`)
	store, err := Load(dir, workspace, false)
	require.NoError(t, err)
	before := store.Config()
	var states []ActiveAgentState
	for _, id := range []string{"explore", "general"} {
		active, ok := before.InstantiateAgent(id)
		require.True(t, ok)
		require.Equal(t, SlotName("shared"), active.Slot)
		require.Equal(t, SelectedModel{Provider: "anthropic", Model: "claude-3"}, active.Model)
		states = append(states, active.State())
	}

	writeRoute(`{"alias":"main"}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	after := store.Config()
	for _, state := range states {
		active, ok := after.Restore(state)
		require.True(t, ok)
		require.Equal(t, SlotName("shared"), active.Slot)
		require.Equal(t, SelectedModel{Provider: "openai", Model: "gpt-4"}, active.Model)
	}
	require.Equal(t, SlotName("other"), before.Slots["route"].Alias)
	require.Equal(t, SlotName("main"), after.Slots["route"].Alias)

	writeRoute(`{"alias":"shared"}`)
	require.ErrorContains(t, store.ReloadFromDisk(t.Context()), "cycle")
	require.Same(t, after, store.Config())
	writeRoute(`{"alias":"main","variant":"fast"}`)
	require.ErrorContains(t, store.ReloadFromDisk(t.Context()), "alias cannot be combined")
	require.Same(t, after, store.Config())
}

func TestSlotAliasFollowsTargetWithoutOverridingPicks(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Slots["base"] = SelectedModel{Provider: "anthropic", Model: "claude", Variant: VariantStack{"careful"}}
	cfg.Slots["fast"] = SelectedModel{Alias: "base"}
	cfg.Slots[SlotMain] = SelectedModel{Alias: "fast"}
	cfg.Agents["custom"] = Agent{ID: "custom", Slot: "fast", Variant: VariantStack{"custom"}}
	require.Equal(t, "anthropic", cfg.GetProviderForSlot(SlotMain).ID)
	require.Equal(t, "claude", cfg.GetModelForSlot(SlotMain).ID)
	fallback, ok := cfg.InstantiateAgent("typo")
	require.True(t, ok)
	require.Equal(t, SlotMain, fallback.Slot)
	require.Equal(t, cfg.Slots["base"], fallback.Model)
	custom, ok := cfg.InstantiateAgent("custom")
	require.True(t, ok)
	require.Equal(t, VariantStack{"custom"}, custom.EffectiveVariants())
	scout, ok := cfg.InstantiateAgent("scout")
	require.True(t, ok)
	require.Equal(t, VariantStack{"careful"}, scout.EffectiveVariants())
	scout.Model.Variant[0] = "changed"
	require.Equal(t, VariantStack{"careful"}, cfg.Slots["base"].Variant)

	store := NewTestStore(cfg)
	store.OverridePreferredModel("base", cfg.Slots[SlotChore])
	state := scout.State()
	restored, ok := store.Config().Restore(state)
	require.True(t, ok)
	require.Equal(t, cfg.Slots[SlotChore], restored.Model)
	require.Equal(t, SlotName("fast"), restored.Slot)
	state.AgentPicks = map[string]AgentModelPick{"scout": {Model: SelectedModel{Provider: "groq", Model: "llama"}}}
	restored, ok = store.Config().Restore(state)
	require.True(t, ok)
	require.Equal(t, "llama", restored.Model.Model)
	state.SessionModel = AgentModelPick{Model: cfg.Slots["base"]}
	restored, ok = store.Config().Restore(state)
	require.True(t, ok)
	require.Equal(t, "claude", restored.Model.Model)
}

func TestSlotAliasLayers(t *testing.T) {
	t.Parallel()

	layers := [][]byte{
		[]byte(`{"slots":{"a.b":{"provider":"p","model":"old","variant":["old"]}}}`),
		[]byte(`{"slots":{"a.b":{"alias":"target"}}}`),
		[]byte(`{"slots":{"a.b":{},"target":{"provider":"p","model":"new","variant":["x","y"]}}}`),
	}
	cfg, err := loadFromBytes(layers)
	require.NoError(t, err)
	require.NoError(t, cfg.validateSlotAliases())
	encoded, err := json.Marshal(cfg.Slots["a.b"])
	require.NoError(t, err)
	require.JSONEq(t, `{"alias":"target"}`, string(encoded))
	model, ok := cfg.ModelForSlot("a.b")
	require.True(t, ok)
	require.Equal(t, SelectedModel{Provider: "p", Model: "new", Variant: VariantStack{"x", "y"}}, model)

	cfg, err = loadFromBytes(append(layers, []byte(`{"slots":{"a.b":{"provider":"other","model":"direct"}}}`)))
	require.NoError(t, err)
	require.Equal(t, SelectedModel{Provider: "other", Model: "direct"}, cfg.Slots["a.b"])
	_, err = loadFromBytes(append(layers, []byte(`{"slots":{"a.b":{"variant":"fast"}}}`)))
	require.ErrorContains(t, err, "replacing an alias")
}

func TestInvalidSlotAlias(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ slots, want string }{
		{`"a":{"alias":""}`, "non-empty"},
		{`"a":{"alias":"  "}`, "non-empty"},
		{`"a":{"alias":null}`, "non-empty"},
		{`"a":{"alias":42}`, "non-empty"},
		{`"a":{"alias":"main","model":"m"}`, "cannot be combined"},
		{`"a":{"alias":"main","provider":"p"}`, "cannot be combined"},
		{`"a":{"alias":"main","variant":[]}`, "cannot be combined"},
		{`"a":{"alias":"lost"}`, `unknown slot "lost"`},
		{`"a":{"alias":"inherited"}`, `reserved slot "inherited"`},
		{`"a":{"alias":"a"}`, "cycle"},
		{`"a":{"alias":"b"},"b":{"alias":"c"},"c":{"alias":"a"}`, "cycle"},
	} {
		t.Run(tt.slots, func(t *testing.T) {
			t.Parallel()
			cfg, err := loadFromBytes([][]byte{[]byte(`{"slots":{` + tt.slots + `}}`)})
			if err == nil {
				err = cfg.validateSlotAliases()
				_, ok := cfg.ModelForSlot("a")
				require.False(t, ok)
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestSlotAliasFallbackDoesNotRewriteConfig(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_CACHE_DIR", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	resetProviderState()
	t.Cleanup(resetProviderState)
	raw := []byte(twoProviderConfig("openai", "gpt-4"))
	require.NoError(t, os.WriteFile(GlobalConfig(), raw, 0o600))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"), []byte(`{
		"slots": {
			"main": {"alias":"offline"},
			"chore": {"alias":"main"},
			"offline": {"provider":"missing","model":"gone"}
		}
	}`), 0o600))
	store, err := Load(dir, "", false)
	require.NoError(t, err)
	selected, ok := store.Config().ModelForSlot(SlotMain)
	require.True(t, ok)
	require.True(t, store.Config().IsModelAvailable(selected.Provider, selected.Model))
	onDisk, err := os.ReadFile(GlobalConfig())
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(onDisk))
	require.Equal(t, SlotName("offline"), store.Config().Slots[SlotMain].Alias)
	require.Equal(t, SlotMain, store.Config().Slots[SlotChore].Alias)
	replacement := SelectedModel{Provider: "anthropic", Model: "claude-3"}
	store.OverridePreferredModel("offline", replacement)
	for _, name := range []SlotName{SlotMain, SlotChore} {
		model, ok := store.Config().ModelForSlot(name)
		require.True(t, ok)
		require.Equal(t, replacement, model)
	}
}
