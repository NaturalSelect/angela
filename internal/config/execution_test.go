package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

type testConfigWorker struct{}

func (testConfigWorker) Handle(ctx context.Context, method string, data []byte) ([]byte, error) {
	return WorkerRequest(ctx, method, data)
}

func (testConfigWorker) Idle() error                    { return nil }
func (testConfigWorker) Shutdown(context.Context) error { return nil }

func startConfigWorker(t *testing.T, project string) *shim.Supervisor {
	t.Helper()
	worker, err := shim.Start(t.Context(), shim.Options{Directory: project}, sandbox.Policy{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	return worker
}

func TestWorkerLiveEndpointExpansion(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	t.Setenv("TEST_ENDPOINT_PART", "first")
	const local = `{"providers":{
		"local":{"base_url":"https://local.test/$(printf literal)","models":[{"id":"m"}]}
	}}`
	const sidecar = `{"providers":{
		"gateway":{"base_url":"https://gateway.test/$TEST_ENDPOINT_PART/$(test -f marker && printf worker || printf host)","models":[{"id":"m"}]},
		"static":{"base_url":"https://static.test","models":[{"id":"m"}]}
	}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "marker"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), []byte(sidecar), 0o600))
	worker := startConfigWorker(t, project)
	store, err := LoadWorkspace(t.Context(), project, workspace, false, worker)
	require.NoError(t, err)
	providers := store.Config().Providers
	gateway, ok := providers.Get("gateway")
	require.True(t, ok)
	require.Equal(t, "https://gateway.test/first/worker", gateway.BaseURL)
	t.Setenv("TEST_ENDPOINT_PART", "second")
	live, err := gateway.ResolveBaseURL()
	require.NoError(t, err)
	require.Equal(t, "https://gateway.test/second/worker", live)

	// NOTE: Worker loss must not cause a fallback to the parent shell.
	require.NoError(t, worker.Close())
	_, err = gateway.ResolveBaseURL()
	require.ErrorContains(t, err, "base_url")
	for id, want := range map[string]string{"local": "https://local.test/$(printf literal)", "static": "https://static.test"} {
		provider, ok := providers.Get(id)
		require.True(t, ok)
		got, err := provider.ResolveBaseURL()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestWorkerAgentDisabledToolsOverride(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("ANGELA_AGENTS_DIR", t.TempDir())
	dir := GeneratedAgentDir(project)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "coder.md"), []byte("---\ndisabled_tools: []\n---\nfixture"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.md"), []byte("fixture"), 0o600))
	store, err := LoadWorkspace(t.Context(), project, workspace, false, startConfigWorker(t, project))
	require.NoError(t, err)
	cfg := store.Config()
	require.Contains(t, cfg.Agents[AgentCoder].AllowedTools.Tools, toolnames.Git)
	require.Equal(t, []string{}, cfg.agentFiles[AgentCoder].DisabledTools)
	require.Contains(t, cfg.agentFiles, "other")
	require.Nil(t, cfg.agentFiles["other"].DisabledTools)
}

func TestWorkerReloadCancellation(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("TEST_RELOAD_ENV", "before")
	path := filepath.Join(project, "angela.json")
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	worker := startConfigWorker(t, project)
	store, err := LoadWorkspace(t.Context(), project, workspace, false, worker)
	require.NoError(t, err)
	store.AddRuntimeMCP(MCPs{"editor": {Type: MCPStdio, Command: "runtime"}})
	before := store.Config()
	var installs int
	require.NoError(t, store.BindExecutionSettings(t.Context(), func(context.Context, ExecutionSettings) error {
		installs++
		if installs > 1 {
			return context.Canceled
		}
		return nil
	}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	body := fmt.Sprintf(`{
		"env":{"TEST_RELOAD_ENV":"after"},
		"mcp":{"editor":{"command":"file"}},
		"providers":{"fixture":{"type":"openai","base_url":%q,"discover_models":true,"models":[{"id":"m"}]}}
	}`, server.URL)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	require.ErrorIs(t, store.ReloadFromDisk(ctx), context.Canceled)
	require.Equal(t, 1, installs)
	require.Equal(t, shim.Ready, worker.State().Phase)
	require.Same(t, before, store.Config())
	require.True(t, store.IsRuntimeMCP("editor"))
	require.Equal(t, "before", os.Getenv("TEST_RELOAD_ENV"))
	require.Contains(t, store.ConfigStaleness().Changed, path)

	// NOTE: A canceled install, in contrast, leaves worker state uncertain.
	require.NoError(t, os.WriteFile(path, []byte(`{"options":{"initialize_as":"new.md"}}`), 0o600))
	require.ErrorIs(t, store.ReloadFromDisk(t.Context()), context.Canceled)
	require.Equal(t, 2, installs)
	require.Equal(t, shim.Unavailable, worker.State().Phase)
	require.Equal(t, "new.md", store.Config().Options.InitializeAs)
}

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
