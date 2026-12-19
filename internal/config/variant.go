package config

import (
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
)

// SelectedModelOverride is a named parameter preset layered over a
// provider's model. Every field is optional: a variant overrides the
// keys it names and leaves the rest of the model's own defaults
// alone. The model identity (provider and model ID) is deliberately
// absent — a variant is a different way to call the same model, not
// a different model.
type SelectedModelOverride struct {
	Speed           *Speed  `json:"speed,omitempty" jsonschema:"description=Processing speed override; auto clears inherited settings,enum=auto,enum=standard,enum=fast,enum=ultrafast,enum=flex"`
	ReasoningEffort *string `json:"reasoning_effort,omitempty" jsonschema:"description=Reasoning effort override,enum=low,enum=medium,enum=high"`
	Think           *bool   `json:"think,omitempty" jsonschema:"description=Thinking mode override for Anthropic models that can reason"`

	ContextWindow    *int64   `json:"context_window,omitempty" jsonschema:"description=Context window in tokens for usage reporting and automatic compaction (0 means unknown),minimum=0"`
	MaxTokens        *int64   `json:"max_tokens,omitempty" jsonschema:"description=Maximum number of tokens for model responses,maximum=200000"`
	Temperature      *float64 `json:"temperature,omitempty" jsonschema:"description=Sampling temperature,minimum=0,maximum=1"`
	TopP             *float64 `json:"top_p,omitempty" jsonschema:"description=Top-p (nucleus) sampling parameter,minimum=0,maximum=1"`
	TopK             *int64   `json:"top_k,omitempty" jsonschema:"description=Top-k sampling parameter"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty" jsonschema:"description=Frequency penalty to reduce repetition"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty" jsonschema:"description=Presence penalty to increase topic diversity"`

	// ProviderOptions merges key by key: the keys a variant names win,
	// the baseline's other keys survive.
	ProviderOptions map[string]any `json:"provider_options,omitempty" jsonschema:"description=Provider-specific options merged over the model's own"`

	// AnthropicBeta layers over the model's list, the variant's say winning.
	AnthropicBeta *AnthropicBeta `json:"anthropic_beta,omitempty" jsonschema:"description=anthropic-beta header values to force on or off\\, layered over the model's own"`
}

// apply overlays the override onto base and returns the result. base is
// not modified.
func (o SelectedModelOverride) apply(base ProviderModel) ProviderModel {
	if o.Speed != nil {
		base.Speed = *o.Speed
	}
	if o.ReasoningEffort != nil {
		base.DefaultReasoningEffort = *o.ReasoningEffort
	}
	if o.Think != nil {
		base.Think = *o.Think
	}
	if o.ContextWindow != nil {
		base.ContextWindow = *o.ContextWindow
	}
	if o.MaxTokens != nil {
		base.DefaultMaxTokens = *o.MaxTokens
	}
	if o.Temperature != nil {
		base.Options.Temperature = o.Temperature
	}
	if o.TopP != nil {
		base.Options.TopP = o.TopP
	}
	if o.TopK != nil {
		base.Options.TopK = o.TopK
	}
	if o.FrequencyPenalty != nil {
		base.Options.FrequencyPenalty = o.FrequencyPenalty
	}
	if o.PresencePenalty != nil {
		base.Options.PresencePenalty = o.PresencePenalty
	}
	if len(o.ProviderOptions) > 0 {
		merged := make(map[string]any, len(base.Options.ProviderOptions)+len(o.ProviderOptions))
		for k, v := range base.Options.ProviderOptions {
			merged[k] = v
		}
		for k, v := range o.ProviderOptions {
			merged[k] = v
		}
		base.Options.ProviderOptions = merged
	}
	base.AnthropicBeta = base.AnthropicBeta.Overlay(o.AnthropicBeta)
	return base
}

// validate reports why the override cannot be used, or nil. Catching
// this at load time names the variant and the field; letting it
// through surfaces much later as a provider error on some turn, with
// nothing pointing back at the variant that caused it.
func (o SelectedModelOverride) validate() error {
	if o.Speed != nil && (*o.Speed == "" || !o.Speed.Valid()) {
		return fmt.Errorf("speed %q must be auto, standard, fast, ultrafast or flex", *o.Speed)
	}
	if o.ContextWindow != nil && *o.ContextWindow < 0 {
		return fmt.Errorf("context_window must not be negative, got %d", *o.ContextWindow)
	}
	if o.MaxTokens != nil && *o.MaxTokens < 0 {
		return fmt.Errorf("max_tokens must not be negative, got %d", *o.MaxTokens)
	}
	if err := checkUnitRange("temperature", o.Temperature); err != nil {
		return err
	}
	if err := checkUnitRange("top_p", o.TopP); err != nil {
		return err
	}
	if err := checkFinite("frequency_penalty", o.FrequencyPenalty); err != nil {
		return err
	}
	return checkFinite("presence_penalty", o.PresencePenalty)
}

// checkFinite rejects NaN and the infinities, which have no JSON
// representation and leave as a malformed request body.
func checkFinite(name string, v *float64) error {
	if v == nil {
		return nil
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) {
		return fmt.Errorf("%s must be a finite number", name)
	}
	return nil
}

// checkUnitRange additionally holds the value to [0,1], the range the
// config schema documents for these fields.
func checkUnitRange(name string, v *float64) error {
	if err := checkFinite(name, v); err != nil {
		return err
	}
	if v != nil && (*v < 0 || *v > 1) {
		return fmt.Errorf("%s must be between 0 and 1, got %v", name, *v)
	}
	return nil
}

// dropInvalidVariants removes variants whose parameters cannot be used,
// so an unusable name never reaches VariantNames and cannot be
// selected.
func dropInvalidVariants(cfg *Config) {
	for providerID, provider := range cfg.Providers.Seq2() {
		changed := false
		for i, model := range provider.Models {
			for variantName, override := range model.Variants {
				if err := override.validate(); err != nil {
					slog.Warn("Ignoring variant with invalid parameters",
						"provider", providerID, "model", model.ID, "variant", variantName, "error", err)
					delete(model.Variants, variantName)
					changed = true
				}
			}
			provider.Models[i] = model
		}
		if changed {
			cfg.Providers.Set(providerID, provider)
		}
	}
}

// reasoningVariant is the override a model's own reasoning level seeds.
// Providers already publish which levels a model accepts, so those
// become variants without the user restating them.
func reasoningVariant(level string) SelectedModelOverride {
	return SelectedModelOverride{ReasoningEffort: &level}
}

// VariantNames lists the variants callable on this model: its own
// reasoning levels first, in the order the provider publishes them,
// then any further user-defined variants, sorted.
//
// A user-defined variant that reuses a reasoning level's name keeps
// that level's position and replaces its behaviour.
func (m ProviderModel) VariantNames() []string {
	names := slices.Clone(m.ReasoningLevels)
	custom := make([]string, 0, len(m.Variants))
	for name := range m.Variants {
		if slices.Contains(names, name) {
			continue
		}
		custom = append(custom, name)
	}
	sort.Strings(custom)
	return append(names, custom...)
}

// VariantOverride resolves a variant name to its override: a
// user-defined variant first, then a seeded reasoning level.
func (m ProviderModel) VariantOverride(name string) (SelectedModelOverride, bool) {
	if override, ok := m.Variants[name]; ok {
		return override, true
	}
	if slices.Contains(m.ReasoningLevels, name) {
		return reasoningVariant(name), true
	}
	return SelectedModelOverride{}, false
}

// WithVariants overlays the stack bottom to top and returns the names
// that applied. An empty stack means the baseline, and an unknown name
// is skipped rather than failing: a variant that disappeared from a
// provider's catalog must not brick a turn. Callers that switch
// variants on a user's behalf check the names against VariantNames
// first, where an unknown name is an error worth showing.
func (m ProviderModel) WithVariants(stack VariantStack) (ProviderModel, VariantStack) {
	var applied VariantStack
	for _, name := range stack {
		override, ok := m.VariantOverride(name)
		if !ok {
			continue
		}
		m = override.apply(m)
		applied = append(applied, name)
	}
	return m, applied
}

// Keys of VariantSetting. The provider options and the anthropic-beta
// values are open-ended, so their keys carry the option name after the
// prefix.
const (
	VariantKeySpeed                 = "speed"
	VariantKeyReasoningEffort       = "reasoning_effort"
	VariantKeyThink                 = "think"
	VariantKeyContextWindow         = "context_window"
	VariantKeyMaxTokens             = "max_tokens"
	VariantKeyTemperature           = "temperature"
	VariantKeyTopP                  = "top_p"
	VariantKeyTopK                  = "top_k"
	VariantKeyFrequencyPenalty      = "frequency_penalty"
	VariantKeyPresencePenalty       = "presence_penalty"
	VariantKeyProviderOptionsPrefix = "provider_options."
	VariantKeyAnthropicBetaPrefix   = "anthropic_beta."
)

// VariantSetting is one key a variant writes. Value is the raw value as
// compact text; an anthropic-beta value is "+" when forced on and "-"
// when forced off.
type VariantSetting struct {
	Key   string
	Value string
	// OverriddenBy names the later variant in the stack that wins this
	// key, and is empty for a setting that takes effect.
	OverriddenBy string
}

// VariantLayer is the settings one variant of a stack contributes.
type VariantLayer struct {
	Name     string
	Settings []VariantSetting
}

func (o SelectedModelOverride) settings() []VariantSetting {
	var out []VariantSetting
	add := func(key, value string) {
		out = append(out, VariantSetting{Key: key, Value: value})
	}
	addInt := func(key string, v *int64) {
		if v != nil {
			add(key, strconv.FormatInt(*v, 10))
		}
	}
	addFloat := func(key string, v *float64) {
		if v != nil {
			add(key, strconv.FormatFloat(*v, 'g', -1, 64))
		}
	}
	if o.Speed != nil {
		add(VariantKeySpeed, string(*o.Speed))
	}
	if o.ReasoningEffort != nil {
		add(VariantKeyReasoningEffort, *o.ReasoningEffort)
	}
	if o.Think != nil {
		add(VariantKeyThink, strconv.FormatBool(*o.Think))
	}
	addInt(VariantKeyContextWindow, o.ContextWindow)
	addInt(VariantKeyMaxTokens, o.MaxTokens)
	addFloat(VariantKeyTemperature, o.Temperature)
	addFloat(VariantKeyTopP, o.TopP)
	addInt(VariantKeyTopK, o.TopK)
	addFloat(VariantKeyFrequencyPenalty, o.FrequencyPenalty)
	addFloat(VariantKeyPresencePenalty, o.PresencePenalty)
	for _, key := range slices.Sorted(maps.Keys(o.ProviderOptions)) {
		add(VariantKeyProviderOptionsPrefix+key, fmt.Sprint(o.ProviderOptions[key]))
	}
	if o.AnthropicBeta != nil {
		disable := normalizeBetas(o.AnthropicBeta.Disable)
		for _, value := range normalizeBetas(o.AnthropicBeta.Enable) {
			if !slices.Contains(disable, value) {
				add(VariantKeyAnthropicBetaPrefix+value, "+")
			}
		}
		for _, value := range disable {
			add(VariantKeyAnthropicBetaPrefix+value, "-")
		}
	}
	return out
}

// DescribeVariant lists the keys the named variant writes, or nil when
// the name is unknown.
func (m ProviderModel) DescribeVariant(name string) []VariantSetting {
	override, ok := m.VariantOverride(name)
	if !ok {
		return nil
	}
	return override.settings()
}

// ExplainVariants describes each known variant of the stack in order
// and marks the settings a later variant overrides.
func (m ProviderModel) ExplainVariants(stack VariantStack) []VariantLayer {
	var layers []VariantLayer
	for _, name := range stack {
		if _, ok := m.VariantOverride(name); !ok {
			continue
		}
		layers = append(layers, VariantLayer{Name: name, Settings: m.DescribeVariant(name)})
	}
	for i := range layers {
		for j := range layers[i].Settings {
			setting := &layers[i].Settings[j]
			for _, later := range layers[i+1:] {
				if slices.ContainsFunc(later.Settings, func(s VariantSetting) bool { return s.Key == setting.Key }) {
					setting.OverriddenBy = later.Name
				}
			}
		}
	}
	return layers
}
