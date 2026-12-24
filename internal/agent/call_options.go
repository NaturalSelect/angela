package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"strings"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/discover"

	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/qjebbs/go-jsons"
)

// hasContextManagement also covers dotted extra-body keys, which providers
// can apply as JSON paths. Unknown edit types must be treated conservatively.
func hasContextManagement(body map[string]any) bool {
	for key := range body {
		if key == "context_management" || strings.HasPrefix(key, "context_management.") {
			return true
		}
	}
	return false
}

// editsContextOnServer combines client defaults and per-request options.
func (r resolvedAgent) editsContextOnServer(options fantasy.ProviderOptions) bool {
	return r.serverManagedContext || serverEditsContext(options)
}

func serverEditsContext(options fantasy.ProviderOptions) bool {
	for _, option := range options {
		body, ok := providerOptionExtraBody(option)
		if !ok || hasContextManagement(body) {
			return true
		}
	}
	return false
}

func providerOptionExtraBody(option fantasy.ProviderOptionsData) (body map[string]any, ok bool) {
	// NOTE: Fantasy's type/data envelope is shared by all provider options.
	raw, err := json.Marshal(option)
	if err != nil {
		return nil, false
	}
	var envelope struct {
		Data *struct {
			ExtraBody map[string]any `json:"extra_body"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, false
	}
	if envelope.Data == nil {
		return nil, string(raw) == "null"
	}
	return envelope.Data.ExtraBody, true
}

func getProviderOptions(model Model, providerCfg config.ProviderConfig, promptCacheKey string) fantasy.ProviderOptions {
	options := fantasy.ProviderOptions{}

	mergedOptions, err := mergeProviderOptionMaps(model.CatwalkCfg.Options.ProviderOptions, providerCfg.ProviderOptions)
	if err != nil {
		return options
	}

	reasoningEffort := effectiveReasoningEffort(model)
	// effectiveReasoningEffort already applied the catalog rules, so a
	// non-empty result is by itself the decision to send an effort.
	shouldSetEffort := reasoningEffort != ""
	speed := speedFor(providerCfg, model.CatwalkCfg)
	setPromptCacheKey(mergedOptions, providerCfg.Type, promptCacheKey)

	switch providerCfg.Type {
	case openai.Name, azure.Name:
		_, hasReasoningEffort := mergedOptions["reasoning_effort"]
		if !hasReasoningEffort && shouldSetEffort {
			mergedOptions["reasoning_effort"] = reasoningEffort
		}
		if responsesAPIEnabled(providerCfg, model.CatwalkCfg, model.CatwalkCfg.ID) {
			if openai.IsResponsesReasoningModel(model.CatwalkCfg.ID) || shouldSetEffort {
				mergedOptions["reasoning_summary"] = "auto"
				mergedOptions["include"] = []openai.IncludeType{openai.IncludeReasoningEncryptedContent}
			}
		}
		return parseRequestOptions(providerCfg, model.CatwalkCfg, mergedOptions, speed)

	case anthropic.Name, bedrock.Name:
		var (
			_, hasEffort = mergedOptions["effort"]
			_, hasThink  = mergedOptions["thinking"]
			extraBody    = make(map[string]any)
		)

		switch providerCfg.ID {
		case string(catwalk.InferenceProviderAlibabaSingapore), string(catwalk.InferenceProviderAlibabaUS):
			switch {
			case !hasEffort && shouldSetEffort:
				extraBody["reasoning_effort"] = reasoningEffort
			case !hasThink && model.CatwalkCfg.CanReason:
				if model.Think {
					extraBody["thinking"] = map[string]any{"type": "enabled"}
				} else {
					extraBody["thinking"] = map[string]any{"type": "disabled"}
				}
			}
			mergedOptions["extra_body"] = extraBody

		default:
			switch {
			case !hasEffort && shouldSetEffort:
				mergedOptions["effort"] = reasoningEffort
			case !hasThink && model.Think:
				mergedOptions["thinking"] = map[string]any{"budget_tokens": 2000}
			}

			// metadata.user_id is an Anthropic-API-specific anti-abuse field.
			// Bedrock (a different providerCfg.Type sharing this case) has its own fixed request schema and does not
			// support it.
			if providerCfg.Type == anthropic.Name {
				existingExtraBody, _ := mergedOptions["extra_body"].(map[string]any)
				mergedOptions["extra_body"] = withAnthropicUserID(flattenOutputConfig(existingExtraBody), promptCacheKey)
			}
		}

		requestVisibleThinking(mergedOptions)

		return parseRequestOptions(providerCfg, model.CatwalkCfg, mergedOptions, speed)

	case openrouter.Name:
		_, hasReasoning := mergedOptions["reasoning"]
		if !hasReasoning && shouldSetEffort {
			mergedOptions["reasoning"] = map[string]any{
				"enabled": true,
				"effort":  reasoningEffort,
			}
		}
		parsed, err := openrouter.ParseOptions(mergedOptions)
		if err == nil {
			options[openrouter.Name] = parsed
		}

	case vercel.Name:
		_, hasReasoning := mergedOptions["reasoning"]
		if !hasReasoning && shouldSetEffort {
			mergedOptions["reasoning"] = map[string]any{
				"enabled": true,
				"effort":  reasoningEffort,
			}
		}
		parsed, err := vercel.ParseOptions(mergedOptions)
		if err == nil {
			options[vercel.Name] = parsed
		}

	case google.Name:
		_, hasReasoning := mergedOptions["thinking_config"]
		if !hasReasoning {
			if strings.HasPrefix(model.CatwalkCfg.ID, "gemini-2") {
				mergedOptions["thinking_config"] = map[string]any{
					"thinking_budget":  2000,
					"include_thoughts": true,
				}
			} else {
				mergedOptions["thinking_config"] = map[string]any{
					"thinking_level":   reasoningEffort,
					"include_thoughts": true,
				}
			}
		}
		parsed, err := google.ParseOptions(mergedOptions)
		if err == nil {
			options[google.Name] = parsed
		}

	case openaicompat.Name:
		extraBody, _ := mergedOptions["extra_body"].(map[string]any)
		if extraBody == nil {
			extraBody = make(map[string]any)
		}

		_, hasReasoningEffort := mergedOptions["reasoning_effort"]
		if !hasReasoningEffort && shouldSetEffort {
			switch providerCfg.ID {
			case string(catwalk.InferenceProviderIoNet):
				extraBody["reasoning"] = map[string]string{"effort": reasoningEffort}
			case string(catwalk.InferenceProviderOpenCodeGo), string(catwalk.InferenceProviderOpenCodeZen):
				// MiniMax models use the "thinking" parameter instead of
				// "reasoning_effort". Other models on these providers still
				// use the standard field.
				if !strings.HasPrefix(strings.ToLower(model.CatwalkCfg.ID), "minimax") {
					mergedOptions["reasoning_effort"] = reasoningEffort
				}
			default:
				mergedOptions["reasoning_effort"] = reasoningEffort
			}
		}

		// "reasoning effort" is a standard OpenAI field, but "thinking" is not.
		// Setting it in the right way for each provider.
		// TODO: Abstract this in Fantasy somehow?
		// TODO: Allow custom providers to specify how to set this?
		switch providerCfg.ID {
		case string(catwalk.InferenceProviderIoNet):
			if _, ok := extraBody["reasoning"]; !ok && model.CatwalkCfg.CanReason {
				if model.Think {
					extraBody["reasoning"] = map[string]string{"effort": "medium"}
				} else {
					extraBody["reasoning"] = map[string]string{"effort": "none"}
				}
			}

		case string(catwalk.InferenceProviderZAI), string(catwalk.InferenceProviderDeepSeek):
			if model.Think || reasoningEffort != "" {
				extraBody["thinking"] = map[string]any{"type": "enabled"}
			} else {
				extraBody["thinking"] = map[string]any{"type": "disabled"}
			}

		case string(catwalk.InferenceProviderFireworks):
			// NOTE: Fireworks break if we set both `reasoning_effort` and `thinking`.
			if reasoningEffort == "" {
				if model.Think {
					extraBody["thinking"] = map[string]any{"type": "enabled"}
				} else {
					extraBody["thinking"] = map[string]any{"type": "disabled"}
				}
			}

		case string(catwalk.InferenceProviderBaseten):
			extraBody["chat_template_args"] = map[string]any{
				"enable_thinking": model.Think || reasoningEffort != "" && reasoningEffort != "none",
			}

		case string(catwalk.InferenceProviderOpenCodeGo), string(catwalk.InferenceProviderOpenCodeZen):
			// MiniMax M3 uses the "thinking" parameter to control reasoning.
			// "reasoning_split" must be true so thinking content is returned
			// in the "reasoning_content" field instead of inline in "content".
			if strings.HasPrefix(strings.ToLower(model.CatwalkCfg.ID), "minimax") {
				if model.CatwalkCfg.CanReason && (model.Think || reasoningEffort != "") {
					extraBody["thinking"] = map[string]any{"type": "adaptive"}
					extraBody["reasoning_split"] = true
				} else {
					extraBody["thinking"] = map[string]any{"type": "disabled"}
				}
			}

		case string(catwalk.InferenceProviderAlibabaSingapore), string(catwalk.InferenceProviderAlibabaUS):
			if model.CatwalkCfg.CanReason {
				extraBody["enable_thinking"] = model.Think || reasoningEffort != ""
			}
		}

		mergedOptions["extra_body"] = extraBody
		return parseRequestOptions(providerCfg, model.CatwalkCfg, mergedOptions, speed)

	default:
		return parseRequestOptions(providerCfg, model.CatwalkCfg, mergedOptions, speed)
	}

	return options
}

func parseRequestOptions(providerCfg config.ProviderConfig, model config.ProviderModel, mergedOptions map[string]any, speed requestSpeed) fantasy.ProviderOptions {
	speed.applyTo(mergedOptions)
	options := fantasy.ProviderOptions{}
	switch providerCfg.Type {
	case openai.Name, azure.Name:
		if responsesAPIEnabled(providerCfg, model, model.ID) {
			if parsed, err := openai.ParseResponsesOptions(mergedOptions); err == nil {
				options[openai.Name] = parsed
			}
		} else if parsed, err := openai.ParseOptions(mergedOptions); err == nil {
			options[openai.Name] = parsed
		}
	case anthropic.Name, bedrock.Name:
		if parsed, err := anthropic.ParseOptions(mergedOptions); err == nil {
			options[anthropic.Name] = parsed
		}
	default:
		if providerCfg.Type != openaicompat.Name && !discover.IsKnownCustomProvider(string(providerCfg.Type)) {
			return options
		}
		parsed, err := openaicompat.ParseOptions(mergedOptions)
		if err == nil {
			options[openaicompat.Name] = parsed
		}

		// Some openai-compat providers silently dispatch specific models
		// to the Responses API even though the provider is configured as
		// openai-compat, and that path reads options[openai.Name]
		// instead of options[openaicompat.Name]. Mirror the full
		// extra_body there too (not just prompt_cache_key), so nothing
		// configured through it silently disappears from the request.
		// Fields with no Responses equivalent are dropped by
		// ParseResponsesOptions like any other unrecognized JSON key.
		// The top-level reasoning_effort is carried over as well, since
		// it lives outside extra_body, together with the summary and
		// encrypted content the openai branch asks for alongside it.
		if providerCfg.Type == openaicompat.Name && openaiCompatUsesResponses(providerCfg, model, model.ID) {
			responsesOpts := maps.Clone(extraBodyOf(mergedOptions))
			if effort, ok := mergedOptions["reasoning_effort"]; ok {
				setDefaultOption(responsesOpts, "reasoning_effort", effort)
				setDefaultOption(responsesOpts, "reasoning_summary", "auto")
				setDefaultOption(responsesOpts, "include", []openai.IncludeType{openai.IncludeReasoningEncryptedContent})
			}
			if respParsed, err := openai.ParseResponsesOptions(responsesOpts); err == nil {
				options[openai.Name] = respParsed
			}
		}
	}

	return options
}

func setDefaultOption(opts map[string]any, key string, value any) {
	if _, ok := opts[key]; !ok {
		opts[key] = value
	}
}

func setPromptCacheKey(options map[string]any, providerType catwalk.Type, key string) {
	if key == "" {
		return
	}
	switch {
	case providerType == openai.Name || providerType == azure.Name:
		setDefaultOption(options, "prompt_cache_key", key)
	case providerType == openaicompat.Name || discover.IsKnownCustomProvider(string(providerType)):
		options["extra_body"] = withPromptCacheKey(extraBodyOf(options), key)
	}
}

// withPromptCacheKey sets extraBody["prompt_cache_key"] to promptCacheKey,
// unless the caller already configured one explicitly or promptCacheKey
// is empty. Used by the openai-compat family, which has no typed
// PromptCacheKey field and instead relies on the extra_body escape hatch.
func withPromptCacheKey(extraBody map[string]any, promptCacheKey string) map[string]any {
	if extraBody == nil {
		extraBody = make(map[string]any)
	}
	if _, ok := extraBody["prompt_cache_key"]; !ok && promptCacheKey != "" {
		extraBody["prompt_cache_key"] = promptCacheKey
	}
	return extraBody
}

// mergeProviderOptionMaps deep-merges a model's provider options with the
// provider's own, the provider's keys winning. Failures are logged and
// returned so callers can fall back to no options at all.
func mergeProviderOptionMaps(modelOpts, providerOpts map[string]any) (map[string]any, error) {
	providerCfgOpts := []byte("{}")
	catwalkOpts := []byte("{}")

	if providerOpts != nil {
		data, err := json.Marshal(providerOpts)
		if err == nil {
			providerCfgOpts = data
		}
	}

	if modelOpts != nil {
		data, err := json.Marshal(modelOpts)
		if err == nil {
			catwalkOpts = data
		}
	}

	readers := []io.Reader{
		bytes.NewReader(catwalkOpts),
		bytes.NewReader(providerCfgOpts),
	}

	got, err := jsons.Merge(readers)
	if err != nil {
		slog.Error("Could not merge call config", "err", err)
		return nil, err
	}

	merged := make(map[string]any)
	if err := json.Unmarshal([]byte(got), &merged); err != nil {
		slog.Error("Could not create config for call", "err", err)
		return nil, err
	}
	return merged, nil
}

// flattenOutputConfig rewrites a nested extra_body.output_config object into
// output_config.<key> entries. extra_body keys are written into the request
// body as JSON paths, so a whole output_config object would replace the one
// the provider builds for effort, while the dotted keys only add to it.
func flattenOutputConfig(extraBody map[string]any) map[string]any {
	outputConfig, ok := extraBody["output_config"].(map[string]any)
	if !ok {
		return extraBody
	}
	delete(extraBody, "output_config")
	for k, v := range outputConfig {
		key := "output_config." + k
		if _, exists := extraBody[key]; !exists {
			extraBody[key] = v
		}
	}
	return extraBody
}

// requestVisibleThinking asks Anthropic to stream its thinking summary.
// Adaptive thinking — which the effort option always selects — omits the
// trace unless display says otherwise, and the default is decided per
// model ID, so a gateway-served or renamed model thinks with nothing to
// show. Setting display here short-circuits that lookup for every model;
// an explicit user setting still wins.
func requestVisibleThinking(mergedOptions map[string]any) {
	if _, ok := mergedOptions["thinking_display"]; ok {
		return
	}
	mergedOptions["thinking_display"] = string(anthropic.ThinkingDisplaySummarized)
}

// withAnthropicUserID sets extraBody["metadata"]["user_id"] to a value
// derived from promptCacheKey, unless the caller already configured a
// metadata.user_id explicitly or promptCacheKey is empty. Anthropic's
// ProviderOptions has no typed Metadata field, so this relies on the
// same extra_body escape hatch as withPromptCacheKey.
func withAnthropicUserID(extraBody map[string]any, promptCacheKey string) map[string]any {
	if promptCacheKey == "" {
		return extraBody
	}
	if extraBody == nil {
		extraBody = make(map[string]any)
	}
	metadata, _ := extraBody["metadata"].(map[string]any)
	if metadata == nil {
		metadata = make(map[string]any)
	}
	if _, ok := metadata["user_id"]; !ok {
		metadata["user_id"] = buildAnthropicUserID(promptCacheKey)
	}
	extraBody["metadata"] = metadata
	return extraBody
}

func mergeCallOptions(model Model, cfg config.ProviderConfig, promptCacheKey string) (fantasy.ProviderOptions, *float64, *float64, *int64, *float64, *float64) {
	modelOptions := getProviderOptions(model, cfg, promptCacheKey)
	temp := model.CatwalkCfg.Options.Temperature
	topP := model.CatwalkCfg.Options.TopP
	topK := model.CatwalkCfg.Options.TopK
	freqPenalty := model.CatwalkCfg.Options.FrequencyPenalty
	presPenalty := model.CatwalkCfg.Options.PresencePenalty
	return modelOptions, temp, topP, topK, freqPenalty, presPenalty
}
