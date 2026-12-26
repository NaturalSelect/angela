package agent

import (
	"os"
	"path/filepath"
	"testing"

	"charm.land/fantasy/providers/openai"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/stretchr/testify/require"
)

// newSplitProviderCoordinator builds a coordinator whose coder agent
// and compact agent sit on different providers, which is the
// configuration that tells the two apart.
func newSplitProviderCoordinator(t *testing.T) *coordinator {
	t.Helper()

	// A key that has to be re-resolved gives the other provider a
	// credential-refresh mechanism, which the running model's provider
	// deliberately lacks.
	t.Setenv("OTHER_KEY", "other-key")

	env := testEnv(t)

	angelaJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {
    "mock": {"id": "mock", "name": "Mock", "type": "openai",
      "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
      "models": [{"id": "large-model", "name": "Large", "context_window": 8192, "max_tokens": 128}]},
    "other": {"id": "other", "name": "Other", "type": "openai",
      "base_url": "http://127.0.0.1:10/v1", "api_key": "other-key",
      "models": [{"id": "tiny-model", "name": "Tiny", "context_window": 8192, "max_tokens": 128}]}},
  "slots": {"main": {"provider": "mock", "model": "large-model"},
             "chore": {"provider": "other", "model": "tiny-model"}}
}`
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "angela.json"), []byte(angelaJSON), 0o644))

	cfg, err := config.Init(env.workingDir, "", false)
	require.NoError(t, err)
	cfg.SetupAgents()

	// The coder runs on main, compaction on chore, so the two resolve
	// to different providers.
	coderCfg := cfg.Config().Agents[config.AgentCoder]
	coderCfg.Model = config.ModelSelection{Slot: config.SlotMain}
	cfg.Config().Agents[config.AgentCoder] = coderCfg

	compactCfg := cfg.Config().Agents[config.AgentCompact]
	compactCfg.Model = config.ModelSelection{Slot: config.SlotChore}
	cfg.Config().Agents[config.AgentCompact] = compactCfg

	// A key stored as a template is what gives a provider something to
	// re-resolve after a 401. Only the compact provider gets one, so a
	// refresh callback can only have come from it.
	other, ok := cfg.Config().Providers.Get("other")
	require.True(t, ok)
	other.APIKeyTemplate = "$OTHER_KEY"
	cfg.Config().Providers.Set("other", other)

	coord := &coordinator{
		mcpClients:     env.mcpClients,
		cfg:            cfg,
		sessions:       env.sessions,
		messages:       env.messages,
		permissions:    env.permissions,
		history:        env.history,
		filetracker:    *env.filetracker,
		subagents:      newSubagentRegistry(),
		branches:       newBranchController(),
		subagentRoutes: csync.NewMap[string, subagentRoute](),
	}
	coord.reconcileSubagents()
	coord.rootExecutor = coord.buildAgent(coderCfg.ID, false)

	return coord
}

// TestCompactSettingsComeFromTheCompactProvider is the C4 regression.
// Auto-compaction used to be handed the running model's provider
// options and credential-refresh callback, so a compact agent on
// another provider received options meant for a different API and,
// on a 401, refreshed the running model's credentials while its own
// stayed stale.
func TestCompactSettingsComeFromTheCompactProvider(t *testing.T) {
	coord := newSplitProviderCoordinator(t)
	other, ok := coord.cfg.Config().Providers.Get("other")
	require.True(t, ok)
	other.Speed = config.SpeedFlex
	coord.cfg.Config().Providers.Set("other", other)

	host := instantiate(t, coord, config.AgentCoder)
	require.Equal(t, "mock", host.Model.Provider, "precondition: the turn runs on mock")

	compact := coord.compactFor(t.Context(), "session", resolvedAgent{Host: host})
	require.True(t, compact.ready, "the compact agent must resolve against its own provider")
	require.Equal(t, "other", compact.agent.Model.ModelCfg.Provider,
		"precondition: compaction runs on the other provider")
	require.Equal(t, new("flex"), compact.options[openai.Name].(*openai.ProviderOptions).ServiceTier)
	require.Equal(t, "other", compact.provider.ID,
		"the options and auth refresh must come from the provider compaction actually talks to")

	// Only the other provider re-resolves its key, so a non-nil
	// callback here can only have been built from that provider — the
	// running model's would have been nil.
	mainProvider, ok := coord.cfg.Config().Providers.Get(host.Model.Provider)
	require.True(t, ok)
	require.Nil(t, coord.makeAuthRefreshCallback(mainProvider),
		"precondition: the running model's provider has nothing to refresh")
	require.NotNil(t, compact.onAuthRefresh,
		"a 401 from the compact model must refresh the compact model's credentials")
}

// TestCompactSettingsAreAbsentWhenCompactionCannotResolve pins that a
// turn still runs when compaction could not be prepared. Refusing to
// start would be worse than starting without a recovery path.
func TestCompactSettingsAreAbsentWhenCompactionCannotResolve(t *testing.T) {
	coord := newSplitProviderCoordinator(t)
	delete(coord.cfg.Config().Agents, config.AgentCompact)

	compact := coord.compactFor(t.Context(), "session", resolvedAgent{Host: instantiate(t, coord, config.AgentCoder)})
	require.False(t, compact.ready)
	require.False(t, compact.agent.Available())
	require.Nil(t, compact.onAuthRefresh,
		"no provider was resolved, so there is nothing to refresh credentials for")
}

// TestCompactForUsesHostsCustomCompactAgent pins that an agent naming
// its own compact_agent is summarized by that agent — its model, slot
// and prompt — instead of always going through the built-in compact
// agent.
func TestCompactForUsesHostsCustomCompactAgent(t *testing.T) {
	coord := newSplitProviderCoordinator(t)

	// Clone the (already fully resolved) built-in compact agent so the
	// custom one starts from a valid shape, then point it at its own
	// id, slot and prompt.
	myCompact := coord.cfg.Config().Agents[config.AgentCompact]
	myCompact.ID = "my-compact"
	myCompact.Model = config.ModelSelection{Slot: config.SlotChore}
	myCompact.Prompt = config.AgentPrompt{Action: config.PromptReplace, Content: "CUSTOM SUMMARY PROMPT"}
	coord.cfg.Config().Agents["my-compact"] = myCompact

	coderCfg := coord.cfg.Config().Agents[config.AgentCoder]
	coderCfg.CompactAgent = "my-compact"
	coord.cfg.Config().Agents[config.AgentCoder] = coderCfg

	host := instantiate(t, coord, config.AgentCoder)
	compact := coord.compactFor(t.Context(), "session", resolvedAgent{Host: host})

	require.True(t, compact.ready)
	require.Equal(t, "my-compact", compact.agent.ID)
	require.Contains(t, compact.agent.SystemPrompt, "CUSTOM SUMMARY PROMPT")
	require.Equal(t, "other", compact.provider.ID,
		"the custom compact agent's own slot must decide its provider, not the coder's")
}

// TestCompactForFallsBackWhenHostsCompactAgentIsInvalid pins that an
// unresolvable compact_agent reference does not take compaction down
// with it: CompactAgentIDFor falls back to the built-in compact agent
// rather than leaving the turn without a recovery path.
func TestCompactForFallsBackWhenHostsCompactAgentIsInvalid(t *testing.T) {
	coord := newSplitProviderCoordinator(t)

	coderCfg := coord.cfg.Config().Agents[config.AgentCoder]
	coderCfg.CompactAgent = "does-not-exist"
	coord.cfg.Config().Agents[config.AgentCoder] = coderCfg

	host := instantiate(t, coord, config.AgentCoder)
	compact := coord.compactFor(t.Context(), "session", resolvedAgent{Host: host})

	require.True(t, compact.ready)
	require.Equal(t, config.AgentCompact, compact.agent.ID)
}

// TestBuildCompactAgentRebuildModelResolvesAgain pins that the
// RebuildModel closure buildCompactAgent attaches to its result
// actually re-resolves the same compact agent it was built from: it
// is the callback a 401 mid-compaction uses to get a fresh model
// after a credential refresh, so it must not be a dead field nobody
// ever calls.
func TestBuildCompactAgentRebuildModelResolvesAgain(t *testing.T) {
	coord := newSplitProviderCoordinator(t)
	host := instantiate(t, coord, config.AgentCoder)

	compact := coord.compactFor(t.Context(), "session", resolvedAgent{Host: host})
	require.True(t, compact.ready)

	model, err := compact.agent.RebuildModel(t.Context())
	require.NoError(t, err)
	require.NotNil(t, model)
}

// TestCompactForSharesHostPrefixOnTheSameModel pins the cache-sharing
// shape: when compaction lands on the host's own model, the summary
// request carries the host's tools and system prompt and the host's
// cache key, and the compact prompt moves to the instructions.
func TestCompactForSharesHostPrefixOnTheSameModel(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	coord.cfg.Config().Options.MaxParallelToolCalls = 2
	host := resolveCoder(t, coord)
	require.Equal(t, 2, host.MaxParallelToolCalls)
	require.NotEmpty(t, host.FormalTools, "precondition: the host has tools to share")

	compact := coord.compactFor(t.Context(), "session", host)
	require.True(t, compact.ready)
	require.True(t, compact.agent.inheritsPrefix())
	require.Equal(t, config.AgentCompact, compact.agent.ID,
		"the summary is still attributed to the compact agent")
	require.Equal(t, host.Model.ModelCfg, compact.agent.Model.ModelCfg)
	require.Len(t, compact.agent.FormalTools, len(host.FormalTools))
	require.Empty(t, compact.agent.ActualTools)
	require.Equal(t, host.MaxParallelToolCalls, compact.agent.MaxParallelToolCalls)
	require.Equal(t, host.SystemPrompt, compact.agent.SystemPrompt)
	require.Contains(t, compact.agent.SupplementalPrompt, "You are summarizing a conversation")

	providerCfg, ok := coord.cfg.Config().Providers.Get("mock")
	require.True(t, ok)
	require.Equal(t, getProviderOptions(host.Model, providerCfg, buildPromptCacheKey("session", host.ID)), compact.options,
		"the request must use the host's cache key to land on the host's cache route")
	require.NotEqual(t, getProviderOptions(host.Model, providerCfg, buildPromptCacheKey("session", config.AgentCompact)), compact.options)
}

// TestCompactForKeepsItsOwnPromptOnAnotherModel pins that a compact
// agent on a different model than its host sends its own prompt: its
// cache is not the host's, so there is nothing to share.
func TestCompactForKeepsItsOwnPromptOnAnotherModel(t *testing.T) {
	coord := newSplitProviderCoordinator(t)
	host := resolveCoder(t, coord)

	compact := coord.compactFor(t.Context(), "session", host)
	require.True(t, compact.ready)
	require.False(t, compact.agent.inheritsPrefix())
	require.Empty(t, compact.agent.SupplementalPrompt)
	require.Contains(t, compact.agent.SystemPrompt, "You are summarizing a conversation")
	require.Empty(t, compact.agent.FormalTools)
	require.Empty(t, compact.agent.ActualTools)
}

// TestCompactForDoesNotShareWithoutAResolvedHost pins that a host that
// only carries its instance, which is what a session that cannot
// resolve its agent gets, falls back to the compact agent's own prompt.
func TestCompactForDoesNotShareWithoutAResolvedHost(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	compact := coord.compactFor(t.Context(), "session", resolvedAgent{Host: instantiate(t, coord, config.AgentCoder)})
	require.True(t, compact.ready)
	require.False(t, compact.agent.inheritsPrefix())
	require.Contains(t, compact.agent.SystemPrompt, "You are summarizing a conversation")
}
