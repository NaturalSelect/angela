package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/oauth"
)

func TestProviderEnvSeparatesMergedExpansion(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	// NOTE: A dollar sign in a resolved global URL must remain literal.
	t.Setenv("BUILD_ROOT", "https://startup.example.test/$LITERAL")
	t.Setenv("LITERAL", "expanded")
	t.Setenv("OUTPUT_DIR", "")
	const global = `{
		"env":{"OUTPUT_DIR":"$BUILD_ROOT/bin"},
		"providers":{"gateway":{
			"base_url":"$OUTPUT_DIR", "api_key":"fixture", "models":[{"id":"m"}],
			"extra_headers":{"X-Output":"$OUTPUT_DIR"}
		}}
	}`
	const local = `{"env":{"BUILD_ROOT":"https://project.example.test"}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		p, ok := store.Config().Providers.Get("gateway")
		require.True(t, ok)
		require.Equal(t, "https://project.example.test/bin", os.Getenv("OUTPUT_DIR"))
		require.Equal(t, os.Getenv("OUTPUT_DIR"), p.ExtraHeaders["X-Output"])
		require.Equal(t, "https://startup.example.test/$LITERAL/bin", p.BaseURL)
		url, err := p.ResolveBaseURL()
		require.NoError(t, err)
		require.Equal(t, p.BaseURL, url)
	}
	check()
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check()
}

func TestStageEnvSharesIdenticalCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_STAGE_PATH", path)
	global := map[string]string{"TEST_STAGE_RESULT": `$(printf x >> "$TEST_STAGE_PATH"; printf value)`}
	cfg := Config{Env: global}
	candidate, _ := cfg.stageEnv(snapshotProcessEnv(), nil, global)
	require.Equal(t, "value", candidate.Get("TEST_STAGE_RESULT"))
	require.Equal(t, "value", cfg.providerEnv.Get("TEST_STAGE_RESULT"))
	calls, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "x", string(calls))
}

func TestLocalProviderEndpointKeepsExpansionPolicy(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	t.Setenv("TEST_LOCAL_ENDPOINT", "https://initial.example.test")
	const local = `{"providers":{
		"gateway":{"base_url":"$TEST_LOCAL_ENDPOINT/$(printf project)", "models":[{"id":"m"}]},
		"plain":{"type":"openai", "base_url":"${TEST_LOCAL_ENDPOINT}", "models":[{"id":"m"}]}
	}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	projectProvider, ok := store.Config().Providers.Get("gateway")
	require.True(t, ok)
	require.Equal(t, "https://initial.example.test/$(printf project)", projectProvider.BaseURL)
	plain, ok := store.Config().Providers.Get("plain")
	require.True(t, ok)

	// NOTE: A newer snapshot must not grant shell expansion to the old one.
	const override = `{"providers":{"gateway":{"base_url":"${TEST_LOCAL_ENDPOINT:?missing}/v1"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), []byte(override), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	workspaceProvider, ok := store.Config().Providers.Get("gateway")
	require.True(t, ok)
	t.Setenv("TEST_LOCAL_ENDPOINT", "https://changed.example.test")
	url, err := projectProvider.ResolveBaseURL()
	require.NoError(t, err)
	require.Equal(t, "https://changed.example.test/$(printf project)", url)
	url, err = workspaceProvider.ResolveBaseURL()
	require.NoError(t, err)
	require.Equal(t, "https://changed.example.test/v1", url)
	require.Equal(t, "https://initial.example.test/v1", workspaceProvider.BaseURL)

	t.Setenv("TEST_LOCAL_ENDPOINT", "")
	for _, p := range []ProviderConfig{plain, projectProvider, workspaceProvider} {
		url, err = p.ResolveBaseURL()
		require.ErrorContains(t, err, "base_url")
		require.Empty(t, url)
	}
	t.Setenv("TEST_LOCAL_ENDPOINT", "/responses")
	_, err = plain.ResolveBaseURL()
	require.ErrorContains(t, err, "base_url")
}

func TestLocalEndpointStopsFollowingEnvAfterCopilotLogin(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	t.Setenv("TEST_COPILOT_URL", "https://initial.example.test")
	const local = `{"providers":{"copilot":{"base_url":"$TEST_COPILOT_URL", "api_key":"fixture"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	p, ok := store.Config().Providers.Get("copilot")
	require.True(t, ok)
	t.Setenv("TEST_COPILOT_URL", "https://changed.example.test")
	url, err := p.ResolveBaseURL()
	require.NoError(t, err)
	require.Equal(t, "https://changed.example.test", url)
	t.Setenv("TEST_COPILOT_URL", "")
	_, err = p.ResolveBaseURL()
	require.ErrorContains(t, err, "base_url")

	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", &oauth.Token{AccessToken: "fixture"}))
	p, ok = store.Config().Providers.Get("copilot")
	require.True(t, ok)
	url, err = p.ResolveBaseURL()
	require.NoError(t, err)
	require.Equal(t, "https://copilot.example.test", url)
}
