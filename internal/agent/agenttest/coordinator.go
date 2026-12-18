// Package agenttest provides test-only constructors for wiring a real
// production agent.Coordinator without booting a full app.App. It is
// imported only from _test.go files and is never referenced by production
// code, so it is compiled only under tests and never ships in the
// production binary or API.
package agenttest

import (
	"context"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/session"
)

// NewCoordinator builds a real agent.Coordinator through the production
// agent.NewCoordinator constructor so the Submit / BeginAccepted /
// run path (including UpdateModels) is the actual code under test.
//
// It installs a minimal config with a single openai-compatible provider
// whose model resolves offline. run rebuilds the model on every call, so
// the provider must construct without network I/O; the cancel-on-entry
// path this helper is built to exercise returns before any model call,
// so no request is ever issued. The coder agent's allowed-tools list is
// cleared to keep tool construction cheap and free of sub-agent wiring.
//
// The optional coordinator dependencies (history, filetracker, LSP,
// notify, runComplete, skills) are nil: run guards the publisher fields
// and the cancel-on-entry path never touches the others.
func NewCoordinator(
	ctx context.Context,
	workingDir string,
	sessions session.Service,
	messages message.Service,
) (agent.Coordinator, error) {
	cfg, err := config.Init(workingDir, "", false)
	if err != nil {
		return nil, err
	}

	const (
		providerID = "test-openai-compat"
		modelID    = "test-model"
	)
	cfg.Config().Providers.Set(providerID, config.ProviderConfig{
		ID:      providerID,
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: "http://127.0.0.1:0/v1",
		APIKey:  "test",
		Models:  []config.ProviderModel{{Model: catwalk.Model{ID: modelID, DefaultMaxTokens: 4096}}},
	})
	selected := config.SlotDefinition{Provider: providerID, Model: modelID}
	// Filled directly rather than through OverridePreferredModel, which
	// is now narrowed to the chore slot: this is test setup writing the
	// starting config, the same way AllowedTools is set below.
	if cfg.Config().Slots == nil {
		cfg.Config().Slots = make(map[config.SlotName]config.SlotDefinition)
	}
	cfg.Config().Slots[config.SlotMain] = selected
	cfg.Config().Slots[config.SlotChore] = selected
	cfg.SetupAgents()

	// Keep buildTools light: no sub-agent construction.
	coderCfg := cfg.Config().Agents[config.AgentCoder]
	coderCfg.AllowedTools = &config.AllowedToolSet{Kind: config.ToolSetScope}
	cfg.Config().Agents[config.AgentCoder] = coderCfg

	return agent.NewCoordinator(ctx, agent.CoordinatorOptions{
		Config:      cfg,
		MCPClients:  mcp.NewClientSet(),
		Sessions:    sessions,
		Messages:    messages,
		Permissions: permission.NewPermissionService(workingDir, permission.ModeYolo, nil),
	})
}
