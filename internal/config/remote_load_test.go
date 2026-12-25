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
