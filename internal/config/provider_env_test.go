package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/oauth"
)

func TestCloudEndpointEnvironmentUsesTrustedLayers(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	const bedrock, vertex = "ANTHROPIC_BEDROCK_BASE_URL", "GOOGLE_VERTEX_BASE_URL"
	t.Setenv(bedrock, "https://startup.example.test")
	t.Setenv(vertex, "")
	require.NoError(t, os.Unsetenv(vertex))
	t.Setenv("AA_CLOUD_HOST", "startup.example.test")
	t.Setenv("AA_CLOUD_URL", "")
	const projectEnv = `{"env":{"AA_CLOUD_HOST":"project.example.test","ANTHROPIC_BEDROCK_BASE_URL":"https://project.example.test"}}`
	const workspaceEnv = `{"env":{"GOOGLE_VERTEX_BASE_URL":"https://workspace.example.test"}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(projectEnv), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), []byte(workspaceEnv), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	checkStartup := func() {
		t.Helper()
		require.Equal(t, "https://startup.example.test", os.Getenv(bedrock))
		_, set := os.LookupEnv(vertex)
		require.False(t, set)
	}
	checkStartup()
	const global = `{"env":{
		"AA_CLOUD_HOST":"trusted.example.test",
		"AA_CLOUD_URL":"$(printf https://%s $AA_CLOUD_HOST)",
		"ANTHROPIC_BEDROCK_BASE_URL":"$AA_CLOUD_URL/bedrock",
		"GOOGLE_VERTEX_BASE_URL":"https://$AA_CLOUD_HOST/vertex"
	}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, "https://project.example.test", os.Getenv("AA_CLOUD_URL"))
	require.Equal(t, "https://trusted.example.test/bedrock", os.Getenv(bedrock))
	require.Equal(t, "https://trusted.example.test/vertex", os.Getenv(vertex))
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(`{}`), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	checkStartup()
}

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
	project, workspace := isolateConfigStack(t)
	path := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_STAGE_PATH", path)
	t.Setenv("TEST_STAGE_RESULT", "startup")
	t.Setenv("TEST_STAGE_Z", "")
	require.NoError(t, os.Unsetenv("TEST_STAGE_Z"))
	const global = `{"env":{
		"TEST_STAGE_RESULT":"$(printf x >> \"$TEST_STAGE_PATH\"; printf value)",
		"TEST_STAGE_Z":"$TEST_STAGE_RESULT"
	}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	for _, want := range []string{"x", "xx", "xxx"} {
		if want != "x" {
			require.NoError(t, store.ReloadFromDisk(t.Context()))
		}
		require.Equal(t, "value", os.Getenv("TEST_STAGE_Z"))
		require.Equal(t, "value", store.Config().providerEnv.Get("TEST_STAGE_Z"))
		calls, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, string(calls))
	}
}

func TestStageEnvSkipsUnusedTrustedCommand(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	path := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_STAGE_PATH", path)
	t.Setenv("TEST_STAGE_A", "startup")
	t.Setenv("TEST_STAGE_B", "")
	const global = `{
		"env":{"TEST_STAGE_B":"$(printf x >> \"$TEST_STAGE_PATH\"; printf value)"},
		"providers":{"one":{"base_url":"https://${TEST_STAGE_A}.example.test/v1","models":[{"id":"m"}]}}
	}`
	const local = `{"env":{"TEST_STAGE_A":"project"}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	calls, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "xx", string(calls))
	require.Equal(t, "value", os.Getenv("TEST_STAGE_B"))
}

func TestStageEnvDefersCommandsUnrelatedToCloudEndpoints(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	path := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_STAGE_PATH", path)
	t.Setenv("AA_STAGE_HOST", "startup.example.test")
	t.Setenv("AA_STAGE_RESULT", "")
	t.Setenv("ANTHROPIC_BEDROCK_BASE_URL", "https://startup.example.test")
	t.Setenv("GOOGLE_VERTEX_BASE_URL", "")
	const global = `{"env":{
		"AA_STAGE_RESULT":"$(printf x >> \"$TEST_STAGE_PATH\"; printf %s \"$ANTHROPIC_BEDROCK_BASE_URL\")",
		"ANTHROPIC_BEDROCK_BASE_URL":"https://global.example.test",
		"GOOGLE_VERTEX_BASE_URL":"https://$AA_STAGE_HOST/vertex"
	}}`
	const local = `{"env":{"AA_STAGE_HOST":"project.example.test"}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.Equal(t, "https://global.example.test", os.Getenv("ANTHROPIC_BEDROCK_BASE_URL"))
	require.Equal(t, "https://startup.example.test/vertex", os.Getenv("GOOGLE_VERTEX_BASE_URL"))
	calls, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "x", string(calls))
	// NOTE: A deferred command must not see a later assignment.
	require.Equal(t, "https://startup.example.test", store.Config().providerEnv.Get("AA_STAGE_RESULT"))
}

func TestStageEnvResolvesTrustedEndpointOnce(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	path := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_STAGE_PATH", path)
	t.Setenv("TEST_STAGE_A", "startup")
	t.Setenv("TEST_STAGE_B", "")
	t.Setenv("TEST_STAGE_C", "")
	const global = `{
		"env":{"TEST_STAGE_B":"$(printf x >> \"$TEST_STAGE_PATH\"; printf %s \"$TEST_STAGE_A\")","TEST_STAGE_C":"https://$TEST_STAGE_B.example.test"},
		"providers":{
			"one":{"base_url":"$TEST_STAGE_C","models":[{"id":"m"}]},
			"two":{"base_url":"${TEST_STAGE_C}/v1","models":[{"id":"m"}]}
		}
	}`
	const local = `{"env":{"TEST_STAGE_A":"project"}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	one, _ := store.Config().Providers.Get("one")
	two, _ := store.Config().Providers.Get("two")
	require.Equal(t, "https://startup.example.test", one.BaseURL)
	require.Equal(t, one.BaseURL+"/v1", two.BaseURL)
	require.Equal(t, "https://project.example.test", os.Getenv("TEST_STAGE_C"))
	calls, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "xx", string(calls))
}

func TestStageEnvRetainsManagedValueAfterFailure(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("TEST_REVIEW_DIR", "base")
	const valid = `{"env":{"TEST_REVIEW_DIR":"$TEST_REVIEW_DIR/bin"}}`
	const invalid = `{"env":{"TEST_REVIEW_DIR":"$(false)"}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(valid), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	reload := func(raw string) {
		t.Helper()
		require.NoError(t, os.WriteFile(GlobalConfig(), []byte(raw), 0o600))
		require.NoError(t, store.ReloadFromDisk(t.Context()))
	}
	for _, raw := range []string{invalid, invalid, valid} {
		reload(raw)
		require.Equal(t, "base/bin", os.Getenv("TEST_REVIEW_DIR"))
	}
	t.Setenv("TEST_REVIEW_DIR", "runtime")
	reload(invalid)
	reload(valid)
	require.Equal(t, "runtime/bin", os.Getenv("TEST_REVIEW_DIR"))
}

func TestStageEnvKeepsRuntimeAndProjectInputsSeparate(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("TEST_STAGE_A", "startup")
	t.Setenv("TEST_STAGE_B", "")
	const global = `{"env":{
		"TEST_STAGE_A":"${TEST_STAGE_A}-global",
		"TEST_STAGE_B":"$(printf %s \"$TEST_STAGE_A\")"
	}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	t.Setenv("TEST_STAGE_A", "runtime")
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, "runtime-global", os.Getenv("TEST_STAGE_B"))
	require.Equal(t, "startup-global", store.Config().providerEnv.Get("TEST_STAGE_B"))

	const local = `{"env":{"TEST_STAGE_A":"project"}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, "project", os.Getenv("TEST_STAGE_B"))
	require.Equal(t, "startup-global", store.Config().providerEnv.Get("TEST_STAGE_B"))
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
