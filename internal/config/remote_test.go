package config

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/env"
)

func TestRemoteOptionsResolve(t *testing.T) {
	t.Parallel()
	e := env.NewFromMap(map[string]string{"FUNNEL_KEY": "from-env", "TS_AUTHKEY": "tsnet-fallback"})
	for _, tt := range []struct {
		name string
		key  *string
		want string
	}{
		{name: "unset leaves login to tsnet"},
		{name: "empty", key: new("")},
		{name: "literal", key: new("literal"), want: "literal"},
		{name: "variable", key: new("$FUNNEL_KEY"), want: "from-env"},
		{name: "braced variable", key: new("${FUNNEL_KEY}"), want: "from-env"},
		{name: "missing variable", key: new("$MISSING")},
		{name: "no command substitution", key: new("$(echo run)"), want: "$(echo run)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := RemoteOptions{TailscaleAuthKey: tt.key}
			r.resolve(e)
			require.Equal(t, tt.want, r.ResolvedTailscaleAuthKey())
		})
	}
}

func TestApplyGlobalOnly_Remote(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	global := GlobalConfig()
	const (
		project   = "/project/angela.json"
		workspace = "/project/.angela/angela.json"
	)
	systemKey := []byte(`{"options":{"remote":{"tailscale_auth_key":"system-value"}}}`)
	globalKey := []byte(`{"options":{"remote":{"tailscale_auth_key":"global-value"}}}`)
	emptyKey := []byte(`{"options":{"remote":{"tailscale_auth_key":""}}}`)
	projectKey := []byte(`{"options":{"debug":true,"remote":{"tailscale_auth_key":"project-value"}}}`)
	workspaceKey := []byte(`{"Options":{"REMOTE":{"TAILSCALE_AUTH_KEY":"workspace-value"}}}`)
	for _, tt := range []struct {
		name   string
		paths  []string
		layers [][]byte
		want   *string
	}{
		{"untrusted only", nil, nil, nil},
		{"system survives project", []string{systemConfigPath}, [][]byte{systemKey}, new("system-value")},
		{"global overrides system", []string{systemConfigPath, global}, [][]byte{systemKey, globalKey}, new("global-value")},
		{"empty global clears system", []string{systemConfigPath, global}, [][]byte{systemKey, emptyKey}, new("")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			paths := append(tt.paths, project, workspace)
			layers := append(tt.layers, projectKey, workspaceKey)
			cfg, err := loadFromBytes(layers)
			require.NoError(t, err)
			newConfigStack(GlobalConfig(), "").applyGlobalOnly(cfg, paths, layers)
			require.Equal(t, tt.want, cfg.Options.Remote.TailscaleAuthKey)
			require.True(t, cfg.Options.Debug)
			require.Equal(t, 2, bytes.Count(logs.Bytes(), []byte("Ignoring remote control setting")))
			require.Contains(t, logs.String(), project)
			require.Contains(t, logs.String(), workspace)
			require.NotContains(t, logs.String(), "-value")
		})
	}
}
