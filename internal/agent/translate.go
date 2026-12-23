package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
)

func (c *coordinator) TranslateText(ctx context.Context, sessionID, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("no text to translate")
	}

	host := c.instanceFor(ctx, sessionID)
	active, model, systemPrompt, err := c.models().resolveInternalAgent(ctx, config.AgentTranslate, host)
	if err != nil {
		return "", fmt.Errorf("failed to resolve the translate agent: %w", err)
	}
	providerCfg, _ := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	systemPromptPrefix := providerCfg.SystemPromptPrefix

	translator := fantasy.NewAgent(
		model.Model,
		fantasy.WithSystemPrompt(systemPrompt),
		fantasy.WithMaxOutputTokens(maxTokensFor(active.Agent, model)),
		fantasy.WithUserAgent(userAgent),
		fantasy.WithStreamIdleTimeout(streamIdleTimeout),
	)
	resp, err := translator.Stream(withModelSession(ctx, sessionID), fantasy.AgentStreamCall{
		Prompt:          text,
		Headers:         sessionHeaders(sessionID),
		ProviderOptions: speedOnlyOptions(providerCfg, model.CatwalkCfg),
		PrepareStep: func(callCtx context.Context, opts fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = prependSystemPromptPrefix(opts.Messages, systemPromptPrefix)
			return callCtx, prepared, nil
		},
	})
	if err != nil {
		return "", err
	}

	translation := strings.TrimSpace(resp.Response.Content.Text())
	if translation == "" {
		return "", errors.New("translation returned an empty message")
	}
	return translation, nil
}
