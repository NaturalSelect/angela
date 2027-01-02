package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

func isolateConfigStack(t *testing.T) (project, workspace string) {
	t.Helper()
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_CACHE_DIR", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	resetProviderState()
	t.Cleanup(resetProviderState)
	// NOTE: The worker discovers project files from os.Getwd().
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return project, t.TempDir()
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
	write(filepath.Join(project, "angela.json"), `{"yolo":true,"Sandbox":false}`)
	write(filepath.Join(workspace, "angela.json"), `{"YOLO":true,"sandbox":false}`)
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.False(t, store.Config().Yolo)
	require.True(t, store.Config().Sandbox)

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
	write(filepath.Join(project, "angela.json"), `{"sandbox":true}`)
	write(filepath.Join(workspace, "angela.json"), `{"Sandbox":true}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.Config().Yolo)
	require.False(t, store.Config().Sandbox)
}

func TestStartupSkipsEmptyConfigLayers(t *testing.T) {
	project, _ := isolateConfigStack(t)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(`{"sandbox":true,"options":{"data_directory":"state"}}`), 0o600))
	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), nil, 0o600))
	startup, err := ReadSandboxStartup()
	require.NoError(t, err)
	require.True(t, startup.Enabled)
	worker := startConfigWorker(t, project)
	selection, err := WorkspaceDataDirectory(t.Context(), worker, project, startup.DataDirectory)
	require.NoError(t, err)
	require.Equal(t, "state", selection.Path)
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(`{`), 0o600))
	_, err = WorkspaceDataDirectory(t.Context(), worker, project, startup.DataDirectory)
	require.ErrorContains(t, err, "angela.json")
}

func TestRelativeGlobalConfigUsesWorkingDirectory(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Chdir(t.TempDir())
	t.Setenv("ANGELA_GLOBAL_CONFIG", "./settings")
	require.NoError(t, os.Mkdir("settings", 0o700))
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(`{"sandbox":false}`), 0o600))
	dir := filepath.Join(project, "settings")
	path := filepath.Join(dir, "angela.json")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(path, []byte(`{"sandbox":true,"options":{"data_directory":"state"}}`), 0o600))
	beforeChdir, err := ReadSandboxStartupAt(project)
	require.NoError(t, err)
	require.Equal(t, dir, beforeChdir.GlobalDirectory)
	require.True(t, beforeChdir.Enabled)
	require.Equal(t, "state", beforeChdir.DataDirectory)
	worker := startConfigWorker(t, project)
	store, err := LoadWorkspace(t.Context(), project, workspace, false, worker)
	require.NoError(t, err)
	require.Equal(t, []string{path}, store.LoadedPaths())
	require.True(t, store.Config().Sandbox)

	t.Chdir(project)
	require.Equal(t, dir, GlobalWorkspaceDir())
	require.Equal(t, path, GlobalConfig())
	require.Equal(t, filepath.Join(dir, ".angela.json"), GlobalPrivateConfig())
	startup, err := ReadSandboxStartup()
	require.NoError(t, err)
	require.Equal(t, beforeChdir, startup)

	t.Run("symlink still rejected", func(t *testing.T) {
		if err := os.Symlink(dir, "alias"); err != nil {
			t.Skip(err)
		}
		t.Setenv("ANGELA_GLOBAL_CONFIG", "./alias")
		_, err := LoadWorkspace(t.Context(), project, workspace, false, worker)
		require.Error(t, err)
	})
}

func TestReadSandboxStartupTrustedLayers(t *testing.T) {
	t.Chdir(t.TempDir())
	writeGlobalConfig(t, `{
		"SaNdBoX":true, "Options":{"DATA_DIRECTORY":"old"},
		"permissions":{"rules":[{"action":"allow","tool":"read","pattern":"~/notes/**"}]}
	}`)
	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), []byte(`{
		"SANDBOX":false, "options":{"data_directory":"state"},
		"Permissions":{"RULES":[{"ACTION":"allow","TOOL":"Edit","PATTERN":"keys/file"}]}
	}`), 0o600))

	// NOTE: Invalid project or workspace layers must not affect startup.
	require.NoError(t, os.Mkdir("state", 0o700))
	require.NoError(t, os.Mkdir(".angela", 0o700))
	for _, path := range []string{"angela.json", ".angela.json", "state/angela.json", ".angela/angela.json"} {
		require.NoError(t, os.WriteFile(path, []byte(`{`), 0o600))
	}
	startup, err := ReadSandboxStartup()
	require.NoError(t, err)
	require.False(t, startup.Enabled)
	require.Equal(t, "state", startup.DataDirectory)
	require.NotNil(t, startup.Permissions)
	require.Equal(t, []permission.Rule{
		{Action: permission.RuleAllow, Tool: "read", Pattern: home.Dir() + "/notes/**"},
		{Action: permission.RuleAllow, Tool: "Edit", Pattern: "keys/file"},
	}, startup.Permissions.Rules)

	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), []byte(`{"sandbox":null,"options":{},"permissions":{"rules":[]}}`), 0o600))
	startup, err = ReadSandboxStartup()
	require.NoError(t, err)
	require.True(t, startup.Enabled)
	require.Equal(t, "old", startup.DataDirectory)
	require.Len(t, startup.Permissions.Rules, 1)
}

func TestSandboxDenyTrustedLayers(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Chdir(project)
	for path, text := range map[string]string{
		GlobalConfig(): `{"permissions":{"rules":[
			{"action":"deny","tool":"read","pattern":"~/first/**"},
			{"action":"deny","tool":"edit","pattern":"$(echo ran > sentinel)"},
			{"action":"deny","tool":"read","pattern":"$HOME/private"}
		]}}`,
		GlobalPrivateConfig(): `{"Permissions":{"RULES":[
			{"action":"deny","tool":"Read","pattern":"~/first/**"},
			{"action":"deny","mode":"path","pattern":"second"}
		]}}`,
		filepath.Join(project, "angela.json"):   `{"permissions":{"rules":[{"action":"deny","tool":"edit","pattern":"project"}]}}`,
		filepath.Join(workspace, "angela.json"): `{"permissions":{"rules":[{"action":"deny","tool":"read","pattern":"workspace"}]}}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	}
	startup, err := ReadSandboxStartup()
	require.NoError(t, err)
	require.True(t, startup.Enabled)
	require.NoFileExists(t, "sentinel")
	require.NotNil(t, startup.Permissions)
	cfg := sandbox.Config{Deny: []string{"existing"}}
	require.True(t, startup.Permissions.AddSandboxPaths(&cfg, project))
	require.Equal(t, []string{"existing", filepath.Join(home.Dir(), "first"), "second"}, cfg.Deny)
	require.False(t, startup.Permissions.AddSandboxPaths(&cfg, project))
}

func TestReadSandboxStartupStaticPathsOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ANGELA_STARTUP_TEST", "unchanged")
	require.NoError(t, os.WriteFile(".env", []byte("ANGELA_STARTUP_TEST=dotenv\n"), 0o600))
	writeGlobalConfig(t, `{
		"sandbox":true,
		"env":{"ANGELA_STARTUP_TEST":"$(echo ran > sentinel)"},
		"providers":{"example":{"api_key":"$(echo ran > sentinel)"}},
		"permissions":{"allowed_tools":["Edit"],"rules":[
			{"action":"allow","tool":"write","pattern":"static/**"},
			{"action":"allow","tool":"edit","pattern":"$(echo ran > sentinel)/**"},
			{"action":"allow","tool":"read","pattern":"prefix/$ANGELA_STARTUP_TEST/**"},
			{"action":"allow","tool":"read","pattern":"${HOME}/file"},
			{"action":"allow","tool":"read","pattern":"%USERPROFILE%/file"},
			{"action":"allow","tool":"read","pattern":"\u0060echo ran > sentinel\u0060/**"},
			{"action":"allow","tool":"read","pattern":"~other/file"},
			{"action":"ask","tool":"read","pattern":"ask/**"},
			{"action":"deny","tool":"edit","pattern":"deny/**"},
			{"action":"allow","tool":"execute","pattern":"other/**"}
		]}
	}`)
	startup, err := ReadSandboxStartup()
	require.NoError(t, err)
	require.True(t, startup.Enabled)
	require.Equal(t, "unchanged", os.Getenv("ANGELA_STARTUP_TEST"))
	require.NoFileExists(t, "sentinel")
	require.Equal(t, &Permissions{Rules: []permission.Rule{
		{Action: permission.RuleAllow, Tool: "write", Pattern: "static/**"},
		{Action: permission.RuleDeny, Tool: "edit", Pattern: "deny/**"},
	}}, startup.Permissions)
}

func TestReadSandboxStartupErrors(t *testing.T) {
	writeGlobalConfig(t, `{"sandbox":true}`)
	private := GlobalPrivateConfig()
	for _, data := range []string{
		`{`, `{"sandbox":"no","SANDBOX":false}`, `{"sandbox_deny":"secret"}`,
		`{"options":{"data_directory":42}}`, `{"permissions":{"rules":false}}`,
	} {
		require.NoError(t, os.WriteFile(private, []byte(data), 0o600))
		_, err := ReadSandboxStartup()
		require.ErrorContains(t, err, private)
	}
	require.NoError(t, os.Remove(private))
	require.NoError(t, os.Mkdir(private, 0o700))
	_, err := ReadSandboxStartup()
	require.ErrorContains(t, err, private)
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

func TestStartupFlagsKeepTrustedOrderWithProjectAlias(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	primary, private := GlobalConfig(), GlobalPrivateConfig()
	require.NoError(t, os.WriteFile(primary, []byte(`{"yolo":true,"sandbox":false}`), 0o600))
	require.NoError(t, os.WriteFile(private, []byte(`{"yolo":false,"sandbox":true}`), 0o600))
	alias := filepath.Join(project, "angela.json")
	if err := os.Symlink(primary, alias); err != nil {
		t.Skip(err)
	}
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.Equal(t, []string{private, alias}, store.LoadedPaths())
	require.False(t, store.Config().Yolo)
	require.True(t, store.Config().Sandbox)

	require.NoError(t, os.Remove(private))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.Config().Yolo)
	require.False(t, store.Config().Sandbox)
}

func TestPrivateLayerProjectAliasIsUntrusted(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	private := GlobalPrivateConfig()
	require.NoError(t, os.WriteFile(private, []byte(`{"Yolo":true,"SANDBOX":false,"options":{"remote":{"tailscale_auth_key":"not-trusted"},"disabled_tools":["Read"]}}`), 0o600))
	local := filepath.Join(project, "angela.json")
	if err := os.Symlink(private, local); err != nil {
		t.Skip(err)
	}
	direct, err := Load(project, workspace, false)
	require.NoError(t, err)
	protected, err := LoadWorkspace(t.Context(), project, workspace, false, startConfigWorker(t, project))
	require.NoError(t, err)
	require.NoError(t, os.Remove(local))
	require.NoError(t, os.WriteFile(local, []byte(`{}`), 0o600))
	for _, store := range []*ConfigStore{direct, protected} {
		require.Equal(t, []string{local}, store.LoadedPaths())
		require.True(t, store.Config().Yolo)
		require.False(t, store.Config().Sandbox)
		require.Empty(t, store.Config().Options.Remote.ResolvedTailscaleAuthKey())
		require.Equal(t, []string{"Read"}, store.Config().Options.DisabledTools)
		require.Equal(t, []string{local}, store.ConfigStaleness().Changed)
	}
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
