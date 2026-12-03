package agent

import (
	"testing"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
)

// TestLSPAvailabilityShapesTheBuiltTools drives the coordinator's own wiring
// with a real LSP manager, as the app does. The manager is never nil in
// production, so the read tool must decide from the config whether it can
// touch LSP state.
func TestLSPAvailabilityShapesTheBuiltTools(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(cfg *config.Config)
		lspOn  bool
	}{
		{
			name:   "default",
			mutate: func(*config.Config) {},
		},
		{
			name:   "auto_lsp false",
			mutate: func(cfg *config.Config) { cfg.Options.AutoLSP = new(false) },
		},
		{
			name:   "auto_lsp true",
			mutate: func(cfg *config.Config) { cfg.Options.AutoLSP = new(true) },
			lspOn:  true,
		},
		{
			name: "server listed under lsp",
			mutate: func(cfg *config.Config) {
				cfg.LSP = config.LSPs{"gopls": {Command: "gopls", FileTypes: []string{"go"}}}
			},
			lspOn: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			coord := newGateTestCoordinator(t, true)
			coord.lspManager = lsp.NewManager(coord.cfg, nil)
			tc.mutate(coord.cfg.Config())

			agentCfg, ok := coord.cfg.Config().Agents[config.AgentCoder]
			require.True(t, ok, "coder agent must be configured")
			built, err := coord.buildTools(agentCfg, config.ActiveAgent{}, "", 0)
			require.NoError(t, err)
			byName := make(map[string]fantasy.AgentTool, len(built))
			for _, tool := range built {
				byName[tool.Info().Name] = tool
			}

			read, ok := byName[toolnames.Read]
			require.True(t, ok)
			require.Equal(t, !tc.lspOn, read.Info().Parallel, "read runs in parallel only while no LSP can run")
			_, hasLSPTools := byName[toolnames.LSPDefinition]
			require.Equal(t, tc.lspOn, hasLSPTools)
		})
	}
}
