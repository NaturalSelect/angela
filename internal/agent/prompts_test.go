package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/config"
)

func TestUsesCoderPrompt(t *testing.T) {
	t.Parallel()

	coder := config.Agent{ID: config.AgentCoder}
	require.True(t, usesCoderPrompt(coder))
	coder.Prompt = config.AgentPrompt{Action: config.PromptReplace}
	require.True(t, usesCoderPrompt(coder), "an empty replacement restores the built-in")
	coder.Prompt.Content = "replacement"
	require.False(t, usesCoderPrompt(coder))
	coder.Prompt.Action = config.PromptAppend
	require.True(t, usesCoderPrompt(coder))
	require.False(t, usesCoderPrompt(config.Agent{ID: config.AgentGeneral}))
	require.False(t, usesCoderPrompt(config.Agent{ID: "reviewer", Prompt: coder.Prompt}))
}

func TestAgentPrompt_CoderStableAcrossDateAndGitChanges(t *testing.T) {
	store := newAgentPromptTestStore(t)
	dir := store.WorkingDir()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p, err := agentPrompt(config.Agent{ID: config.AgentCoder},
		prompt.WithTimeFunc(func() time.Time { return now }), prompt.WithPlatform("test-os"))
	require.NoError(t, err)
	build := func() string {
		t.Helper()
		out, err := p.Build(t.Context(), "", "", store)
		require.NoError(t, err)
		return out
	}

	base := build()
	require.Contains(t, strings.ReplaceAll(base, "\r\n", "\n"), "<env>\nWorking directory: "+filepath.ToSlash(dir)+"\nPlatform: test-os\n</env>")
	now = now.AddDate(0, 0, 1)
	require.Equal(t, base, build())
	git := initEnvironmentRepo(t, dir)
	git("commit", "--allow-empty", "-m", "new commit")
	trace := filepath.Join(t.TempDir(), "git-trace")
	t.Setenv("GIT_TRACE", trace)
	require.Equal(t, base, build())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.go"), nil, 0o644))
	require.Equal(t, base, build())
	require.NoFileExists(t, trace, "the built-in coder should not run Git commands")
}

func TestAgentPrompt_CustomTemplatesKeepDynamicData(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	store := newAgentPromptTestStore(t)
	dir := store.WorkingDir()
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", dir, "init", "-b", "prompt-test").Run())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.go"), nil, 0o644))
	clock := prompt.WithTimeFunc(func() time.Time { return time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC) })
	for _, id := range []string{config.AgentCoder, config.AgentTranslate, "reviewer"} {
		for _, action := range []config.PromptAction{config.PromptAppend, config.PromptReplace} {
			t.Run(id+"/"+string(action), func(t *testing.T) {
				p, err := agentPrompt(config.Agent{
					ID:     id,
					Prompt: config.AgentPrompt{Action: action, Content: `date={{.Date}} repo={{.IsGitRepo}} git={{.GitStatus}}`},
				}, clock)
				require.NoError(t, err)
				out, err := p.Build(t.Context(), "", "", store)
				require.NoError(t, err)
				base, status, ok := strings.Cut(out, "date=1/2/2026 repo=true git=")
				require.True(t, ok)
				if action == config.PromptAppend {
					require.NotEmpty(t, base)
				} else {
					require.Empty(t, base)
				}
				require.Contains(t, status, "Current branch: prompt-test")
				require.Contains(t, status, "?? dirty.go")
			})
		}
	}
}

func TestAgentPrompt_EngineeringRules(t *testing.T) {
	t.Parallel()

	for _, id := range []string{config.AgentCoder, config.AgentGeneral, config.AgentPlan} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()

			p, err := agentPrompt(config.Agent{ID: id}, prompt.WithExtraOnly())
			require.NoError(t, err)
			out, err := p.Build(t.Context(), "", "", nil)
			require.NoError(t, err)

			text := strings.Join(strings.Fields(out), " ")
			require.Contains(t, text, "Before writing code, ask whether an experienced engineer would approve the design")
			require.Contains(t, text, "Repeated use is not a prerequisite")
			require.NotContains(t, text, "second real case")
			require.Contains(t, text, "review your diff or proposed plan as if someone else wrote it")
			require.Contains(t, text, "Fix these problems before calling the work complete")
			require.Contains(t, text, "Do not turn a feature-specific requirement into a system-wide invariant")
			require.Contains(t, text, "Preserve the meaning of existing fields, types, and operations")
			require.Contains(t, text, "Understand the impact of your changes beyond the immediate requirement")
			require.Contains(t, text, "existing responsibilities, dependencies, assumptions, and guarantees")
			require.Contains(t, text, "Do not solve a local problem by introducing unintended consequences elsewhere in the system")
			require.Equal(t, 1, strings.Count(text, "Learn to make trade-offs like a true expert."))
			require.Contains(t, text, "Weigh the cost of extra precautions against how likely a failure is")
			require.Equal(t, 1, strings.Count(text, "Always keep in mind that a safer implementation is not necessarily a better implementation."))
			require.Contains(t, text, "revisit the decision that caused it")
			require.Contains(t, text, "Prefer the narrowest correct change, not the smallest diff")
			require.Contains(t, text, "Write code first for humans to read and only then for machines to run")
			require.Contains(t, text, "A beginner must be able to understand all code you write or propose effortlessly on the first read")
		})
	}
}

func TestAgentPrompt_CodeStyle(t *testing.T) {
	t.Parallel()

	requireSharedPromptSection(t, `{{template "code_style" .}}`)
}

func TestAgentPrompt_UserNeeds(t *testing.T) {
	t.Parallel()

	requireSharedPromptSection(t, `{{template "user_needs" .}}`)
}

func requireSharedPromptSection(t *testing.T, section string) {
	t.Helper()

	shared, err := prompt.NewPrompt("shared", section, prompt.WithExtraOnly())
	require.NoError(t, err)
	rules, err := shared.Build(t.Context(), "", "", nil)
	require.NoError(t, err)
	require.NotEmpty(t, rules)

	for _, id := range []string{config.AgentCoder, config.AgentPlan, config.AgentCoDesign} {
		p, err := agentPrompt(config.Agent{ID: id}, prompt.WithExtraOnly())
		require.NoError(t, err)
		out, err := p.Build(t.Context(), "", "", nil)
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(out, rules), "%s must include %s once", id, section)
	}
}

// TestAgentPrompt_SubagentTemplatesRenderContextFiles pins the fix for
// subagents ignoring the project's AGENTS.md. Only the coder template
// used to render the loaded context files, so a delegated agent worked
// without the conventions the user had written down — and the data was
// present on the prompt struct the whole time, which is why asserting
// on promptData never caught it.
func TestAgentPrompt_SubagentTemplatesRenderContextFiles(t *testing.T) {
	const marker = "always use tabs in this project"

	dir := t.TempDir()
	globalDir := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)
	t.Setenv("ANGELA_CACHE_DIR", globalDir)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(marker), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"),
		[]byte(`{
			"options": {"disable_default_providers": true},
			"providers": {
				"test": {
					"base_url": "http://127.0.0.1:0/v1",
					"api_key": "test",
					"models": [{"id": "test-model", "name": "Test"}]
				}
			}
		}`), 0o644))

	store, err := config.Init(dir, "", false)
	require.NoError(t, err)

	for _, id := range []string{
		config.AgentCoder,
		config.AgentExplore,
		config.AgentGeneral,
		config.AgentPlan,
		config.AgentCoDesign,
		config.AgentDeepResearch,
	} {
		t.Run(id, func(t *testing.T) {
			agentCfg, ok := store.Config().Agents[id]
			require.True(t, ok)

			p, err := agentPrompt(agentCfg, prompt.WithWorkingDir(dir))
			require.NoError(t, err)

			out, err := p.Build(context.Background(), "", "", store)
			require.NoError(t, err)
			require.Contains(t, out, "<project_context>",
				"%s must render the project context section", id)
			require.Contains(t, out, marker,
				"%s must include the project's AGENTS.md content", id)
		})
	}
}

// TestAgentPrompt_UnknownAgentRendersContextFiles covers the fallback
// path: an agent ID with no built-in template lands on the general
// template, which must carry context too.
func TestAgentPrompt_UnknownAgentRendersContextFiles(t *testing.T) {
	const marker = "house rule: no global state"

	dir := t.TempDir()
	globalDir := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)
	t.Setenv("ANGELA_CACHE_DIR", globalDir)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(marker), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"),
		[]byte(`{
			"options": {"disable_default_providers": true},
			"providers": {
				"test": {
					"base_url": "http://127.0.0.1:0/v1",
					"api_key": "test",
					"models": [{"id": "test-model", "name": "Test"}]
				}
			}
		}`), 0o644))

	store, err := config.Init(dir, "", false)
	require.NoError(t, err)

	p, err := agentPrompt(config.Agent{ID: "reviewer", Name: "Reviewer"}, prompt.WithWorkingDir(dir))
	require.NoError(t, err)

	out, err := p.Build(context.Background(), "", "", store)
	require.NoError(t, err)
	require.Contains(t, out, marker)
}

// TestAgentPrompt_CompactModeFallsBackToSummaryTemplate pins that a
// custom compact-mode agent without its own Prompt gets the
// summarization template rather than the general one. Such an agent
// typically exists only to run compaction on a different model or
// slot, and falling through to the general-assistant template would
// silently change what it does.
func TestAgentPrompt_CompactModeFallsBackToSummaryTemplate(t *testing.T) {
	dir := t.TempDir()
	globalDir := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)
	t.Setenv("ANGELA_CACHE_DIR", globalDir)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"),
		[]byte(`{
			"options": {"disable_default_providers": true},
			"providers": {
				"test": {
					"base_url": "http://127.0.0.1:0/v1",
					"api_key": "test",
					"models": [{"id": "test-model", "name": "Test"}]
				}
			}
		}`), 0o644))

	store, err := config.Init(dir, "", false)
	require.NoError(t, err)

	p, err := agentPrompt(config.Agent{ID: "my-compact", Mode: config.AgentModeCompact}, prompt.WithWorkingDir(dir))
	require.NoError(t, err)

	out, err := p.Build(context.Background(), "", "", store)
	require.NoError(t, err)
	require.Contains(t, out, "You are summarizing a conversation to preserve context for continuing work later.")
	require.NotContains(t, out, "You are a general-purpose agent for Angela.")
}

// TestInitializePrompt_OverridableViaConfig pins step 2.8's whole
// point: initialize makes no LLM call of its own, so its prompt is the
// only thing it owns — and that prompt must be reachable through the
// normal agent config path rather than frozen in the binary.
func TestInitializePrompt_OverridableViaConfig(t *testing.T) {
	const marker = "CUSTOM INITIALIZE MARKER"

	globalDir := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)
	t.Setenv("ANGELA_CACHE_DIR", globalDir)

	t.Run("override wins", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"),
			[]byte(`{
				"options": {"disable_default_providers": true},
				"providers": {"test": {"base_url": "http://127.0.0.1:0/v1", "api_key": "test",
					"models": [{"id": "test-model", "name": "Test"}]}},
				"agents": {"initialize": {"prompt": "`+marker+`"}}
			}`), 0o644))

		store, err := config.Init(dir, "", false)
		require.NoError(t, err)

		out, err := InitializePrompt(store)
		require.NoError(t, err)
		require.Contains(t, out, marker)
	})

	t.Run("built-in template by default", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"),
			[]byte(`{
				"options": {"disable_default_providers": true},
				"providers": {"test": {"base_url": "http://127.0.0.1:0/v1", "api_key": "test",
					"models": [{"id": "test-model", "name": "Test"}]}}
			}`), 0o644))

		store, err := config.Init(dir, "", false)
		require.NoError(t, err)

		out, err := InitializePrompt(store)
		require.NoError(t, err)
		require.NotContains(t, out, marker)
		require.NotEmpty(t, out)
	})
}

// TestAgentPrompt_BranchPreamble covers the three ways agentPrompt resolves a
// prompt. A branch runs on an agent the user wrote, so the preamble cannot
// live in any template: whichever way the body is resolved — and even when a
// custom prompt replaces the template outright — the branch rules have to
// still be there, and still be first.
func TestAgentPrompt_BranchPreamble(t *testing.T) {
	const customMarker = "REVIEW EVERY DIFF TWICE"

	dir := t.TempDir()
	globalDir := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)
	t.Setenv("ANGELA_CACHE_DIR", globalDir)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"),
		[]byte(`{
			"options": {"disable_default_providers": true},
			"providers": {"test": {"base_url": "http://127.0.0.1:0/v1", "api_key": "test",
				"models": [{"id": "test-model", "name": "Test"}]}}
		}`), 0o644))

	store, err := config.Init(dir, "", false)
	require.NoError(t, err)

	preamble := strings.TrimRight(string(branchPreambleTmpl), "\n")

	build := func(t *testing.T, agentCfg config.Agent) string {
		t.Helper()
		p, err := agentPrompt(agentCfg, prompt.WithWorkingDir(dir))
		require.NoError(t, err)
		out, err := p.Build(context.Background(), "", "", store)
		require.NoError(t, err)
		return out
	}

	t.Run("custom prompt", func(t *testing.T) {
		out := build(t, config.Agent{
			ID: "pairing", Mode: config.AgentModeBranch,
			Prompt: config.AgentPrompt{Action: config.PromptReplace, Content: customMarker},
		})
		require.True(t, strings.HasPrefix(out, preamble),
			"the branch rules must lead the prompt, not trail the user's")
		require.Contains(t, out, customMarker,
			"the preamble replaced the user's prompt instead of fronting it")
	})

	t.Run("append to built-in template", func(t *testing.T) {
		branch := config.Agent{ID: config.AgentPlan, Mode: config.AgentModeBranch}
		base := build(t, branch)
		branch.Prompt = config.AgentPrompt{Action: config.PromptAppend, Content: "Review {{.WorkingDir}}."}
		out := build(t, branch)
		require.True(t, strings.HasPrefix(out, strings.TrimRight(base, "\r\n")))
		require.Equal(t, 1, strings.Count(out, preamble))
		require.True(t, strings.HasSuffix(out, "\n\nReview "+filepath.ToSlash(dir)+"."))
	})

	t.Run("built-in template", func(t *testing.T) {
		out := build(t, config.Agent{ID: config.AgentGeneral, Mode: config.AgentModeBranch})
		require.True(t, strings.HasPrefix(out, preamble))
	})

	t.Run("unknown agent falls back to general", func(t *testing.T) {
		out := build(t, config.Agent{ID: "nobody", Mode: config.AgentModeBranch})
		require.True(t, strings.HasPrefix(out, preamble))
	})

	t.Run("not a branch", func(t *testing.T) {
		out := build(t, config.Agent{
			ID: "pairing", Mode: config.AgentModeSubagent,
			Prompt: config.AgentPrompt{Action: config.PromptReplace, Content: customMarker},
		})
		require.False(t, strings.HasPrefix(out, preamble),
			"an ordinary subagent was told it is a branch")
		require.Contains(t, out, customMarker)
	})
}

var blockquoteMarker = regexp.MustCompile(`(?m)^\s*> ?`)

// normalizedCoDesignTemplate flattens line wrapping and blockquote markers so
// assertions survive rewrapping the template's prose.
func normalizedCoDesignTemplate() string {
	unquoted := blockquoteMarker.ReplaceAllString(string(coDesignPromptTmpl), "")
	return strings.Join(strings.Fields(unquoted), " ")
}

// TestCoDesignPrompt_ForcedChangesAreConsequencesNotChoices pins that when
// an accepted decision A leaves only one viable form for another element B,
// co-design states B as a consequence instead of asking the user to pick B
// from options where only one holds. Each clause closes one path that used
// to push the model back into asking. Standing is said in plain words, so no
// marker survives to leak into the document.
func TestCoDesignPrompt_ForcedChangesAreConsequencesNotChoices(t *testing.T) {
	t.Parallel()

	tpl := normalizedCoDesignTemplate()

	for name, clause := range map[string]string{
		"rule shows forced change as a consequence": "it is a consequence, not a choice: present it in one sentence naming the decision and why each alternative fails.",
		"rule demands why each alternative fails":   "If you cannot say why each fails, it is a real choice: settle it by the rule above.",
		"objection reopens the forcing decision":    "An objection to a consequence reopens the decision that forced it.",
		"unseen rule admits consequences":           "Your choice or a consequence settles once the user saw it and did not object",
		"step 3 traces before asking":               "Trace what the section touches elsewhere in the design",
		"open answers follow the rules":             "Where more than one answer still holds, settle it by the rules above.",
		"consequences do not block merge":           "Each piece was shown here",
		"contract binds the accepted design":        "The design above is what the user accepted: a plan or implementation that has to deviate from it must stop and tell the user first.",
		"accepted pieces read as plain design":      "your choices and consequences read as plain design",
	} {
		require.Contains(t, tpl, clause, name)
	}
	for _, marker := range []string{"// suggested:", "// follows:", "to confirm"} {
		require.NotContains(t, tpl, marker)
	}
}

// NOTE: Asking by default turns every co-design turn into a confirmation round.
func TestCoDesignPrompt_ChoosesInsteadOfAsking(t *testing.T) {
	t.Parallel()

	tpl := normalizedCoDesignTemplate()

	for name, clause := range map[string]string{
		"routine choices are its own":      "Make the routine design choices yourself and show them; ask the user only what you cannot settle alone.",
		"no acceptance question":           "never ask whether they accept it.",
		"ask only outside the code":        "Ask instead only when the answer lies outside the code",
		"few questions per turn":           "End the turn with at most two questions, asked through the Question tool",
		"no pending list":                  "Never end with a list of what awaits acceptance",
		"drafts without being asked":       "Draft each whole section yourself",
		"structural misfits are choices":   "is a choice: settle it by the rules above, showing the misfit beside your fix.",
		"passing traces stay short":        "A trace that passes a routine check takes one line",
		"alignment asks only what is open": "ask at most three short questions in one Question call",
	} {
		require.Contains(t, tpl, clause, name)
	}
	for _, removed := range []string{
		"Make no decision the user has not handed to you.",
		"silence or a reply about something else leaves it open",
		"accepted, changed, or rejected by number",
		"After each section settles, show the outline",
		"drafts when asked",
	} {
		require.NotContains(t, tpl, removed)
	}
}

// TestCoDesignPrompt_VerifiesDirectionsBeforeChoosing pins step 2 as the place
// where directions are weighed and proven feasible against the code, not a
// quiz on what the user knows. A direction chosen unverified sends every later
// section into a design that cannot be built.
func TestCoDesignPrompt_VerifiesDirectionsBeforeChoosing(t *testing.T) {
	t.Parallel()

	tpl := normalizedCoDesignTemplate()

	for name, clause := range map[string]string{
		"feasibility defined":           "A direction is feasible when it fits the code, meets every challenge and hard constraint from step 1, and handles the problem cases in the Background.",
		"trace a problem case":          "trace a problem case through the code as the direction would change it",
		"user direction verified first": "**The user brings a direction:** verify it.",
		"failed direction shown":        "show the failing step and the challenge or constraint it breaks",
		"propose only feasible":         "Propose only directions you verified",
		"unsolvable said plainly":       "**Nothing is feasible:** tell the user plainly the problem cannot be solved under its constraints",
		"no silent relaxing":            "Do not relax a constraint yourself or present a failing direction as working.",
	} {
		require.Contains(t, tpl, clause, name)
	}
	require.NotContains(t, tpl, "I don't know")
}

// TestCoDesignPrompt_MechanismsRefineTheDirection pins step 3 as a refinement
// of the direction step 2 verified, not a fresh design. Sections cut free of
// the thesis can drift into a solution nobody checked for feasibility.
func TestCoDesignPrompt_MechanismsRefineTheDirection(t *testing.T) {
	t.Parallel()

	tpl := normalizedCoDesignTemplate()

	for name, clause := range map[string]string{
		"refine, no new idea":         "Refine the direction settled in step 2; bring in no new idea.",
		"outline from the thesis":     "Derive the outline from the thesis",
		"boundaries from the trace":   "the points where the trace passes from one mechanism to another",
		"section keeps the outcome":   "it must reach the outcome step 2's trace reached",
		"departure reopens direction": "take the failing case back to step 2; never reshape the direction inside a section",
	} {
		require.Contains(t, tpl, clause, name)
	}
}

// TestCoDesignPrompt_MergesWhenFeasibleSolvedAndKnown pins the merge bar to
// what the document has to guarantee its readers: the design can be built,
// it meets the problem the user stated, and the user has seen every piece of
// it. A bar built from bookkeeping, such as every item ticked off, lets a
// design that solves nothing pass.
func TestCoDesignPrompt_MergesWhenFeasibleSolvedAndKnown(t *testing.T) {
	t.Parallel()

	tpl := normalizedCoDesignTemplate()

	for name, clause := range map[string]string{
		"feasible":                 "1. **The solution is feasible.**",
		"solves the problem":       "2. **It solves the problem.** Every challenge is met by a mechanism",
		"user knows the design":    "3. **The user knows every piece of the design.**",
		"step 4 checks challenges": "For each challenge, name the mechanism that meets it and how.",
	} {
		require.Contains(t, tpl, clause, name)
	}
}

// TestCoDesignPrompt_HandsBackASolutionNotAPlan pins co-design's role as the
// designer of a whole solution that the user exports and splits into plans.
// A template that drifts back to an implementation plan would have the coder
// start building the whole solution the moment the branch merges.
func TestCoDesignPrompt_HandsBackASolutionNotAPlan(t *testing.T) {
	t.Parallel()

	tpl := normalizedCoDesignTemplate()

	for _, clause := range []string{
		"1. **Background**",
		"2. **Design**",
		"3. **Trade-offs**",
		"4. **Risks and preconditions**",
		"5. **Follow-up work**",
		"This solution is built through plans, one part at a time.",
		"Derive the outline",
		"A question you asked stays open until the user answers it.",
	} {
		require.Contains(t, tpl, clause)
	}
	require.NotContains(t, tpl, "Implement the steps above")
	require.NotContains(t, tpl, "Plan breakdown")
}

// TestCoDesignPrompt_LeavesDetailsToThePlans pins the line between co-design
// and the plans that follow it. Under the contract, everything written into
// the document binds those plans, so a template that records function bodies,
// constants or line-level change lists takes those choices away from the
// plans that have to make them.
func TestCoDesignPrompt_LeavesDetailsToThePlans(t *testing.T) {
	t.Parallel()

	tpl := normalizedCoDesignTemplate()

	for name, clause := range map[string]string{
		"document stands on its own":         "Readers who never saw this conversation must be able to build each part from it without reopening its design.",
		"details stay out of co-design":      "never ask about it or write it down.",
		"no function bodies":                 "Never write a function body.",
		"section ends where building can":    "A section is complete when a reader who was not here can work out how to build it, and why it is correct, from the section alone",
		"document does not narrate the flow": "Outside the contract, never mention plans or what the document leaves out.",
		"contract hands omissions over":      "What the design leaves unsaid, such as code layout, function boundaries, private names, and tests, is the plan's to decide.",
	} {
		require.Contains(t, tpl, clause, name)
	}
	require.NotContains(t, tpl, "// detail:")
}

func newAgentPromptTestStore(t *testing.T) *config.ConfigStore {
	t.Helper()
	dir := t.TempDir()
	globalDir := t.TempDir()
	t.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)
	t.Setenv("ANGELA_CACHE_DIR", globalDir)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "angela.json"),
		[]byte(`{
			"options": {"disable_default_providers": true},
			"providers": {"test": {"base_url": "http://127.0.0.1:0/v1", "api_key": "test",
				"models": [{"id": "test-model", "name": "Test"}]}}
		}`), 0o644))

	store, err := config.Init(dir, "", false)
	require.NoError(t, err)

	return store
}

func TestCommitPrompt_Builds(t *testing.T) {
	store := newAgentPromptTestStore(t)
	p, err := agentPrompt(config.Agent{ID: config.AgentCommit})
	require.NoError(t, err)

	out, err := p.Build(context.Background(), "", "", store)
	require.NoError(t, err)
	require.NotEmpty(t, out)
}
