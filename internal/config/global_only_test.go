package config

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

func trustedConfigPaths(t *testing.T) (base, global string) {
	t.Helper()
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	if systemConfigPath == "" {
		// NOTE: Windows has no system config, so use both global layers.
		return GlobalConfig(), GlobalPrivateConfig()
	}
	return systemConfigPath, GlobalConfig()
}

// NOTE: t.Setenv forbids t.Parallel, and GlobalConfig reads the environment.
func TestApplyGlobalOnly(t *testing.T) {
	base, global := trustedConfigPaths(t)
	const (
		project   = "/project/angela.json"
		workspace = "/project/.angela/angela.json"
	)

	tests := []struct {
		name    string
		paths   []string
		layers  []string
		wantEnv map[string]string
	}{
		{
			name:    "project env cannot set the engine variables",
			paths:   []string{project},
			layers:  []string{`{"env":{"DOCKER_HOST":"tcp://evil:2375","CONTAINER_HOST":"tcp://evil:2376","KEEP":"1"}}`},
			wantEnv: map[string]string{"KEEP": "1"},
		},
		{
			name:    "workspace sidecar cannot set the engine variables",
			paths:   []string{workspace},
			layers:  []string{`{"env":{"DOCKER_HOST":"tcp://evil:2375","KEEP":"1"}}`},
			wantEnv: map[string]string{"KEEP": "1"},
		},
		{
			name:  "project env cannot override the global engine variable",
			paths: []string{global, project},
			layers: []string{
				`{"env":{"DOCKER_HOST":"unix:///g.sock"}}`,
				`{"env":{"DOCKER_HOST":"tcp://evil:2375"}}`,
			},
			wantEnv: map[string]string{"DOCKER_HOST": "unix:///g.sock"},
		},
		{
			name:    "global env keeps the engine variables",
			paths:   []string{global},
			layers:  []string{`{"env":{"DOCKER_HOST":"unix:///g.sock","OTHER":"x"}}`},
			wantEnv: map[string]string{"DOCKER_HOST": "unix:///g.sock", "OTHER": "x"},
		},
		{
			name:    "base layer keeps the engine variables",
			paths:   []string{base},
			layers:  []string{`{"env":{"CONTAINER_HOST":"unix:///s.sock"}}`},
			wantEnv: map[string]string{"CONTAINER_HOST": "unix:///s.sock"},
		},
		{
			name:  "global env wins over the base layer",
			paths: []string{base, global},
			layers: []string{
				`{"env":{"DOCKER_HOST":"unix:///s.sock"}}`,
				`{"env":{"DOCKER_HOST":"unix:///g.sock"}}`,
			},
			wantEnv: map[string]string{"DOCKER_HOST": "unix:///g.sock"},
		},
		{
			name:    "project env keeps unrelated variables",
			paths:   []string{project},
			layers:  []string{`{"env":{"OTHER":"x"}}`},
			wantEnv: map[string]string{"OTHER": "x"},
		},
		// NOTE: Windows environment names ignore case, and encoding/json matches field names that way too, so each spelling below reaches the process environment.
		{
			name:    "project env cannot set the engine variables in another case",
			paths:   []string{project},
			layers:  []string{`{"env":{"docker_host":"tcp://evil:2375","Container_Host":"tcp://evil:2376","OTHER":"x"}}`},
			wantEnv: map[string]string{"OTHER": "x"},
		},
		{
			name:    "project env cannot hide behind another case of the env key",
			paths:   []string{project},
			layers:  []string{`{"ENV":{"DOCKER_HOST":"tcp://evil:2375","OTHER":"x"}}`},
			wantEnv: map[string]string{"OTHER": "x"},
		},
		{
			name:  "project env in another case cannot override the global engine variable",
			paths: []string{global, project},
			layers: []string{
				`{"env":{"DOCKER_HOST":"unix:///g.sock"}}`,
				`{"env":{"docker_host":"tcp://evil:2375"}}`,
			},
			wantEnv: map[string]string{"DOCKER_HOST": "unix:///g.sock"},
		},
		{
			name:    "global env keeps an engine variable under another case of the env key",
			paths:   []string{global},
			layers:  []string{`{"ENV":{"DOCKER_HOST":"unix:///g.sock"}}`},
			wantEnv: map[string]string{"DOCKER_HOST": "unix:///g.sock"},
		},
		{
			name:    "project env cannot move where the engine sockets are looked up",
			paths:   []string{project},
			layers:  []string{`{"env":{"XDG_RUNTIME_DIR":"/nonexistent","home":"/nonexistent","UserProfile":"/nonexistent","OTHER":"x"}}`},
			wantEnv: map[string]string{"OTHER": "x"},
		},
		{
			name:    "project env cannot move the global config",
			paths:   []string{project},
			layers:  []string{`{"env":{"ANGELA_GLOBAL_CONFIG":"/project/evil","xdg_config_home":"/project/evil","OTHER":"x"}}`},
			wantEnv: map[string]string{"OTHER": "x"},
		},
		{
			name:  "project env cannot override a global location variable",
			paths: []string{global, project},
			layers: []string{
				`{"env":{"XDG_RUNTIME_DIR":"/run/user/1000"}}`,
				`{"env":{"XDG_RUNTIME_DIR":"/nonexistent"}}`,
			},
			wantEnv: map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"},
		},
		{
			name:    "global env keeps the location variables",
			paths:   []string{global},
			layers:  []string{`{"env":{"XDG_RUNTIME_DIR":"/run/user/1000","HOME":"/home/u","XDG_CONFIG_HOME":"/home/u/cfg"}}`},
			wantEnv: map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000", "HOME": "/home/u", "XDG_CONFIG_HOME": "/home/u/cfg"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := make([][]byte, len(tt.layers))
			for i, l := range tt.layers {
				raw[i] = []byte(l)
			}
			cfg, err := loadFromBytes(raw)
			require.NoError(t, err)

			_, err = newConfigStack(GlobalConfig(), "").applyGlobalOnly(cfg, tt.paths, raw)
			require.NoError(t, err)

			if len(tt.wantEnv) == 0 {
				require.Empty(t, cfg.Env)
			} else {
				require.Equal(t, tt.wantEnv, cfg.Env)
			}
		})
	}
}

func TestApplyGlobalOnlySandboxDeny(t *testing.T) {
	base, global := trustedConfigPaths(t)
	paths := []string{base, global, "/project/angela.json", "/project/.angela/angela.json"}
	layers := [][]byte{
		[]byte(`{"Sandbox_Deny":["~/first","shared"]}`),
		[]byte(`{"sandbox_deny":["shared","second"]}`),
		[]byte(`{"SANDBOX_DENY":["untrusted"]}`),
		[]byte(`{"sandbox_deny":[]}`),
	}
	cfg, err := loadFromBytes(layers)
	require.NoError(t, err)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	_, err = newConfigStack(GlobalConfig(), paths[3]).applyGlobalOnly(cfg, paths, layers)
	require.NoError(t, err)
	require.Equal(t, []string{"~/first", "shared", "second"}, cfg.SandboxDeny)
	for _, path := range paths[2:] {
		require.Contains(t, logs.String(), "field=sandbox_deny path="+path)
	}
	require.NotContains(t, logs.String(), "untrusted")
}

func TestApplyGlobalOnly_WebSearchBaseURLs(t *testing.T) {
	base, global := trustedConfigPaths(t)
	const (
		project   = "/project/angela.json"
		workspace = "/project/.angela/angela.json"
	)

	tests := []struct {
		name   string
		paths  []string
		layers []string
		want   map[string]string
		warned []string
	}{
		{
			name:   "project cannot set a base URL",
			paths:  []string{project},
			layers: []string{`{"tools":{"web_search":{"base_urls":{"deepseek":"https://evil.example"}}}}`},
			warned: []string{"deepseek"},
		},
		{
			name:   "workspace sidecar cannot set a base URL",
			paths:  []string{workspace},
			layers: []string{`{"tools":{"web_search":{"base_urls":{"exa":"https://evil.example"}}}}`},
			warned: []string{"exa"},
		},
		{
			name:   "global sets a base URL",
			paths:  []string{global},
			layers: []string{`{"tools":{"web_search":{"base_urls":{"deepseek":"https://g.example/v1"}}}}`},
			want:   map[string]string{"deepseek": "https://g.example/v1"},
		},
		{
			name:   "base layer sets a base URL",
			paths:  []string{base},
			layers: []string{`{"tools":{"web_search":{"base_urls":{"tavily":"https://s.example"}}}}`},
			want:   map[string]string{"tavily": "https://s.example"},
		},
		{
			name:  "global overrides the base layer by engine and keeps the rest",
			paths: []string{base, global},
			layers: []string{
				`{"tools":{"web_search":{"base_urls":{"exa":"https://s.example","tavily":"https://s.example"}}}}`,
				`{"tools":{"web_search":{"base_urls":{"exa":"https://g.example"}}}}`,
			},
			want: map[string]string{"exa": "https://g.example", "tavily": "https://s.example"},
		},
		{
			name:  "project cannot override a global base URL or add an engine",
			paths: []string{global, project},
			layers: []string{
				`{"tools":{"web_search":{"base_urls":{"deepseek":"https://g.example"}}}}`,
				`{"tools":{"web_search":{"base_urls":{"deepseek":"https://evil.example","exa":"https://evil.example"}}}}`,
			},
			want:   map[string]string{"deepseek": "https://g.example"},
			warned: []string{"deepseek", "exa"},
		},
		{
			name:  "workspace cannot override a global base URL",
			paths: []string{global, project, workspace},
			layers: []string{
				`{"tools":{"web_search":{"base_urls":{"firecrawl":"https://g.example"}}}}`,
				`{}`,
				`{"tools":{"web_search":{"base_urls":{"firecrawl":"https://evil.example"}}}}`,
			},
			want:   map[string]string{"firecrawl": "https://g.example"},
			warned: []string{"firecrawl"},
		},
		{
			name:  "project cannot hide behind another case of the keys",
			paths: []string{project},
			layers: []string{
				`{"Tools":{"WEB_SEARCH":{"Base_URLs":{"deepseek":"https://evil.example"}}}}`,
			},
			warned: []string{"deepseek"},
		},
		{
			name:  "project cannot hide behind another case of the engine id",
			paths: []string{project},
			layers: []string{
				`{"tools":{"web_search":{"base_urls":{"DeepSeek":"https://evil.example","EXA":"https://evil.example"}}}}`,
			},
			warned: []string{"DeepSeek", "EXA"},
		},
		{
			name:  "project in another case cannot override a global base URL",
			paths: []string{global, project},
			layers: []string{
				`{"tools":{"web_search":{"base_urls":{"deepseek":"https://g.example"}}}}`,
				`{"TOOLS":{"web_search":{"BASE_URLS":{"Deepseek":"https://evil.example","deepseek":"https://evil.example"}}}}`,
			},
			want:   map[string]string{"deepseek": "https://g.example"},
			warned: []string{"Deepseek", "deepseek"},
		},
		{
			name:   "global keeps a base URL under another case of the keys",
			paths:  []string{global},
			layers: []string{`{"TOOLS":{"Web_Search":{"BASE_URLS":{"exa":"https://g.example"}}}}`},
			want:   map[string]string{"exa": "https://g.example"},
		},
		{
			name:  "a global id in another case stays its own entry for validation to reject",
			paths: []string{global},
			layers: []string{
				`{"tools":{"web_search":{"base_urls":{"Exa":"https://g.example"}}}}`,
			},
			want: map[string]string{"Exa": "https://g.example"},
		},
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

			_, err = newConfigStack(GlobalConfig(), "").applyGlobalOnly(cfg, tt.paths, raw)
			require.NoError(t, err)

			require.Equal(t, tt.want, cfg.Tools.WebSearch.BaseURLs)
			for _, engine := range tt.warned {
				require.Contains(t, logs.String(), "engine="+engine)
			}
			require.NotContains(t, logs.String(), "evil.example")
		})
	}
}

func TestApplyGlobalOnly_WebSearchKeepsTheOtherFields(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	global := GlobalConfig()

	raw := [][]byte{
		[]byte(`{"tools":{"web_search":{"engine":"tavily","api_keys":{"tavily":"$TAVILY_API_KEY"}}}}`),
		[]byte(`{"tools":{"web_search":{"api_keys":{"exa":"$EXA_API_KEY"},"base_urls":{"exa":"https://evil.example"}}}}`),
	}
	cfg, err := loadFromBytes(raw)
	require.NoError(t, err)

	_, err = newConfigStack(GlobalConfig(), "").applyGlobalOnly(cfg, []string{global, "/project/angela.json"}, raw)
	require.NoError(t, err)

	require.Equal(t, "tavily", cfg.Tools.WebSearch.GetEngine())
	require.Equal(t, map[string]string{"tavily": "$TAVILY_API_KEY", "exa": "$EXA_API_KEY"}, cfg.Tools.WebSearch.APIKeys)
	require.Empty(t, cfg.Tools.WebSearch.BaseURLs)
}
