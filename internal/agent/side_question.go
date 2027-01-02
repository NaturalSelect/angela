package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
)

// SideQuestion answers a one-off question from a session's existing
// context without joining the turn queue, taking the per-session lock,
// or writing anything to the session's message history. Unlike Run and
// Summarize, it never registers itself in activeRequests, so it runs
// concurrently with a turn already in flight on the same session and
// Cancel cannot stop it.
func (a *sessionAgent) SideQuestion(ctx context.Context, sessionID, question string, promptContext message.PromptContext, resolved resolvedAgent, opts fantasy.ProviderOptions) (string, error) {
	if !resolved.Available() {
		if resolved.Err != nil {
			return "", fmt.Errorf("agent unavailable: %w", resolved.Err)
		}
		return "", errors.New("agent unavailable")
	}

	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("failed to get session: %w", err)
	}
	msgs, err := getSessionMessages(ctx, a.messages, currentSession)
	if err != nil {
		return "", err
	}
	if len(msgs) == 0 {
		return "", errors.New("no conversation context yet")
	}
	aiMsgs, _ := a.preparePrompt(msgs, resolved.Model.CatwalkCfg.SupportsImages)
	a.skillIndex(resolved, opts).prepare(aiMsgs)
	var notices []string
	if resolved.readEnvironment != nil {
		notices, _ = resolved.readEnvironment(ctx).AppendTo(notices, message.LastTurnEnvironment(msgs))
	}
	notices, _ = promptContext.AppendTo(notices, message.LastPromptContext(msgs))
	for _, notice := range notices {
		aiMsgs = append(aiMsgs, fantasy.NewUserMessage(notice))
	}

	// NOTE: Formal tools are sent so the tools block matches the turn's and
	// stays cached; with no actual tools bound, unboundTool refuses every call.
	resolved = resolved.lendPrefix(sideQuestionInstructions)

	var agentOpts []fantasy.AgentOption
	if resolved.MaxTokens > 0 {
		agentOpts = append(agentOpts, fantasy.WithMaxOutputTokens(resolved.MaxTokens))
	}
	sideAgent := newRequestAgent(resolved, a.bindRequestTools(resolved), agentOpts...)

	spent := streamUsage{model: &resolved.Model}
	resp, err := sideAgent.Stream(withModelSession(ctx, sessionID), fantasy.AgentStreamCall{
		Prompt:          resolved.composeUserPrompt(question),
		Messages:        aiMsgs,
		Headers:         sessionHeaders(sessionID),
		ProviderOptions: opts,
		PrepareStep:     a.prepareStepFor(resolved),
		OnStepStart:     spent.start,
		OnStreamFinish:  spent.finish,
		OnRetry:         spent.retry,
		// NOTE: tool_choice stays at the turn's default of auto. Changing it
		// invalidates the message cache on Anthropic.
		StopWhen: []fantasy.StopCondition{fantasy.StepCountIs(inheritedPrefixMaxSteps)},
	})
	spent.report(a, sessionID)
	spent.chargeOutOfContext(ctx, a.sessions, sessionID)
	if err != nil {
		return "", err
	}
	if OutputTruncated(resp) {
		return "", ErrOutputTruncated
	}

	answer := ResponseText(resp)
	if answer == "" {
		return "", errors.New("side question returned an empty answer")
	}
	return answer, nil
}

// sideQuestionInstructions wraps the rules of a side question in a
// system-reminder block so the model treats it as a one-shot, tool-free
// aside instead of the next step in whatever task is already in progress.
var sideQuestionInstructions = reminder.Wrap(`The user is asking a side question ("by the way") that stands apart from the task you are working on. Answer it directly and completely in plain text, in a single turn.

Rules for this answer:
- Do not call any tools. Tools are disabled for this request and every call is refused. Answer only from what you already know and from the conversation above.
- Do not say you will look something up, check a file, or come back with an answer — you have exactly this one turn, with no tool access.
- If the context does not contain what is needed to answer, say so plainly instead of guessing.
- Do not mention being interrupted or paused — your main task, if any, keeps running independently and is unaffected by this question.
- Do not treat this as a new instruction for the main task; it is a separate, standalone question.`)

// AskSideQuestion answers a one-off question from a session's existing
// context, concurrently with any turn already running on it, without
// adding the question or its answer to the session's message history.
//
// Executor and identity are resolved together through turnExecutorFor,
// the same resolution a real turn on sessionID would get: a child
// (sub-agent) session is answered by that sub-agent's own executor,
// model, system prompt and delegation depth, not the top-level active
// agent at depth zero. Resolving them separately — the executor routed
// to the child but the identity resolved as if sessionID were
// top-level — was a bug: it answered a /btw asked inside an explore (or
// other subagent) session with the coder's model and prompt.
func (c *coordinator) AskSideQuestion(ctx context.Context, sessionID, question string, promptContext message.PromptContext) (message.SideExchange, error) {
	var exchange message.SideExchange
	target, err := c.turnExecutorFor(ctx, sessionID)
	if err != nil {
		return exchange, err
	}
	executor, resolved := target.executor, target.resolved

	providerCfg, ok := c.cfg.Config().Providers.Get(resolved.Model.ModelCfg.Provider)
	if !ok {
		return exchange, errModelProviderNotConfigured
	}
	if err := c.refreshTokenIfExpired(ctx, providerCfg); err != nil {
		slog.Error("Failed to refresh OAuth2 token before side question. Proceeding with existing token.", "error", err)
	}
	// NOTE: The request carries the turn's own prefix, so it must key the
	// same cache route the turn does.
	opts := getProviderOptions(resolved.Model, providerCfg, buildPromptCacheKey(sessionID, resolved.ID))

	tr, enabled := c.newTranslator()
	exchange.Question.Working = question
	if enabled {
		req := translationRequest{sessionID: sessionID, direction: toWorkingLanguage}
		translated, err := tr.translateText(ctx, req, question)
		if err == nil {
			exchange.Question = message.BilingualText{Working: translated, Communication: question}
		} else {
			tr.reportFailure(ctx, sessionID, "Side question", err)
		}
	}
	if target.child {
		defer c.trackCost(ctx, sessionID, "")()
	}
	exchange.Answer.Working, err = executor.SideQuestion(ctx, sessionID, exchange.Question.Working, promptContext, resolved, opts)
	if err != nil {
		return exchange, err
	}
	if enabled {
		req := translationRequest{sessionID: sessionID, direction: toCommunicationLanguage}
		exchange.Answer.Communication, err = tr.translateText(ctx, req, exchange.Answer.Working)
		if err != nil {
			tr.reportFailure(ctx, sessionID, "Side answer", err)
		}
	}
	return exchange, ctx.Err()
}
