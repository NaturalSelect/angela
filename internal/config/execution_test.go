package config

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExecutionSettingsRoundTrip(t *testing.T) {
	const managed = "ANGELA_TEST_WORKER_MANAGED"
	const private = "ANGELA_TEST_WORKER_PRIVATE"
	t.Setenv(managed, "initial")
	t.Setenv(private, "worker")
	cfg := &Config{Options: &Options{DataDirectory: t.TempDir()}}
	cfg.Tools.WebFetch = ToolWebFetch{Engine: new("deepseek"), resolvedBaseURL: "https://fetch.example.invalid", resolvedAPIKey: "fixture-value"}
	cfg.Tools.WebSearch.resolvedBaseURLs = map[string]string{"bing": "https://search.example.invalid"}
	source := NewTestStore(cfg)
	source.dataTrust = &dataFieldTrust{mcp: map[string]map[string]bool{"project": {"url": true}}}
	source.AddRuntimeMCP(MCPs{"editor": {Type: MCPStdio, Command: "fixture"}})
	settings := source.ExecutionSettings()
	settings.Environment = envSnapshot{managed: "first"}
	wire, err := json.Marshal(settings)
	require.NoError(t, err)
	var received ExecutionSettings
	require.NoError(t, json.Unmarshal(wire, &received))
	worker, err := NewExecutionStore(received)
	require.NoError(t, err)
	base, key, enabled := worker.Config().Tools.WebFetch.DeepSeek()
	require.True(t, enabled)
	require.Equal(t, "https://fetch.example.invalid", base)
	require.Equal(t, "fixture-value", key)
	require.Equal(t, cfg.Tools.WebSearch.ResolvedBaseURLs(), worker.Config().Tools.WebSearch.ResolvedBaseURLs())
	literal := "${" + managed + "}"
	got, err := worker.MCPFieldResolver("editor", "url").ResolveValue(literal)
	require.NoError(t, err)
	require.Equal(t, literal, got)
	got, err = worker.MCPFieldResolver("project", "url").ResolveValue(literal)
	require.NoError(t, err)
	require.Equal(t, "first", got)
	got, err = worker.MCPFieldResolver("project", "url").ResolveValue("$(echo forbidden)")
	require.NoError(t, err)
	require.Equal(t, "$(echo forbidden)", got)
	received.Environment = envSnapshot{managed: "second"}
	require.NoError(t, worker.Install(received))
	require.Equal(t, "second", os.Getenv(managed))
	received.Environment = nil
	require.NoError(t, worker.Install(received))
	_, exists := os.LookupEnv(managed)
	require.False(t, exists)
	require.Equal(t, "worker", os.Getenv(private))
}
