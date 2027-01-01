package agent

import (
	"context"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// resolvedAgent is everything a turn needs to know about the agent it
// runs on, frozen at the moment the turn was dispatched.
//
// It is a value, and that is the whole point. The session agent used to
// hold the model, tools and system prompt as mutable fields that
// UpdateModels rewrote in place; a second session resolving its own
// agent would then silently rewrite what a running turn was using. A
// turn now carries its own copy, so no other session can reach it.
type resolvedAgent struct {
	ID    string
	Name  string
	Model Model

	// FormalTools are the tool definitions advertised to the model in
	// the request's tools block.
	FormalTools []fantasy.AgentTool
	// ActualTools are the subset of FormalTools that may actually run,
	// matched by tool name. Entries absent from FormalTools are neither
	// advertised nor executed.
	ActualTools []fantasy.AgentTool

	// OpenAI-compatible providers can also inject context_management at
	// client construction, outside the per-request provider options.
	serverManagedContext bool

	// NOTE: SystemPrompt is the whole system slot, MCP instructions included.
	SystemPrompt         string
	SystemPromptPrefix   string
	readEnvironment      func(context.Context) reminder.TurnEnvironment
	MaxTokens            int64
	MaxParallelToolCalls int
	MaxRecordingBytes    int64

	// Host is the instance this turn was resolved from. Internal
	// agents dispatched on the turn's behalf resolve through it, so
	// compaction follows the model the session actually picked.
	Host config.ActiveAgent

	// RebuildModel re-resolves Model against the config as it stands
	// now. Refreshing credentials does not touch the instance frozen
	// here, so a retry after a 401 needs a freshly built one.
	RebuildModel func(context.Context) (fantasy.LanguageModel, error)

	// Err holds why this agent could not be resolved. Only
	// buildCompactAgent populates it: compaction is a recovery path,
	// not a precondition, so a resolution failure is recorded here
	// instead of aborting the turn. Callers must check Available
	// before assuming Model is usable.
	Err error

	// NOTE: SupplementalPrompt leads the last user message when the request
	// borrows another agent's prefix; it is empty for a normal turn.
	SupplementalPrompt string
}

// NOTE: inheritedPrefixMaxSteps bounds a request on a borrowed prefix,
// where every tool call is refused and the model gets another step.
const inheritedPrefixMaxSteps = 3

// lendPrefix returns r as a request that sends r's model, formal tools and
// system prompt but runs none of the tools, with instructions standing in
// for its own system prompt at the head of the last user message.
// instructions must not be empty, or the request is not seen as inheriting.
func (r resolvedAgent) lendPrefix(instructions string) resolvedAgent {
	r.ActualTools = nil
	r.SupplementalPrompt = instructions
	return r
}

// inheritsPrefix reports whether r is a request on a borrowed prefix.
func (r resolvedAgent) inheritsPrefix() bool {
	return r.SupplementalPrompt != ""
}

// composeUserPrompt puts r's supplemental prompt in front of the text of the
// last user message.
func (r resolvedAgent) composeUserPrompt(text string) string {
	if !r.inheritsPrefix() {
		return text
	}
	return r.SupplementalPrompt + "\n\n" + text
}

// Available reports whether this agent resolved cleanly and can
// actually be run. Meaningful for values that might carry Err, such
// as the compact agent; resolveAgent's own callers get a Go error
// instead and never populate it.
func (r resolvedAgent) Available() bool {
	return r.Err == nil && r.Model.Model != nil
}

// bindTools returns the tool slice passed to fantasy: each formal
// tool is bound by name to its matching actual tool, or wrapped in
// an unboundTool that refuses execution. Order follows FormalTools
// so the provider sees a stable tools block for prompt caching.
func (r resolvedAgent) bindTools() []fantasy.AgentTool {
	if len(r.FormalTools) == 0 {
		return nil
	}
	actualByName := make(map[string]fantasy.AgentTool, len(r.ActualTools))
	for _, t := range r.ActualTools {
		actualByName[t.Info().Name] = t
	}
	var actualNames []string
	for _, formal := range r.FormalTools {
		name := formal.Info().Name
		if _, ok := actualByName[name]; ok {
			actualNames = append(actualNames, name)
		}
	}
	bound := make([]fantasy.AgentTool, len(r.FormalTools))
	for i, formal := range r.FormalTools {
		name := formal.Info().Name
		if actual, ok := actualByName[name]; ok {
			bound[i] = actual
		} else {
			bound[i] = &unboundTool{formal: formal, actualNames: actualNames}
		}
		if name == toolnames.Read {
			bound[i] = tools.WithReadAttachments(bound[i], r.Model.AttachmentFormats.Extensions(), r.MaxRecordingBytes)
		}
	}
	return bound
}

// resolveAgent turns an agent's configuration into the immutable value
// a turn runs on. Every turn calls this, so a config edit takes effect
// on the next turn without anything being mutated underneath a turn
// already in flight.
//
// depth is how many delegation hops separate this agent from the
// top-level primary agent: 0 for a primary turn, 1 for a subagent it
// dispatched, 2 for a subagent that subagent dispatched, and so on. It
// drives both isSubAgent-flavored behavior (depth > 0) and, in
// buildTools, whether this agent is still within its delegation budget.
func (c *coordinator) resolveAgent(ctx context.Context, active config.ActiveAgent, depth int) (resolvedAgent, error) {
	agentCfg := active.Agent
	isSubAgent := depth > 0

	factory := c.models()
	model, err := factory.buildModel(ctx, active, isSubAgent)
	if err != nil {
		return resolvedAgent{}, err
	}

	tools, err := c.buildTools(agentCfg, active, modelDisplayName(model), depth)
	if err != nil {
		return resolvedAgent{}, err
	}

	dir := c.cfg.WorkingDir()
	opts := []prompt.Option{prompt.WithWorkingDir(dir)}
	if agentCfg.ID == config.AgentTranslate {
		policy := c.translationPolicy()
		if policy.CommunicationLanguage != "" {
			policy.Enabled = true
			if err := policy.Validate(); err != nil {
				return resolvedAgent{}, err
			}
		}
		extra := translationPromptData(policy)
		extra["Dispatched"] = true
		opts = append(opts, prompt.WithExtra(extra))
	}
	p, err := agentPrompt(agentCfg, opts...)
	if err != nil {
		return resolvedAgent{}, err
	}
	systemPrompt, err := p.Build(ctx, model.Model.Provider(), model.Model.Model(), c.cfg)
	if err != nil {
		return resolvedAgent{}, err
	}
	systemPrompt = withMCPInstructions(systemPrompt, clientStates(c.mcpClients))

	var readEnvironment func(context.Context) reminder.TurnEnvironment
	if usesCoderPrompt(agentCfg) {
		readEnvironment = func(ctx context.Context) reminder.TurnEnvironment {
			if worker := c.cfg.Execution(); worker != nil {
				var env reminder.TurnEnvironment
				_ = worker.Request(ctx, "agent.environment", nil, &env)
				return env
			}
			return readTurnEnvironment(ctx, dir)
		}
	}

	cfg := c.cfg.Config()
	providerCfg, _ := cfg.Providers.Get(model.ModelCfg.Provider)

	return resolvedAgent{
		ID:                   agentCfg.ID,
		Name:                 agentCfg.Name,
		Model:                model,
		FormalTools:          tools,
		ActualTools:          tools,
		SystemPrompt:         systemPrompt,
		readEnvironment:      readEnvironment,
		SystemPromptPrefix:   providerCfg.SystemPromptPrefix,
		serverManagedContext: hasContextManagement(providerCfg.ExtraBody),
		MaxTokens:            maxTokensFor(agentCfg, model),
		MaxParallelToolCalls: cfg.Options.MaxParallelToolCalls,
		MaxRecordingBytes:    cfg.RecordingByteLimit(),
		Host:                 active,
		RebuildModel:         factory.rebuilder(active, isSubAgent),
	}, nil
}

func (f modelFactory) rebuilder(active config.ActiveAgent, isSubAgent bool) func(context.Context) (fantasy.LanguageModel, error) {
	return func(ctx context.Context) (fantasy.LanguageModel, error) {
		model, err := f.buildModel(ctx, active, isSubAgent)
		return model.Model, err
	}
}

// NOTE: Some providers reject an explicit zero limit.
func outputTokenLimit(limit int64) *int64 {
	if limit <= 0 {
		return nil
	}
	return &limit
}

// maxTokensFor picks the output cap for a turn: the agent's own
// override when set, otherwise the model's configured cap, otherwise
// the model's catalog default.
func maxTokensFor(agentCfg config.Agent, model Model) int64 {
	if agentCfg.MaxTokens != nil && *agentCfg.MaxTokens > 0 {
		return *agentCfg.MaxTokens
	}
	return model.CatwalkCfg.DefaultMaxTokens
}
