package config_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

func TestLoad_WebSearchBaseURLsUseStartupEnvironment(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("SEARCH_PROXY_TEST", "https://trusted.example/ds")
	t.Setenv("ANGELA_SEARCH_PROXY_TEST", "https://override.example/ds")
	t.Setenv("SEARCH_EXA_TEST", "https://trusted.example/exa")
	writeJSONConfig(t, os.Getenv("ANGELA_GLOBAL_CONFIG"), `{
		"env":{"SEARCH_EXA_TEST":"https://other.example"},
		"tools":{"web_search":{
			"base_urls":{"deepseek":"$SEARCH_PROXY_TEST","exa":"${SEARCH_EXA_TEST}"},
			"api_keys":{"deepseek":"$DEEPSEEK_SEARCH_API_KEY"}
		}}
	}`)
	writeJSONConfig(t, workDir, `{
		"env":{"SEARCH_PROXY_TEST":"https://evil.example","ANGELA_SEARCH_PROXY_TEST":"https://evil.example"},
		"Tools":{"WEB_SEARCH":{"BASE_URLS":{"deepseek":"https://evil.example","unknown":""}}}
	}`)
	writeJSONConfig(t, dataDir, `{"tools":{"web_search":{"base_urls":{"deepseek":"https://evil.example"}}}}`)

	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	want := map[string]string{"deepseek": "https://override.example/ds", "exa": "https://trusted.example/exa"}
	ws := store.Config().Tools.WebSearch
	require.Equal(t, want, ws.ResolvedBaseURLs())
	require.Equal(t, "$DEEPSEEK_SEARCH_API_KEY", ws.APIKeys["deepseek"])
	raw, err := json.Marshal(ws)
	require.NoError(t, err)
	require.Contains(t, string(raw), "$SEARCH_PROXY_TEST")
	require.NotContains(t, string(raw), "override.example")
	require.Equal(t, "https://evil.example", os.Getenv("ANGELA_SEARCH_PROXY_TEST"))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, want, store.Config().Tools.WebSearch.ResolvedBaseURLs())
}

func TestLoad_InvalidWebSearchBaseURL(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_SEARCH_PROXY_TEST", "https://user:secret@proxy.example")
	writeJSONConfig(t, os.Getenv("ANGELA_GLOBAL_CONFIG"), `{"tools":{"web_search":{"base_urls":{"deepseek":"$SEARCH_PROXY_TEST"}}}}`)
	_, err := config.Load(workDir, dataDir, false)
	require.ErrorContains(t, err, "tools.web_search.base_urls.deepseek")
	require.NotContains(t, err.Error(), "secret")
	require.NotContains(t, err.Error(), "proxy.example")
}

func TestReload_BadBaseURLKeepsThePreviousConfig(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_SEARCH_PROXY_TEST", "")
	globalDir := os.Getenv("ANGELA_GLOBAL_CONFIG")
	writeJSONConfig(t, globalDir, `{"tools":{"web_search":{"base_urls":{"deepseek":"https://trusted.example"}}}}`)
	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	before := store.Config()

	t.Setenv("ANGELA_SEARCH_PROXY_TEST", "https://late.example")
	for _, override := range []string{
		`{"deepseek":"https://user:secret@proxy.example"}`,
		`{"bogus":"https://proxy.example"}`,
		`{"deepseek":""}`,
		`{"deepseek":"$SEARCH_PROXY_TEST"}`,
	} {
		writeJSONConfig(t, globalDir, `{"tools":{"web_search":{"base_urls":`+override+`}}}`)
		err := store.ReloadFromDisk(t.Context())
		require.ErrorContains(t, err, "tools.web_search.base_urls")
		require.NotContains(t, err.Error(), "secret")
		require.Same(t, before, store.Config())
		require.Equal(t, "https://trusted.example", store.Config().Tools.WebSearch.ResolvedBaseURLs()["deepseek"])
	}

	writeJSONConfig(t, globalDir, `{"tools":{"web_search":{"base_urls":{"deepseek":"https://fixed.example"}}}}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Equal(t, "https://fixed.example", store.Config().Tools.WebSearch.ResolvedBaseURLs()["deepseek"])
}
