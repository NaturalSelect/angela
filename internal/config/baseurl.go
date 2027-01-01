package config

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"charm.land/catwalk/pkg/catwalk"

	"github.com/NaturalSelect/angela/internal/discover"
	"github.com/NaturalSelect/angela/internal/env"
)

func openCodeModelsURL(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	segments := strings.Split(u.EscapedPath(), "/")
	// NOTE: Keep proxy prefixes intact for /zen/go/v1 and /zen/v1/go.
	i := len(segments) - 1
	if i > 0 && looksVersioned(segments[i]) {
		i--
	}
	if segments[i] == "go" {
		segments = append(segments[:i], segments[i+1:]...)
	}
	u.RawPath = strings.Join(segments, "/") + "/models"
	u.Path, err = url.PathUnescape(u.RawPath)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (p ProviderConfig) resolveBaseURL(resolver VariableResolver) (string, error) {
	endpoint, err := resolver.ResolveValue(cmp.Or(p.BaseURL, p.catalogURL))
	// NOTE: Catalog variables are optional. Explicit templates are not.
	if err == nil && p.BaseURL == "" && endpoint == "" {
		switch p.Type {
		case catwalk.TypeOpenAI, catwalk.TypeOpenAICompat:
			return "https://api.openai.com/v1", nil
		case catwalk.TypeAnthropic:
			return "https://api.anthropic.com", nil
		case catwalk.TypeGoogle:
			return "https://generativelanguage.googleapis.com", nil
		}
		return p.adapterBaseURL("")
	}
	if err != nil || strings.TrimSpace(NormalizeBaseURL(endpoint, p.Type)) == "" || p.localBaseURL != "" && !validProviderURL(endpoint) {
		return "", fmt.Errorf("cannot resolve base_url for provider %s", p.ID)
	}
	return p.adapterBaseURL(endpoint)
}

func (p ProviderConfig) adapterBaseURL(endpoint string) (string, error) {
	if p.Type != catwalk.TypeOpenRouter {
		return endpoint, nil
	}
	// NOTE: Fantasy's OpenRouter adapter always uses this endpoint.
	const fixed = "https://openrouter.ai/api/v1"
	if endpoint != "" && NormalizeBaseURL(endpoint, p.Type) != fixed {
		return "", fmt.Errorf("provider %s does not support a custom base_url", p.ID)
	}
	return fixed, nil
}

// NOTE: An unset host in "$ENDPOINT/v1" leaves a nonempty path.
func validProviderURL(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

type deferredProviderEnv struct {
	base     envSnapshot
	pending  envSnapshot
	expanded func() envSnapshot
	opts     []ShellResolverOption
}

func deferProviderEnv(base envSnapshot, keys []string, global map[string]string, opts ...ShellResolverOption) *deferredProviderEnv {
	pending := make(envSnapshot, len(keys))
	for _, k := range keys {
		pending[envKey(k)] = k
	}
	return &deferredProviderEnv{
		base:    base,
		pending: pending,
		opts:    opts,
		expanded: sync.OnceValue(func() envSnapshot {
			full := maps.Clone(base)
			resolver := NewShellVariableResolver(full, opts...)
			for _, k := range keys {
				if value, ok := resolveEnvVar(resolver, k, global[k]); ok {
					full[envKey(k)] = value
				}
			}
			return full
		}),
	}
}

func (e *deferredProviderEnv) Get(key string) string { return e.expanded().Get(key) }
func (e *deferredProviderEnv) Env() []string         { return e.expanded().Env() }

var endpointVariable = regexp.MustCompile(`\$(?:[a-zA-Z_][a-zA-Z_0-9]*|\{[a-zA-Z_][a-zA-Z_0-9]*\})`)

func (e *deferredProviderEnv) needsPending(template string) bool {
	// NOTE: Ignore simple references unrelated to deferred variables. Any
	// other shell expression may read the entire trusted environment.
	remaining := endpointVariable.ReplaceAllStringFunc(template, func(ref string) string {
		if e.pending.Get(strings.Trim(ref[1:], "{}")) == "" {
			return ""
		}
		return ref
	})
	return strings.ContainsAny(remaining, "$`")
}

func (e *deferredProviderEnv) ResolveValue(template string) (string, error) {
	if e.needsPending(template) {
		return NewShellVariableResolver(e.expanded(), e.opts...).ResolveValue(template)
	}
	return NewShellVariableResolver(e.base, e.opts...).ResolveValue(template)
}

func (c *Config) globalEndpointResolver() VariableResolver {
	if deferred, ok := c.providerEnv.(*deferredProviderEnv); ok {
		return deferred
	}
	if c.providerEnv == nil {
		return NewShellVariableResolver(envSnapshot{})
	}
	return NewShellVariableResolver(c.providerEnv, WithExpander(c.expander))
}

func (c *Config) bindProviderEndpoint(p *ProviderConfig, trust *dataFieldTrust, shell, envOnly VariableResolver) error {
	setup := c.providerSetup[p.ID]
	resolver := providerFieldResolver(trust, shell, envOnly, p.ID, "base_url")
	if setup.LocalEndpoint {
		// NOTE: Cloud SDKs can authenticate with ambient credentials.
		if p.Type == catwalk.TypeVertexAI || p.Type == catwalk.TypeBedrock && p.APIKey == "" {
			return fmt.Errorf("cannot use cloud credentials with a local base_url for %s", p.ID)
		}
		if p.APIKey != "" && (!setup.LocalKey || !setup.HasKey) {
			return fmt.Errorf("cannot use a global key with a local base_url for %s", p.ID)
		}
		if setup.globalHeaders && len(p.ExtraHeaders) != 0 {
			return fmt.Errorf("cannot use global headers with a local base_url for %s", p.ID)
		}
		if strings.ContainsAny(p.BaseURL, "$`") {
			p.localBaseURL = p.BaseURL
			live := env.New()
			p.localBaseURLResolver = providerFieldResolver(trust,
				NewShellVariableResolver(live, WithExpander(c.expander)),
				NewEnvOnlyVariableResolver(live), p.ID, "base_url")
		}
	} else if c.providerEnv != nil {
		resolver = c.globalEndpointResolver()
	}
	endpoint, err := p.resolveBaseURL(resolver)
	if err != nil {
		return err
	}
	p.BaseURL = endpoint
	return nil
}

// NOTE: Only local templates follow live environment changes between builds.
func (p ProviderConfig) ResolveBaseURL() (string, error) {
	if p.localBaseURL == "" || p.OAuthToken != nil {
		return p.adapterBaseURL(p.BaseURL)
	}
	p.BaseURL = p.localBaseURL
	return p.resolveBaseURL(p.localBaseURLResolver)
}

// NormalizeBaseURL rewrites a user-supplied provider base URL to the form
// the underlying SDK actually expects, regardless of whether the user
// included a trailing version segment.
//
// Anthropic's SDK hardcodes "v1/messages" as a relative request path, so
// its base URL must be the bare host; a user-supplied "/v1" suffix would
// otherwise be duplicated. OpenAI-style SDKs never add a version segment
// themselves, so their base URL must already contain whatever path the
// vendor's API requires; NormalizeBaseURL only strips an accidentally
// copied "/chat/completions" or "/responses" suffix there — it never
// appends a missing version segment, since doing so would corrupt real
// endpoints that intentionally sit at the domain root (e.g. Copilot) or
// under a non-"/v1" path (e.g. Zhipu).
func NormalizeBaseURL(baseURL string, providerType catwalk.Type) string {
	if baseURL == "" {
		return baseURL
	}
	switch {
	case providerType == catwalk.TypeAnthropic:
		return stripAnthropicSuffixes(baseURL)
	case isOpenAIStyle(providerType):
		return stripOpenAISuffixes(baseURL)
	default:
		return baseURL
	}
}

// isOpenAIStyle reports whether providerType routes through an
// OpenAI-compatible SDK, whose relative request paths never carry a
// version segment.
func isOpenAIStyle(providerType catwalk.Type) bool {
	switch providerType {
	case catwalk.TypeOpenAI, catwalk.TypeOpenAICompat, catwalk.TypeOpenRouter, catwalk.TypeVercel:
		return true
	default:
		return discover.IsKnownCustomProvider(string(providerType))
	}
}

// stripAnthropicSuffixes removes a trailing "/v1" or "/v1/messages" (with
// or without a trailing slash) that the Anthropic SDK would otherwise
// duplicate itself.
func stripAnthropicSuffixes(baseURL string) string {
	for {
		trimmed := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1/messages")
		trimmed = strings.TrimSuffix(strings.TrimRight(trimmed, "/"), "/v1")
		if trimmed == baseURL {
			return baseURL
		}
		baseURL = trimmed
	}
}

// stripOpenAISuffixes removes a trailing "/chat/completions" or
// "/responses" segment that the OpenAI SDK would otherwise duplicate
// itself. It never adds a version segment: unlike Anthropic, OpenAI-style
// APIs have no fixed convention for where "/v1" sits, or whether it
// exists at all, so guessing would corrupt real endpoints.
func stripOpenAISuffixes(baseURL string) string {
	for {
		trimmed := strings.TrimRight(baseURL, "/")
		trimmed = strings.TrimSuffix(trimmed, "/chat/completions")
		trimmed = strings.TrimSuffix(trimmed, "/responses")
		if trimmed == baseURL {
			return baseURL
		}
		baseURL = trimmed
	}
}

// looksVersioned reports whether baseURL's last path segment looks like
// an API version marker (e.g. "v1", "v2", "v10"). It is used to decide
// whether a connection failure is worth hinting at a missing version
// segment; it is deliberately not used to append one automatically.
func looksVersioned(baseURL string) bool {
	trimmed := strings.TrimRight(baseURL, "/")
	segment := trimmed[strings.LastIndex(trimmed, "/")+1:]
	if len(segment) < 2 || segment[0] != 'v' {
		return false
	}
	for _, r := range segment[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
