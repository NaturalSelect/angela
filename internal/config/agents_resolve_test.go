package config

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/stretchr/testify/require"
)

// newAgentTestConfig returns a Config whose AgentPaths point at a temp
// directory containing the given markdown agent files (name -> content),
// so tests can exercise the markdown merge layer without touching global
// or project directories.
func newAgentTestConfig(t *testing.T, mdFiles map[string]string) *Config {
	t.Helper()
	cfg := &Config{Options: &Options{}, Providers: csync.NewMap[string, ProviderConfig]()}
	if len(mdFiles) == 0 {
		return cfg
	}
	dir := t.TempDir()
	for name, content := range mdFiles {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o644))
	}
	cfg.Options.AgentPaths = []string{dir}
	return cfg
}

func TestResolveAgents_ThreeLayerOverride(t *testing.T) {
	cfg := newAgentTestConfig(t, map[string]string{
		"explore": "---\ndescription: Custom explore description\n---\n",
	})
	cfg.AgentConfigs = map[string]Agent{
		AgentExplore: {Model: ModelSelection{Slot: SlotMain}},
	}

	agents := cfg.ResolveAgents()
	explore, ok := agents[AgentExplore]
	require.True(t, ok)
	require.Equal(t, "Custom explore description", explore.Description, "markdown layer should win for description")
	require.Equal(t, SlotMain, explore.Model.Slot, "JSON layer should win for model")
	require.Equal(t, AgentModeSubagent, explore.Mode, "builtin default should survive when no layer overrides it")
}

func TestResolveAgents_Idempotent(t *testing.T) {
	cfg := newAgentTestConfig(t, map[string]string{
		"reviewer": "---\ndescription: Reviews code\n---\nYou review code.",
	})

	first := cfg.ResolveAgents()
	second := cfg.ResolveAgents()
	require.Equal(t, first, second)
}

func TestResolveAgents_GlobalDisabledToolsOverridesExplicitWhitelist(t *testing.T) {
	cfg := &Config{
		Options: &Options{DisabledTools: []string{"Bash"}},
		AgentConfigs: map[string]Agent{
			"reviewer": {Description: "x", AllowedTools: &AllowedToolSet{Kind: ToolSetScope, Tools: []string{"Bash", "Read"}}},
		},
	}

	agents := cfg.ResolveAgents()
	reviewer, ok := agents["reviewer"]
	require.True(t, ok)
	require.NotContains(t, reviewer.AllowedTools.Tools, "Bash", "global DisabledTools must win over an agent's explicit whitelist")
	require.Contains(t, reviewer.AllowedTools.Tools, "Read")
}

func TestResolveAgents_CustomAgentDefaultsToBaseTools(t *testing.T) {
	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			"reviewer": {
				Description: "Reviews code", Mode: AgentModeSubagent,
				Prompt: AgentPrompt{Action: PromptReplace, Content: "Review the diff."},
			},
		},
	}

	agents := cfg.ResolveAgents()
	reviewer, ok := agents["reviewer"]
	require.True(t, ok)
	require.NotEmpty(t, reviewer.AllowedTools.Tools)
	require.ElementsMatch(t, filterSlice(allToolNames(), []string{"Git"}, false), reviewer.AllowedTools.Tools)
}

// TestResolveAgents_CustomPrimaryIsNotDowngraded pins that primary mode
// is no longer reserved for the coder. A user agent declaring
// "mode: primary" is one a session can be switched to, so silently
// rewriting it to a subagent made the declaration a lie: the agent
// showed up as a delegation target instead of a session driver.
func TestResolveAgents_CustomPrimaryIsNotDowngraded(t *testing.T) {
	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			"reviewer": {Description: "x", Mode: AgentModePrimary},
		},
	}

	agents := cfg.ResolveAgents()
	reviewer, ok := agents["reviewer"]
	require.True(t, ok)
	require.Equal(t, AgentModePrimary, reviewer.Mode,
		"a custom agent that declares primary mode must keep it")
	require.Equal(t, AgentModePrimary, agents[AgentCoder].Mode,
		"a second primary must not cost the coder its own primary mode")
}

// TestResolveAgents_DefaultModeIsSubagent pins the other half: primary
// has to be asked for. An agent that says nothing about mode is a
// delegation target, not a session driver.
func TestResolveAgents_DefaultModeIsSubagent(t *testing.T) {
	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			"reviewer": {Description: "x"},
		},
	}

	agents := cfg.ResolveAgents()
	require.Equal(t, AgentModeSubagent, agents["reviewer"].Mode)
}

// A branch is dispatched like a subagent but is not one: it forks the
// caller's transcript and then talks to the user. Angela ships no branch of
// its own, so this mode only ever arrives from user configuration — losing it
// in resolution would accept "mode: branch" and then quietly demote it to an
// ordinary delegation that nobody can reply to.
func TestResolveAgents_CustomBranchIsNotDowngraded(t *testing.T) {
	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			"pairing": {Description: "x", Mode: AgentModeBranch},
		},
	}

	agents := cfg.ResolveAgents()
	require.Equal(t, AgentModeBranch, agents["pairing"].Mode)
	require.NotEqual(t, AgentModeSubagent, agents["pairing"].Mode)
}

// Branch mode suspends the caller until a human resolves it, so it is never
// the right default for an agent the user did not ask for. plan,
// co-design and deep-research are the deliberate exceptions; co-design is
// never forked on the model's own initiative, only when the user asks for
// it. This keeps any other builtin from drifting into branch mode.
func TestResolveAgents_BuiltinBranchesAreExactlyPlanCoDesignAndDeepResearch(t *testing.T) {
	cfg := &Config{Options: &Options{}}

	var branches []string
	for id, agent := range cfg.ResolveAgents() {
		if agent.Mode == AgentModeBranch {
			branches = append(branches, id)
		}
	}
	slices.Sort(branches)
	require.Equal(t, []string{AgentCoDesign, AgentDeepResearch, AgentPlan}, branches)
}

func TestResolveAgents_PlanIsNotRequiredForRoutineFixes(t *testing.T) {
	t.Parallel()

	agents := (&Config{Options: &Options{}}).ResolveAgents()
	plan := agents[AgentPlan].Description
	require.Contains(t, plan, "explicitly asks for an implementation plan")
	require.Contains(t, plan, "substantial design tradeoffs")
	require.Contains(t, plan, "skip planning for routine fixes")
	require.Contains(t, plan, "use `Question` instead")
	require.NotContains(t, plan, "Use it proactively")
	require.Contains(t, agents[AgentExplore].Description, "Use it proactively")
}

// Co-design hands back a design document the user builds through plans. If its
// description told the coder to implement the result, merging the branch
// would start building the whole solution at once.
func TestResolveAgents_CoDesignDescriptionDoesNotAskForImplementation(t *testing.T) {
	description := (&Config{Options: &Options{}}).ResolveAgents()[AgentCoDesign].Description

	require.Contains(t, description, "do not start implementing it")
	require.NotContains(t, description, "takes the place of plan")
}

// A config written for the removed sketch agent has no builtin left to merge
// onto. Resolved as a fresh custom agent it would inherit every coder tool and
// be offered for dispatch with no description, so it must be dropped loudly.
func TestResolveAgents_RetiredSketchConfigIsIgnored(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) *Config
	}{
		{"json", func(t *testing.T) *Config {
			cfg := newAgentTestConfig(t, nil)
			cfg.AgentConfigs = map[string]Agent{"sketch": {Model: ModelSelection{Slot: SlotMain}}}
			return cfg
		}},
		{"markdown", func(t *testing.T) *Config {
			return newAgentTestConfig(t, map[string]string{
				"sketch": "---\nmode: branch\n---\nYou sketch designs.",
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureWarnings(t)

			agents := tc.setup(t).ResolveAgents()

			require.NotContains(t, agents, "sketch")
			require.Contains(t, buf.String(), "no longer exists")
			require.Contains(t, buf.String(), `"replacement":"co-design"`)
		})
	}
}

// Only deep-research runs commands, because a root cause needs a reproduction.
// Plan and co-design read git history through the read-only Git tool and hold no
// shell. Writing is off the table for all three, so the branch's document stays
// its only product.
func TestResolveAgents_BranchesDoNotWrite(t *testing.T) {
	cfg := &Config{Options: &Options{}}
	agents := cfg.ResolveAgents()
	shell := []string{"Bash", "JobOutput", "JobKill"}

	for _, id := range []string{AgentPlan, AgentCoDesign, AgentDeepResearch} {
		t.Run(id, func(t *testing.T) {
			allowed := agents[id].AllowedTools.Tools

			for _, tool := range []string{"Edit", "MultiEdit", "Write", "Download", "LSPRename", "LSPReplaceSymbol"} {
				require.NotContains(t, allowed, tool)
			}
			if id == AgentDeepResearch {
				for _, tool := range shell {
					require.Contains(t, allowed, tool)
				}
				require.NotContains(t, allowed, "Git")
				return
			}
			require.Contains(t, allowed, "Git")
			for _, tool := range shell {
				require.NotContains(t, allowed, tool)
			}
		})
	}
}

func TestResolveAgents_ExploreHasNoBash(t *testing.T) {
	cfg := &Config{Options: &Options{}}
	agents := cfg.ResolveAgents()
	require.NotContains(t, agents[AgentExplore].AllowedTools.Tools, "Bash")
}

// TestResolveAgents_AlwaysMaterialized locks the structural postcondition
// that replaced the old "filterSlice never returns nil" convention: no
// matter what any layer sets, every agent ResolveAgents returns has a
// non-nil AllowedTools already expanded to a concrete whitelist.
func TestResolveAgents_AlwaysMaterialized(t *testing.T) {
	tests := []struct {
		name string
		cfg  func(t *testing.T) *Config
	}{
		{"no DisabledTools", func(t *testing.T) *Config {
			return &Config{Options: &Options{}}
		}},
		{"empty DisabledTools", func(t *testing.T) *Config {
			return &Config{Options: &Options{DisabledTools: []string{}}}
		}},
		{"every read-only tool disabled", func(t *testing.T) *Config {
			return &Config{Options: &Options{DisabledTools: []string{
				"Glob", "Grep", "LS", "LSPCallHierarchy", "LSPDefinition", "LSPSymbols", "Sourcegraph", "Read",
			}}}
		}},
		{"custom agent with explicit empty whitelist", func(t *testing.T) *Config {
			return &Config{
				Options: &Options{},
				AgentConfigs: map[string]Agent{
					"silent": {Description: "x", AllowedTools: &AllowedToolSet{Kind: ToolSetScope, Tools: []string{}}},
				},
			}
		}},
		{"markdown agent without allowed_tools", func(t *testing.T) *Config {
			return newAgentTestConfig(t, map[string]string{
				"reviewer": "---\ndescription: x\n---\nbody",
			})
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agents := tt.cfg(t).ResolveAgents()
			require.NotEmpty(t, agents)
			for id, a := range agents {
				require.NotNilf(t, a.AllowedTools, "agent %q must have a materialized AllowedTools", id)
				require.Equalf(t, ToolSetScope, a.AllowedTools.Kind, "agent %q must be materialized to ToolSetScope", id)
			}
		})
	}

	t.Run("explicit empty whitelist stays empty, not promoted to all", func(t *testing.T) {
		agents := (&Config{
			Options: &Options{},
			AgentConfigs: map[string]Agent{
				"silent": {Description: "x", AllowedTools: &AllowedToolSet{Kind: ToolSetScope, Tools: []string{}}},
			},
		}).ResolveAgents()
		require.Empty(t, agents["silent"].AllowedTools.Tools)
	})
}

func TestResolveAgents_DisabledTriState(t *testing.T) {
	t.Run("explicit JSON false re-enables a markdown-disabled agent", func(t *testing.T) {
		cfg := newAgentTestConfig(t, map[string]string{
			"reviewer": "---\ndescription: x\ndisabled: true\n---\nbody",
		})
		enabled := false
		cfg.AgentConfigs = map[string]Agent{"reviewer": {Disabled: &enabled}}

		agents := cfg.ResolveAgents()
		_, ok := agents["reviewer"]
		require.True(t, ok, "explicit disabled: false in a higher layer should re-enable the agent")
	})

	t.Run("markdown disabled true removes the agent", func(t *testing.T) {
		cfg := newAgentTestConfig(t, map[string]string{
			"reviewer": "---\ndescription: x\ndisabled: true\n---\nbody",
		})

		agents := cfg.ResolveAgents()
		_, ok := agents["reviewer"]
		require.False(t, ok)
	})

	t.Run("coder can never be disabled", func(t *testing.T) {
		disabled := true
		cfg := &Config{
			Options:      &Options{},
			AgentConfigs: map[string]Agent{AgentCoder: {Disabled: &disabled}},
		}

		agents := cfg.ResolveAgents()
		_, ok := agents[AgentCoder]
		require.True(t, ok)
	})
}

// TestResolveAgents_HiddenTriState mirrors the Disabled tri-state: a
// hidden agent stays resolvable (unlike a disabled one, which is
// dropped), so the coordinator can still build it by ID. What Hidden
// controls is dispatch and completion visibility, not existence.
func TestResolveAgents_HiddenTriState(t *testing.T) {
	t.Run("markdown hidden true is resolvable but marked hidden", func(t *testing.T) {
		cfg := newAgentTestConfig(t, map[string]string{
			"reviewer": "---\ndescription: x\nhidden: true\n---\nbody",
		})

		agents := cfg.ResolveAgents()
		got, ok := agents["reviewer"]
		require.True(t, ok, "hidden agents must stay resolvable")
		require.True(t, got.IsHidden())
	})

	t.Run("explicit JSON false un-hides a markdown-hidden agent", func(t *testing.T) {
		cfg := newAgentTestConfig(t, map[string]string{
			"reviewer": "---\ndescription: x\nhidden: true\n---\nbody",
		})
		visible := false
		cfg.AgentConfigs = map[string]Agent{"reviewer": {Hidden: &visible}}

		agents := cfg.ResolveAgents()
		got, ok := agents["reviewer"]
		require.True(t, ok)
		require.False(t, got.IsHidden(), "explicit hidden: false in a higher layer should un-hide")
	})

	t.Run("explicit JSON true hides a visible agent", func(t *testing.T) {
		cfg := newAgentTestConfig(t, map[string]string{
			"reviewer": "---\ndescription: x\n---\nbody",
		})
		hidden := true
		cfg.AgentConfigs = map[string]Agent{"reviewer": {Hidden: &hidden}}

		agents := cfg.ResolveAgents()
		got, ok := agents["reviewer"]
		require.True(t, ok)
		require.True(t, got.IsHidden())
	})

	t.Run("unset stays visible", func(t *testing.T) {
		cfg := newAgentTestConfig(t, map[string]string{
			"reviewer": "---\ndescription: x\n---\nbody",
		})

		agents := cfg.ResolveAgents()
		got, ok := agents["reviewer"]
		require.True(t, ok)
		require.False(t, got.IsHidden())
	})
}

func TestResolveAgents_MaxTokensOverride(t *testing.T) {
	t.Parallel()

	cfg := newAgentTestConfig(t, map[string]string{
		"reviewer": "---\ndescription: x\n---\nbody",
	})
	maxTokens := int64(40)
	cfg.AgentConfigs = map[string]Agent{"reviewer": {MaxTokens: &maxTokens}}

	agents := cfg.ResolveAgents()
	got, ok := agents["reviewer"]
	require.True(t, ok)
	require.NotNil(t, got.MaxTokens)
	require.Equal(t, int64(40), *got.MaxTokens)
}

// TestResolveAgents_DisableTombstoneRemovesMarkdownAgent covers the only way
// to retract a markdown-defined agent: a disable tombstone in the JSON layer
// must suppress it, since the lower layer cannot delete itself.
func TestResolveAgents_DisableTombstoneRemovesMarkdownAgent(t *testing.T) {
	t.Parallel()

	cfg := newAgentTestConfig(t, map[string]string{
		"reviewer": "---\ndescription: Reviews code\n---\nYou review code.",
	})
	disabled := true
	cfg.AgentConfigs = map[string]Agent{"reviewer": {Disabled: &disabled}}

	agents := cfg.ResolveAgents()
	require.NotContains(t, agents, "reviewer")
}

func TestResolveAgents_InheritedFollowsCoderScope(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			AgentCoder: {AllowedTools: &AllowedToolSet{Kind: ToolSetScope, Tools: []string{"Read", "Grep"}}},
			"reviewer": {Description: "Reviews code"},
		},
	}

	agents := cfg.ResolveAgents()

	require.ElementsMatch(t, []string{"Read", "Grep"}, agents[AgentCoder].AllowedTools.Tools)
	require.ElementsMatch(t, []string{"Read", "Grep"}, agents["reviewer"].AllowedTools.Tools,
		"an agent that never mentions allowed_tools inherits the coder's resolved set")
	require.ElementsMatch(t, []string{"Read", "Grep"}, agents[AgentGeneral].AllowedTools.Tools,
		"the built-in general agent inherits too")
}

func TestResolveAgents_InheritedMinusOwnDisabledTools(t *testing.T) {
	t.Parallel()

	cfg := &Config{Options: &Options{}}
	agents := cfg.ResolveAgents()

	general := agents[AgentGeneral]
	require.NotContains(t, general.AllowedTools.Tools, "Todos",
		"the agent's own disabled_tools still applies on top of the inherited set")
	require.Contains(t, general.AllowedTools.Tools, "Bash",
		"with an unrestricted coder, inheriting is equivalent to the previous all-tools default")
}

func TestResolveAgents_ExplicitScopeIsNotWidenedByInheritance(t *testing.T) {
	t.Parallel()

	cfg := &Config{Options: &Options{}}
	agents := cfg.ResolveAgents()

	// task/explore declare their own scope, so a permissive coder must
	// not widen them.
	require.NotContains(t, agents[AgentExplore].AllowedTools.Tools, "Bash")
	require.NotContains(t, agents[AgentExplore].AllowedTools.Tools, "Write")
}

func TestResolveAgents_CoderCannotInherit(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			AgentCoder: {
				AllowedTools: &AllowedToolSet{Kind: ToolSetInherited},
				AllowedMCP:   &AllowedMCPSet{Kind: ToolSetInherited},
			},
		},
	}

	agents := cfg.ResolveAgents()
	coder := agents[AgentCoder]
	require.Equal(t, ToolSetScope, coder.AllowedTools.Kind)
	require.ElementsMatch(t, filterSlice(allToolNames(), []string{"Git"}, false), coder.AllowedTools.Tools,
		"the inheritance root falls back to every tool rather than to nothing")
	require.Equal(t, ToolSetAll, coder.AllowedMCP.Kind)
}

func TestResolveAgents_CoderModelCannotInherit(t *testing.T) {
	t.Parallel()

	buf := captureWarnings(t)
	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			AgentCoder: {Model: ModelSelection{Inherited: true, Variant: variantPick("low")}},
		},
	}

	agents := cfg.ResolveAgents()
	require.Equal(t, ModelSelection{Slot: SlotMain, Variant: variantPick("low")}, agents[AgentCoder].Model,
		"the coder has no dispatcher to inherit from and must fall back to main")
	require.Contains(t, buf.String(), "cannot inherit its model")
}

func TestResolveAgents_InheritedMCPFollowsCoder(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			AgentCoder: {AllowedMCP: &AllowedMCPSet{
				Kind:    ToolSetScope,
				Servers: map[string][]string{"github": {"create_issue"}},
			}},
			"reviewer": {Description: "Reviews code"},
		},
	}

	agents := cfg.ResolveAgents()

	reviewer := agents["reviewer"]
	require.True(t, reviewer.AllowedMCP.Allows("github", "create_issue"))
	require.False(t, reviewer.AllowedMCP.Allows("github", "delete_repo"),
		"inheriting a scoped coder must not widen the tool list")
	require.False(t, reviewer.AllowedMCP.Allows("gitlab", "create_issue"))
}

// TestResolveAgents_ReadOnlyAgentsGetNoMCP pins the gap that made an
// explicit empty tool whitelist meaningless: the read-only built-ins
// must not pick up MCP tools through the separate MCP control plane.
func TestResolveAgents_ReadOnlyAgentsGetNoMCP(t *testing.T) {
	t.Parallel()

	agents := (&Config{Options: &Options{}}).ResolveAgents()

	for _, id := range []string{AgentExplore} {
		require.Equal(t, ToolSetScope, agents[id].AllowedMCP.Kind)
		require.False(t, agents[id].AllowedMCP.Allows("github", "create_issue"),
			"%s must not reach any MCP server", id)
	}
}

func TestResolveAgents_AlwaysMaterializesMCP(t *testing.T) {
	t.Parallel()

	cfg := newAgentTestConfig(t, map[string]string{
		"reviewer": "---\ndescription: x\n---\nbody",
	})

	for id, a := range cfg.ResolveAgents() {
		require.NotNilf(t, a.AllowedMCP, "agent %q must have a materialized AllowedMCP", id)
		require.NotEqualf(t, ToolSetInherited, a.AllowedMCP.Kind,
			"agent %q must not keep an unresolved inherited MCP set", id)
	}
}

func TestResolveAgents_RejectsInvalidJSONAgent(t *testing.T) {
	t.Parallel()

	nan := math.NaN()
	tests := []struct {
		name  string
		agent Agent
	}{
		{"unknown mode", Agent{Description: "x", Mode: AgentMode("primray")}},
		{"NaN temperature", Agent{Description: "x", Temperature: &nan}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{
				Options:      &Options{},
				AgentConfigs: map[string]Agent{"reviewer": tt.agent},
			}
			require.NotContains(t, cfg.ResolveAgents(), "reviewer",
				"an invalid JSON agent must be skipped, not run with unexpected settings")
		})
	}
}

// TestResolveAgents_ArbitraryModelNameAccepted pins the open value
// domain for Agent.Model: model config names are user-defined, so
// validation must not gate on a fixed set. An unknown name is a
// resolution-time warning, not a config error.
func TestResolveAgents_ArbitraryModelNameAccepted(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Options:      &Options{},
		AgentConfigs: map[string]Agent{"reviewer": {Description: "x", Model: ModelSelection{Slot: "medium"}}},
	}

	agents := cfg.ResolveAgents()
	got, ok := agents["reviewer"]
	require.True(t, ok, "an unknown model config name must not disqualify the agent")
	require.Equal(t, SlotName("medium"), got.Model.Slot)
}

func TestResolveAgents_InvalidJSONAgentDoesNotDropBuiltins(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			AgentExplore: {Mode: AgentMode("bogus")},
		},
	}

	agents := cfg.ResolveAgents()
	require.Contains(t, agents, AgentExplore,
		"a rejected override must leave the built-in definition intact")
	require.Equal(t, AgentModeSubagent, agents[AgentExplore].Mode)
}

// TestResolveAgents_CompactModeIsForcedHiddenAndToolless pins that a
// custom compact-mode agent gets the same shape as the built-in
// compact agent regardless of what it asks for: it must never show up
// as a dispatch target and must never hold tools, MCP access or its
// own delegation, since its only job is to summarize another agent's
// session.
func TestResolveAgents_CompactModeIsForcedHiddenAndToolless(t *testing.T) {
	t.Parallel()

	visible := false
	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			"my-compact": {
				Description:   "x",
				Mode:          AgentModeCompact,
				Hidden:        &visible,
				AllowedTools:  &AllowedToolSet{Kind: ToolSetAll},
				AllowedMCP:    &AllowedMCPSet{Kind: ToolSetAll},
				AllowedAgents: &AllowedAgentSet{Kind: ToolSetScope, Agents: []string{AgentExplore}},
			},
		},
	}

	agents := cfg.ResolveAgents()
	got, ok := agents["my-compact"]
	require.True(t, ok)
	require.True(t, got.IsHidden(), "a compact agent must be hidden even if configured visible")
	require.Empty(t, got.AllowedTools.Tools, "a compact agent must never hold tools")
	require.False(t, got.AllowedAgents.Allows(AgentExplore), "a compact agent must never delegate")
}

// TestResolveAgents_CompactAgentField pins that compact_agent survives
// the three-layer merge like any other string field: a higher layer's
// non-empty value wins over a lower layer's.
func TestResolveAgents_CompactAgentField(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			"my-compact":    {Description: "x", Mode: AgentModeCompact},
			"other-compact": {Description: "x", Mode: AgentModeCompact},
			"reviewer":      {Description: "x", CompactAgent: "my-compact"},
		},
	}

	agents := cfg.ResolveAgents()
	require.Equal(t, "my-compact", agents["reviewer"].CompactAgent)

	// A markdown layer's value is overridden by a higher-priority JSON
	// layer, the same way every other agent field merges.
	mdCfg := newAgentTestConfig(t, map[string]string{
		"reviewer": "---\ndescription: x\ncompact_agent: other-compact\n---\nbody",
	})
	mdCfg.AgentConfigs = map[string]Agent{
		"other-compact": {Description: "x", Mode: AgentModeCompact},
		"my-compact":    {Description: "x", Mode: AgentModeCompact},
		"reviewer":      {CompactAgent: "my-compact"},
	}
	merged := mdCfg.ResolveAgents()
	require.Equal(t, "my-compact", merged["reviewer"].CompactAgent, "JSON layer must win over markdown for compact_agent")
}

// TestConfig_CompactAgentIDFor pins the fallback ladder: an unset,
// unknown, or non-compact-mode reference all resolve to the built-in
// compact agent, and only a real compact-mode agent is ever returned
// in its place.
func TestConfig_CompactAgentIDFor(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Options: &Options{},
		AgentConfigs: map[string]Agent{
			"my-compact": {Description: "x", Mode: AgentModeCompact},
		},
	}
	cfg.Agents = cfg.ResolveAgents()

	require.Equal(t, AgentCompact, cfg.CompactAgentIDFor(Agent{ID: "reviewer"}),
		"an unset compact_agent must fall back to the built-in compact agent")
	require.Equal(t, "my-compact", cfg.CompactAgentIDFor(Agent{ID: "reviewer", CompactAgent: "my-compact"}),
		"a valid reference to a compact-mode agent must be honored")
	require.Equal(t, AgentCompact, cfg.CompactAgentIDFor(Agent{ID: "reviewer", CompactAgent: "does-not-exist"}),
		"an unknown compact_agent id must fall back to the built-in compact agent")
	require.Equal(t, AgentCompact, cfg.CompactAgentIDFor(Agent{ID: "reviewer", CompactAgent: AgentExplore}),
		"a compact_agent that does not resolve to a compact-mode agent must fall back")
}
