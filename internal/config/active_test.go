package config

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/stretchr/testify/require"
)

func activeTestConfig() *Config {
	temp := 0.5
	return &Config{
		Options: &Options{},
		Slots: map[SlotName]SlotDefinition{
			SlotMain:  {Provider: "anthropic", Model: "claude"},
			SlotChore: {Provider: "openai", Model: "gpt-mini"},
			"fast":    {Provider: "groq", Model: "llama"},
		},
		// The preset that used to live on SlotMain's SelectedModel now
		// lives on the provider's catalog entry.
		Providers: csync.NewMapFrom(map[string]ProviderConfig{
			"anthropic": {
				ID: "anthropic",
				Models: []ProviderModel{
					{
						Model: catwalk.Model{
							ID:      "claude",
							Options: catwalk.ModelOptions{ProviderOptions: map[string]any{"beta": true}},
						},
						Variants: map[string]SelectedModelOverride{
							"careful": {Temperature: &temp},
						},
					},
				},
			},
			"openai": {
				ID:     "openai",
				Models: []ProviderModel{{Model: catwalk.Model{ID: "gpt-mini"}}},
			},
			"groq": {
				ID:     "groq",
				Models: []ProviderModel{{Model: catwalk.Model{ID: "llama"}}},
			},
		}),
		Agents: map[string]Agent{
			"coder":   {ID: "coder", Model: ModelSelection{Slot: SlotMain}, DisabledTools: []string{"bash"}},
			"scout":   {ID: "scout", Model: ModelSelection{Slot: "fast"}, ContextPaths: []string{"NOTES.md"}},
			"typo":    {ID: "typo", Model: ModelSelection{Slot: "mian"}},
			"unnamed": {ID: "unnamed"},
		},
	}
}

func TestInstantiateAgentCopiesFromGlobalConfig(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	active, ok := cfg.InstantiateAgent("scout")
	require.True(t, ok)
	require.Equal(t, "scout", active.Agent.ID)
	require.Equal(t, SlotName("fast"), active.Agent.Model.Slot)
	require.Equal(t, "groq", active.Model.Provider)
	require.Equal(t, "llama", active.Model.Model)
}

func TestInstantiateAgentRejectsUnknownAgent(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	_, ok := cfg.InstantiateAgent("ghost")
	require.False(t, ok)
}

func TestInstantiateAgentFallsBackToMainOnBadModelName(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	// A typo in the model name must not brick the agent.
	active, ok := cfg.InstantiateAgent("typo")
	require.True(t, ok)
	require.Equal(t, "claude", active.Model.Model)

	// An agent that names no model at all resolves to main too.
	active, ok = cfg.InstantiateAgent("unnamed")
	require.True(t, ok)
	require.Equal(t, "claude", active.Model.Model)
}

func TestInstantiatedAgentsDoNotShareMutableState(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	a, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	b, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)

	// Editing one session's instance must not reach the other, nor
	// the published config every other reader still holds.
	a.Agent.DisabledTools[0] = "read"

	require.Equal(t, "bash", b.Agent.DisabledTools[0])
	require.Equal(t, "bash", cfg.Agents["coder"].DisabledTools[0])
}

func TestActiveAgentStateRoundTripKeepsModelAndRefreshesDefinition(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	// The session picks a model the config never named for it.
	picked := ModelSelection{Provider: "groq", Model: "llama"}
	active, ok := cfg.InstantiateLayered("coder", picked, nil, ActiveAgent{})
	require.True(t, ok)
	state := active.State()

	require.Equal(t, "coder", state.Agent)
	require.Equal(t, picked, state.SessionModel)

	// Meanwhile the config file changed the agent's prompt.
	agent := cfg.Agents["coder"]
	agent.Prompt = AgentPrompt{Action: PromptReplace, Content: "You are new."}
	cfg.Agents["coder"] = agent

	restored, ok := cfg.Restore(state)
	require.True(t, ok)

	// Definition follows the config file...
	require.Equal(t, agent.Prompt, restored.Agent.Prompt)
	// ...while the model selection stays the session's own.
	require.Equal(t, "groq", restored.Model.Provider)
	require.Equal(t, "llama", restored.Model.Model)
}

func TestRestoreSlotAlwaysFollowsTheCurrentConfigLayout(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	picked := ModelSelection{Provider: "groq", Model: "llama"}
	state := ActiveAgentState{
		Agent:        "coder",
		SessionModel: picked,
	}

	restored, ok := cfg.Restore(state)
	require.True(t, ok)
	require.Equal(t, SlotMain, restored.Agent.Model.Slot, "coder's own config currently names SlotMain")

	// The config is reorganized: "coder" now runs on a different slot.
	agent := cfg.Agents["coder"]
	agent.Model.Slot = SlotChore
	cfg.Agents["coder"] = agent

	restored, ok = cfg.Restore(state)
	require.True(t, ok)
	require.Equal(t, SlotChore, restored.Agent.Model.Slot,
		"restoring the exact same persisted state must follow the slot layout as it stands now")
}

// TestStateOmitsModelWhenNothingWasPicked pins the other half of A1: a
// session that never picked a model must not freeze whatever the
// config happened to resolve at instantiation time into its persisted
// state, or a later config change would stop reaching it.
func TestStateOmitsModelWhenNothingWasPicked(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	active, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	require.True(t, active.SessionModel.IsZero(), "a freshly instantiated agent has picked nothing")

	state := active.State()
	require.Empty(t, state.AgentPicks, "no pick may be persisted until the user actually makes one")
	require.True(t, state.SessionModel.IsZero(), "no pick may be persisted until the user actually makes one")
}

func TestRestoreFallsBackWhenStateCarriesNoModel(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	// A state written before the session ever chose a model must not
	// blank out the agent's configured model.
	restored, ok := cfg.Restore(ActiveAgentState{Agent: "scout"})
	require.True(t, ok)
	require.Equal(t, SlotName("fast"), restored.Agent.Model.Slot)
	require.Equal(t, "llama", restored.Model.Model)
}

func TestRestoreReportsAgentThatNoLongerResolves(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	_, ok := cfg.Restore(ActiveAgentState{Agent: "deleted"})
	require.False(t, ok)
}

func TestActiveAgentStateIsZero(t *testing.T) {
	t.Parallel()

	require.True(t, ActiveAgentState{}.IsZero())
	require.False(t, ActiveAgentState{Agent: "coder"}.IsZero())
}

func TestInternalAgentDoesNotInheritOnAMatchingSlot(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["compact"] = Agent{ID: "compact", Model: ModelSelection{Slot: SlotMain}}

	host, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	host.Model = SelectedModel{Provider: "anthropic", Model: "claude-opus"}

	compact, ok := cfg.InstantiateUnder("compact", host)
	require.True(t, ok)
	require.Equal(t, "claude", compact.Model.Model, "sharing a slot does not imply inheritance")
}

// TestInternalAgentOnAnotherRoleIgnoresTheHost pins the other half:
// the session overrode one role, and titling is not on it, so titling
// stays on the cheap model the config assigns it.
func TestInternalAgentOnAnotherRoleIgnoresTheHost(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["title"] = Agent{ID: "title", Model: ModelSelection{Slot: SlotChore}}

	host, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	host.Model = SelectedModel{Provider: "anthropic", Model: "claude-opus"}

	title, ok := cfg.InstantiateUnder("title", host)
	require.True(t, ok)
	require.Equal(t, "gpt-mini", title.Model.Model,
		"a role the session never chose for must stay on its configured model")
}

// TestInternalAgentWithoutAHostFallsBackToConfig covers the callers
// that belong to no session at all.
func TestInternalAgentWithoutAHostFallsBackToConfig(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["generate"] = Agent{ID: "generate", Model: ModelSelection{Slot: SlotMain}}

	generate, ok := cfg.InstantiateUnder("generate", ActiveAgent{})
	require.True(t, ok)
	require.Equal(t, "claude", generate.Model.Model)
}

// TestInternalAgentDoesNotShareMutableStateWithItsHost pins that an
// inherited model is copied by value, not aliased: retuning the
// host's model after the internal agent was instantiated must not
// reach back into the instance that already copied it.
func TestInternalAgentDoesNotShareMutableStateWithItsHost(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["compact"] = Agent{ID: "compact", Model: ModelSelection{Inherited: true}}

	host, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	host.Model.Variant = VariantStack{"careful"}

	compact, ok := cfg.InstantiateUnder("compact", host)
	require.True(t, ok)
	require.Equal(t, host.Model, compact.Model)

	host.Model.Variant[0] = "changed"
	require.Equal(t, VariantStack{"careful"}, compact.Model.Variant)
	host.Model = SelectedModel{Provider: "changed", Model: "changed"}

	require.Equal(t, "anthropic", compact.Model.Provider,
		"the inherited model must be copied, not aliased to the host's")
	require.Equal(t, "claude", compact.Model.Model)
}

// TestUnknownInternalAgentIsReported keeps a missing agent a caller
// decision rather than a silent empty instance.
func TestUnknownInternalAgentIsReported(t *testing.T) {
	t.Parallel()

	_, ok := activeTestConfig().InstantiateUnder("nope", ActiveAgent{})
	require.False(t, ok)
}

// TestInstantiateAgentFallsBackToSlotVariant pins the new fallback: a
// slot's own Variant takes effect for an agent that names none of its
// own, the same way its model and Think default already do.
func TestInstantiateAgentFallsBackToSlotVariant(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	slot := cfg.Slots[SlotMain]
	slot.Variant = variantPick("careful")
	cfg.Slots[SlotMain] = slot

	active, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	require.Empty(t, active.Agent.Model.Variant, "the agent config itself still names nothing")
	require.Equal(t, VariantStack{"careful"}, active.Model.Variant)
}

// TestInstantiateAgentVariantOutranksSlotVariant pins the priority
// order: when both the agent and its slot name a variant, the
// agent's own wins.
func TestInstantiateAgentVariantOutranksSlotVariant(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	slot := cfg.Slots[SlotMain]
	slot.Variant = variantPick("careful")
	cfg.Slots[SlotMain] = slot
	agent := cfg.Agents["coder"]
	agent.Model.Variant = variantPick("custom")
	cfg.Agents["coder"] = agent

	active, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	require.Equal(t, VariantStack{"custom"}, active.Model.Variant)
}

// TestRestoreExplicitBaselinePickOutranksSlotVariant pins that backing
// out of a preset is a hard opt-out: it must not fall through to the
// slot's own default, or a user could never actually reach baseline
// on a slot that names one.
func TestRestoreExplicitBaselinePickOutranksSlotVariant(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	slot := cfg.Slots[SlotMain]
	slot.Variant = variantPick("careful")
	cfg.Slots[SlotMain] = slot

	active, ok := cfg.Restore(ActiveAgentState{
		Agent:        "coder",
		SessionModel: ModelSelection{Variant: variantPick()},
	})
	require.True(t, ok)
	require.Empty(t, active.Model.Variant,
		"an explicit baseline pick must not fall back to the slot's variant")
}

func TestModelSelectionOutranksConfig(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	agent := cfg.Agents["scout"]
	agent.Model.Variant = variantPick("custom")
	cfg.Agents["scout"] = agent

	active, ok := cfg.InstantiateWith("scout", map[string]ModelSelection{
		"scout": {Provider: "anthropic", Model: "claude", Variant: variantPick("careful")},
	})
	require.True(t, ok)
	require.Equal(t, "anthropic", active.Model.Provider)
	require.Equal(t, "claude", active.Model.Model)
	require.Equal(t, VariantStack{"careful"}, active.Model.Variant,
		"the pick's variant must outrank the agent's own configured variant")
	require.Equal(t, SlotName("fast"), active.Agent.Model.Slot,
		"a pick must leave the configured source alone")
}

func TestInstantiateUnderIgnoresHostWhenTargetHasItsOwnPick(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["compact"] = Agent{ID: "compact", Model: ModelSelection{Inherited: true}}

	host, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	host.Model = SelectedModel{Provider: "anthropic", Model: "claude-opus"}
	host.AgentPicks = map[string]ModelSelection{
		"compact": {Provider: "groq", Model: "llama"},
	}

	compact, ok := cfg.InstantiateUnder("compact", host)
	require.True(t, ok)
	require.Equal(t, "llama", compact.Model.Model,
		"compact's own pick must win over inheriting the host's model")
}

// TestRestoreKeepsBothPickLayers pins that both layers are restored
// whole: the running agent runs on its session model while the table
// for other agents stays available to whatever it dispatches.
func TestRestoreKeepsBothPickLayers(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	state := ActiveAgentState{
		Agent:        "coder",
		SessionModel: ModelSelection{Provider: "openai", Model: "gpt-mini"},
		AgentPicks: map[string]ModelSelection{
			"scout": {Provider: "anthropic", Model: "claude"},
		},
	}

	restored, ok := cfg.Restore(state)
	require.True(t, ok)
	require.Equal(t, "gpt-mini", restored.Model.Model)
	require.Equal(t, "claude", restored.AgentPicks["scout"].Model,
		"a pick made for another agent must survive the restore")
	require.Equal(t, state, restored.State(),
		"both layers must round-trip through State unchanged")
}

// TestInstantiateUnderWithoutParentFallsBackToCoderSlot pins
// InstantiateUnder's fallback: dispatching an inherited agent with no
// live parent — the zero ActiveAgent a top-level or hostless call
// passes — runs on the coder's own slot, exactly like InstantiateAgent
// resolves "inherited" on its own.
func TestInstantiateUnderWithoutParentFallsBackToCoderSlot(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	agent := cfg.Agents["coder"]
	agent.Model.Slot = "fast"
	cfg.Agents["coder"] = agent
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	active, ok := cfg.InstantiateUnder("inherits", ActiveAgent{})
	require.True(t, ok)
	require.True(t, active.Agent.Model.Inherited)
	require.Equal(t, "llama", active.Model.Model)
}

func TestInstantiateUnderInheritsParentsLiveModel(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	parent, ok := cfg.InstantiateAgent("scout")
	require.True(t, ok)
	// The dispatcher moved off its own configured slot's model, the
	// way a session's own runtime model pick would.
	parent.Model = SelectedModel{Provider: "openai", Model: "gpt-mini"}

	active, ok := cfg.InstantiateUnder("inherits", parent)
	require.True(t, ok)
	require.Equal(t, "openai", active.Model.Provider)
	require.Equal(t, "gpt-mini", active.Model.Model)
	require.True(t, active.State().SessionModel.IsZero(), "the child must not persist the parent's model")
}

// TestInstantiateUnderVariantFollowsParentsEffectiveVariant pins that
// a plain inherited agent (naming no variant of its own) follows
// whatever preset the parent is actually running, not the model's own
// catalog default.
func TestInstantiateUnderVariantFollowsParentsEffectiveVariant(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	parent, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	parent.Model.Variant = VariantStack{"careful"}

	active, ok := cfg.InstantiateUnder("inherits", parent)
	require.True(t, ok)
	require.Equal(t, VariantStack{"careful"}, active.Model.Variant,
		"a plain inherited agent must follow the parent's own picked preset")
}

// TestInstantiateUnderOwnVariantOutranksParents pins the other half:
// a child that names its own variant keeps it, the same as it would
// against a named slot's own default.
func TestInstantiateUnderOwnVariantOutranksParents(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true, Variant: variantPick("custom")}}

	parent, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	parent.Model.Variant = VariantStack{"careful"}

	active, ok := cfg.InstantiateUnder("inherits", parent)
	require.True(t, ok)
	require.Equal(t, VariantStack{"custom"}, active.Model.Variant,
		"the child's own configured variant must outrank the parent's")
}

// TestInstantiateUnderParentsExplicitBaselineOverridesSlotDefault pins
// that a parent who explicitly backed out of a preset propagates that
// opt-out downward, rather than letting the child fall through to
// whatever default its own coder-slot fallback would have carried.
func TestInstantiateUnderParentsExplicitBaselineOverridesSlotDefault(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	slot := cfg.Slots[SlotMain]
	slot.Variant = variantPick("careful")
	cfg.Slots[SlotMain] = slot
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	parent, ok := cfg.InstantiateLayered("coder", ModelSelection{Variant: variantPick()}, nil, ActiveAgent{})
	require.True(t, ok)

	active, ok := cfg.InstantiateUnder("inherits", parent)
	require.True(t, ok)
	require.Empty(t, active.Model.Variant,
		"the parent's explicit baseline pick must not fall back to a slot default")
}

// TestInstantiateUnderThinkFollowsParentsExplicitPick pins that a
// parent's own explicit thinking-mode pick propagates down like its
// variant does, rather than being recomputed from the model's catalog
// default.
func TestInstantiateUnderThinkFollowsParentsExplicitPick(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	parent, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	parent.Think = true
	thinkPick := true
	parent.ThinkPick = &thinkPick

	active, ok := cfg.InstantiateUnder("inherits", parent)
	require.True(t, ok)
	require.True(t, active.Think, "the parent's explicit thinking pick must propagate")
}

// TestInstantiateUnderPickOutranksInheritance pins that a model pick
// for the dispatched agent itself, found in the parent's table, wins
// over inheriting the parent's model, the same as it already wins over
// a named slot.
func TestInstantiateUnderPickOutranksInheritance(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	parent, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	parent.AgentPicks = map[string]ModelSelection{
		"inherits": {Provider: "groq", Model: "llama"},
	}

	active, ok := cfg.InstantiateUnder("inherits", parent)
	require.True(t, ok)
	require.Equal(t, "groq", active.Model.Provider)
	require.Equal(t, "llama", active.Model.Model)
}

// TestInstantiateUnderLeavesNonInheritedAgentsUnchanged pins that
// InstantiateUnder is a strict superset of InstantiateAgent: an agent
// pinned to a real slot ignores parent entirely and resolves the same
// either way it is instantiated.
func TestInstantiateUnderLeavesNonInheritedAgentsUnchanged(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	parent, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	parent.Model = SelectedModel{Provider: "groq", Model: "llama"}

	viaAgent, ok := cfg.InstantiateAgent("scout")
	require.True(t, ok)
	viaUnder, ok := cfg.InstantiateUnder("scout", parent)
	require.True(t, ok)

	require.Equal(t, viaAgent.Agent.Model, viaUnder.Agent.Model)
	require.Equal(t, viaAgent.Model, viaUnder.Model)
}

// TestInstantiateUnderRejectsUnknownAgent mirrors
// TestInstantiateAgentRejectsUnknownAgent for the new entry point.
func TestInstantiateUnderRejectsUnknownAgent(t *testing.T) {
	t.Parallel()

	_, ok := activeTestConfig().InstantiateUnder("ghost", ActiveAgent{})
	require.False(t, ok)
}

// TestInstantiateUnderDoesNotShareMutableStateWithParent mirrors
// TestInternalAgentDoesNotShareMutableStateWithItsHost: the inherited
// model is copied by value, so retuning the parent's model after
// dispatch must not reach back into the instance that already
// inherited it.
func TestInstantiateUnderDoesNotShareMutableStateWithParent(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	parent, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)

	active, ok := cfg.InstantiateUnder("inherits", parent)
	require.True(t, ok)
	require.Equal(t, parent.Model, active.Model)

	parent.Model = SelectedModel{Provider: "changed", Model: "changed"}

	require.Equal(t, "anthropic", active.Model.Provider,
		"the inherited model must be copied, not aliased to the parent's")
	require.Equal(t, "claude", active.Model.Model)
}

func TestInternalAgentExplicitlyInheritsHostModel(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["reviewer"] = Agent{ID: "reviewer", Model: ModelSelection{Slot: "fast"}}
	cfg.Agents["compact"] = Agent{ID: "compact", Model: ModelSelection{Inherited: true}}

	host, ok := cfg.InstantiateAgent("reviewer")
	require.True(t, ok)

	compact, ok := cfg.InstantiateUnder("compact", host)
	require.True(t, ok)
	require.Equal(t, "groq", compact.Model.Provider,
		"an inherited internal agent must follow the host even though its own coder-slot fallback names a different slot")
	require.Equal(t, "llama", compact.Model.Model)
	require.Equal(t, host.Model, compact.Model)
}

// TestBuiltinCompactFollowsHostModel pins that the shipped compact
// definition follows whichever model its host runs on, so the summary
// request can reuse the host's prompt cache.
func TestBuiltinCompactFollowsHostModel(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["reviewer"] = Agent{ID: "reviewer", Model: ModelSelection{Slot: "fast"}}
	cfg.Agents[AgentCompact] = builtinAgents(nil, nil)[AgentCompact]

	host, ok := cfg.InstantiateAgent("reviewer")
	require.True(t, ok)

	compact, ok := cfg.InstantiateUnder(AgentCompact, host)
	require.True(t, ok)
	require.Equal(t, "groq", compact.Model.Provider)
	require.Equal(t, "llama", compact.Model.Model)
}

// TestSessionModelOutranksTheTreePickOutranksTheConfig pins the order of
// the stack, nearest layer winning.
func TestSessionModelOutranksTheTreePickOutranksTheConfig(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	tree := map[string]ModelSelection{"scout": {Provider: "anthropic", Model: "claude"}}
	session := ModelSelection{Provider: "openai", Model: "gpt-mini"}

	configOnly, ok := cfg.InstantiateLayered("scout", ModelSelection{}, nil, ActiveAgent{})
	require.True(t, ok)
	require.Equal(t, "llama", configOnly.Model.Model)

	withTree, ok := cfg.InstantiateLayered("scout", ModelSelection{}, tree, ActiveAgent{})
	require.True(t, ok)
	require.Equal(t, "claude", withTree.Model.Model, "the tree's pick must outrank the config")

	withSession, ok := cfg.InstantiateLayered("scout", session, tree, ActiveAgent{})
	require.True(t, ok)
	require.Equal(t, "gpt-mini", withSession.Model.Model, "the session's pick must outrank the tree's")
	require.Equal(t, SlotName("fast"), withSession.Agent.Model.Slot, "a pick leaves the configuration alone")
}

// TestAPresetOnlySessionPickKeepsTheTreesModel pins the overlay rule: a
// layer that names only a preset changes the preset and leaves the model
// to the layer below.
func TestAPresetOnlySessionPickKeepsTheTreesModel(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	tree := map[string]ModelSelection{"scout": {Provider: "anthropic", Model: "claude"}}

	active, ok := cfg.InstantiateLayered("scout", ModelSelection{Variant: variantPick("careful")}, tree, ActiveAgent{})
	require.True(t, ok)
	require.Equal(t, "claude", active.Model.Model, "the model must come from the tree's pick")
	require.Equal(t, VariantStack{"careful"}, active.Model.Variant)
}

// TestAModelSessionPickDropsTheTreesPreset pins the other half: a layer
// that names a model owns the preset too, since the tree's preset was
// chosen for a model this layer replaced.
func TestAModelSessionPickDropsTheTreesPreset(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	tree := map[string]ModelSelection{"coder": {
		Provider: "anthropic", Model: "claude",
		Variant: variantPick("careful"),
	}}

	active, ok := cfg.InstantiateLayered("coder", ModelSelection{Provider: "groq", Model: "llama"}, tree, ActiveAgent{})
	require.True(t, ok)
	require.Equal(t, "llama", active.Model.Model)
	require.Empty(t, active.Model.Variant)
}

func TestInheritedPickReplacesConfiguredSource(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		parent  bool
		variant *VariantStack
	}{
		{name: "no dispatcher"},
		{name: "live dispatcher", parent: true},
		{name: "agent preset", parent: true, variant: variantPick("custom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := activeTestConfig()
			cfg.Agents["configured"] = Agent{ID: "configured", Model: ModelSelection{Inherited: true}}
			cfg.Agents["picked"] = Agent{ID: "picked", Model: ModelSelection{Slot: SlotChore, Variant: tc.variant}}
			var parent ActiveAgent
			if tc.parent {
				parent, _ = cfg.InstantiateAgent("scout")
				parent.Model.Variant = VariantStack{"careful"}
				parent.Think = true
			}
			parent.AgentPicks = map[string]ModelSelection{"picked": {Inherited: true}}
			want, ok := cfg.InstantiateUnder("configured", parent)
			require.True(t, ok)
			got, ok := cfg.InstantiateUnder("picked", parent)
			require.True(t, ok)
			require.Equal(t, SlotChore, got.Agent.Model.Slot)
			require.Equal(t, want.Model, got.Model)
			require.Equal(t, want.Think, got.Think)
			require.True(t, got.SessionModel.IsZero())
		})
	}
}

func TestLayeredVariantThinking(t *testing.T) {
	t.Parallel()
	cfg := activeTestConfig()
	enabled := true
	provider, ok := cfg.Providers.Get("anthropic")
	require.True(t, ok)
	provider.Models[0].Variants["deep"] = SelectedModelOverride{Think: &enabled}
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}
	parent, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	deep := ModelSelection{Variant: variantPick("deep")}
	inherit := ModelSelection{Inherited: true}
	inheritDeep := ModelSelection{Inherited: true, Variant: variantPick("deep")}

	pinned := ModelSelection{Provider: parent.Model.Provider, Model: parent.Model.Model, Variant: variantPick("deep")}
	for _, tc := range []struct {
		name     string
		agent    string
		tree     ModelSelection
		local    ModelSelection
		inherits bool
	}{
		{"local preset on a configured model", "coder", ModelSelection{}, deep, false},
		{"local preset on configured inheritance", "inherits", ModelSelection{}, deep, true},
		{"local preset on tree inheritance", "scout", inherit, deep, true},
		{"tree inheritance with preset", "scout", inheritDeep, ModelSelection{}, true},
		{"local inheritance with preset", "scout", ModelSelection{}, inheritDeep, true},
		{"concrete model over inheritance", "inherits", inherit, pinned, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			picks := map[string]ModelSelection{tc.agent: tc.tree}
			active, ok := cfg.InstantiateLayered(tc.agent, tc.local, picks, parent)
			require.True(t, ok)
			require.True(t, active.Think)
			require.Nil(t, active.ThinkPick)

			dispatcher := parent
			disabled := false
			dispatcher.ThinkPick = &disabled
			active, ok = cfg.InstantiateLayered(tc.agent, tc.local, picks, dispatcher)
			require.True(t, ok)
			require.Equal(t, !tc.inherits, active.Think, "only inherited models follow explicit dispatcher thinking")
			require.Nil(t, active.ThinkPick)
		})
	}

	withPreset, ok := cfg.Restore(ActiveAgentState{Agent: "coder", SessionModel: deep})
	require.True(t, ok)
	require.True(t, withPreset.Think)
	baseline := ModelSelection{Variant: variantPick()}
	active, ok := cfg.InstantiateLayered("inherits", baseline, nil, withPreset)
	require.True(t, ok)
	require.False(t, active.Think, "opting out of the parent's preset restores baseline thinking")

	withPreset.ThinkPick = &enabled
	withPreset.AgentPicks = map[string]ModelSelection{"compact": baseline}
	cfg.Agents["compact"] = Agent{ID: "compact", Model: ModelSelection{Slot: SlotMain}}
	compact, ok := cfg.InstantiateUnder("compact", withPreset)
	require.True(t, ok)
	require.False(t, compact.Think, "a shared slot does not inherit the host's thinking choice")
}

func TestInheritedPickLayerPrecedence(t *testing.T) {
	t.Parallel()
	cfg := activeTestConfig()
	parent, ok := cfg.InstantiateAgent("coder")
	require.True(t, ok)
	parent.Model.Variant = VariantStack{"careful"}
	parent.Think = true
	inherit := ModelSelection{Inherited: true}
	require.False(t, inherit.IsZero())
	pinned := ModelSelection{Provider: "openai", Model: "gpt-mini", Variant: variantPick()}

	active, ok := cfg.InstantiateLayered("scout", inherit, map[string]ModelSelection{"scout": pinned}, parent)
	require.True(t, ok)
	require.Equal(t, parent.Model.Model, active.Model.Model)
	require.Equal(t, parent.Model.Variant, active.Model.Variant)
	require.True(t, active.Think)
	require.True(t, active.SessionModel.Inherited)
	require.Nil(t, active.SessionModel.Variant)
	require.Equal(t, inherit, active.State().SessionModel)

	restored, ok := cfg.Restore(active.State())
	require.True(t, ok)
	require.Equal(t, active.State(), restored.State())
	require.True(t, restored.SessionModel.Inherited)
	require.Equal(t, "claude", restored.Model.Model)
	require.Empty(t, restored.Model.Variant)

	active, ok = cfg.InstantiateLayered("scout", pinned, map[string]ModelSelection{"scout": inherit}, parent)
	require.True(t, ok)
	require.Equal(t, SlotName("fast"), active.Agent.Model.Slot)
	require.Equal(t, SelectedModel{Provider: pinned.Provider, Model: pinned.Model}, active.Model)
	require.Equal(t, pinned.Variant, active.SessionModel.Variant)
	require.False(t, active.Think)
}

// TestAnInheritedAgentFollowsTheDispatchersSessionModel pins live
// inheritance: the dispatcher's own session pick is what it actually
// runs, so it is what an inherited child runs.
func TestAnInheritedAgentFollowsTheDispatchersSessionModel(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	dispatcher, ok := cfg.Restore(ActiveAgentState{
		Agent:        "coder",
		SessionModel: ModelSelection{Provider: "groq", Model: "llama"},
	})
	require.True(t, ok)

	child, ok := cfg.InstantiateUnder("inherits", dispatcher)
	require.True(t, ok)
	require.Equal(t, "llama", child.Model.Model)
	require.True(t, child.SessionModel.IsZero(), "an inherited model is not the child's own session pick")
}

// TestATreePickOutranksInheritingTheDispatchersSessionModel pins that the
// middle layer still sits above inheritance, which is the bottom layer.
func TestATreePickOutranksInheritingTheDispatchersSessionModel(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["inherits"] = Agent{ID: "inherits", Model: ModelSelection{Inherited: true}}

	dispatcher, ok := cfg.Restore(ActiveAgentState{
		Agent:        "coder",
		SessionModel: ModelSelection{Provider: "groq", Model: "llama"},
		AgentPicks: map[string]ModelSelection{
			"inherits": {Provider: "openai", Model: "gpt-mini"},
		},
	})
	require.True(t, ok)

	child, ok := cfg.InstantiateUnder("inherits", dispatcher)
	require.True(t, ok)
	require.Equal(t, "gpt-mini", child.Model.Model)
}

// TestAnAgentThatIsNotInheritedIgnoresTheDispatchersSessionModel pins
// that a session pick reaches only the agents that inherit.
func TestAnAgentThatIsNotInheritedIgnoresTheDispatchersSessionModel(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()

	dispatcher, ok := cfg.Restore(ActiveAgentState{
		Agent:        "coder",
		SessionModel: ModelSelection{Provider: "openai", Model: "gpt-mini"},
	})
	require.True(t, ok)

	child, ok := cfg.InstantiateUnder("scout", dispatcher)
	require.True(t, ok)
	require.Equal(t, "llama", child.Model.Model, "scout is pinned to its own slot")
}

func TestAHostedAgentUsesItsOwnSlotUnlessItHasAPick(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	cfg.Agents["compact"] = Agent{ID: "compact", Model: ModelSelection{Slot: SlotMain}}
	session := ModelSelection{Provider: "groq", Model: "llama"}

	host, ok := cfg.InstantiateLayered("coder", session, nil, ActiveAgent{})
	require.True(t, ok)
	compact, ok := cfg.InstantiateUnder("compact", host)
	require.True(t, ok)
	require.Equal(t, "claude", compact.Model.Model, "an explicit slot ignores the host's selection")

	host, ok = cfg.InstantiateLayered("coder", session, map[string]ModelSelection{
		"compact": {Provider: "openai", Model: "gpt-mini"},
	}, ActiveAgent{})
	require.True(t, ok)
	compact, ok = cfg.InstantiateUnder("compact", host)
	require.True(t, ok)
	require.Equal(t, "gpt-mini", compact.Model.Model, "a pick for compact must outrank the host's model")
	require.Equal(t, SlotMain, compact.Agent.Model.Slot)
}

// TestAPickThatNoLongerResolvesStaysInItsLayer pins that skipping a pick
// at resolve time never rewrites the persisted layers.
func TestAPickThatNoLongerResolvesStaysInItsLayer(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	gone := ModelSelection{Provider: "ghost", Model: "gone"}
	state := ActiveAgentState{
		Agent:        "coder",
		SessionModel: gone,
		AgentPicks:   map[string]ModelSelection{"scout": gone},
	}

	restored, ok := cfg.Restore(state)
	require.True(t, ok)
	require.Equal(t, "claude", restored.Model.Model, "the agent must fall back to the config")
	require.Equal(t, state, restored.State(), "both layers must stay as they were written")
}

// TestAFallenBackSessionPickStillLetsTheTreePickApply pins that an
// unresolvable nearest layer does not hide the layer below it.
func TestAFallenBackSessionPickStillLetsTheTreePickApply(t *testing.T) {
	t.Parallel()

	cfg := activeTestConfig()
	tree := map[string]ModelSelection{"coder": {Provider: "groq", Model: "llama"}}
	gone := ModelSelection{Provider: "ghost", Model: "gone"}

	active, ok := cfg.InstantiateLayered("coder", gone, tree, ActiveAgent{})
	require.True(t, ok)
	require.Equal(t, "llama", active.Model.Model)
}
