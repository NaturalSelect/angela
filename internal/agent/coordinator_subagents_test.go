package agent

import (
	"context"
	"testing"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
)

// toolNames lists the tools a built agent ended up with, so tests can
// assert on the permission set that actually reached it rather than on
// the config it was supposed to come from.
func toolNames(ra resolvedAgent) []string {
	var names []string
	for _, tool := range ra.FormalTools {
		names = append(names, tool.Info().Name)
	}
	return names
}

// dispatchTools resolves an entry the way a dispatch does and reports
// the tool names that dispatch would carry. It simulates a primary
// agent (depth 0) dispatching the entry, so the entry resolves at
// depth 1.
func dispatchTools(t *testing.T, coord *coordinator, entry *subagentEntry) []string {
	t.Helper()
	_, resolved, err := coord.dispatchSubAgent(context.Background(), entry, 1, config.ActiveAgent{})
	require.NoError(t, err)
	return toolNames(resolved)
}

// TestUpdateModelsReconcilesSubagentsAfterConfigChange pins the
// hot-reload fix. Subagents used to be built once and never rebuilt, so
// a config reload that revoked a tool left the cached agent running with
// the tool still in its list — the user's edit appeared to take effect
// and did not. Narrowing an agent's whitelist must replace its entry.
func TestUpdateModelsReconcilesSubagentsAfterConfigChange(t *testing.T) {
	coord := newGateTestCoordinator(t, false)

	before, ok := coord.subagents.Get(config.AgentGeneral)
	require.True(t, ok)

	require.Contains(t, dispatchTools(t, coord, before), toolnames.Bash,
		"sanity check: general starts with bash")

	agents := coord.cfg.Config().Agents
	narrowed := agents[config.AgentGeneral]
	narrowed.AllowedTools = &config.AllowedToolSet{Kind: config.ToolSetScope, Tools: []string{toolnames.Read}}
	agents[config.AgentGeneral] = narrowed

	require.NoError(t, coord.UpdateModels(context.Background()))

	after, ok := coord.subagents.Get(config.AgentGeneral)
	require.True(t, ok)
	require.NotSame(t, before, after, "a permission change must replace the cached entry")

	require.NotContains(t, dispatchTools(t, coord, after), toolnames.Bash,
		"a revoked tool must be gone from the rebuilt subagent")
}

// TestUpdateModelsKeepsUnchangedSubagents is the other half of
// reconciliation: rebuilding indiscriminately would re-parse prompt
// templates and reconstruct providers on the run hot path.
func TestUpdateModelsKeepsUnchangedSubagents(t *testing.T) {
	coord := newGateTestCoordinator(t, false)

	before := map[string]*subagentEntry{}
	for _, id := range coord.subagents.IDs() {
		e, ok := coord.subagents.Get(id)
		require.True(t, ok)
		before[id] = e
	}
	require.NotEmpty(t, before)

	require.NoError(t, coord.UpdateModels(context.Background()))
	require.NoError(t, coord.UpdateModels(context.Background()))

	require.Len(t, before, coord.subagents.Len())
	for id, entry := range before {
		after, ok := coord.subagents.Get(id)
		require.Truef(t, ok, "subagent %q must still be present", id)
		require.Samef(t, entry, after, "unchanged subagent %q must not be replaced", id)
	}
}

// TestUpdateModelsDropsDisabledSubagent covers the removal direction:
// an agent the user disables at runtime must stop being dispatchable.
func TestUpdateModelsDropsDisabledSubagent(t *testing.T) {
	coord := newGateTestCoordinator(t, false)

	_, ok := coord.subagents.Get(config.AgentExplore)
	require.True(t, ok, "sanity check: explore starts dispatchable")

	delete(coord.cfg.Config().Agents, config.AgentExplore)
	require.NoError(t, coord.UpdateModels(context.Background()))

	_, ok = coord.subagents.Get(config.AgentExplore)
	require.False(t, ok, "a disabled agent must leave the dispatch table")
}

// TestDispatchIsolatesExecuteTimeTemplateError pins the blast radius of
// a broken subagent. Its prompt parses, so the failure only surfaces
// when the template is executed — which happens on its own dispatch
// path. It must fail that one dispatch and leave every other subagent
// dispatchable.
//
// The failure is not cached: resolution runs per dispatch, so fixing
// the prompt takes effect on the next call instead of staying broken
// for the life of the process.
func TestDispatchIsolatesExecuteTimeTemplateError(t *testing.T) {
	coord := newGateTestCoordinator(t, false)

	brokenCfg := config.Agent{
		ID:           "broken",
		Name:         "Broken",
		Description:  "parses fine, fails at execute time",
		Mode:         config.AgentModeSubagent,
		Prompt:       "{{.NoSuchField}}",
		AllowedTools: &config.AllowedToolSet{Kind: config.ToolSetScope, Tools: []string{toolnames.Read}},
		AllowedMCP:   &config.AllowedMCPSet{Kind: config.ToolSetScope},
	}
	coord.cfg.Config().Agents["broken"] = brokenCfg
	coord.reconcileSubagents()

	broken, ok := coord.subagents.Get("broken")
	require.True(t, ok, "a broken agent is still registered; it fails on dispatch, not on reconcile")

	_, _, err := coord.dispatchSubAgent(context.Background(), broken, 1, config.ActiveAgent{})
	require.Error(t, err, "an execute-time template error must surface to its own dispatch")

	healthy, ok := coord.subagents.Get(config.AgentExplore)
	require.True(t, ok)
	_, _, err = coord.dispatchSubAgent(context.Background(), healthy, 1, config.ActiveAgent{})
	require.NoError(t, err, "an unrelated subagent must still dispatch")

	// Fixing the prompt takes effect on the next dispatch.
	brokenCfg.Prompt = "now valid"
	coord.cfg.Config().Agents["broken"] = brokenCfg
	coord.reconcileSubagents()

	fixed, ok := coord.subagents.Get("broken")
	require.True(t, ok)
	_, resolved, err := coord.dispatchSubAgent(context.Background(), fixed, 1, config.ActiveAgent{})
	require.NoError(t, err, "a repaired prompt must dispatch without restarting the process")
	require.Equal(t, "now valid", resolved.SystemPrompt)
}

// TestReconcileReplacesEntriesWhenHooksChange pins the second staleness
// axis: hooks are baked into a built agent's tool wrappers, so adding a
// PreToolUse hook at runtime has to invalidate cached subagents too.
func TestReconcileReplacesEntriesWhenHooksChange(t *testing.T) {
	t.Parallel()

	reg := newSubagentRegistry()
	agents := map[string]config.Agent{
		"reviewer": {ID: "reviewer", Mode: config.AgentModeSubagent},
	}

	reg.Reconcile(agents, nil)
	before, ok := reg.Get("reviewer")
	require.True(t, ok)

	reg.Reconcile(agents, nil)
	unchanged, _ := reg.Get("reviewer")
	require.Same(t, before, unchanged, "an unchanged hook set must not churn entries")

	reg.Reconcile(agents, []config.HookConfig{{Command: "exit 2"}})
	after, _ := reg.Get("reviewer")
	require.NotSame(t, before, after, "a new hook must invalidate cached subagents")
}

// TestDispatchSubAgentInheritsParentModel pins the point of
// slot: "inherited": a dispatched agent configured with it runs on
// the model that actually dispatched it, not on whatever its own
// coder-slot fallback would have produced.
func TestDispatchSubAgentInheritsParentModel(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	coord.cfg.Config().Agents["inherits"] = config.Agent{
		ID:           "inherits",
		Mode:         config.AgentModeSubagent,
		Slot:         config.SlotInherited,
		AllowedTools: &config.AllowedToolSet{Kind: config.ToolSetScope},
		AllowedMCP:   &config.AllowedMCPSet{Kind: config.ToolSetScope},
	}
	coord.reconcileSubagents()
	entry, ok := coord.subagents.Get("inherits")
	require.True(t, ok)

	// The coder's own slot is chore ("small-model"); the parent below
	// deliberately runs something else, so a resolution matching it
	// can only have come from inheriting the dispatcher rather than
	// falling back to the coder's slot.
	parent := instantiate(t, coord, config.AgentCoder)
	parent.Model = config.SelectedModel{Provider: "mock", Model: "large-model"}

	_, resolved, err := coord.dispatchSubAgent(context.Background(), entry, 1, parent)
	require.NoError(t, err)
	require.Equal(t, "large-model", resolved.Model.ModelCfg.Model)
}

// TestDispatchSubAgentWithoutParentFallsBackToCoderSlot pins the
// other half: a dispatch with no live parent — the zero value used
// when nothing actually dispatched the agent — falls back to the
// coder's own slot, the same as InstantiateAgent resolves "inherited"
// on its own.
func TestDispatchSubAgentWithoutParentFallsBackToCoderSlot(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	coord.cfg.Config().Agents["inherits"] = config.Agent{
		ID:           "inherits",
		Mode:         config.AgentModeSubagent,
		Slot:         config.SlotInherited,
		AllowedTools: &config.AllowedToolSet{Kind: config.ToolSetScope},
		AllowedMCP:   &config.AllowedMCPSet{Kind: config.ToolSetScope},
	}
	coord.reconcileSubagents()
	entry, ok := coord.subagents.Get("inherits")
	require.True(t, ok)

	_, resolved, err := coord.dispatchSubAgent(context.Background(), entry, 1, config.ActiveAgent{})
	require.NoError(t, err)
	require.Equal(t, "small-model", resolved.Model.ModelCfg.Model,
		"the coder's own slot is chore (small-model)")
}

func TestReconcileExcludesPrimaryAgents(t *testing.T) {
	t.Parallel()

	reg := newSubagentRegistry()
	reg.Reconcile(map[string]config.Agent{
		config.AgentCoder: {ID: config.AgentCoder, Mode: config.AgentModePrimary},
		"reviewer":        {ID: "reviewer", Mode: config.AgentModeSubagent},
	}, nil)

	require.Equal(t, []string{"reviewer"}, reg.IDs())

	// An agent promoted to primary must leave the table, not linger.
	reg.Reconcile(map[string]config.Agent{
		"reviewer": {ID: "reviewer", Mode: config.AgentModePrimary},
	}, nil)
	require.Empty(t, reg.IDs())
}

// TestWebFetchSubagentIsRegistered pins the config.AgentWebFetch
// sub-agent: it must be dispatchable and carry the AI-driven web
// tools, but neither bash nor the ability to delegate further.
func TestWebFetchSubagentIsRegistered(t *testing.T) {
	coord := newGateTestCoordinator(t, false)

	entry, ok := coord.subagents.Get(config.AgentWebFetch)
	require.True(t, ok, "web-fetch must be a dispatchable sub-agent")

	names := dispatchTools(t, coord, entry)
	require.Contains(t, names, toolnames.WebFetch)
	require.Contains(t, names, toolnames.WebSearch)
	require.Contains(t, names, toolnames.MultiSearch)
	require.Contains(t, names, toolnames.Read)
	require.NotContains(t, names, toolnames.Bash)
	require.NotContains(t, names, toolnames.Agent)
}
