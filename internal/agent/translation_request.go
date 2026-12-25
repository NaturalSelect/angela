package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/schema"

	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/config"
)

const translationTimeout = time.Minute

type translationCall struct {
	model     Model
	system    string
	prefix    string
	history   []fantasy.Message
	request   string
	options   fantasy.ProviderOptions
	maxTokens int64
}

func (tr translator) prepareTranslation(ctx context.Context, req translationRequest, text string) (translationCall, error) {
	host := tr.hostFor(ctx, req.sessionID)
	factory := tr.models()
	active, model, system, err := factory.resolveInternalAgent(ctx, config.AgentTranslate, host, prompt.WithExtra(map[string]any{
		"WorkingLanguage":       tr.policy.WorkingLanguage,
		"CommunicationLanguage": tr.policy.CommunicationLanguage,
	}))
	if err != nil {
		return translationCall{}, fmt.Errorf("failed to resolve the translate agent: %w", err)
	}
	history, err := tr.loadHistory(ctx, req, int64(model.CatwalkCfg.ContextWindow))
	if err != nil {
		return translationCall{}, err
	}
	provider, _ := factory.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	var cacheKey string
	if req.sessionID != "" {
		cacheKey = buildPromptCacheKey(req.sessionID, config.AgentTranslate)
	}
	return translationCall{
		model:     model,
		system:    system,
		prefix:    provider.SystemPromptPrefix,
		history:   history,
		request:   tr.render(req.direction, text),
		options:   translationOptions(provider, model.CatwalkCfg, cacheKey),
		maxTokens: maxTokensFor(active.Agent, model),
	}, nil
}

func translationOptions(provider config.ProviderConfig, model config.ProviderModel, promptCacheKey string) fantasy.ProviderOptions {
	options := make(map[string]any)
	setPromptCacheKey(options, provider.Type, promptCacheKey)
	if len(options) == 0 {
		return speedOnlyOptions(provider, model)
	}
	return parseRequestOptions(provider, model, options, speedFor(provider, model))
}

func (call translationCall) prepareMessages(messages []fantasy.Message) []fantasy.Message {
	// NOTE: Every source block is a user message, including the previous tip.
	for i := range messages {
		if messages[i].Role == fantasy.MessageRoleSystem || i >= len(messages)-2 {
			messages[i].ProviderOptions = getCacheControlOptions(call.model.PromptCacheTTL)
		}
	}
	return prependSystemPromptPrefix(messages, call.prefix)
}

func (tr translator) recordTranslationUsage(ctx context.Context, id string, model Model, usage fantasy.Usage, override *float64) {
	slog.Info(
		"Translation response received",
		"session_id", id,
		"input_tokens", usage.InputTokens,
		"output_tokens", usage.OutputTokens,
		"cache_read_tokens", usage.CacheReadTokens,
		"cache_creation_tokens", usage.CacheCreationTokens,
	)
	if id == "" {
		return
	}
	cost := model.billedCost(model.usageCost(usage), override)
	if cost != 0 {
		if err := tr.sessions.AddTranslationCost(context.WithoutCancel(ctx), id, cost); err != nil {
			slog.Warn("Failed to record translation cost", "session_id", id, "error", err)
		}
	}
}

func (tr translator) translateText(ctx context.Context, req translationRequest, text string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, translationTimeout)
	defer cancel()
	return tr.streamTranslation(ctx, req, text)
}

func (tr translator) streamTranslation(ctx context.Context, req translationRequest, text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("no text to translate")
	}
	ctx = withModelSession(ctx, req.sessionID)
	call, err := tr.prepareTranslation(ctx, req, text)
	if err != nil {
		return "", err
	}
	translateAgent := fantasy.NewAgent(call.model.Model, fantasy.WithSystemPrompt(call.system),
		fantasy.WithMaxOutputTokens(call.maxTokens), fantasy.WithUserAgent(userAgent), fantasy.WithStreamIdleTimeout(streamIdleTimeout))
	resp, err := translateAgent.Stream(ctx, fantasy.AgentStreamCall{
		Prompt:          call.request,
		Messages:        call.history,
		Headers:         sessionHeaders(req.sessionID),
		ProviderOptions: call.options,
		PrepareStep: func(callCtx context.Context, opts fantasy.PrepareStepFunctionOptions) (context.Context, fantasy.PrepareStepResult, error) {
			return callCtx, fantasy.PrepareStepResult{Messages: call.prepareMessages(opts.Messages)}, nil
		},
	})
	if resp != nil {
		tr.recordTranslationUsage(ctx, req.sessionID, call.model, resp.TotalUsage, addOpenrouterCosts(nil, resp.Steps))
	}
	if err != nil {
		return "", err
	}
	if OutputTruncated(resp) {
		return "", errors.New("translation was truncated")
	}
	translation := strings.TrimSpace(resp.Response.Content.Text())
	if translation == "" {
		return "", errors.New("translation returned an empty message")
	}
	return translation, nil
}

type translatedFields struct {
	Translations []string `json:"translations" description:"One translation per input string in the same order"`
}

func (tr translator) translateTexts(ctx context.Context, req translationRequest, texts []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(withModelSession(ctx, req.sessionID), translationTimeout)
	defer cancel()
	input, err := json.Marshal(texts)
	if err != nil {
		return nil, err
	}
	call, err := tr.prepareTranslation(ctx, req, string(input))
	if err != nil {
		return nil, err
	}
	messages := append([]fantasy.Message{fantasy.NewSystemMessage(call.system)}, call.history...)
	messages = append(messages, fantasy.NewUserMessage("Translate each JSON array entry independently. Return a translations array in the same order.\n"+call.request))
	obj := fantasy.ObjectCall{
		Prompt:          call.prepareMessages(messages),
		Schema:          schema.Generate(reflect.TypeOf(translatedFields{})),
		SchemaName:      "translation",
		Headers:         sessionHeaders(req.sessionID),
		UserAgent:       userAgent,
		ProviderOptions: call.options,
	}
	if call.maxTokens > 0 {
		obj.MaxOutputTokens = &call.maxTokens
	}
	resp, err := generateObjectWithDeadline(ctx, call.model.Model, obj)
	if resp != nil {
		tr.recordTranslationUsage(ctx, req.sessionID, call.model, resp.Usage, openrouterCost(resp.ProviderMetadata))
	}
	if err != nil {
		return nil, err
	}
	if resp.FinishReason == fantasy.FinishReasonLength {
		return nil, errors.New("translation was truncated")
	}
	return decodeTranslations(resp.Object, len(texts))
}

func decodeTranslations(object any, count int) ([]string, error) {
	raw, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	var fields translatedFields
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if len(fields.Translations) != count {
		return nil, fmt.Errorf("expected %d translations, got %d", count, len(fields.Translations))
	}
	for i, value := range fields.Translations {
		fields.Translations[i] = strings.TrimSpace(value)
		if fields.Translations[i] == "" {
			return nil, errors.New("translation returned an empty field")
		}
	}
	return fields.Translations, nil
}
