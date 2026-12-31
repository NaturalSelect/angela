package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func isolateConfigStack(t *testing.T) (project, workspace string) {
	t.Helper()
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_CACHE_DIR", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	resetProviderState()
	t.Cleanup(resetProviderState)
	return t.TempDir(), t.TempDir()
}

func TestGlobalPrivateLayer(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	primary, private := GlobalConfig(), GlobalPrivateConfig()
	require.Equal(t, filepath.Join(os.Getenv("ANGELA_GLOBAL_CONFIG"), ".angela.json"), private)
	local := filepath.Join(project, "angela.json")
	state := filepath.Join(workspace, "angela.json")
	for path, contents := range map[string]string{
		primary: `{"options":{"notifications":"bell","disabled_tools":["Bash"]},"agents":{"coder":{"allowed_tools":["read","edit"]}},"slots":{"other":{"provider":"a","model":"old"}}}`,
		private: `{"options":{"debug":true,"notifications":"osc","disabled_tools":["Read"],"remote":{"tailscale_auth_key":"private"}},"agents":{"coder":{"allowed_tools":["read"]}},"slots":{"other":{"provider":"a","model":"new"}},"mcp":{"private":{"type":"http","url":"$(echo private)"}}}`,
		local:   `{"options":{"debug":false,"initialize_as":"PROJECT.md","remote":{"tailscale_auth_key":"project"}}}`,
		state:   `{"options":{"initialize_as":"STATE.md"}}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	}
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		require.Equal(t, []string{primary, private, local, state}, store.LoadedPaths())
		cfg := store.Config()
		require.False(t, cfg.Options.Debug)
		require.Equal(t, "osc", cfg.Options.Notifications)
		require.Equal(t, "STATE.md", cfg.Options.InitializeAs)
		require.Equal(t, "private", cfg.Options.Remote.ResolvedTailscaleAuthKey())
		require.Equal(t, []string{"Bash", "Read"}, cfg.Options.DisabledTools)
		require.Equal(t, []string{"read"}, cfg.AgentConfigs["coder"].AllowedTools.Tools)
		model, ok := cfg.ModelForSlot("other")
		require.True(t, ok)
		require.Equal(t, "new", model.Model)
		url, err := store.MCPFieldResolver("private", "url").ResolveValue(cfg.MCP["private"].URL)
		require.NoError(t, err)
		require.Equal(t, "private", url)
	}
	check()
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check()
}

func TestStartupDefaultsTrust(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	write := func(path, settings string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(settings), 0o600))
	}
	write(filepath.Join(project, "angela.json"), `{"yolo":true,"Sandbox":true}`)
	write(filepath.Join(workspace, "angela.json"), `{"YOLO":true,"sandbox":true}`)
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.False(t, store.Config().Yolo)
	require.False(t, store.Config().Sandbox)

	write(GlobalConfig(), `{"yolo":true,"sandbox":true}`)
	write(filepath.Join(project, "angela.json"), `{"yolo":false,"SANDBOX":false}`)
	write(filepath.Join(workspace, "angela.json"), `{"Yolo":false,"sandbox":false}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.Config().Yolo)
	require.True(t, store.Config().Sandbox)

	write(GlobalPrivateConfig(), `{"yolo":false}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.False(t, store.Config().Yolo)
	require.True(t, store.Config().Sandbox)

	write(GlobalPrivateConfig(), `{"sandbox":false}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.Config().Yolo)
	require.False(t, store.Config().Sandbox)
}

func TestPrivateLayerStaleness(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("ANGELA_GLOBAL_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	private := GlobalPrivateConfig()
	require.Equal(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "angela", ".angela.json"), private)
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.False(t, store.ConfigStaleness().Dirty)
	require.NoError(t, os.MkdirAll(filepath.Dir(private), 0o700))
	require.NoError(t, os.WriteFile(private, []byte(`{"options":{"debug":true}}`), 0o600))
	require.Contains(t, store.ConfigStaleness().Changed, private)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, []string{private}, store.LoadedPaths())
	require.True(t, store.Config().Options.Debug)
	require.False(t, store.ConfigStaleness().Dirty)
	require.NoError(t, os.Remove(private))
	require.Contains(t, store.ConfigStaleness().Missing, private)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.False(t, store.Config().Options.Debug)
}

func TestTypedWriteKeepsPendingPrivateChange(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), []byte(`{"options":{"debug":true}}`), 0o600))
	require.NoError(t, store.SetCompactMode(ScopeGlobal, true))
	require.Equal(t, []string{GlobalPrivateConfig()}, store.ConfigStaleness().Changed)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.Config().Options.Debug)
}

func TestTypedWriteKeepsExternalEditInSameFile(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	path := GlobalPrivateConfig()
	require.NoError(t, os.WriteFile(path, []byte(`{"options":{"tui":{"compact_mode":false}}}`), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(`{"options":{"debug":true,"tui":{"compact_mode":false}}}`), 0o600))
	require.NoError(t, store.SetCompactMode(ScopeGlobal, true))
	require.Contains(t, store.ConfigStaleness().Changed, path)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.Config().Options.Debug)
	require.True(t, store.Config().Options.TUI.CompactMode)
}

func TestLegacyMCPOrphansAfterMerge(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	legacy := `{"MCP":{"orphan":{"OAUTH_TOKEN":{},"timeout":12},"inherited":{"oauth_token":{},"timeout":18},"later":{"oauth_token":{},"timeout":24}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(`{"MCP":{"inherited":{"type":"stdio","command":"test"}}}`), 0o600))
	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), []byte(legacy), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), []byte(`{"mcp":{"later":{"type":"http","url":"https://example.test"}}}`), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	servers := store.Config().MCP
	require.NotContains(t, servers, "orphan")
	require.Equal(t, "test", servers["inherited"].Command)
	require.Equal(t, 18, servers["inherited"].Timeout)
	require.Equal(t, MCPHttp, servers["later"].Type)
	require.Equal(t, 24, servers["later"].Timeout)
}

func TestPrivateLayerProjectAliasIsUntrusted(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	private := GlobalPrivateConfig()
	require.NoError(t, os.WriteFile(private, []byte(`{"options":{"remote":{"tailscale_auth_key":"not-trusted"},"disabled_tools":["Read"]}}`), 0o600))
	local := filepath.Join(project, "angela.json")
	if err := os.Symlink(private, local); err != nil {
		t.Skip(err)
	}
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.Equal(t, []string{local}, store.LoadedPaths())
	require.Empty(t, store.Config().Options.Remote.ResolvedTailscaleAuthKey())
	require.Equal(t, []string{"Read"}, store.Config().Options.DisabledTools)
}

func TestLoadLeavesLegacyConfigUntouched(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	shared := `{"options":{"disable_notifications":true},"providers":{"openai":{"api_key":"static"}},"slots":{"main":{"provider":"missing","model":"gone"}}}`
	private := `{
		"options":{"notification_style":"bell","disable_notifications":true},
		"providers":{"openai":{"api_key":"old-access","oauth":{"access_token":"old-access"}},"anthropic":{"api_key":"keep","oauth":{"access_token":"other-access"}}},
		"mcp":{"stdio":{"type":"stdio","command":"npx"},"malformed":{"command":"npx","oauth_token":false},"orphan":{"oauth_token":{"access_token":"old-mcp"}},"real":{"type":"http","url":"https://example.com","oauth":true,"oauth_token":{"access_token":"old-mcp"}}}
	}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(shared), 0o600))
	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), []byte(private), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	cfg := store.Config()
	require.Equal(t, "bell", cfg.Options.Notifications)
	for id, key := range map[string]string{"openai": "static", "anthropic": "keep"} {
		provider, ok := cfg.Providers.Get(id)
		require.True(t, ok)
		require.Nil(t, provider.OAuthToken)
		require.Equal(t, key, provider.APIKey)
	}
	require.NotContains(t, cfg.MCP, "orphan")
	require.True(t, cfg.MCP["real"].OAuth)
	require.Equal(t, MCPStdio, cfg.MCP["stdio"].Type)
	require.Equal(t, "npx", cfg.MCP["malformed"].Command)
	warnings := store.Warnings()
	require.Len(t, warnings, 2)
	for _, warning := range warnings {
		require.Contains(t, warning, GlobalPrivateConfig())
		require.Contains(t, warning, "log in again")
		require.NotContains(t, warning, "old-")
		require.NotContains(t, warning, "other-access")
	}
	warnings[0] = "modified"
	require.NotContains(t, store.Warnings(), "modified")
	for path, want := range map[string]string{GlobalConfig(): shared, GlobalPrivateConfig(): private} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), []byte(`{"options":{"notifications":"native","notification_style":"osc"}}`), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Empty(t, store.Warnings())
	require.Equal(t, "native", store.Config().Options.Notifications)
	require.NotContains(t, strings.Join(store.LoadedPaths(), " "), ".oauth.json")
}
