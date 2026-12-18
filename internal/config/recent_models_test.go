package config

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// readConfigJSON reads and unmarshals the JSON config file at path.
func readConfigJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	baseDir := filepath.Dir(path)
	fileName := filepath.Base(path)
	b, err := fs.ReadFile(os.DirFS(baseDir), fileName)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(b, &out))
	return out
}

// readRecentModels reads the recent-models sidecar file that sits next
// to the config file at configPath.
func readRecentModels(t *testing.T, configPath string) map[string]any {
	t.Helper()
	return readConfigJSON(t, recentModelsSidecarPath(configPath))
}

// testStoreWithPath creates a ConfigStore backed by a Config for recent model tests.
func testStoreWithPath(cfg *Config, dir string) *ConfigStore {
	return &ConfigStore{
		config:         cfg,
		globalDataPath: filepath.Join(dir, "config.json"),
	}
}

// configWithRecents builds a Config seeded with the given recent models for
// the large type, for exercising the pure nextRecentModels helper.
func configWithRecents(recents ...SelectedModel) *Config {
	return &Config{
		RecentModels: map[SlotName][]SelectedModel{
			SlotMain: recents,
		},
	}
}

func TestNextRecentModels_AddsToFront(t *testing.T) {
	t.Parallel()

	cfg := configWithRecents()
	updated, changed := nextRecentModels(cfg, SlotMain, SelectedModel{Provider: "openai", Model: "gpt-4o"})
	require.True(t, changed)
	require.Equal(t, []SelectedModel{{Provider: "openai", Model: "gpt-4o"}}, updated)
}

func TestNextRecentModels_DedupeAndMoveToFront(t *testing.T) {
	t.Parallel()

	cfg := configWithRecents(
		SelectedModel{Provider: "anthropic", Model: "claude"},
		SelectedModel{Provider: "openai", Model: "gpt-4o"},
	)
	updated, changed := nextRecentModels(cfg, SlotMain, SelectedModel{Provider: "openai", Model: "gpt-4o"})
	require.True(t, changed)
	require.Equal(t, []SelectedModel{
		{Provider: "openai", Model: "gpt-4o"},
		{Provider: "anthropic", Model: "claude"},
	}, updated)
}

func TestNextRecentModels_TrimsToMax(t *testing.T) {
	t.Parallel()

	var seed []SelectedModel
	for _, id := range []string{"m5", "m4", "m3", "m2", "m1"} {
		seed = append(seed, SelectedModel{Provider: "p", Model: id})
	}
	cfg := configWithRecents(seed...)

	updated, changed := nextRecentModels(cfg, SlotMain, SelectedModel{Provider: "p", Model: "m6"})
	require.True(t, changed)
	require.Len(t, updated, maxRecentModelsPerType)
	require.Equal(t, SelectedModel{Provider: "p", Model: "m6"}, updated[0])
	require.Equal(t, SelectedModel{Provider: "p", Model: "m2"}, updated[maxRecentModelsPerType-1])
}

func TestNextRecentModels_SkipsEmptyValues(t *testing.T) {
	t.Parallel()

	cfg := configWithRecents()
	_, changed := nextRecentModels(cfg, SlotMain, SelectedModel{Provider: "", Model: "m"})
	require.False(t, changed)
	_, changed = nextRecentModels(cfg, SlotMain, SelectedModel{Provider: "p", Model: ""})
	require.False(t, changed)
}

func TestNextRecentModels_NoChangeWhenAlreadyFront(t *testing.T) {
	t.Parallel()

	entry := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	cfg := configWithRecents(entry)
	_, changed := nextRecentModels(cfg, SlotMain, entry)
	require.False(t, changed)
}

func TestUpdatePreferredModel_PersistsModelAndRecents(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &Config{}
	cfg.setDefaults(dir, "")
	store := testStoreWithPath(cfg, dir)

	sel := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, SlotMain, sel))

	// in-memory state (read through the store; copy-on-write publishes a
	// new Config, so the seed cfg pointer is intentionally unchanged).
	selected, ok := store.Config().ModelForSlot(SlotMain)
	require.True(t, ok)
	require.Equal(t, sel, selected)
	require.Len(t, store.Config().RecentModels[SlotMain], 1)

	// persisted state
	rm := readRecentModels(t, store.globalDataPath)
	large, ok := rm[string(SlotMain)].([]any)
	require.True(t, ok)
	require.Len(t, large, 1)
	item := large[0].(map[string]any)
	require.Equal(t, "openai", item["provider"])
	require.Equal(t, "gpt-4o", item["model"])
}

func TestRecordRecentModel_LeavesTheSelectionAlone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &Config{}
	cfg.setDefaults(dir, "")
	store := testStoreWithPath(cfg, dir)

	configured := SelectedModel{Provider: "anthropic", Model: "claude"}
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, SlotMain, configured))

	// A session picking its own model records the pick without moving
	// the global default off the configured one.
	sessionPick := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	require.NoError(t, store.RecordRecentModel(ScopeGlobal, SlotMain, sessionPick))

	selected, ok := store.Config().ModelForSlot(SlotMain)
	require.True(t, ok)
	require.Equal(t, configured, selected,
		"recording a recent model must not change the selected model")
	require.Equal(t, sessionPick, store.Config().RecentModels[SlotMain][0],
		"the pick must be at the front of the recents list")
	require.Len(t, store.Config().RecentModels[SlotMain], 2)

	rm := readRecentModels(t, store.globalDataPath)
	persisted, ok := rm[string(SlotMain)].([]any)
	require.True(t, ok)
	require.Len(t, persisted, 2)
	require.Equal(t, "gpt-4o", persisted[0].(map[string]any)["model"])

	// The selection on disk is still the configured one.
	slots, ok := readConfigJSON(t, store.globalDataPath)["slots"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "claude", slots[string(SlotMain)].(map[string]any)["model"])
}

func TestRecordRecentModel_IsANoOpWhenAlreadyFront(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &Config{}
	cfg.setDefaults(dir, "")
	store := testStoreWithPath(cfg, dir)

	sel := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	require.NoError(t, store.RecordRecentModel(ScopeGlobal, SlotMain, sel))
	require.NoError(t, store.RecordRecentModel(ScopeGlobal, SlotMain, sel))

	require.Len(t, store.Config().RecentModels[SlotMain], 1,
		"re-picking the same model must not duplicate it")
}

func TestUpdatePreferredModel_TypeIsolation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &Config{}
	cfg.setDefaults(dir, "")
	store := testStoreWithPath(cfg, dir)

	largeModel := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	smallModel := SelectedModel{Provider: "anthropic", Model: "claude"}
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, SlotMain, largeModel))
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, SlotChore, smallModel))

	// Adding to large leaves small untouched.
	anotherLarge := SelectedModel{Provider: "google", Model: "gemini"}
	require.NoError(t, store.UpdatePreferredModel(ScopeGlobal, SlotMain, anotherLarge))

	require.Len(t, store.Config().RecentModels[SlotMain], 2)
	require.Equal(t, anotherLarge, store.Config().RecentModels[SlotMain][0])
	require.Len(t, store.Config().RecentModels[SlotChore], 1)
	require.Equal(t, smallModel, store.Config().RecentModels[SlotChore][0])
}

// TestPruneRecentModels_KeepsAPickMadeAfterTheDecision is B6. The model
// dialog decides what is stale when the catalog lands, but the user can
// pick a model before that verdict is written. Pruning names the dead
// entries so the store filters the live list; writing back the list of
// survivors would erase the newer pick.
func TestPruneRecentModels_KeepsAPickMadeAfterTheDecision(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &Config{}
	cfg.setDefaults(dir, "")
	store := testStoreWithPath(cfg, dir)

	dead := SelectedModel{Provider: "gone", Model: "vanished"}
	survivor := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	require.NoError(t, store.RecordRecentModel(ScopeGlobal, SlotMain, survivor))
	require.NoError(t, store.RecordRecentModel(ScopeGlobal, SlotMain, dead))

	// The dialog decided `dead` is stale. Before that lands, the user
	// picks a model the dialog never saw.
	latePick := SelectedModel{Provider: "anthropic", Model: "claude"}
	require.NoError(t, store.RecordRecentModel(ScopeGlobal, SlotMain, latePick))

	require.NoError(t, store.PruneRecentModels(ScopeGlobal, SlotMain, []SelectedModel{dead}))

	require.Equal(t, []SelectedModel{latePick, survivor}, store.Config().RecentModels[SlotMain],
		"the late pick must survive a prune decided before it existed")

	rm := readRecentModels(t, store.globalDataPath)
	persisted, ok := rm[string(SlotMain)].([]any)
	require.True(t, ok)
	require.Len(t, persisted, 2)
	require.Equal(t, "claude", persisted[0].(map[string]any)["model"])
}

func TestPruneRecentModels_IsANoOpWhenNothingMatches(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &Config{}
	cfg.setDefaults(dir, "")
	store := testStoreWithPath(cfg, dir)

	sel := SelectedModel{Provider: "openai", Model: "gpt-4o"}
	require.NoError(t, store.RecordRecentModel(ScopeGlobal, SlotMain, sel))

	require.NoError(t, store.PruneRecentModels(ScopeGlobal, SlotMain,
		[]SelectedModel{{Provider: "never", Model: "existed"}}))

	require.Equal(t, []SelectedModel{sel}, store.Config().RecentModels[SlotMain])
}

// TestRecordRecentModel_UsesSidecarFile pins the storage-location
// contract: recording a pick must never touch the hand-edited config
// file, only the sidecar file next to it.
func TestRecordRecentModel_UsesSidecarFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)
	resetProviderState()
	t.Cleanup(resetProviderState)

	require.NoError(t, os.WriteFile(configPath, []byte(twoProviderConfig("openai", "gpt-4")), 0o600))

	store, err := Load(dir, dir, false)
	require.NoError(t, err)
	store.globalDataPath = configPath
	store.CaptureStalenessSnapshot([]string{configPath})

	sel := SelectedModel{Provider: "anthropic", Model: "claude-3"}
	require.NoError(t, store.RecordRecentModel(ScopeGlobal, SlotMain, sel))

	require.Equal(t, sel, store.Config().RecentModels[SlotMain][0])

	raw, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "recent_models",
		"recording a pick must not add a recent_models key to the config file")

	sidecar, err := os.ReadFile(recentModelsSidecarPath(configPath))
	require.NoError(t, err)
	require.Contains(t, string(sidecar), "claude-3",
		"the pick must land in the sidecar file next to the config file")
}

// TestLoad_MigratesLegacyRecentModelsToSidecar covers upgrading from the
// old storage, where recent models were embedded directly in the config
// file under a recent_models key: the first load must carry that
// history into the new sidecar file rather than silently dropping it.
func TestLoad_MigratesLegacyRecentModelsToSidecar(t *testing.T) {
	// globalDir and workDir are kept distinct: if they were the same
	// directory, lookupConfigs would find angela.json both as the
	// global config and as a project config in the same walk, merging
	// it with itself and doubling every array field it carries,
	// recent_models included.
	globalDir := t.TempDir()
	workDir := t.TempDir()
	configPath := filepath.Join(globalDir, "angela.json")

	t.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)
	t.Setenv("ANGELA_CACHE_DIR", globalDir)
	resetProviderState()
	t.Cleanup(resetProviderState)

	legacy := `{
		"slots": {
			"main": {"provider": "openai", "model": "gpt-4"}
		},
		"providers": {
			"openai": {
				"api_key": "test-key",
				"models": [{"id": "gpt-4", "name": "GPT-4"}]
			}
		},
		"recent_models": {
			"main": [{"provider": "anthropic", "model": "claude-3"}]
		}
	}`
	require.NoError(t, os.WriteFile(configPath, []byte(legacy), 0o600))

	store, err := Load(workDir, workDir, false)
	require.NoError(t, err)
	store.globalDataPath = configPath

	require.Equal(t,
		[]SelectedModel{{Provider: "anthropic", Model: "claude-3"}},
		store.Config().RecentModels[SlotMain],
		"legacy recent_models embedded in the config file must survive the first load")

	sidecar := loadRecentModelsFile(recentModelsSidecarPath(configPath))
	require.Equal(t,
		[]SelectedModel{{Provider: "anthropic", Model: "claude-3"}},
		sidecar[SlotMain],
		"the legacy entry must be migrated onto disk, not just held in memory")
}
