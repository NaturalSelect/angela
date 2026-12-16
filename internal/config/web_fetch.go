package config

import (
	"fmt"

	"github.com/NaturalSelect/angela/internal/env"
)

// NOTE: A missing key is not an error here; the tool rejects it when it runs.
func (t *ToolWebFetch) resolve(e env.Env) error {
	t.resolvedBaseURL, t.resolvedAPIKey = "", ""
	engine := t.GetEngine()
	if engine != "direct" && engine != "deepseek" {
		return fmt.Errorf("tools.web_fetch.engine: expected direct or deepseek")
	}
	if t.BaseURL != nil {
		value, err := resolveWebBaseURL(e, *t.BaseURL)
		if err != nil {
			return fmt.Errorf("tools.web_fetch.base_url: %w", err)
		}
		t.resolvedBaseURL = value
	}
	if engine == "direct" {
		return nil
	}
	// NOTE: An explicit key wins even when empty; only an unset key falls back.
	if t.APIKey == nil {
		t.resolvedAPIKey = e.Get("DEEPSEEK_FETCH_API_KEY")
		return nil
	}
	t.resolvedAPIKey, _ = NewEnvOnlyVariableResolver(e).ResolveValue(*t.APIKey)
	return nil
}
