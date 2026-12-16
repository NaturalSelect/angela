package config

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/NaturalSelect/angela/internal/env"
)

var webSearchBaseURLEnvRef = regexp.MustCompile(`^\$(?:[A-Za-z_][A-Za-z0-9_]*|\{[A-Za-z_][A-Za-z0-9_]*\})$`)

func (t ToolWebSearch) ResolvedBaseURLs() map[string]string {
	return maps.Clone(t.resolvedBaseURLs)
}

func (t *ToolWebSearch) resolveBaseURLs(e env.Env) error {
	resolver := NewEnvOnlyVariableResolver(e)
	resolved := maps.Clone(t.BaseURLs)
	for _, engine := range slices.Sorted(maps.Keys(resolved)) {
		switch engine {
		case "deepseek", "exa", "tavily", "anysearch", "firecrawl":
		default:
			return fmt.Errorf("tools.web_search.base_urls: unknown engine %q", engine)
		}
		field := "tools.web_search.base_urls." + engine
		value := resolved[engine]
		if webSearchBaseURLEnvRef.MatchString(value) {
			value, _ = resolver.ResolveValue(value)
			if value == "" {
				return fmt.Errorf("%s: environment variable is unset or empty", field)
			}
		}
		if err := validateWebSearchBaseURL(value); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		resolved[engine] = value
	}
	t.resolvedBaseURLs = resolved
	return nil
}

func validateWebSearchBaseURL(value string) error {
	if strings.ContainsAny(value, "$`\\") {
		return fmt.Errorf("expected a literal URL or a single $VAR or ${VAR} reference")
	}
	if strings.ContainsAny(value, "?#") {
		return fmt.Errorf("must not contain a query or fragment")
	}
	if strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("must not contain whitespace or control characters")
	}
	// NOTE: A parse error can include the URL and embedded credentials.
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("expected an absolute HTTP or HTTPS URL with a host")
	}
	if u.User != nil {
		return fmt.Errorf("must not contain credentials")
	}
	return nil
}
