package config_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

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
