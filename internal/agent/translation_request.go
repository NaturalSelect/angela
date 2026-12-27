package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/schema"

	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/config"
)

const (
	translationTimeout           = time.Minute
	defaultTranslationWindow     = 32_000
	translationTagOpen           = "<translation>"
	translationTagClose          = "</translation>"
	translationFormatInstruction = "\n\nReturn exactly one " + translationTagOpen + "..." + translationTagClose +
		" block with nothing before or after it. Inside the tags, write only the translation of <input> as raw Markdown. Do not copy the request attributes, context, or CDATA markers."
)

type translationCall struct {
	model         Model
	system        string
	prefix        string
	history       []fantasy.Message
	request       string
	nativeSchema  *schema.Schema
	options       fantasy.ProviderOptions
	maxTokens     *int64
	onAuthRefresh fantasy.OnAuthRefreshFunc
	modelProvider func() fantasy.LanguageModel
}

func (call translationCall) contextWindow() int64 {
	if window := int64(call.model.CatwalkCfg.ContextWindow); window > 0 {
		return window
	}
	return defaultTranslationWindow
}

func (call translationCall) historyWindow() int64 {
	window := call.contextWindow()
	if call.maxTokens != nil {
		window -= *call.maxTokens
	}
	return window
}

func (call translationCall) promptTokens() int64 {
	messages := []fantasy.Message{fantasy.NewSystemMessage(call.system), fantasy.NewUserMessage(call.request)}
	return estimateMessageTokens(prependSystemPromptPrefix(messages, call.prefix)) + estimateMessageTokens(call.history)
}

func (tr translator) prepareTranslation(ctx context.Context, req translationRequest, text string, structured bool) (translationCall, error) {
	call, err := tr.modelFor(ctx, req.sessionID, tr.policy)
	if err != nil {
		return translationCall{}, fmt.Errorf("failed to resolve the translate agent: %w", err)
	}
	threshold := call.compactionThreshold()
	call.request = tr.render(req.direction, text)
	window := call.historyWindow()
	var reserved int64
	if call.maxTokens == nil {
		reserved = approxTokenCount(text)
	}
	if structured {
		call.system += "\n\nTranslate each JSON array entry in <input> independently. " +
			`Return a JSON object of the form {"translations":["..."]} with one string per entry in order. Do not wrap it in XML or code fences.`
		// NOTE: Other providers emulate schemas by forcing a tool call,
		// which conflicts with thinking even when enabled upstream.
		switch call.model.Model.Provider() {
		case openai.Name, azure.Name, google.Name:
			call.nativeSchema = new(schema.Generate(reflect.TypeOf(translatedFields{})))
			encoded, err := json.Marshal(call.nativeSchema)
			if err != nil {
				return translationCall{}, err
			}
			reserved += approxTokenCount(string(encoded)) + approxTokenCount(translationSchemaName)
		}
		if call.maxTokens == nil {
			reserved += approxTokenCount(`{"translations":[]}`)
		}
	} else {
		call.system += translationFormatInstruction
		if call.maxTokens == nil {
			reserved += approxTokenCount(translationTagOpen + translationTagClose)
		}
	}
	var estimate translationEstimate
	call.history, estimate, err = tr.loadHistory(ctx, req, window, reserved+call.promptTokens())
	estimate.threshold = threshold
	if req.estimate != nil {
		*req.estimate = estimate
	}
	if err == nil && window > 0 && estimate.full() {
		// NOTE: A resumed session may already be over budget.
		tr.scheduleCompaction(req.sessionID)
	}
	return call, err
}

func translationPromptData(policy config.TranslationPolicy) map[string]any {
	return map[string]any{
		"WorkingLanguage":       policy.WorkingLanguage,
		"CommunicationLanguage": policy.CommunicationLanguage,
	}
}

func (c *coordinator) translationModel(ctx context.Context, sessionID string, policy config.TranslationPolicy) (translationCall, error) {
	host := c.instanceFor(ctx, sessionID)
	factory := c.models()
	active, ok := factory.cfg.Config().InstantiateUnder(config.AgentTranslate, host)
	if !ok {
		return translationCall{}, fmt.Errorf("agent %q not configured", config.AgentTranslate)
	}
	provider, _ := factory.cfg.Config().Providers.Get(active.Model.Provider)
	if err := c.refreshTokenIfExpired(ctx, provider); err != nil {
		return translationCall{}, err
	}
	model, system, err := factory.buildInternalAgent(ctx, active, prompt.WithExtra(translationPromptData(policy)))
	if err != nil {
		return translationCall{}, err
	}
	retryModel := &atomic.Pointer[fantasy.LanguageModel]{}
	retryModel.Store(&model.Model)
	agent := resolvedAgent{RebuildModel: factory.rebuilder(active, true)}
	var cacheKey string
	if sessionID != "" {
		cacheKey = buildPromptCacheKey(sessionID, config.AgentTranslate)
	}
	return translationCall{
		model:         model,
		system:        system,
		prefix:        provider.SystemPromptPrefix,
		modelProvider: func() fantasy.LanguageModel { return *retryModel.Load() },
		onAuthRefresh: authRefreshRebuilding(sessionID, agent, c.makeAuthRefreshCallback(provider), retryModel),
		options:       translationOptions(provider, model.CatwalkCfg, cacheKey),
		maxTokens:     outputTokenLimit(maxTokensFor(active.Agent, model)),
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
	applyCacheBreakpoints(messages, call.model)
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
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), translationWriteTimeout)
		defer cancel()
		if err := tr.sessions.AddTranslationCost(writeCtx, id, cost); err != nil {
			slog.Warn("Failed to record translation cost", "session_id", id, "error", err)
		}
	}
}

func translationContext(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(withModelSession(ctx, sessionID), requestBoundAuthKey{}, true)
}

func (tr translator) translateMessage(ctx context.Context, req translationRequest, text string) (string, translationEstimate, error) {
	var estimate translationEstimate
	req.estimate = &estimate
	translated, err := tr.translateText(ctx, req, text)
	return translated, estimate, err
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
	ctx = translationContext(ctx, req.sessionID)
	call, err := tr.prepareTranslation(ctx, req, text, false)
	if err != nil {
		return "", err
	}
	response, err := tr.streamTranslationCall(ctx, req.sessionID, call)
	if err != nil {
		return "", err
	}
	translation, ok := extractTaggedText(response, translationTagOpen, translationTagClose)
	if !ok {
		return "", errors.New("translation output missing " + translationTagOpen + " tags or containing an empty message")
	}
	// NOTE: A literal tag in a code sample can mask a missing delimiter.
	for _, tag := range []string{translationTagOpen, translationTagClose} {
		literals := strings.Count(text, tag)
		if strings.Count(translation, tag) != literals || strings.Count(response, tag) != literals+1 {
			return "", errors.New("translation returned mismatched " + translationTagOpen + " tags")
		}
	}
	if req.estimate != nil {
		turn := translationTurn(call.request, translation)
		req.estimate.tokens += estimateMessageTokens(turn[:])
	}
	return translation, nil
}

func (tr translator) streamTranslationCall(ctx context.Context, sessionID string, call translationCall) (string, error) {
	translateAgent := fantasy.NewAgent(call.model.Model, fantasy.WithSystemPrompt(call.system),
		fantasy.WithUserAgent(userAgent), fantasy.WithStreamIdleTimeout(streamIdleTimeout))
	sampling := call.model.CatwalkCfg.Options
	resp, err := translateAgent.Stream(ctx, fantasy.AgentStreamCall{
		Prompt:           call.request,
		Messages:         call.history,
		OnAuthRefresh:    call.onAuthRefresh,
		ModelProvider:    call.modelProvider,
		Headers:          sessionHeaders(sessionID),
		ProviderOptions:  call.options,
		MaxOutputTokens:  call.maxTokens,
		Temperature:      sampling.Temperature,
		TopP:             sampling.TopP,
		TopK:             sampling.TopK,
		PresencePenalty:  sampling.PresencePenalty,
		FrequencyPenalty: sampling.FrequencyPenalty,
		// NOTE: Cancellation can discard the result after billing.
		OnStreamFinish: func(usage fantasy.Usage, _ fantasy.FinishReason, metadata fantasy.ProviderMetadata) error {
			tr.recordTranslationUsage(ctx, sessionID, call.model, usage, openrouterCost(metadata))
			return nil
		},
		PrepareStep: func(callCtx context.Context, opts fantasy.PrepareStepFunctionOptions) (context.Context, fantasy.PrepareStepResult, error) {
			return callCtx, fantasy.PrepareStepResult{Messages: call.prepareMessages(opts.Messages)}, nil
		},
	})
	if err != nil {
		return "", err
	}
	if err := checkTranslationFinish(resp.Response.FinishReason); err != nil {
		return "", err
	}
	return ResponseText(resp), nil
}

const translationSchemaName = "translation"

type translatedFields struct {
	Translations []string `json:"translations" description:"One translation per input string in the same order"`
}

func (tr translator) translateTexts(ctx context.Context, req translationRequest, texts []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(translationContext(ctx, req.sessionID), translationTimeout)
	defer cancel()
	input, err := json.Marshal(texts)
	if err != nil {
		return nil, err
	}
	call, err := tr.prepareTranslation(ctx, req, string(input), true)
	if err != nil {
		return nil, err
	}
	var raw []byte
	if call.nativeSchema != nil {
		raw, err = tr.translateWithSchema(ctx, req.sessionID, call)
	} else {
		var text string
		text, err = tr.streamTranslationCall(ctx, req.sessionID, call)
		raw = []byte(stripCodeFence(text))
	}
	if err != nil {
		return nil, err
	}
	return decodeTranslations(raw, len(texts))
}

func (tr translator) translateWithSchema(ctx context.Context, sessionID string, call translationCall) ([]byte, error) {
	messages := append([]fantasy.Message{fantasy.NewSystemMessage(call.system)}, call.history...)
	messages = append(messages, fantasy.NewUserMessage(call.request))
	sampling := call.model.CatwalkCfg.Options
	obj := fantasy.ObjectCall{
		Prompt:           call.prepareMessages(messages),
		Schema:           *call.nativeSchema,
		SchemaName:       translationSchemaName,
		Headers:          sessionHeaders(sessionID),
		UserAgent:        userAgent,
		ProviderOptions:  call.options,
		MaxOutputTokens:  call.maxTokens,
		Temperature:      sampling.Temperature,
		TopP:             sampling.TopP,
		TopK:             sampling.TopK,
		PresencePenalty:  sampling.PresencePenalty,
		FrequencyPenalty: sampling.FrequencyPenalty,
	}
	retry := fantasy.RetryWithExponentialBackoffRespectingRetryHeaders[*fantasy.ObjectResponse](fantasy.RetryOptions{OnAuthRefresh: call.onAuthRefresh})
	resp, err := retry(ctx, func() (*fantasy.ObjectResponse, error) {
		// NOTE: Retry discards responses returned with errors.
		resp, err := generateObjectWithDeadline(ctx, call.modelProvider(), obj)
		if resp != nil {
			tr.recordTranslationUsage(ctx, sessionID, call.model, resp.Usage, openrouterCost(resp.ProviderMetadata))
		}
		return resp, err
	})
	if err != nil {
		return nil, err
	}
	if err := checkTranslationFinish(resp.FinishReason); err != nil {
		return nil, err
	}
	return json.Marshal(resp.Object)
}

func checkTranslationFinish(reason fantasy.FinishReason) error {
	if reason == fantasy.FinishReasonStop {
		return nil
	}
	if reason == fantasy.FinishReasonLength {
		return errors.New("translation was truncated")
	}
	return fmt.Errorf("translation did not complete: %s", reason)
}

func decodeTranslations(raw []byte, count int) ([]string, error) {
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
