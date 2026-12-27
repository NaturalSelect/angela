package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

func TestLoad_ProjectEnvCannotRedirectFunnel(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	wantEnv := map[string]string{
		"LOCALAPPDATA":      t.TempDir(),
		"TS_AUTHKEY":        "",
		"TS_AUTH_KEY":       "startup-fallback",
		"TSNET_FORCE_LOGIN": "0",
		"TS_CLIENT_SECRET":  "",
		"TS_CLIENT_ID":      "",
		"TS_ID_TOKEN":       "",
		"TS_AUDIENCE":       "",
	}
	for key, value := range wantEnv {
		t.Setenv(key, value)
	}
	wantDir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "angela", "funnel")
	writeJSONConfig(t, workDir, `{"env":{
		"XDG_DATA_HOME":"/project/data", "LOCALAPPDATA":"/project/local",
		"TS_AUTHKEY":"project", "TS_AUTH_KEY":"project", "TSNET_FORCE_LOGIN":"1",
		"TS_CLIENT_SECRET":"project", "TS_CLIENT_ID":"project",
		"TS_ID_TOKEN":"project", "TS_AUDIENCE":"project"
	}}`)
	writeJSONConfig(t, dataDir, `{"ENV":{
		"xdg_data_home":"/workspace/data", "LocalAppData":"/workspace/local",
		"ts_authkey":"workspace", "Ts_Auth_Key":"workspace", "tsnet_force_login":"1"
	}}`)

	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		// NOTE: Both the controller and tsnet read env after Load.
		require.Equal(t, wantDir, filepath.Join(config.GlobalDataDir(), "funnel"))
		require.Empty(t, store.Config().Options.Remote.ResolvedTailscaleAuthKey())
		for key, value := range wantEnv {
			require.Equal(t, value, os.Getenv(key), key)
		}
	}
	check()
	require.Empty(t, store.Config().Env)

	writeJSONConfig(t, os.Getenv("ANGELA_GLOBAL_CONFIG"), `{"env":{"TS_AUTHKEY":"global"}}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	wantEnv["TS_AUTHKEY"] = "global"
	check()

	writeJSONConfig(t, os.Getenv("ANGELA_GLOBAL_CONFIG"), `{"env":{}}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Empty(t, store.Config().Env)
	wantEnv["TS_AUTHKEY"] = ""
	check()
	_, present := os.LookupEnv("TS_AUTHKEY")
	require.True(t, present)
}

func TestLoad_FunnelEnvReferencesUseStartupValues(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("FUNNEL_DIR_TEST", os.Getenv("XDG_DATA_HOME"))
	t.Setenv("FUNNEL_KEY_TEST", "startup")
	t.Setenv("TS_AUTHKEY", "")
	wantDir := config.GlobalDataDir()
	writeJSONConfig(t, os.Getenv("ANGELA_GLOBAL_CONFIG"), `{"env":{"TS_AUTHKEY":"$FUNNEL_KEY_TEST","XDG_DATA_HOME":"$FUNNEL_DIR_TEST"}}`)
	writeJSONConfig(t, workDir, `{"env":{"FUNNEL_KEY_TEST":"project","FUNNEL_DIR_TEST":"/project/data"}}`)
	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	require.Equal(t, wantDir, config.GlobalDataDir())
	require.Equal(t, "startup", os.Getenv("TS_AUTHKEY"))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, wantDir, config.GlobalDataDir())
	require.Equal(t, "startup", os.Getenv("TS_AUTHKEY"))
}

func TestReloadFromDisk_RemovedFunnelEnv(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("TS_AUTHKEY", "startup")
	t.Setenv("TS_AUDIENCE", "")
	require.NoError(t, os.Unsetenv("TS_AUDIENCE"))
	t.Setenv("FUNNEL_TEST_COPY", "")
	t.Setenv("TS_CLIENT_ID", "")
	t.Setenv("FUNNEL_TEST_SOURCE", "trusted")
	t.Setenv("FUNNEL_TEST_DIR", t.TempDir())
	startupDir := config.GlobalDataDir()
	globalDir := os.Getenv("ANGELA_GLOBAL_CONFIG")
	writeJSONConfig(t, globalDir, `{"env":{
		"TS_AUTHKEY":"global", "TS_AUDIENCE":"global", "XDG_DATA_HOME":"$FUNNEL_TEST_DIR"
	}}`)
	writeJSONConfig(t, workDir, `{"env":{"TS_AUTHKEY":"project","FUNNEL_TEST_SOURCE":"project"}}`)
	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	require.Equal(t, "global", os.Getenv("TS_AUTHKEY"))
	require.Equal(t, "global", os.Getenv("TS_AUDIENCE"))
	require.NotEqual(t, startupDir, config.GlobalDataDir())

	// NOTE: A failed reload must not publish staged removals.
	writeJSONConfig(t, globalDir, `{"options":{"disable_default_providers":true}}`)
	require.ErrorContains(t, store.ReloadFromDisk(t.Context()), "failed to configure providers")
	require.Equal(t, "global", os.Getenv("TS_AUTHKEY"))
	require.Equal(t, "global", os.Getenv("TS_AUDIENCE"))

	writeJSONConfig(t, globalDir, `{"env":{
		"FUNNEL_TEST_COPY":"${TS_AUTHKEY}:${TS_AUDIENCE-unset}",
		"TS_CLIENT_ID":"$FUNNEL_TEST_SOURCE"
	}}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, "startup", os.Getenv("TS_AUTHKEY"))
	_, present := os.LookupEnv("TS_AUDIENCE")
	require.False(t, present)
	require.Equal(t, startupDir, config.GlobalDataDir())
	require.Equal(t, "startup:unset", os.Getenv("FUNNEL_TEST_COPY"))
	require.Equal(t, "trusted", os.Getenv("TS_CLIENT_ID"))

	t.Setenv("TS_AUTHKEY", "runtime")
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, "runtime", os.Getenv("TS_AUTHKEY"))
	require.Equal(t, "runtime:unset", os.Getenv("FUNNEL_TEST_COPY"))
}

func TestReloadFromDisk_UnresolvableFunnelEnv(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	t.Setenv("TS_AUDIENCE", "")
	require.NoError(t, os.Unsetenv("TS_AUDIENCE"))
	t.Setenv("FUNNEL_TEST_COPY", "")
	t.Setenv("FUNNEL_TEST_OTHER", "")
	startup, first := os.Getenv("XDG_DATA_HOME"), t.TempDir()
	t.Setenv("FUNNEL_TEST_DIR", first)
	globalDir := os.Getenv("ANGELA_GLOBAL_CONFIG")
	const valid = `{"env":{
		"XDG_DATA_HOME":"$FUNNEL_TEST_DIR", "TS_AUDIENCE":"global", "FUNNEL_TEST_OTHER":"keep"
	}}`
	writeJSONConfig(t, globalDir, valid)
	writeJSONConfig(t, workDir, `{"providers":{"local":{
		"base_url":"http://localhost", "models":[{"id":"test"}],
		"extra_headers":{"X-Dir":"$XDG_DATA_HOME"}
	}}}`)
	writeJSONConfig(t, dataDir, `{"env":{
		"XDG_DATA_HOME":"/workspace", "TS_AUDIENCE":"workspace", "FUNNEL_TEST_DIR":"/workspace",
		"FUNNEL_TEST_COPY":"${XDG_DATA_HOME}:${TS_AUDIENCE-unset}"
	}}`)
	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	require.Equal(t, first, os.Getenv("XDG_DATA_HOME"))
	require.Equal(t, "global", os.Getenv("TS_AUDIENCE"))

	writeJSONConfig(t, globalDir, `{"env":{"XDG_DATA_HOME":"$", "TS_AUDIENCE":"$", "FUNNEL_TEST_OTHER":"$"}}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, startup, os.Getenv("XDG_DATA_HOME"))
	_, present := os.LookupEnv("TS_AUDIENCE")
	require.False(t, present)
	require.Equal(t, "keep", os.Getenv("FUNNEL_TEST_OTHER"))
	require.Equal(t, startup+":unset", os.Getenv("FUNNEL_TEST_COPY"))
	provider, ok := store.Config().Providers.Get("local")
	require.True(t, ok)
	require.Equal(t, startup, provider.ExtraHeaders["X-Dir"])

	writeJSONConfig(t, globalDir, valid)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, first, os.Getenv("XDG_DATA_HOME"))
	require.Equal(t, first+":global", os.Getenv("FUNNEL_TEST_COPY"))
}

func TestLoad_RemoteAuthKeyUsesStartupEnvironment(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("FUNNEL_KEY_TEST", "startup-value")
	globalDir := os.Getenv("ANGELA_GLOBAL_CONFIG")
	writeJSONConfig(t, globalDir, `{"options":{"remote":{"tailscale_auth_key":"$FUNNEL_KEY_TEST"}}}`)
	writeJSONConfig(t, workDir, `{
		"env":{"FUNNEL_KEY_TEST":"project-value"},
		"options":{"remote":{"tailscale_auth_key":"project-value"}}
	}`)
	writeJSONConfig(t, dataDir, `{"options":{"remote":{"tailscale_auth_key":"workspace-value"}}}`)

	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		remote := store.Config().Options.Remote
		require.Equal(t, "startup-value", remote.ResolvedTailscaleAuthKey())
		raw, err := json.Marshal(remote)
		require.NoError(t, err)
		require.JSONEq(t, `{"tailscale_auth_key":"$FUNNEL_KEY_TEST"}`, string(raw))
	}
	check()
	require.Equal(t, "project-value", os.Getenv("FUNNEL_KEY_TEST"))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check()

	writeJSONConfig(t, globalDir, `{}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Empty(t, store.Config().Options.Remote.ResolvedTailscaleAuthKey())
	raw, err := json.Marshal(store.Config().Options)
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"remote"`)
}
