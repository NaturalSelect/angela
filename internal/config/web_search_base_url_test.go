package config

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/env"
)

func TestResolveWebSearchBaseURLs(t *testing.T) {
	t.Parallel()
	e := env.NewFromMap(map[string]string{
		"SEARCH_URL": "https://proxy.example/api/",
		"LOCAL_URL":  "http://127.0.0.1:9000",
	})
	ws := ToolWebSearch{BaseURLs: map[string]string{
		"deepseek":  "$SEARCH_URL",
		"exa":       "${LOCAL_URL}",
		"tavily":    "https://proxy.example/tavily",
		"anysearch": "https://proxy.example/any/",
		"firecrawl": "https://proxy.example/firecrawl",
	}}
	require.NoError(t, ws.resolveBaseURLs(e))
	require.Equal(t, map[string]string{
		"deepseek":  "https://proxy.example/api/",
		"exa":       "http://127.0.0.1:9000",
		"tavily":    "https://proxy.example/tavily",
		"anysearch": "https://proxy.example/any/",
		"firecrawl": "https://proxy.example/firecrawl",
	}, ws.ResolvedBaseURLs())
	require.Equal(t, "$SEARCH_URL", ws.BaseURLs["deepseek"])
}

func TestRejectWebSearchBaseURLs(t *testing.T) {
	t.Parallel()
	e := env.NewFromMap(map[string]string{
		"EMPTY":    "",
		"USERINFO": "https://user:secret@proxy.example",
		"QUERY":    "https://proxy.example/?key=secret",
		"COMMAND":  "https://proxy.example/$(secret)",
	})
	for name, value := range map[string]string{
		"empty": "", "blank": "   ", "unset": "$UNSET", "empty variable": "${EMPTY}",
		"relative": "/v1", "no host": "https:///v1", "scheme": "ftp://proxy.example",
		"userinfo": "https://user:secret@proxy.example", "query": "https://proxy.example/?key=secret",
		"fragment": "https://proxy.example/#secret", "invalid escape": "https://proxy.example/%secret",
		"command": "https://proxy.example/$(secret)", "backticks": "https://proxy.example/`secret`",
		"partial": "https://proxy.example/$PATH", "default": "${HOST:-https://proxy.example}",
		"suffix": "${USERINFO}/x", "space": "https://proxy.example/ secret", "newline": "https://proxy.example/\nsecret",
		"expanded userinfo": "$USERINFO", "expanded query": "$QUERY", "expanded command": "$COMMAND",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws := ToolWebSearch{BaseURLs: map[string]string{"deepseek": value, "exa": "https://valid.example"}}
			err := ws.resolveBaseURLs(e)
			require.ErrorContains(t, err, "tools.web_search.base_urls.deepseek")
			require.NotContains(t, err.Error(), "secret")
			require.NotContains(t, err.Error(), "proxy.example")
			require.Empty(t, ws.ResolvedBaseURLs())
		})
	}
	for _, id := range []string{"bing", "searxng", "DeepSeek", "unknown"} {
		ws := ToolWebSearch{BaseURLs: map[string]string{id: "https://proxy.example"}}
		require.ErrorContains(t, ws.resolveBaseURLs(e), "unknown engine")
	}
}
