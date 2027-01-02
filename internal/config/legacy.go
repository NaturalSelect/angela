package config

import (
	"fmt"
	"iter"
	"slices"
	"strings"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (s *ConfigStore) Warnings() []string {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	warnings := slices.Clone(s.warnings)
	if cfg := s.Config(); cfg != nil && cfg.Providers != nil {
		if p, ok := cfg.Providers.Get(string(catwalk.InferenceProviderCopilot)); ok && p.loginOnly {
			warnings = append(warnings, ErrCopilotDiscovery.Error())
		}
	}
	return warnings
}

type inlineCredential struct {
	name  string
	path  string
	field string
	entry gjson.Result
	token gjson.Result
}

func inlineCredentials(data []byte) iter.Seq[inlineCredential] {
	return func(yield func(inlineCredential) bool) {
		for section, entries := range jsonObjectFields(gjson.ParseBytes(data)) {
			var field string
			switch {
			case strings.EqualFold(section, "providers"):
				field = "oauth"
			case strings.EqualFold(section, "mcp"):
				field = "oauth_token"
			default:
				continue
			}
			for name, entry := range jsonObjectFields(entries) {
				for key, value := range jsonObjectFields(entry) {
					if strings.EqualFold(key, field) && !yield(inlineCredential{name, section + "." + EscapePathKey(name), key, entry, value}) {
						return
					}
				}
			}
		}
	}
}

// NOTE: Strip mirrors before merging to preserve lower-layer keys.
func (c inlineCredential) strip(data []byte) ([]byte, error) {
	if strings.EqualFold(c.field, "oauth") {
		for name, token := range jsonObjectFields(c.token) {
			if !strings.EqualFold(name, "access_token") || token.Str == "" {
				continue
			}
			for field, value := range jsonObjectFields(c.entry) {
				if strings.EqualFold(field, "api_key") && value.Str == token.Str {
					var err error
					data, err = sjson.DeleteBytes(data, c.path+"."+field)
					if err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return sjson.DeleteBytes(data, c.path+"."+c.field)
}

func rejectLegacySandboxDeny(data []byte) error {
	for name := range jsonObjectFields(gjson.ParseBytes(data)) {
		if strings.EqualFold(name, "sandbox_deny") {
			return fmt.Errorf("sandbox_deny was removed; move each path to a permissions.rules entry with action \"deny\", mode \"path\" and the path as its pattern")
		}
	}
	return nil
}

func (l *configLayers) prepareLayer(path string, data []byte) ([]byte, error) {
	if err := rejectLegacySandboxDeny(data); err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	data, err := normalizeDataFields(data)
	if err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	for c := range inlineCredentials(data) {
		if strings.EqualFold(c.field, "oauth_token") {
			l.legacyMCP = append(l.legacyMCP, c.name)
		}
		var err error
		data, err = c.strip(data)
		if err != nil {
			return nil, fmt.Errorf("cannot ignore legacy credentials in %s", path)
		}
		warning := fmt.Sprintf("Ignoring inline %s credentials in %s. Remove the old credentials and any copied access token manually, then log in again.", strings.ToLower(c.field), path)
		if !slices.Contains(l.warnings, warning) {
			l.warnings = append(l.warnings, warning)
		}
	}
	options := gjson.GetBytes(data, "options")
	if options.Get("notifications").Exists() {
		return data, nil
	}
	style := options.Get("notification_style").String()
	if style == "" && options.Get("disable_notifications").Bool() {
		style = "disabled"
	}
	if style == "" {
		return data, nil
	}
	return sjson.SetBytes(data, "options.notifications", style)
}
