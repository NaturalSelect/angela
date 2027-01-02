package agent

import (
	"context"
	_ "embed"

	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/config"
)

//go:embed templates/coder.md.tpl
var coderPromptTmpl []byte

//go:embed templates/explore.md.tpl
var explorePromptTmpl []byte

//go:embed templates/general.md.tpl
var generalPromptTmpl []byte

//go:embed templates/plan.md.tpl
var planPromptTmpl []byte

//go:embed templates/deep_research.md.tpl
var deepResearchPromptTmpl []byte

//go:embed templates/co_design.md.tpl
var coDesignPromptTmpl []byte

//go:embed templates/initialize.md.tpl
var initializePromptTmpl []byte

//go:embed templates/commit.md
var commitPromptTmpl []byte

//go:embed templates/describe.md
var describePromptTmpl []byte

//go:embed templates/translate.md.tpl
var translatePromptTmpl []byte

//go:embed templates/title.md.tpl
var titlePromptTmpl []byte

//go:embed templates/summary.md
var summaryPromptTmpl []byte

//go:embed templates/web_fetch_prompt.md.tpl
var webFetchPromptTmpl []byte

//go:embed templates/generate_agent.md.tpl
var generateAgentPromptTmpl []byte

// branchPreambleTmpl fronts the system prompt of every branch-mode agent,
// the built-in plan, co-design and deep-research agents as well as any the
// user defines. It is the only place the rules the fork machinery
// depends on are guaranteed to be stated, so a custom branch prompt
// cannot drop them by omission.
//
//go:embed templates/branch_preamble.md.tpl
var branchPreambleTmpl []byte

var builtinPromptForAgent = map[string]string{
	config.AgentCoder:         string(coderPromptTmpl),
	config.AgentCoDesign:      string(coDesignPromptTmpl),
	config.AgentDeepResearch:  string(deepResearchPromptTmpl),
	config.AgentExplore:       string(explorePromptTmpl),
	config.AgentGeneral:       string(generalPromptTmpl),
	config.AgentPlan:          string(planPromptTmpl),
	config.AgentTitle:         string(titlePromptTmpl),
	config.AgentCompact:       string(summaryPromptTmpl),
	config.AgentWebFetch:      string(webFetchPromptTmpl),
	config.AgentGenerateAgent: string(generateAgentPromptTmpl),
	config.AgentInitialize:    string(initializePromptTmpl),
	config.AgentCommit:        string(commitPromptTmpl),
	config.AgentDescribe:      string(describePromptTmpl),
	config.AgentTranslate:     string(translatePromptTmpl),
}

// NOTE: The coverage test checks that every template is configurable.
var builtinPromptTemplateFile = map[string]string{
	config.AgentCoder:         "coder.md.tpl",
	config.AgentCoDesign:      "co_design.md.tpl",
	config.AgentDeepResearch:  "deep_research.md.tpl",
	config.AgentExplore:       "explore.md.tpl",
	config.AgentGeneral:       "general.md.tpl",
	config.AgentPlan:          "plan.md.tpl",
	config.AgentTitle:         "title.md.tpl",
	config.AgentCompact:       "summary.md",
	config.AgentWebFetch:      "web_fetch_prompt.md.tpl",
	config.AgentGenerateAgent: "generate_agent.md.tpl",
	config.AgentInitialize:    "initialize.md.tpl",
	config.AgentCommit:        "commit.md",
	config.AgentDescribe:      "describe.md",
	config.AgentTranslate:     "translate.md.tpl",
}

func usesCoderPrompt(agentCfg config.Agent) bool {
	return agentCfg.ID == config.AgentCoder &&
		(agentCfg.Prompt.Content == "" || agentCfg.Prompt.Action != config.PromptReplace)
}

func agentPrompt(agentCfg config.Agent, opts ...prompt.Option) (*prompt.Prompt, error) {
	opts = append(opts, prompt.WithContextPaths(agentCfg.ContextPaths))
	// NOTE: The branch rules must survive even a full replacement.
	if agentCfg.Mode == config.AgentModeBranch {
		opts = append(opts, prompt.WithPreamble(string(branchPreambleTmpl)))
	}

	// NOTE: Appended custom templates can also reference Git status.
	if agentCfg.Prompt.Content == "" {
		if agentCfg.ID == config.AgentTranslate {
			opts = append(opts, prompt.WithExtraOnly())
		} else if agentCfg.ID != config.AgentTitle {
			opts = append(opts, prompt.WithoutGitStatus())
		}
	}

	base, ok := builtinPromptForAgent[agentCfg.ID]
	if !ok {
		base = builtinPromptForAgent[config.AgentGeneral]
		if agentCfg.Mode == config.AgentModeCompact {
			base = builtinPromptForAgent[config.AgentCompact]
		}
	}
	return prompt.NewPrompt(agentCfg.ID, agentCfg.Prompt.ApplyTo(base), opts...)
}

// InitializePrompt renders the user message that seeds project
// initialization. Unlike the other internal agents, initialize never
// makes an LLM call of its own — the rendered text is injected into an
// ordinary session and runs on whatever agent is primary at the time.
// Its prompt is the only thing it owns, and going through agentPrompt
// is what makes that prompt overridable through the normal three-layer
// config path.
func InitializePrompt(store *config.ConfigStore) (string, error) {
	agentCfg, ok := store.Config().Agents[config.AgentInitialize]
	if !ok {
		agentCfg = config.Agent{ID: config.AgentInitialize}
	}
	systemPrompt, err := agentPrompt(agentCfg)
	if err != nil {
		return "", err
	}
	return systemPrompt.Build(context.Background(), "", "", store)
}
