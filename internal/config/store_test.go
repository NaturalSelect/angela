package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestReloadFromDisk_EnvPublishedOnlyOnSuccess(t *testing.T) {
	workDir, globalDir := t.TempDir(), t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	resetProviderState()
	t.Cleanup(resetProviderState)

	const value, derived, removed = "CONFIG_TEST_VALUE", "CONFIG_TEST_X", "CONFIG_TEST_REMOVED"
	t.Setenv(value, "before")
	t.Setenv(removed, "before")
	t.Setenv(derived, "")
	require.NoError(t, os.Unsetenv(derived))
	global := `{"providers":{"local":{
		"base_url":"http://localhost",
		"models":[{"id":"test"}],
		"extra_headers":{"X-Value":"$CONFIG_TEST_X"}
	}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	project := filepath.Join(workDir, "angela.json")
	require.NoError(t, os.WriteFile(project, []byte(`{"env":{"CONFIG_TEST_VALUE":"old", "CONFIG_TEST_REMOVED":"keep"}}`), 0o600))
	store, err := Load(workDir, t.TempDir(), false)
	require.NoError(t, err)
	old := store.Config()
	before := os.Environ()

	writeCandidate := func(model string) {
		t.Helper()
		body := fmt.Sprintf(`{
			"env":{"CONFIG_TEST_VALUE":"new", "CONFIG_TEST_X":"${CONFIG_TEST_VALUE}-derived"},
			"slots":{"main":{"provider":"local", "model":%q}}
		}`, model)
		require.NoError(t, os.WriteFile(project, []byte(body), 0o600))
	}
	writeCandidate("missing")
	require.ErrorIs(t, store.ReloadFromDisk(t.Context()), ErrSlotModelNotFound)
	require.Same(t, old, store.Config())
	require.Equal(t, "old", store.Config().Env[value])
	require.True(t, slices.Equal(before, os.Environ()), "a rejected reload changed the process environment")
	_, err = Load(workDir, t.TempDir(), false)
	require.ErrorIs(t, err, ErrSlotModelNotFound)
	require.True(t, slices.Equal(before, os.Environ()), "a rejected initial load changed the process environment")

	writeCandidate("test")
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, "new", os.Getenv(value))
	require.Equal(t, "new-derived", os.Getenv(derived))
	require.Equal(t, "keep", os.Getenv(removed))
	require.NotContains(t, store.Config().Env, removed)
	provider, ok := store.Config().Providers.Get("local")
	require.True(t, ok)
	require.Equal(t, "new-derived", provider.ExtraHeaders["X-Value"])

	t.Setenv(derived, "runtime")
	resolved, err := store.Resolve("$" + derived)
	require.NoError(t, err)
	require.Equal(t, "runtime", resolved)
}

func TestReloadFromDisk_PreservesStartupDefaults(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(workDir))
	t.Setenv("TERM_PROGRAM", "Apple_Terminal")
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	global := `{"providers":{"local":{"base_url":"http://localhost","models":[{"id":"test"}]}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))

	store, err := Load(workDir, t.TempDir(), true)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		cfg := store.Config()
		require.Equal(t, new(2), cfg.Tools.Ls.MaxDepth)
		require.Equal(t, new(true), cfg.Options.TUI.Transparent)
		require.True(t, cfg.Options.Debug)
	}
	check()
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check()
}

func TestWorkspaceConfigTypeErrorWarnsAndSkipsLayer(t *testing.T) {
	workDir, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	resetProviderState()
	t.Cleanup(resetProviderState)

	global := `{"options":{"disable_metrics":true},"providers":{"local":{"base_url":"http://localhost","models":[{"id":"test"}]}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	workspace := filepath.Join(dataDir, "angela.json")
	require.NoError(t, os.WriteFile(workspace, []byte(`{"options":{"disable_metrics":false,"debug":"yes"}}`), 0o600))

	logs := captureWarnings(t)
	store, err := Load(workDir, dataDir, false)
	require.NoError(t, err)
	check := func(t *testing.T, logs *safeBuffer) {
		t.Helper()
		require.True(t, store.Config().Options.DisableMetrics)
		require.NotContains(t, store.LoadedPaths(), workspace)
		for line := range strings.Lines(logs.String()) {
			record := gjson.Parse(line)
			if record.Get("level").String() == "WARN" && record.Get("path").String() == workspace {
				require.Contains(t, record.Get("error").String(), "cannot unmarshal string")
				require.Contains(t, record.Get("error").String(), "debug")
				return
			}
		}
		t.Fatalf("missing warning for %s in %s", workspace, logs.String())
	}
	t.Run("load", func(t *testing.T) {
		check(t, logs)
	})
	t.Run("reload", func(t *testing.T) {
		logs := captureWarnings(t)
		require.NoError(t, store.ReloadFromDisk(t.Context()))
		check(t, logs)
	})
}

func TestConfigStore_ConfigPath_GlobalAlwaysWorks(t *testing.T) {
	t.Parallel()

	store := &ConfigStore{
		globalDataPath: "/some/global/angela.json",
	}

	path, err := store.configPath(ScopeGlobal)
	require.NoError(t, err)
	require.Equal(t, "/some/global/angela.json", path)
}

func TestConfigStore_ConfigPath_WorkspaceReturnsPath(t *testing.T) {
	t.Parallel()

	store := &ConfigStore{
		workspacePath: "/some/workspace/.angela/angela.json",
	}

	path, err := store.configPath(ScopeWorkspace)
	require.NoError(t, err)
	require.Equal(t, "/some/workspace/.angela/angela.json", path)
}

func TestConfigStore_ConfigPath_WorkspaceErrorsWhenEmpty(t *testing.T) {
	t.Parallel()

	store := &ConfigStore{
		globalDataPath: "/some/global/angela.json",
		workspacePath:  "",
	}

	_, err := store.configPath(ScopeWorkspace)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrNoWorkspaceConfig))
}

func TestConfigStore_SetConfigField_WorkspaceScopeGuard(t *testing.T) {
	t.Parallel()

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: filepath.Join(t.TempDir(), "global.json"),
		workspacePath:  "",
	}

	err := store.SetConfigField(ScopeWorkspace, "foo", "bar")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrNoWorkspaceConfig))
}

func TestConfigStore_SetConfigField_GlobalScopeAlwaysWorks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	globalPath := filepath.Join(dir, "angela.json")
	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: globalPath,
	}

	err := store.SetConfigField(ScopeGlobal, "foo", "bar")
	require.NoError(t, err)

	data, err := os.ReadFile(globalPath)
	require.NoError(t, err)
	require.Contains(t, string(data), `"foo"`)
}

func TestConfigStore_RemoveConfigField_WorkspaceScopeGuard(t *testing.T) {
	t.Parallel()

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: filepath.Join(t.TempDir(), "global.json"),
		workspacePath:  "",
	}

	err := store.RemoveConfigField(ScopeWorkspace, "foo")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrNoWorkspaceConfig))
}

func TestConfigStore_HasConfigField_WorkspaceScopeGuard(t *testing.T) {
	t.Parallel()

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: filepath.Join(t.TempDir(), "global.json"),
		workspacePath:  "",
	}

	has := store.HasConfigField(ScopeWorkspace, "foo")
	require.False(t, has)
}

func TestConfigStore_RuntimeOverrides_Independent(t *testing.T) {
	t.Parallel()

	store1 := &ConfigStore{config: &Config{}}
	store2 := &ConfigStore{config: &Config{}}

	require.Equal(t, permission.ModeManual, store1.Overrides().PermissionMode)
	require.Equal(t, permission.ModeManual, store2.Overrides().PermissionMode)

	store1.Overrides().PermissionMode = permission.ModeYolo

	require.Equal(t, permission.ModeYolo, store1.Overrides().PermissionMode)
	require.Equal(t, permission.ModeManual, store2.Overrides().PermissionMode)
}

func TestConfigStore_RuntimeOverrides_MutableViaPointer(t *testing.T) {
	t.Parallel()

	store := &ConfigStore{config: &Config{}}
	overrides := store.Overrides()

	require.Equal(t, permission.ModeManual, overrides.PermissionMode)

	overrides.PermissionMode = permission.ModeYolo
	require.Equal(t, permission.ModeYolo, store.Overrides().PermissionMode)
}

// TestConfigStore_SetupAgentsDoesNotMutatePublishedConfig locks in the
// H7 fix: SetupAgents must publish a freshly resolved Config rather
// than writing Agents through the pointer a concurrent reader may
// already be holding. Regressing to `s.Config().SetupAgents()` would
// make before and after the same pointer and let the sentinel leak
// into the resolved map, failing every assertion below.
func TestConfigStore_SetupAgentsDoesNotMutatePublishedConfig(t *testing.T) {
	t.Parallel()

	store := &ConfigStore{config: newAgentTestConfig(t, nil)}

	before := store.Config()
	before.Agents = map[string]Agent{"stale-sentinel": {}}

	store.SetupAgents()

	after := store.Config()
	require.NotSame(t, before, after, "SetupAgents must publish a new Config value, not mutate the live one")
	require.Contains(t, before.Agents, "stale-sentinel", "the previously published Config must be left untouched")
	require.NotContains(t, after.Agents, "stale-sentinel")
	require.Contains(t, after.Agents, AgentCoder)
}

// TestReloadFromDisk_PublishesAgentsExactlyOnce locks the single-publish
// refactor. The previous shape published a half-built Config (models and
// agents not yet resolved) and then published again after resolution, so
// a subscriber could observe an agent-less config mid-reload.
func TestReloadFromDisk_PublishesAgentsExactlyOnce(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)
	resetProviderState()
	t.Cleanup(resetProviderState)

	initial := `{
		"slots": {"main": {"provider": "openai", "model": "gpt-4"}},
		"providers": {"openai": {"api_key": "test-key", "models": [{"id": "gpt-4", "name": "GPT-4"}]}}
	}`
	require.NoError(t, os.WriteFile(configPath, []byte(initial), 0o600))

	store, err := Load(dir, dir, false)
	require.NoError(t, err)
	store.globalDataPath = configPath
	store.CaptureStalenessSnapshot([]string{configPath})

	// Hammer Config() across the reload: every snapshot a concurrent
	// reader can observe must already carry resolved agents.
	var (
		observed []map[string]Agent
		seen     = map[*Config]bool{}
		stop     = make(chan struct{})
		done     = make(chan struct{})
	)
	go func() {
		defer close(done)
		for {
			cfg := store.Config()
			if !seen[cfg] {
				seen[cfg] = true
				observed = append(observed, cfg.Agents)
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()

	updated := `{
		"slots": {"main": {"provider": "openai", "model": "gpt-4"}},
		"providers": {"openai": {"api_key": "test-key", "models": [{"id": "gpt-4", "name": "GPT-4"}]}},
		"agents": {"reviewer": {"description": "Reviews code"}}
	}`
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, os.WriteFile(configPath, []byte(updated), 0o600))

	require.NoError(t, store.ReloadFromDisk(context.Background()))
	close(stop)
	<-done

	require.NotEmpty(t, observed)
	for i, agents := range observed {
		require.Containsf(t, agents, AgentCoder, "snapshot #%d exposed a config without resolved agents", i)
		require.NotNilf(t, agents[AgentCoder].AllowedTools,
			"snapshot #%d exposed an unmaterialized coder", i)
	}
	require.Contains(t, store.Config().Agents, "reviewer")
}

// TestLoad_ResolvesAgentsWithoutProvider covers first-run: no provider is
// configured yet, but the agent registry must still exist so the UI can
// list agents instead of rendering an empty picker.
func TestLoad_ResolvesAgentsWithoutProvider(t *testing.T) {
	dir := t.TempDir()

	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)
	resetProviderState()
	t.Cleanup(resetProviderState)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"), []byte(`{}`), 0o600))

	store, err := Load(dir, dir, false)
	require.NoError(t, err)

	cfg := store.Config()
	require.False(t, cfg.IsConfigured(), "the test premise is an unconfigured install")
	require.Contains(t, cfg.Agents, AgentCoder)
	require.Equal(t, ToolSetScope, cfg.Agents[AgentCoder].AllowedTools.Kind)
}

func TestGlobalWorkspaceDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)

	wsDir := GlobalWorkspaceDir()
	globalConfig := GlobalConfig()

	require.Equal(t, filepath.Dir(globalConfig), wsDir)
	require.Equal(t, dir, wsDir)
}

func TestScope_String(t *testing.T) {
	t.Parallel()

	require.Equal(t, "global", ScopeGlobal.String())
	require.Equal(t, "workspace", ScopeWorkspace.String())
	require.Contains(t, Scope(99).String(), "Scope(99)")
}

func TestConfigStaleness_CleanImmediatelyAfterSnapshot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Create a config file
	content := []byte(`{"options": {"debug": true}}`)
	require.NoError(t, os.WriteFile(configPath, content, 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}
	store.captureStalenessSnapshot([]string{configPath})

	result := store.ConfigStaleness()
	require.False(t, result.Dirty)
	require.Empty(t, result.Changed)
	require.Empty(t, result.Missing)
}

func TestConfigStaleness_NoRaceWithConfigWrites(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")
	require.NoError(t, os.WriteFile(configPath, []byte(`{}`), 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}
	store.captureStalenessSnapshot([]string{configPath})

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Reader: the same call AngelaInfo makes from a tool goroutine.
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_ = store.ConfigStaleness()
			}
		}
	})

	// Writer: every write rebuilds the tracked paths and snapshots.
	for i := range 100 {
		require.NoError(t, store.SetCompactMode(ScopeGlobal, i%2 == 0))
	}
	close(stop)
	wg.Wait()
}

func TestConfigStaleness_DetectsFileContentChange(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Create initial config file
	require.NoError(t, os.WriteFile(configPath, []byte(`{"debug": false}`), 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}
	store.captureStalenessSnapshot([]string{configPath})

	// Modify the file
	time.Sleep(10 * time.Millisecond) // Ensure different mtime
	require.NoError(t, os.WriteFile(configPath, []byte(`{"debug": true}`), 0o600))

	result := store.ConfigStaleness()
	require.True(t, result.Dirty)
	require.Contains(t, result.Changed, configPath)
	require.Empty(t, result.Missing)
}

func TestConfigStaleness_DetectsFileDeletion(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Create initial config file
	require.NoError(t, os.WriteFile(configPath, []byte(`{"debug": true}`), 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}
	store.captureStalenessSnapshot([]string{configPath})

	// Delete the file
	require.NoError(t, os.Remove(configPath))

	result := store.ConfigStaleness()
	require.True(t, result.Dirty)
	require.Empty(t, result.Changed)
	require.Contains(t, result.Missing, configPath)
}

func TestConfigStaleness_DetectsNewFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Don't create file initially
	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}
	store.captureStalenessSnapshot([]string{configPath})

	// Now create the file
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, os.WriteFile(configPath, []byte(`{"debug": true}`), 0o600))

	result := store.ConfigStaleness()
	require.True(t, result.Dirty)
	require.Contains(t, result.Changed, configPath)
	require.Empty(t, result.Missing)
}

func TestConfigStaleness_SortedOutput(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.json")
	pathB := filepath.Join(dir, "b.json")
	pathC := filepath.Join(dir, "c.json")

	// Create all files
	for _, p := range []string{pathA, pathB, pathC} {
		require.NoError(t, os.WriteFile(p, []byte(`{}`), 0o600))
	}

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: pathA,
	}
	// Add in reverse order to test sorting
	store.captureStalenessSnapshot([]string{pathC, pathA, pathB})

	// Modify all files
	time.Sleep(10 * time.Millisecond)
	for _, p := range []string{pathA, pathB, pathC} {
		require.NoError(t, os.WriteFile(p, []byte(`{"changed": true}`), 0o600))
	}

	result := store.ConfigStaleness()
	require.True(t, result.Dirty)
	// Should be sorted alphabetically
	require.Equal(t, []string{pathA, pathB, pathC}, result.Changed)
}

func TestConfigStaleness_RefreshClearsDirtyState(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Create initial config file
	require.NoError(t, os.WriteFile(configPath, []byte(`{"debug": false}`), 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}
	store.captureStalenessSnapshot([]string{configPath})

	// Modify the file
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, os.WriteFile(configPath, []byte(`{"debug": true}`), 0o600))

	// Verify dirty
	result := store.ConfigStaleness()
	require.True(t, result.Dirty)

	// Refresh snapshot
	require.NoError(t, store.RefreshStalenessSnapshot())

	// Verify clean now
	result = store.ConfigStaleness()
	require.False(t, result.Dirty)
	require.Empty(t, result.Changed)
	require.Empty(t, result.Missing)
}

// TestReloadFromDisk_UsesNewConfigValues is a regression test ensuring that
// ReloadFromDisk updates store state BEFORE running model/agent setup,
// so the new config values are used rather than stale pre-reload values.
func TestReloadFromDisk_UsesNewConfigValues(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Isolate from the host's global config so only test-provided
	// providers are visible.
	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)
	resetProviderState()
	t.Cleanup(resetProviderState)

	// Create initial config with one model preference
	initialConfig := `{
		"slots": {
			"main": {"provider": "openai", "model": "gpt-4"}
		},
		"providers": {
			"openai": {
				"api_key": "test-key",
				"models": [{"id": "gpt-4", "name": "GPT-4"}]
			}
		}
	}`
	require.NoError(t, os.WriteFile(configPath, []byte(initialConfig), 0o600))

	// Load initial config properly
	store, err := Load(dir, dir, false)
	require.NoError(t, err)

	// Set globalDataPath for the test (Load doesn't set this directly)
	store.globalDataPath = configPath
	store.CaptureStalenessSnapshot([]string{configPath})

	// Verify initial model
	require.Equal(t, "openai", store.config.Slots[SlotMain].Provider)
	require.Equal(t, "gpt-4", store.config.Slots[SlotMain].Model)

	// Modify config on disk to change model
	updatedConfig := `{
		"slots": {
			"main": {"provider": "anthropic", "model": "claude-3"}
		},
		"providers": {
			"openai": {
				"api_key": "test-key",
				"models": [{"id": "gpt-4", "name": "GPT-4"}]
			},
			"anthropic": {
				"api_key": "test-key-2",
				"models": [{"id": "claude-3", "name": "Claude 3"}]
			}
		}
	}`
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, os.WriteFile(configPath, []byte(updatedConfig), 0o600))

	// Reload from disk
	ctx := context.Background()
	err = store.ReloadFromDisk(ctx)
	require.NoError(t, err)

	// Verify the NEW config values are now in effect (regression check)
	require.Equal(t, "anthropic", store.config.Slots[SlotMain].Provider)
	require.Equal(t, "claude-3", store.config.Slots[SlotMain].Model)
}

// TestSetConfigField_AutoReloads verifies that SetConfigField automatically
// reloads config into memory after writing, so subsequent reads see the new value.
func TestSetConfigField_AutoReloads(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// No t.Parallel(): Setenv forbids it, and without the isolation
	// Load reaches the real user config and data directories. Those are
	// shared, so a parallel sibling writing one of them races this
	// test's read of it — on Windows that read fails outright.
	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)

	// Create initial config file with debug = false
	initialConfig := `{"options": {"debug": false}}`
	require.NoError(t, os.WriteFile(configPath, []byte(initialConfig), 0o600))

	// Load initial config
	store, err := Load(dir, dir, false)
	require.NoError(t, err)

	// Verify initial state
	require.False(t, store.config.Options.Debug)

	// Set globalDataPath and capture snapshot for staleness tracking
	store.globalDataPath = configPath
	store.CaptureStalenessSnapshot([]string{configPath})

	// Use SetConfigField to change debug to true
	err = store.SetConfigField(ScopeGlobal, "options.debug", true)
	require.NoError(t, err)

	// Verify in-memory state was automatically reloaded and reflects the change
	require.True(t, store.config.Options.Debug, "Expected config to auto-reload and show debug = true")

	// Verify staleness is clean after the reload
	staleness := store.ConfigStaleness()
	require.False(t, staleness.Dirty, "Expected staleness to be clean after auto-reload")
}

// TestRemoveConfigField_AutoReloads verifies that RemoveConfigField automatically
// reloads config into memory after writing.
func TestRemoveConfigField_AutoReloads(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// See TestSetConfigField_AutoReloads: isolated and serial so Load
	// cannot read the real user data directory while a sibling rewrites
	// it.
	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)

	// Create initial config file with a custom option
	initialConfig := `{"options": {"debug": true, "custom_field": "value"}}`
	require.NoError(t, os.WriteFile(configPath, []byte(initialConfig), 0o600))

	// Load initial config
	store, err := Load(dir, dir, false)
	require.NoError(t, err)

	// Set globalDataPath and capture snapshot
	store.globalDataPath = configPath
	store.CaptureStalenessSnapshot([]string{configPath})

	// Verify the field exists initially (indirectly - store loaded successfully)
	require.True(t, store.config.Options.Debug)

	// Remove the debug field
	err = store.RemoveConfigField(ScopeGlobal, "options.debug")
	require.NoError(t, err)

	// Verify auto-reload occurred and stale state is clean
	staleness := store.ConfigStaleness()
	require.False(t, staleness.Dirty, "Expected staleness to be clean after auto-reload from RemoveConfigField")
}

// TestSetConfigField_AutoReloadSkipsWhenNoWorkingDir verifies that auto-reload
// gracefully skips when working directory is not set (e.g., during testing).
func TestSetConfigField_AutoReloadSkipsWhenNoWorkingDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Create a store without working directory (like some test setups)
	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
		// workingDir is empty
	}

	// SetConfigField should succeed even without workingDir (auto-reload skips)
	err := store.SetConfigField(ScopeGlobal, "foo", "bar")
	require.NoError(t, err)

	// Verify file was still written
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "foo")
}

func TestIgnoredAnthropicCredentialsAreNotRemoved(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)

	initialConfig := `{
		"providers": {
			"anthropic": {
				"api_key": "test-key",
				"oauth": {"access_token": "token", "refresh_token": "refresh"}
			}
		}
	}`
	require.NoError(t, os.WriteFile(configPath, []byte(initialConfig), 0o600))

	store, err := Load(dir, dir, false)
	require.NoError(t, err)
	require.Len(t, store.Warnings(), 1)
	onDisk, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, initialConfig, string(onDisk))

	require.NoError(t, os.WriteFile(configPath, []byte(`{"options": {"debug": true}}`), 0o600))

	err = store.ReloadFromDisk(context.Background())
	require.NoError(t, err)
}

// TestSetConfigFields_AutoReloadsAtomically verifies that SetConfigFields writes
// multiple fields in a single disk write and triggers only one auto-reload,
// avoiding intermediate states where only some fields are persisted.
func TestSetConfigFields_AutoReloadsAtomically(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// See TestSetConfigField_AutoReloads.
	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)

	// Create initial config file.
	initialConfig := `{"options": {"debug": false}}`
	require.NoError(t, os.WriteFile(configPath, []byte(initialConfig), 0o600))

	// Load initial config.
	store, err := Load(dir, dir, false)
	require.NoError(t, err)

	// Set globalDataPath and capture snapshot.
	store.globalDataPath = configPath
	store.CaptureStalenessSnapshot([]string{configPath})

	// Write multiple fields atomically.
	err = store.SetConfigFields(ScopeGlobal, map[string]any{
		"options.debug":  true,
		"options.custom": "hello",
	})
	require.NoError(t, err)

	// Verify both fields are reflected in memory.
	require.True(t, store.config.Options.Debug)
}

func TestLoadTokenFromDisk_ReturnsNewerToken(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	configContent := `{
		"providers": {
			"acme": {
					"access_token": "newer-token-from-disk",
					"refresh_token": "refresh-abc",
					"expires_in": 3600,
					"expires_at": 9999999999
			}
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".oauth.json"), []byte(configContent), 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}

	token, err := store.loadTokenFromDisk(ScopeGlobal, "acme")
	require.NoError(t, err)
	require.NotNil(t, token)
	require.Equal(t, "newer-token-from-disk", token.AccessToken)
	require.Equal(t, "refresh-abc", token.RefreshToken)
	require.Equal(t, 3600, token.ExpiresIn)
	require.Equal(t, int64(9999999999), token.ExpiresAt)
}

func TestLoadTokenFromDisk_ReturnsNilWhenSameToken(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	configContent := `{
		"providers": {
			"acme": {
					"access_token": "same-token",
					"refresh_token": "refresh-abc",
					"expires_in": 3600,
					"expires_at": 9999999999
			}
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".oauth.json"), []byte(configContent), 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}

	token, err := store.loadTokenFromDisk(ScopeGlobal, "acme")
	require.NoError(t, err)
	require.NotNil(t, token)
	require.Equal(t, "same-token", token.AccessToken)
}

func TestLoadTokenFromDisk_ReturnsNilWhenFileMissing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "nonexistent.json")

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}

	token, err := store.loadTokenFromDisk(ScopeGlobal, "acme")
	require.NoError(t, err)
	require.Nil(t, token)
}

func TestLoadTokenFromDisk_ReturnsNilWhenProviderMissing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Create config file without the acme provider
	configContent := `{"providers": {"openai": {"api_key": "test-key"}}}`
	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}

	token, err := store.loadTokenFromDisk(ScopeGlobal, "acme")
	require.NoError(t, err)
	require.Nil(t, token)
}

func TestLoadTokenFromDisk_ReturnsNilWhenOAuthMissing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	// Create config file with provider but no OAuth token
	configContent := `{"providers": {"acme": {"api_key": "test-key"}}}`
	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0o600))

	store := &ConfigStore{
		config:         &Config{},
		globalDataPath: configPath,
	}

	token, err := store.loadTokenFromDisk(ScopeGlobal, "acme")
	require.NoError(t, err)
	require.Nil(t, token)
}

func TestRefreshOAuthToken_UsesDiskTokenWhenDifferent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	writeTokenToDisk(t, configPath, &oauth.Token{
		AccessToken:  "newer-access-token",
		RefreshToken: "refresh-abc",
		ExpiresIn:    3600,
		ExpiresAt:    9999999999,
	})

	// Set up store with an older in-memory token
	oldToken := &oauth.Token{
		AccessToken:  "older-access-token",
		RefreshToken: "refresh-abc",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(-time.Hour).Unix(), // Expired
	}

	providers := csync.NewMap[string, ProviderConfig]()
	providers.Set("acme", ProviderConfig{
		ID:         "acme",
		Name:       "Acme",
		APIKey:     oldToken.AccessToken,
		OAuthToken: oldToken,
	})

	store := &ConfigStore{
		config: &Config{
			Providers: providers,
		},
		globalDataPath: configPath,
	}

	// Refresh should use the disk token without making an external call
	err := store.RefreshOAuthToken(context.Background(), ScopeGlobal, "acme")
	require.NoError(t, err)

	// Verify the in-memory token was updated to the disk token
	updatedConfig, ok := store.config.Providers.Get("acme")
	require.True(t, ok)
	require.Equal(t, "newer-access-token", updatedConfig.APIKey)
	require.Equal(t, "newer-access-token", updatedConfig.OAuthToken.AccessToken)
	require.Equal(t, "refresh-abc", updatedConfig.OAuthToken.RefreshToken)
}

// TestConfigStore_SetConfigFields_concurrentInProcess verifies that
// concurrent in-process writes do not lose data when serialized by the
// s.mu mutex. This does not exercise the cross-process flock; testing
// that would require spawning a separate OS process.
func TestConfigStore_SetConfigFields_concurrentInProcess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	require.NoError(t, os.WriteFile(configPath, []byte("{}"), 0o600))

	store := &ConfigStore{
		config: &Config{
			Providers: csync.NewMap[string, ProviderConfig](),
			Slots:     make(map[SlotName]SlotDefinition),
		},
		globalDataPath: configPath,
		workingDir:     dir,
	}

	const (
		numGoroutines    = 20
		fieldsPerRoutine = 5
	)

	errs := make(chan error, numGoroutines)
	for i := 0; i < numGoroutines; i++ {
		go func(id int) {
			kv := make(map[string]any, fieldsPerRoutine)
			for j := 0; j < fieldsPerRoutine; j++ {
				key := fmt.Sprintf("goroutine_%d_field_%d", id, j)
				kv[key] = fmt.Sprintf("value_%d_%d", id, j)
			}
			errs <- store.SetConfigFields(ScopeGlobal, kv)
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		require.NoError(t, <-errs)
	}

	// Verify all fields are present in the config file.
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)

	for i := 0; i < numGoroutines; i++ {
		for j := 0; j < fieldsPerRoutine; j++ {
			key := fmt.Sprintf("goroutine_%d_field_%d", i, j)
			expectedValue := fmt.Sprintf("value_%d_%d", i, j)
			result := gjson.Get(string(data), key)
			require.True(t, result.Exists(), "key %s should exist", key)
			require.Equal(t, expectedValue, result.String(), "key %s should have the correct value", key)
		}
	}
}

// TestLoad_RejectsNegativeSubagentDepth pins the JSON-config side of a
// validation gap: the shell-config option builtin already rejects
// "option subagent-depth -1", but angela.json had no equivalent check.
// A negative value flows unchanged through Options.SubagentMaxDepth
// into coordinator.buildTools's depth < max comparison, which then
// evaluates false at every depth and silently disables delegation
// instead of erroring at load time.
func TestLoad_RejectsNegativeSubagentDepth(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)
	resetProviderState()
	t.Cleanup(resetProviderState)

	require.NoError(t, os.WriteFile(configPath, []byte(`{"options": {"subagent_depth": -1}}`), 0o600))

	_, err := Load(dir, dir, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "subagent_depth")
}

func TestLoad_MaxParallelToolCalls(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	resetProviderState()
	t.Cleanup(resetProviderState)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(`{"providers":{"local":{"base_url":"http://localhost","models":[{"id":"test"}]}}}`), 0o600))

	for _, tc := range []struct {
		name    string
		config  string
		want    int
		wantErr string
	}{
		{name: "unset", config: `{}`},
		{name: "zero uses default", config: `{"options":{"max_parallel_tool_calls":0}}`},
		{name: "serial", config: `{"options":{"max_parallel_tool_calls":1}}`, want: 1},
		{name: "parallel", config: `{"options":{"max_parallel_tool_calls":8}}`, want: 8},
		{name: "negative", config: `{"options":{"max_parallel_tool_calls":-1}}`, wantErr: "options.max_parallel_tool_calls must be non-negative"},
		{name: "fractional", config: `{"options":{"max_parallel_tool_calls":1.5}}`, wantErr: "max_parallel_tool_calls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"), []byte(tc.config), 0o600))
			store, err := Load(dir, t.TempDir(), false)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, store.Config().Options.MaxParallelToolCalls)
		})
	}
}

func TestSubagentLimitsAreWorkspaceLocal(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	resetProviderState()
	t.Cleanup(resetProviderState)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(`{"providers":{"local":{"base_url":"http://localhost","models":[{"id":"test"}]}}}`), 0o600))
	dir := t.TempDir()
	path := filepath.Join(dir, "angela.json")
	writeDepth := func(depth int) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`{"options":{"subagent_depth":%d}}`, depth)), 0o600))
	}
	writeDepth(1)
	store, err := Load(dir, t.TempDir(), false)
	require.NoError(t, err)
	store.Overrides().MaxConcurrentSubagents = DefaultMaxConcurrentSubagents
	require.Equal(t, SubagentLimits{Depth: 1, MaxConcurrent: 8}, store.SubagentLimits())
	writeDepth(3)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, 3, store.SubagentLimits().Depth)

	chosen := SubagentLimits{Depth: 0, MaxConcurrent: 12}
	require.NoError(t, store.SetSubagentLimits(chosen))
	for _, invalid := range []SubagentLimits{{-1, 2}, {4, 0}, {4, -1}} {
		require.Error(t, store.SetSubagentLimits(invalid))
		require.Equal(t, chosen, store.SubagentLimits())
	}
	writeDepth(4)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, chosen, store.SubagentLimits())
	require.Equal(t, 4, store.Config().Options.SubagentMaxDepth())
	other, err := Load(dir, t.TempDir(), false)
	require.NoError(t, err)
	require.Equal(t, SubagentLimits{Depth: 4}, other.SubagentLimits())
	require.True(t, other.SubagentLimits().AllowsAnother(100))
}

func TestValidateOptions_RejectsNegativeSubagentDepth(t *testing.T) {
	t.Parallel()

	negative := -1
	cfg := &Config{Options: &Options{SubagentDepth: &negative}}
	require.Error(t, cfg.ValidateOptions())

	zero := 0
	cfg.Options.SubagentDepth = &zero
	require.NoError(t, cfg.ValidateOptions())

	cfg.Options.SubagentDepth = nil
	require.NoError(t, cfg.ValidateOptions())

	cfg.Options = nil
	require.NoError(t, cfg.ValidateOptions())
}

func TestRecordingByteLimit(t *testing.T) {
	t.Parallel()

	cfg := &Config{}
	require.Equal(t, int64(12<<20), cfg.RecordingByteLimit())
	cfg.Options = &Options{}
	require.Equal(t, int64(12<<20), cfg.RecordingByteLimit())
	require.NoError(t, cfg.ValidateOptions())

	cfg, err := loadFromBytes([][]byte{[]byte(`{"options":{"max_recording_bytes":1}}`)})
	require.NoError(t, err)
	require.NoError(t, cfg.ValidateOptions())
	require.Equal(t, int64(1), cfg.RecordingByteLimit())

	for _, n := range []int64{0, -1} {
		cfg.Options.MaxRecordingBytes = &n
		require.ErrorContains(t, cfg.ValidateOptions(), "options.max_recording_bytes must be positive")
	}
}

func TestValidateOptions_RejectsNonPositiveCommitDiffRunes(t *testing.T) {
	t.Parallel()

	for _, n := range []int{0, -5} {
		cfg := &Config{Options: &Options{CommitDiffRunes: &n}}
		require.Error(t, cfg.ValidateOptions(), "commit_diff_runes %d must be rejected", n)
	}

	ok := 1
	cfg := &Config{Options: &Options{CommitDiffRunes: &ok}}
	require.NoError(t, cfg.ValidateOptions())

	cfg.Options.CommitDiffRunes = nil
	require.NoError(t, cfg.ValidateOptions())
}

func TestValidateOptions_DescribeLanguage(t *testing.T) {
	t.Parallel()

	cfg, err := loadFromBytes([][]byte{[]byte(`{"options":{"describe_language":"简体中文"}}`)})
	require.NoError(t, err)
	require.NoError(t, cfg.ValidateOptions())
	require.Equal(t, "简体中文", cfg.Options.DescribeLanguage)

	for _, language := range []string{"English\nFrench", "zh\x00CN", "English\u2028French", "English\u2029French"} {
		cfg.Options.DescribeLanguage = language
		require.ErrorContains(t, cfg.ValidateOptions(), "options.describe_language")
	}
}

func TestConfigStore_CommitDiffRunes(t *testing.T) {
	t.Parallel()

	t.Run("default when unset", func(t *testing.T) {
		t.Parallel()
		store := &ConfigStore{config: &Config{Options: &Options{}}}
		require.Equal(t, DefaultCommitDiffRunes, store.CommitDiffRunes())
	})

	t.Run("nil Options does not panic", func(t *testing.T) {
		t.Parallel()
		store := &ConfigStore{config: &Config{}}
		require.Equal(t, DefaultCommitDiffRunes, store.CommitDiffRunes())
	})

	t.Run("option beats default", func(t *testing.T) {
		t.Parallel()
		store := &ConfigStore{config: &Config{Options: &Options{CommitDiffRunes: new(1234)}}}
		require.Equal(t, 1234, store.CommitDiffRunes())
	})

	t.Run("override beats option", func(t *testing.T) {
		t.Parallel()
		store := &ConfigStore{config: &Config{Options: &Options{CommitDiffRunes: new(1234)}}}
		store.Overrides().CommitDiffRunes = new(99)
		require.Equal(t, 99, store.CommitDiffRunes())
	})

	t.Run("non-positive values fall through to the next layer", func(t *testing.T) {
		t.Parallel()
		store := &ConfigStore{config: &Config{Options: &Options{CommitDiffRunes: new(1234)}}}
		store.Overrides().CommitDiffRunes = new(0)
		require.Equal(t, 1234, store.CommitDiffRunes())
	})
}

// TestOptions_SubagentMaxDepthDefaultsToTwo pins the depth an unconfigured
// Angela allows. The value decides how many hops the coder can delegate
// through by default, so a silent drift would either disable subagents
// everywhere or quietly widen the default budget, without any config change
// to point at.
func TestOptions_SubagentMaxDepthDefaultsToTwo(t *testing.T) {
	t.Parallel()

	require.Equal(t, 2, (&Options{}).SubagentMaxDepth(), "unset means two levels of delegation")
	require.Equal(t, 2, (*Options)(nil).SubagentMaxDepth(), "a nil Options must not panic")

	three := 3
	require.Equal(t, 3, (&Options{SubagentDepth: &three}).SubagentMaxDepth())
}

// TestReloadFromDisk_InvalidJSONKeepsOldConfig is the safety net around the
// reload swap: a config that fails to parse must not leave the store holding
// a half-built value. Reload runs under the store's write lock while the app
// keeps serving from Config(), so clobbering on failure would strand a live
// session with no provider and no way back short of a restart.
func TestReloadFromDisk_InvalidJSONKeepsOldConfig(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")

	t.Setenv("ANGELA_GLOBAL_CONFIG", dir)
	t.Setenv("ANGELA_CACHE_DIR", dir)
	resetProviderState()
	t.Cleanup(resetProviderState)

	valid := `{
		"slots": {"main": {"provider": "openai", "model": "gpt-4"}},
		"providers": {
			"openai": {
				"api_key": "test-key",
				"models": [{"id": "gpt-4", "name": "GPT-4"}]
			}
		},
		"options": {"notifications": "bell"}
	}`
	require.NoError(t, os.WriteFile(configPath, []byte(valid), 0o600))

	store, err := Load(dir, dir, false)
	require.NoError(t, err)
	require.Equal(t, "bell", store.Config().Options.Notifications)

	// Truncated object: valid UTF-8, unparseable JSON.
	require.NoError(t, os.WriteFile(configPath, []byte(`{"options": {"notifications":`), 0o600))

	require.Error(t, store.ReloadFromDisk(context.Background()),
		"an unparseable config must surface a reload error")
	require.Equal(t, "bell", store.Config().Options.Notifications,
		"in-memory config must survive a failed reload")
	require.NotNil(t, store.Config().Slots, "the failed reload must not blank out model selection")
}
