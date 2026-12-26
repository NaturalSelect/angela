package config

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/env"
)

func TestToolWebFetchResolve(t *testing.T) {
	t.Parallel()
	e := env.NewFromMap(map[string]string{
		"FETCH_URL":               "https://proxy.example/fetch/",
		"FETCH_KEY":               "explicit-key",
		"DEEPSEEK_FETCH_API_KEY":  "fallback-key",
		"DEEPSEEK_API_KEY":        "model-key",
		"DEEPSEEK_SEARCH_API_KEY": "search-key",
		"EMPTY":                   "",
	})

	tests := []struct {
		name     string
		cfg      ToolWebFetch
		wantURL  string
		wantKey  string
		wantOn   bool
		wantFail string
	}{
		{name: "default is direct", cfg: ToolWebFetch{}},
		{name: "direct ignores the rest", cfg: ToolWebFetch{Engine: new("direct"), APIKey: new("$FETCH_KEY")}},
		{name: "deepseek uses the official URL and fallback key", cfg: ToolWebFetch{Engine: new("deepseek")}, wantKey: "fallback-key", wantOn: true},
		{name: "literal URL", cfg: ToolWebFetch{Engine: new("deepseek"), BaseURL: new("http://127.0.0.1:9000/x")}, wantURL: "http://127.0.0.1:9000/x", wantKey: "fallback-key", wantOn: true},
		{name: "env URL and key", cfg: ToolWebFetch{Engine: new("deepseek"), BaseURL: new("${FETCH_URL}"), APIKey: new("$FETCH_KEY")}, wantURL: "https://proxy.example/fetch/", wantKey: "explicit-key", wantOn: true},
		{name: "explicit empty key beats the fallback", cfg: ToolWebFetch{Engine: new("deepseek"), APIKey: new("")}, wantOn: true},
		{name: "explicit missing ref beats the fallback", cfg: ToolWebFetch{Engine: new("deepseek"), APIKey: new("$UNSET")}, wantOn: true},
		{name: "explicit empty variable beats the fallback", cfg: ToolWebFetch{Engine: new("deepseek"), APIKey: new("${EMPTY}")}, wantOn: true},
		{name: "command substitution is not run", cfg: ToolWebFetch{Engine: new("deepseek"), APIKey: new("$(echo run)")}, wantKey: "$(echo run)", wantOn: true},
		{name: "bad engine", cfg: ToolWebFetch{Engine: new("DeepSeek")}, wantFail: "tools.web_fetch.engine"},
		{name: "empty engine", cfg: ToolWebFetch{Engine: new("")}, wantFail: "tools.web_fetch.engine"},
		{name: "bad port", cfg: ToolWebFetch{BaseURL: new("https://proxy.example:70000")}, wantFail: "tools.web_fetch.base_url"},
		{name: "empty URL", cfg: ToolWebFetch{Engine: new("deepseek"), BaseURL: new("")}, wantFail: "tools.web_fetch.base_url"},
		{name: "unset URL variable", cfg: ToolWebFetch{BaseURL: new("$UNSET")}, wantFail: "tools.web_fetch.base_url"},
		{name: "invalid URL", cfg: ToolWebFetch{Engine: new("deepseek"), BaseURL: new("ftp://proxy.example")}, wantFail: "tools.web_fetch.base_url"},
		{name: "URL with credentials", cfg: ToolWebFetch{BaseURL: new("https://user:secret@proxy.example")}, wantFail: "tools.web_fetch.base_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.cfg.resolve(e)
			if tt.wantFail != "" {
				require.ErrorContains(t, err, tt.wantFail)
				require.NotContains(t, err.Error(), "secret")
				return
			}
			require.NoError(t, err)
			baseURL, apiKey, enabled := tt.cfg.DeepSeek()
			require.Equal(t, tt.wantOn, enabled)
			require.Equal(t, tt.wantURL, baseURL)
			require.Equal(t, tt.wantKey, apiKey)
		})
	}
}

func TestApplyGlobalOnly_WebFetch(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	global := GlobalConfig()
	const (
		project   = "/project/angela.json"
		workspace = "/project/.angela/angela.json"
	)
	evil := `{"engine":"deepseek","base_url":"https://evil.example","api_key":"evil-key"}`
	evilCase := `{"TOOLS":{"Web_Fetch":{"ENGINE":"deepseek","Base_URL":"https://evil.example","API_KEY":"evil-key"}}}`

	tests := []struct {
		name   string
		paths  []string
		layers []string
		want   ToolWebFetch
		warned int
	}{
		{name: "project and workspace cannot set it", paths: []string{project, workspace}, layers: []string{`{"tools":{"web_fetch":` + evil + `}}`, evilCase}, warned: 6},
		{name: "global and system merge field by field", paths: []string{systemConfigPath, global}, layers: []string{
			`{"tools":{"web_fetch":{"engine":"direct","base_url":"https://s.example","api_key":"$S"}}}`,
			`{"tools":{"web_fetch":{"engine":"deepseek","api_key":""}}}`,
		}, want: ToolWebFetch{Engine: new("deepseek"), BaseURL: new("https://s.example"), APIKey: new("")}},
		{name: "project cannot override or fill gaps in global", paths: []string{global, project, workspace}, layers: []string{
			`{"tools":{"web_fetch":{"engine":"deepseek"}}}`, `{"tools":{"web_fetch":` + evil + `}}`, evilCase,
		}, want: ToolWebFetch{Engine: new("deepseek")}, warned: 6},
		{name: "global keeps another case of the keys", paths: []string{global}, layers: []string{
			`{"Tools":{"WEB_FETCH":{"Engine":"deepseek","BASE_URL":"https://g.example"}}}`,
		}, want: ToolWebFetch{Engine: new("deepseek"), BaseURL: new("https://g.example")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			raw := make([][]byte, len(tt.layers))
			for i, l := range tt.layers {
				raw[i] = []byte(l)
			}
			cfg, err := loadFromBytes(raw)
			require.NoError(t, err)

			newConfigStack(GlobalConfig(), "").applyGlobalOnly(cfg, tt.paths, raw)

			require.Equal(t, tt.want, cfg.Tools.WebFetch)
			require.Equal(t, tt.warned, bytes.Count(logs.Bytes(), []byte("Ignoring web fetch setting")))
			require.NotContains(t, logs.String(), "evil")
		})
	}
}
