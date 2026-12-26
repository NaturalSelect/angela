package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/config"
)

// stripCodeFence removes a Markdown code fence that wraps the whole of
// s, which models sometimes add despite being told not to. Backticks
// inside the text are left alone, since a description can legitimately
// start or end with inline code.
func stripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") || !strings.HasSuffix(s, "```") {
		return s
	}
	_, body, ok := strings.Cut(s, "\n")
	if !ok {
		return s
	}
	body = strings.TrimSuffix(body, "```")
	return strings.TrimSpace(body)
}

// NOTE: The overview precedes the diff so it survives truncation.
func (c *coordinator) GenerateChangeDescription(ctx context.Context, sessionID, base, head, changes string) (string, error) {
	changes = strings.TrimSpace(changes)
	if changes == "" {
		return "", errors.New("no changes to describe")
	}
	changes = truncateRunes(changes, c.cfg.CommitDiffRunes())

	host := c.instanceFor(ctx, sessionID)
	if host.Agent.ID == "" {
		slog.Warn("Failed to resolve the session's agent for change description; using the configured describe model",
			"sessionID", sessionID)
	}
	active, model, systemPrompt, err := c.models().resolveInternalAgent(ctx, config.AgentDescribe, host)
	if err != nil {
		return "", fmt.Errorf("failed to resolve the describe agent: %w", err)
	}
	cfg := c.cfg.Config()
	if language := strings.TrimSpace(cfg.Options.DescribeLanguage); language != "" {
		systemPrompt += fmt.Sprintf("\n\nWrite the description in %s, translating the section headings as well. Keep code identifiers, paths, and branch names unchanged.", language)
	}
	prompt := fmt.Sprintf("Write a description of the changes on %q relative to %q.\n\n%s", head, base, changes)
	text, err := c.generateChangeText(ctx, sessionID, active.Agent, model, systemPrompt, prompt)
	if err != nil {
		return "", err
	}
	description := stripCodeFence(text)
	if description == "" {
		return "", errors.New("change description generation returned an empty description")
	}
	return description, nil
}

func (c *coordinator) generateChangeText(ctx context.Context, sessionID string, target config.Agent, model Model, systemPrompt, prompt string) (string, error) {
	providerCfg, _ := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	systemPromptPrefix := providerCfg.SystemPromptPrefix

	agent := fantasy.NewAgent(
		model.Model,
		fantasy.WithSystemPrompt(systemPrompt),
		fantasy.WithMaxOutputTokens(titleMaxTokens(target, model)),
		fantasy.WithUserAgent(userAgent),
		fantasy.WithStreamIdleTimeout(streamIdleTimeout),
	)
	spent := streamUsage{model: &model}
	resp, err := agent.Stream(withModelSession(ctx, sessionID), fantasy.AgentStreamCall{
		Prompt:          prompt,
		OnStepStart:     spent.start,
		OnStreamFinish:  spent.finish,
		OnRetry:         spent.retry,
		Headers:         sessionHeaders(sessionID),
		ProviderOptions: speedOnlyOptions(providerCfg, model.CatwalkCfg),
		PrepareStep: func(callCtx context.Context, opts fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = prependSystemPromptPrefix(opts.Messages, systemPromptPrefix)
			return callCtx, prepared, nil
		},
	})
	if sessionID != "" && !spent.empty() {
		defer c.trackCost(ctx, sessionID, "")()
		spent.chargeOutOfContext(ctx, c.sessions, sessionID)
	}
	if err != nil {
		return "", err
	}

	if OutputTruncated(resp) {
		return "", ErrOutputTruncated
	}
	return ResponseText(resp), nil
}
