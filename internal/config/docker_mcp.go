package config

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"time"
)

var dockerMCPVersionRunner = func(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "docker", "mcp", "version")
	return cmd.Run()
}

const dockerMCPAvailabilityTTL = 10 * time.Second

var dockerMCPAvailabilityCache struct {
	mu        sync.Mutex
	available bool
	checkedAt time.Time
	known     bool
}

// DockerMCPName is the name of the Docker MCP configuration.
const DockerMCPName = "docker"

// IsDockerMCPAvailable checks if Docker MCP is available by running
// 'docker mcp version'.
func IsDockerMCPAvailable() bool {
	return probeDockerMCP(context.Background())
}

func probeDockerMCP(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return dockerMCPVersionRunner(ctx) == nil
}

// DockerMCPAvailabilityCached returns a fresh result without doing I/O.
// Supervised workspaces keep their cache in the worker so a policy change
// cannot reuse a result from another execution environment.
func (s *ConfigStore) DockerMCPAvailabilityCached() (available bool, known bool) {
	if s.Execution() != nil {
		return false, false
	}

	dockerMCPAvailabilityCache.mu.Lock()
	defer dockerMCPAvailabilityCache.mu.Unlock()

	if !dockerMCPAvailabilityCache.known {
		return false, false
	}
	if time.Since(dockerMCPAvailabilityCache.checkedAt) > dockerMCPAvailabilityTTL {
		return dockerMCPAvailabilityCache.available, false
	}
	return dockerMCPAvailabilityCache.available, true
}

// DockerMCPAvailable checks the execution environment that will run Docker.
// The command palette may use cached results; enabling the server must not.
func (s *ConfigStore) DockerMCPAvailable(ctx context.Context, useCache bool) (bool, error) {
	if worker := s.Execution(); worker != nil {
		var available bool
		err := worker.Request(ctx, "workspace.dockerMCPAvailable", useCache, &available)
		return available, err
	}
	if !useCache {
		return probeDockerMCP(ctx), nil
	}
	if available, known := s.DockerMCPAvailabilityCached(); known {
		return available, nil
	}
	available := probeDockerMCP(ctx)
	dockerMCPAvailabilityCache.mu.Lock()
	dockerMCPAvailabilityCache.available = available
	dockerMCPAvailabilityCache.checkedAt = time.Now()
	dockerMCPAvailabilityCache.known = true
	dockerMCPAvailabilityCache.mu.Unlock()
	return available, nil
}

// IsDockerMCPEnabled checks if Docker MCP is already configured.
func (c *Config) IsDockerMCPEnabled() bool {
	if c.MCP == nil {
		return false
	}
	_, exists := c.MCP[DockerMCPName]
	return exists
}

// DockerMCPConfig returns the default Docker MCP stdio configuration.
func DockerMCPConfig() MCPConfig {
	return MCPConfig{
		Type:     MCPStdio,
		Command:  "docker",
		Args:     []string{"mcp", "gateway", "run"},
		Disabled: false,
	}
}

// PrepareDockerMCPConfig validates Docker MCP availability and stages the
// Docker MCP configuration in memory.
func (s *ConfigStore) PrepareDockerMCPConfig() (MCPConfig, error) {
	available, err := s.DockerMCPAvailable(context.Background(), false)
	if err != nil {
		return MCPConfig{}, err
	}
	if !available {
		return MCPConfig{}, fmt.Errorf("docker mcp is not available, please ensure docker is installed and 'docker mcp version' succeeds")
	}

	mcpConfig := DockerMCPConfig()
	// In-memory only; persistence happens in PersistDockerMCPConfig.
	s.mutateInMemory(func(c *Config) {
		if c.MCP == nil {
			c.MCP = make(map[string]MCPConfig)
		}
		c.MCP[DockerMCPName] = mcpConfig
	})
	return mcpConfig, nil
}

// PersistDockerMCPConfig persists a previously prepared Docker MCP
// configuration to the global config file.
func (s *ConfigStore) PersistDockerMCPConfig(mcpConfig MCPConfig) error {
	if err := s.SetConfigField(ScopeGlobal, "mcp."+DockerMCPName, mcpConfig); err != nil {
		return fmt.Errorf("failed to persist docker mcp configuration: %w", err)
	}
	return nil
}

// EnableDockerMCP adds Docker MCP configuration and persists it.
func (s *ConfigStore) EnableDockerMCP() error {
	mcpConfig, err := s.PrepareDockerMCPConfig()
	if err != nil {
		return err
	}
	if err := s.PersistDockerMCPConfig(mcpConfig); err != nil {
		return err
	}
	return nil
}

// DisableDockerMCP removes Docker MCP configuration and persists the change.
func (s *ConfigStore) DisableDockerMCP() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	written, err := s.writeScopeLocked(ScopeGlobal, func(files scopeEdits) error {
		return files.remove("mcp." + DockerMCPName)
	})
	if err := s.reconcileWriteLocked(written, err); err != nil {
		return err
	}
	if cfg := s.Config(); cfg.IsDockerMCPEnabled() {
		if s.workingDir != "" {
			slog.Warn("Docker MCP remains configured outside global settings and may return on reload")
		}
		next := cfg.cloneForWrite()
		delete(next.MCP, DockerMCPName)
		s.setConfig(next)
	}
	return nil
}

// RemoveDockerMCPInMemory removes the Docker MCP entry from the in-memory
// config via copy-on-write, without persisting to disk. It rolls back a
// staged PrepareDockerMCPConfig when starting or persisting the server
// fails, so callers must not mutate Config().MCP directly.
func (s *ConfigStore) RemoveDockerMCPInMemory() {
	s.mutateInMemory(func(c *Config) {
		delete(c.MCP, DockerMCPName)
	})
}
