package config

import (
	"cmp"
	"fmt"
	"strings"
	"unicode"
)

// TranslationOptions describes the language pair in options.translation.
type TranslationOptions struct {
	Enabled               bool   `json:"enabled,omitempty" jsonschema:"description=Translate prompts and replies,default=false"`
	WorkingLanguage       string `json:"working_language,omitempty" jsonschema:"description=Language used by the model,default=English"`
	CommunicationLanguage string `json:"communication_language,omitempty" jsonschema:"description=Language used to communicate with the user. Required when translation is enabled.,example=Simplified Chinese"`
}

// TranslationPolicy is a snapshot of the effective settings for one turn.
type TranslationPolicy struct {
	Enabled               bool
	WorkingLanguage       string
	CommunicationLanguage string
	Warning               string
}

// ResolveTranslationPolicy applies an optional process override. On error
// the policy is safe to use with translation off. An explicit request to
// enable translation must report the error instead of silently falling back.
func (c *Config) ResolveTranslationPolicy(override *bool) (TranslationPolicy, error) {
	var opts TranslationOptions
	if c != nil && c.Options != nil && c.Options.Translation != nil {
		opts = *c.Options.Translation
	}
	policy := TranslationPolicy{
		Enabled:               ptrValOr(override, opts.Enabled),
		WorkingLanguage:       cmp.Or(strings.TrimSpace(opts.WorkingLanguage), "English"),
		CommunicationLanguage: strings.TrimSpace(opts.CommunicationLanguage),
	}
	if err := policy.Validate(); err != nil {
		policy.Enabled = false
		policy.Warning = "Translation disabled: " + err.Error()
		return policy, err
	}
	return policy, nil
}

// Validate checks the language names before they enter a translation prompt.
func (p TranslationPolicy) Validate() error {
	if !p.Enabled {
		return nil
	}
	if err := validateTranslationLanguage("working_language", p.WorkingLanguage); err != nil {
		return err
	}
	return validateTranslationLanguage("communication_language", p.CommunicationLanguage)
}

func validateTranslationLanguage(field, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("options.translation.%s is required when translation is enabled", field)
	}
	return validateLanguageName("options.translation."+field, name)
}

func validateLanguageName(field, name string) error {
	if strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.ContainsAny(name, "\u2028\u2029") {
		return fmt.Errorf("%s must be a single language name without control characters", field)
	}
	return nil
}

// TranslationPolicy reads the config and its override together without
// waiting for reload I/O.
func (s *ConfigStore) TranslationPolicy() TranslationPolicy {
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	policy, _ := s.config.ResolveTranslationPolicy(s.overrides.TranslationEnabled)
	return policy
}

// SetTranslationEnabled changes only this process's override. Serialize with
// reload so neither can invalidate the other's language check.
func (s *ConfigStore) SetTranslationEnabled(enabled bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if _, err := s.config.ResolveTranslationPolicy(&enabled); err != nil {
		return err
	}
	s.overrides.TranslationEnabled = &enabled
	return nil
}
