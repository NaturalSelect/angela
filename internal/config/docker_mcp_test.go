package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/stretchr/testify/require"
)

var errDockerUnavailable = errors.New("docker unavailable")

func setDockerMCPVersionRunner(t *testing.T, runner func(context.Context) error) {
	t.Helper()
	orig := dockerMCPVersionRunner
	dockerMCPVersionRunner = runner
	t.Cleanup(func() {
		dockerMCPVersionRunner = orig
	})
}

func TestIsDockerMCPEnabled(t *testing.T) {
	t.Parallel()

	t.Run("returns false when MCP is nil", func(t *testing.T) {
		t.Parallel()
		cfg := &Config{
			MCP: nil,
		}
		require.False(t, cfg.IsDockerMCPEnabled())
	})

	t.Run("returns false when docker mcp not configured", func(t *testing.T) {
		t.Parallel()
		cfg := &Config{
			MCP: make(map[string]MCPConfig),
		}
		require.False(t, cfg.IsDockerMCPEnabled())
	})

	t.Run("returns true when docker mcp is configured", func(t *testing.T) {
		t.Parallel()
		cfg := &Config{
			MCP: map[string]MCPConfig{
				DockerMCPName: {
					Type:    MCPStdio,
					Command: "docker",
				},
			},
		}
		require.True(t, cfg.IsDockerMCPEnabled())
	})
}

func TestDockerMCPUnavailableWorkerDoesNotUseHost(t *testing.T) {
	setDockerMCPVersionRunner(t, func(context.Context) error {
		t.Fatal("unexpected host Docker probe")
		return nil
	})
	store := &ConfigStore{config: &Config{}, execution: &shim.Supervisor{}}
	_, known := store.DockerMCPAvailabilityCached()
	require.False(t, known)
	available, err := store.DockerMCPAvailable(t.Context(), true)
	require.ErrorIs(t, err, shim.ErrUnavailable)
	require.False(t, available)
	_, err = store.PrepareDockerMCPConfig()
	require.ErrorIs(t, err, shim.ErrUnavailable)
	require.False(t, store.Config().IsDockerMCPEnabled())
}

func TestEnableDockerMCP(t *testing.T) {
	t.Run("adds docker mcp to config", func(t *testing.T) {
		setDockerMCPVersionRunner(t, func(context.Context) error { return nil })

		// Create a temporary directory for config.
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "angela.json")

		cfg := &Config{
			MCP: make(map[string]MCPConfig),
		}
		store := &ConfigStore{
			config:         cfg,
			globalDataPath: configPath,
			resolver:       NewShellVariableResolver(env.New()),
		}

		err := store.EnableDockerMCP()
		require.NoError(t, err)

		// Check in-memory config via the store (copy-on-write publishes
		// a new Config; the captured cfg pointer stays unchanged).
		require.True(t, store.Config().IsDockerMCPEnabled())
		mcpConfig, exists := store.Config().MCP[DockerMCPName]
		require.True(t, exists)
		require.Equal(t, MCPStdio, mcpConfig.Type)
		require.Equal(t, "docker", mcpConfig.Command)
		require.Equal(t, []string{"mcp", "gateway", "run"}, mcpConfig.Args)
		require.False(t, mcpConfig.Disabled)

		// Check persisted config.
		data, err := os.ReadFile(configPath)
		require.NoError(t, err)
		require.Contains(t, string(data), "docker")
		require.Contains(t, string(data), "gateway")
	})

	t.Run("fails when docker mcp not available", func(t *testing.T) {
		setDockerMCPVersionRunner(t, func(context.Context) error { return errDockerUnavailable })

		// Create a temporary directory for config.
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "angela.json")

		cfg := &Config{
			MCP: make(map[string]MCPConfig),
		}
		store := &ConfigStore{
			config:         cfg,
			globalDataPath: configPath,
			resolver:       NewShellVariableResolver(env.New()),
		}

		err := store.EnableDockerMCP()
		require.Error(t, err)
		require.Contains(t, err.Error(), "docker mcp is not available")
	})
}

func TestDisableDockerMCP(t *testing.T) {
	t.Parallel()

	t.Run("removes docker mcp from config", func(t *testing.T) {
		t.Parallel()

		// Create a temporary directory for config.
		tmpDir := t.TempDir()
		configPath := filepath.Join(tmpDir, "angela.json")

		cfg := &Config{
			MCP: map[string]MCPConfig{
				DockerMCPName: {
					Type:     MCPStdio,
					Command:  "docker",
					Args:     []string{"mcp", "gateway", "run"},
					Disabled: false,
				},
			},
		}
		store := &ConfigStore{
			config:         cfg,
			globalDataPath: configPath,
			resolver:       NewShellVariableResolver(env.New()),
		}

		// Verify it's enabled first.
		require.True(t, cfg.IsDockerMCPEnabled())

		err := store.DisableDockerMCP()
		require.NoError(t, err)

		// Check in-memory config via the store (copy-on-write publishes a
		// new Config; the original cfg pointer is intentionally unchanged).
		require.False(t, store.Config().IsDockerMCPEnabled())
		_, exists := store.Config().MCP[DockerMCPName]
		require.False(t, exists)
	})

	t.Run("does nothing when MCP is nil", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{
			MCP: nil,
		}
		store := &ConfigStore{
			config:         cfg,
			globalDataPath: filepath.Join(t.TempDir(), "angela.json"),
			resolver:       NewShellVariableResolver(env.New()),
		}

		err := store.DisableDockerMCP()
		require.NoError(t, err)
	})
}

func TestDisableDockerMCPKeepsOtherScopesPrivate(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	local, state := filepath.Join(project, "angela.json"), filepath.Join(workspace, "angela.json")
	docs := map[string]string{
		GlobalConfig():        `{"mcp":{"docker":{"type":"stdio","command":"docker"},"shared":{"type":"stdio","command":"shared"}}}`,
		GlobalPrivateConfig(): `{"mcp":{"docker":{"args":["private"]},"personal":{"type":"stdio","command":"private"}}}`,
		local:                 `{"mcp":{"docker":{"type":"stdio","command":"project"},"local":{"type":"stdio","command":"project"}}}`,
		state:                 `{"mcp":{"state":{"type":"stdio","command":"workspace"}}}`,
	}
	for path, raw := range docs {
		require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
	}
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	store.AddRuntimeMCP(map[string]MCPConfig{"runtime": {Type: MCPStdio, Command: "runtime"}})
	before := store.Config()
	require.NoError(t, store.DisableDockerMCP())
	require.True(t, before.IsDockerMCPEnabled())
	require.False(t, store.Config().IsDockerMCPEnabled())
	require.Len(t, store.Config().MCP, 5)
	docs[GlobalConfig()] = `{"mcp":{"shared":{"type":"stdio","command":"shared"}}}`
	docs[GlobalPrivateConfig()] = `{"mcp":{"personal":{"type":"stdio","command":"private"}}}`
	for path, want := range docs {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.JSONEq(t, want, string(got))
	}
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, "project", store.Config().MCP[DockerMCPName].Command)
	before = store.Config()
	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), []byte(`{`), 0o600))
	require.Error(t, store.DisableDockerMCP())
	require.Same(t, before, store.Config())
}

func TestEnableDockerMCPWithRealDockerWhenAvailable(t *testing.T) {
	t.Parallel()

	if !IsDockerMCPAvailable() {
		t.Skip("docker mcp not available on this machine")
	}

	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "angela.json")

	cfg := &Config{
		MCP: make(map[string]MCPConfig),
	}
	store := &ConfigStore{
		config:         cfg,
		globalDataPath: configPath,
		resolver:       NewShellVariableResolver(env.New()),
	}

	err := store.EnableDockerMCP()
	require.NoError(t, err)
	require.True(t, store.Config().IsDockerMCPEnabled())
}
