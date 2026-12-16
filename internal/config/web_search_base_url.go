package config

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/NaturalSelect/angela/internal/env"
)

var webBaseURLEnvRef = regexp.MustCompile(`^\$(?:[A-Za-z_][A-Za-z0-9_]*|\{[A-Za-z_][A-Za-z0-9_]*\})$`)

func (t ToolWebSearch) ResolvedBaseURLs() map[string]string {
	return maps.Clone(t.resolvedBaseURLs)
}

func (t *ToolWebSearch) resolveBaseURLs(e env.Env) error {
	resolved := maps.Clone(t.BaseURLs)
	for _, engine := range slices.Sorted(maps.Keys(resolved)) {
		switch engine {
		case "deepseek", "exa", "tavily", "anysearch", "firecrawl":
		default:
			return fmt.Errorf("tools.web_search.base_urls: unknown engine %q", engine)
		}
		field := "tools.web_search.base_urls." + engine
		value, err := resolveWebBaseURL(e, resolved[engine])
		if err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		resolved[engine] = value
	}
	t.resolvedBaseURLs = resolved
	return nil
}

func resolveWebBaseURL(e env.Env, value string) (string, error) {
	if webBaseURLEnvRef.MatchString(value) {
		value, _ = NewEnvOnlyVariableResolver(e).ResolveValue(value)
		if value == "" {
			return "", fmt.Errorf("environment variable is unset or empty")
		}
	}
	if err := validateWebBaseURL(value); err != nil {
		return "", err
	}
	return value, nil
}

func validateWebBaseURL(value string) error {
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
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return fmt.Errorf("invalid port")
		}
	}
	if u.User != nil {
		return fmt.Errorf("must not contain credentials")
	}
	return nil
}
