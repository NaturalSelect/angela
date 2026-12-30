package agent

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/config"
)

// resolveInternalAgent looks up one of Angela's hidden built-in agents
// and resolves everything a one-shot LLM call needs from it: the model
// it runs on and its system prompt.
//
// Hidden agents are not in the subagent registry (they are never
// dispatchable), so they are resolved straight from config each time
// they are used — which is also what lets a user retune them without a
// restart.
func (f modelFactory) resolveInternalAgent(ctx context.Context, agentID string, host config.ActiveAgent, promptOpts ...prompt.Option) (active config.ActiveAgent, model Model, systemPrompt string, err error) {
	active, model, err = f.resolveInternalModel(ctx, agentID, host)
	if err != nil {
		return active, Model{}, "", err
	}
	systemPrompt, err = f.buildInternalPrompt(ctx, active.Agent, model, promptOpts...)
	return active, model, systemPrompt, err
}

func (f modelFactory) resolveInternalModel(ctx context.Context, agentID string, host config.ActiveAgent) (config.ActiveAgent, Model, error) {
	active, ok := f.cfg.Config().InstantiateUnder(agentID, host)
	if !ok {
		return config.ActiveAgent{}, Model{}, fmt.Errorf("agent %q not configured", agentID)
	}
	model, err := f.buildModel(ctx, active, true)
	return active, model, err
}

func (f modelFactory) buildInternalAgent(ctx context.Context, active config.ActiveAgent, promptOpts ...prompt.Option) (Model, string, error) {
	model, err := f.buildModel(ctx, active, true)
	if err != nil {
		return Model{}, "", err
	}
	systemPrompt, err := f.buildInternalPrompt(ctx, active.Agent, model, promptOpts...)
	return model, systemPrompt, err
}

func (f modelFactory) buildInternalPrompt(ctx context.Context, agent config.Agent, model Model, promptOpts ...prompt.Option) (string, error) {
	p, err := agentPrompt(agent, promptOpts...)
	if err != nil {
		return "", err
	}
	return p.Build(ctx, model.Model.Provider(), model.Model.Model(), f.cfg)
}

// buildCompactAgent resolves the compact agent into the value a turn
// carries so it can summarize itself mid-flight. Resolution failures
// are logged and recorded on the returned value rather than aborting:
// compaction is a recovery path, and refusing to start the turn
// because it could not be prepared would be worse than the turn
// running without it. Callers check Available before using it.
func (c *coordinator) buildCompactAgent(ctx context.Context, host config.ActiveAgent) resolvedAgent {
	compactID := c.cfg.Config().CompactAgentIDFor(host.Agent)
	factory := c.models()
	active, model, systemPrompt, err := factory.resolveInternalAgent(ctx, compactID, host)
	if err != nil {
		slog.Error("Failed to resolve the compact agent", "error", err)
		return resolvedAgent{Err: err}
	}
	providerCfg, _ := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	return resolvedAgent{
		ID:                   active.Agent.ID,
		Name:                 active.Agent.Name,
		Model:                model,
		SystemPrompt:         systemPrompt,
		SystemPromptPrefix:   providerCfg.SystemPromptPrefix,
		serverManagedContext: hasContextManagement(providerCfg.ExtraBody),
		MaxTokens:            maxTokensFor(active.Agent, model),
		Host:                 active,
		RebuildModel:         factory.rebuilder(active, true),
	}
}

// sameRequestModel reports whether two resolved models send the same
// model request settings: same provider, model, preset and thinking
// state.
func sameRequestModel(a, b Model) bool {
	return a.ModelCfg.Provider == b.ModelCfg.Provider &&
		a.ModelCfg.Model == b.ModelCfg.Model &&
		a.Variants.Equal(b.Variants) &&
		a.Think == b.Think && a.dataMasking == b.dataMasking
}

// shareHostPrefix turns a resolved compact agent into one that sends
// its host's model, formal tools and system prompt, so the summary
// request reads the prompt cache the host's turns wrote, while binding
// no actual tools so none can execute. The compact prompt it replaces
// becomes the supplemental prompt. Identity, output cap and the host it
// was resolved from stay the compact agent's own, so the summary
// message is still attributed to it.
func shareHostPrefix(compact, host resolvedAgent) resolvedAgent {
	lent := host.lendPrefix(compact.SystemPrompt)
	lent.ID = compact.ID
	lent.Name = compact.Name
	lent.MaxTokens = compact.MaxTokens
	lent.Host = compact.Host
	return lent
}
