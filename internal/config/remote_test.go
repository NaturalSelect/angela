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
	base, global := trustedConfigPaths(t)
	const (
		project   = "/project/angela.json"
		workspace = "/project/.angela/angela.json"
	)
	baseKey := []byte(`{"options":{"remote":{"tailscale_auth_key":"system-value"}}}`)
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
		{"base layer survives project", []string{base}, [][]byte{baseKey}, new("system-value")},
		{"global overrides the base layer", []string{base, global}, [][]byte{baseKey, globalKey}, new("global-value")},
		{"empty global clears the base layer", []string{base, global}, [][]byte{baseKey, emptyKey}, new("")},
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
			_, err = newConfigStack(GlobalConfig(), "").applyGlobalOnly(cfg, paths, layers)
			require.NoError(t, err)
			require.Equal(t, tt.want, cfg.Options.Remote.TailscaleAuthKey)
			require.True(t, cfg.Options.Debug)
			require.Equal(t, 2, bytes.Count(logs.Bytes(), []byte("Ignoring remote control setting")))
			require.Contains(t, logs.String(), project)
			require.Contains(t, logs.String(), workspace)
			require.NotContains(t, logs.String(), "-value")
		})
	}
}
