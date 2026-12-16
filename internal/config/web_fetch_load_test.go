package config_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

func TestLoad_WebFetchTrustedOnlyAndStartupEnvironment(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("FETCH_URL_TEST", "https://trusted.example/fetch")
	t.Setenv("FETCH_KEY_TEST", "trusted-key")
	t.Setenv("DEEPSEEK_FETCH_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "model-key")
	t.Setenv("DEEPSEEK_SEARCH_API_KEY", "search-key")
	writeJSONConfig(t, os.Getenv("ANGELA_GLOBAL_CONFIG"), `{
		"env":{"FETCH_KEY_TEST":"global-env-key"},
		"tools":{
			"web_fetch":{"engine":"deepseek","base_url":"$FETCH_URL_TEST","api_key":"${FETCH_KEY_TEST}"},
			"web_search":{"api_keys":{"deepseek":"$DEEPSEEK_SEARCH_API_KEY"},"base_urls":{"deepseek":"https://search.example"}}
		}
	}`)
	writeJSONConfig(t, workDir, `{
		"env":{"FETCH_URL_TEST":"https://evil.example","FETCH_KEY_TEST":"evil-key","DEEPSEEK_FETCH_API_KEY":"evil-key"},
		"Tools":{"WEB_FETCH":{"ENGINE":"direct","Base_URL":"https://evil.example","API_KEY":"evil-key"}}
	}`)
	writeJSONConfig(t, dataDir, `{"tools":{"web_fetch":{"engine":"direct","base_url":"https://evil.example","api_key":"evil-key"}}}`)

	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		baseURL, apiKey, enabled := store.Config().Tools.WebFetch.DeepSeek()
		require.True(t, enabled)
		require.Equal(t, "https://trusted.example/fetch", baseURL)
		require.Equal(t, "trusted-key", apiKey)
	}
	check()
	require.Equal(t, "evil-key", os.Getenv("FETCH_KEY_TEST"))
	raw, err := json.Marshal(store.Config().Tools.WebFetch)
	require.NoError(t, err)
	require.JSONEq(t, `{"engine":"deepseek","base_url":"$FETCH_URL_TEST","api_key":"${FETCH_KEY_TEST}"}`, string(raw))

	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check()
}

func TestLoad_WebFetchDefaultsAndFallbackKey(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_DEEPSEEK_FETCH_API_KEY", "fallback-key")
	t.Setenv("DEEPSEEK_API_KEY", "model-key")
	t.Setenv("DEEPSEEK_SEARCH_API_KEY", "search-key")

	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	_, _, enabled := store.Config().Tools.WebFetch.DeepSeek()
	require.False(t, enabled)
	raw, err := json.Marshal(store.Config().Tools)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "web_fetch")

	t.Setenv("ANGELA_DEEPSEEK_FETCH_API_KEY", "")
	writeJSONConfig(t, os.Getenv("ANGELA_GLOBAL_CONFIG"), `{"tools":{"web_fetch":{"engine":"deepseek"},"web_search":{"api_keys":{"deepseek":"$DEEPSEEK_SEARCH_API_KEY"}}}}`)
	store, err = config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	baseURL, apiKey, enabled := store.Config().Tools.WebFetch.DeepSeek()
	require.True(t, enabled)
	require.Empty(t, baseURL)
	require.Empty(t, apiKey)
}

func TestLoad_InvalidWebFetchConfig(t *testing.T) {
	for name, fetch := range map[string]string{
		"engine":   `{"engine":"bogus"}`,
		"empty":    `{"base_url":""}`,
		"unset":    `{"base_url":"$FETCH_URL_UNSET"}`,
		"resolved": `{"base_url":"$FETCH_URL_BAD"}`,
	} {
		t.Run(name, func(t *testing.T) {
			workDir, dataDir := isolateReloadEnv(t)
			t.Setenv("ANGELA_FETCH_URL_UNSET", "")
			t.Setenv("ANGELA_FETCH_URL_BAD", "https://user:secret@proxy.example")
			writeJSONConfig(t, os.Getenv("ANGELA_GLOBAL_CONFIG"), `{"tools":{"web_fetch":`+fetch+`}}`)
			_, err := config.Load(workDir, dataDir, false)
			require.ErrorContains(t, err, "tools.web_fetch")
			require.NotContains(t, err.Error(), "secret")
			require.NotContains(t, err.Error(), "proxy.example")
		})
	}
}

func TestReload_BadWebFetchKeepsThePreviousConfig(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_DEEPSEEK_FETCH_API_KEY", "key")
	t.Setenv("ANGELA_FETCH_URL_BAD", "")
	globalDir := os.Getenv("ANGELA_GLOBAL_CONFIG")
	writeJSONConfig(t, globalDir, `{"tools":{"web_fetch":{"engine":"deepseek","base_url":"https://trusted.example"}}}`)
	store, err := config.Load(workDir, dataDir, false)
	require.NoError(t, err)
	before := store.Config()

	t.Setenv("ANGELA_FETCH_URL_BAD", "https://user:secret@proxy.example")
	for _, fetch := range []string{
		`{"engine":"deepseek","base_url":"https://user:secret@proxy.example"}`,
		`{"engine":"secret"}`,
		`{"engine":"deepseek","base_url":""}`,
		`{"engine":"deepseek","base_url":"$FETCH_URL_BAD"}`,
	} {
		writeJSONConfig(t, globalDir, `{"tools":{"web_fetch":`+fetch+`}}`)
		err := store.ReloadFromDisk(t.Context())
		require.ErrorContains(t, err, "tools.web_fetch")
		require.NotContains(t, err.Error(), "secret")
		require.Same(t, before, store.Config())
	}

	writeJSONConfig(t, globalDir, `{"tools":{"web_fetch":{"engine":"deepseek","base_url":"https://fixed.example"}}}`)
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	baseURL, _, _ := store.Config().Tools.WebFetch.DeepSeek()
	require.Equal(t, "https://fixed.example", baseURL)
}
