package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestScopedBatchWrite(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	primary := GlobalConfig()
	private := GlobalPrivateConfig()
	require.NoError(t, os.WriteFile(primary, []byte(`{"options":{"notifications":"native"},"same":1}`), 0o600))
	require.NoError(t, os.WriteFile(private, []byte(`{"options":{"debug":false,"tui":{"compact_mode":false}},"same":2,"nullable":null,"empty":"","providers":{"openai":{"api_key":"private-value"}}}`), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	before := store.Config()
	require.True(t, store.HasConfigField(ScopeGlobal, "nullable"))
	require.False(t, store.HasConfigField(ScopeWorkspace, "nullable"))
	require.NoError(t, store.SetConfigFields(ScopeGlobal, map[string]any{
		"options.notifications": "bell", "options.debug": true, "same": 3, "nullable": false, "empty": "filled",
		"providers.openai.api_key": "private-replacement", "providers.openai.base_url": "https://example.org",
	}))
	require.False(t, before.Options.Debug)
	require.True(t, store.Config().Options.Debug)
	require.Equal(t, "bell", store.Config().Options.Notifications)
	require.NoError(t, store.SetCompactMode(ScopeGlobal, true))
	require.False(t, store.ConfigStaleness().Dirty)
	shared, err := os.ReadFile(primary)
	require.NoError(t, err)
	require.JSONEq(t, `{"options":{"notifications":"bell"},"same":1,"providers":{"openai":{"base_url":"https://example.org"}}}`, string(shared))
	secret, err := os.ReadFile(private)
	require.NoError(t, err)
	require.JSONEq(t, `{"options":{"debug":true,"tui":{"compact_mode":true}},"same":3,"nullable":false,"empty":"filled","providers":{"openai":{"api_key":"private-replacement"}}}`, string(secret))
	require.NoError(t, store.SetConfigField(ScopeWorkspace, "same", 4))
	require.NoError(t, store.RemoveConfigField(ScopeGlobal, "same"))
	require.False(t, store.HasConfigField(ScopeGlobal, "same"))
	require.True(t, store.HasConfigField(ScopeWorkspace, "same"))
	require.Error(t, store.SetConfigField(ScopeEphemeral, "same", 5))
}

func TestScopedEditsRejectUnsafeTargets(t *testing.T) {
	t.Parallel()
	store := newUpsertStore(t, "provider")
	primary, private := store.globalDataPath, privateConfigPath(store.globalDataPath)
	require.NoError(t, store.RemoveConfigField(ScopeGlobal, "absent"))
	require.NoFileExists(t, primary)
	require.NoFileExists(t, private)
	require.NoError(t, store.SetConfigField(ScopeGlobal, "one", "original"))
	require.NoFileExists(t, private)
	before, err := os.ReadFile(primary)
	require.NoError(t, err)
	for _, bad := range []string{"{", "null", "[]", ""} {
		require.NoError(t, os.WriteFile(private, []byte(bad), 0o600))
		require.Error(t, store.SetConfigField(ScopeGlobal, "secret", "private-value"))
		require.Error(t, store.RemoveConfigField(ScopeGlobal, "one"))
	}
	require.NoError(t, os.WriteFile(private, []byte(`{"two":false}`), 0o600))
	for _, edits := range []map[string]any{
		{"one": "modified", "two": func() {}},
		{"one": "modified", "providers.test.oauth.access_token": "private-value"},
		{"one": "modified", "mcp.server": map[string]any{"oauth_token": "private-value"}},
	} {
		err := store.SetConfigFields(ScopeGlobal, edits)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-value")
	}
	after, err := os.ReadFile(primary)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoError(t, os.Remove(private))
	if err := os.Link(primary, private); err != nil {
		t.Skip(err)
	}
	require.ErrorContains(t, store.SetConfigField(ScopeGlobal, "one", "modified"), "same file")
}

func TestProviderModelTargetsOnlyPrivateArray(t *testing.T) {
	t.Parallel()
	id := `a.b*?\z`
	store := newUpsertStore(t, id)
	private := privateConfigPath(store.globalDataPath)
	require.NoError(t, os.WriteFile(private, []byte(`{"providers":{"a.b*?\\z":{"models":[{"id":"existing"}]}}}`), 0o600))
	require.NoError(t, store.UpsertProviderModel(ScopeGlobal, id, ProviderModel{Model: catwalk.Model{ID: "existing", Name: "new"}}))
	require.NoFileExists(t, store.globalDataPath)
	got := readProviderModels(t, private, id)
	require.Len(t, got, 1)
	require.Equal(t, "new", got[0].Name)
}

func TestProviderFieldPathsUseLiteralIDs(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"123", ":team", "a|b", "a@b#c", `a.b*?\z`} {
		store := newUpsertStore(t, id)
		key := "providers." + EscapePathKey(id) + ".api_key"
		require.NoError(t, store.SetConfigField(ScopeGlobal, key, "test"))
		require.True(t, store.HasConfigField(ScopeGlobal, key), id)
		raw, err := os.ReadFile(store.globalDataPath)
		require.NoError(t, err)
		providers := gjson.GetBytes(raw, "providers").Map()
		require.Equal(t, "test", providers[id].Get("api_key").String(), id)
		require.NoError(t, store.RemoveConfigField(ScopeGlobal, key))
		require.False(t, store.HasConfigField(ScopeGlobal, key), id)
	}
}

func TestScopedEditsRejectAmbiguousFields(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, data, key string
	}{
		{"leaf", `{"options":{"debug":false,"DEBUG":true}}`, "options.debug"},
		{"parent", `{"OPTIONS":{"debug":false},"options":{"debug":true}}`, "options.debug"},
		{"repeated", `{"options":{"debug":true,"debug":false}}`, "options.debug"},
		{"provider", `{"providers":{"a.b":{"base_url":"one","BASE_URL":"two"}}}`, `providers.a\.b.base_url`},
		{"embedded field", `{"providers":{"a":{"models":[{"id":"one","ID":"two"}]}}}`, "providers.a.models.0.id"},
		{"empty map key", `{"mcp":{"":{},"":{}}}`, "mcp..url"},
		{"dynamic leaf", `{"providers":{"a":{"extra_body":{"options":{"mode":1,"mode":2}}}}}`, "providers.a.extra_body.options.mode"},
		{"dynamic parent", `{"providers":{"a":{"extra_body":{"a":{"b":{},"b":{}}}}}}`, "providers.a.extra_body.a.b.mode"},
		{"dynamic array", `{"providers":{"a":{"extra_body":{"items":[{"a.b":1,"a\u002eb":2}]}}}}`, `providers.a.extra_body.items.0.a\.b`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newUpsertStore(t, "provider")
			private := privateConfigPath(store.globalDataPath)
			require.NoError(t, os.WriteFile(private, []byte(tc.data), 0o600))
			for _, err := range []error{
				store.SetConfigField(ScopeGlobal, tc.key, false),
				store.SetConfigFields(ScopeGlobal, map[string]any{"another": true, tc.key: false}),
				store.RemoveConfigField(ScopeGlobal, tc.key),
			} {
				require.ErrorContains(t, err, "ambiguous")
				require.ErrorContains(t, err, tc.key)
				require.ErrorContains(t, err, private)
			}
			got, err := os.ReadFile(private)
			require.NoError(t, err)
			require.Equal(t, tc.data, string(got))
			require.NoFileExists(t, store.globalDataPath)
		})
	}
}

func TestScopedEditsPreserveDynamicKeyCase(t *testing.T) {
	t.Parallel()
	store := newUpsertStore(t, "gateway")
	const original = `{"providers":{"gateway":{"extra_body":{"options":{"mode":1,"Mode":2}}}}}`
	require.NoError(t, os.WriteFile(store.globalDataPath, []byte(original), 0o600))
	require.NoError(t, store.SetConfigField(ScopeGlobal, "providers.gateway.extra_body.options.mode", 3))
	got, err := os.ReadFile(store.globalDataPath)
	require.NoError(t, err)
	require.JSONEq(t, `{"providers":{"gateway":{"extra_body":{"options":{"mode":3,"Mode":2}}}}}`, string(got))
}

func TestScopedEditsRejectDuplicateProviderIDs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id, entries string
	}{
		{"acme", `"acme":{"api_key":"one"},"acme":{"api_key":"two"}`},
		{`a.b*?\z`, `"a.b*?\\z":{"api_key":"one"},"a\u002eb*?\\z":{"api_key":"two"}`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			store := newUpsertStore(t, tc.id)
			primary, private := store.globalDataPath, privateConfigPath(store.globalDataPath)
			shared := fmt.Sprintf(`{"providers":{%q:{"api_key":"shared"}}}`, tc.id)
			ambiguous := `{"providers":{` + tc.entries + `}}`
			require.NoError(t, os.WriteFile(primary, []byte(shared), 0o600))
			require.NoError(t, os.WriteFile(private, []byte(ambiguous), 0o600))
			key := "providers." + EscapePathKey(tc.id) + ".api_key"
			for _, err := range []error{
				store.SetProviderAPIKey(ScopeGlobal, tc.id, "replacement"),
				store.RemoveConfigField(ScopeGlobal, key),
			} {
				require.ErrorContains(t, err, "ambiguous")
				require.ErrorContains(t, err, key)
				require.ErrorContains(t, err, private)
			}
			for path, want := range map[string]string{primary: shared, private: ambiguous} {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
		})
	}
}

func TestScopedWriteUsesPrivateFieldSpelling(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	private := GlobalPrivateConfig()
	original := `{"PROVIDERS":{"copilot":{"API_KEY":"original"},"Copilot":{"api_key":"other"}},"OPTIONS":{"Tui":{"Compact_MODE":false}}}`
	require.NoError(t, os.WriteFile(private, []byte(original), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	const key = "providers.copilot.api_key"
	require.True(t, store.HasConfigField(ScopeGlobal, key))
	require.False(t, store.HasConfigField(ScopeGlobal, "providers.COPILOT.api_key"))
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", "replacement"))
	require.NoError(t, store.SetCompactMode(ScopeGlobal, true))
	pc, ok := store.Config().Providers.Get("copilot")
	require.True(t, ok)
	require.Equal(t, "replacement", pc.APIKey)
	got, err := os.ReadFile(private)
	require.NoError(t, err)
	require.JSONEq(t, `{"PROVIDERS":{"copilot":{"API_KEY":"replacement"},"Copilot":{"api_key":"other"}},"OPTIONS":{"Tui":{"Compact_MODE":true}}}`, string(got))
	require.NoError(t, store.RemoveConfigField(ScopeGlobal, key))
	require.False(t, store.HasConfigField(ScopeGlobal, key))
	require.True(t, store.HasConfigField(ScopeGlobal, "providers.Copilot.api_key"))
	require.NoFileExists(t, GlobalConfig())
}

func TestAPIKeyUpdateRoutesBothFieldsBeforeSignaling(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	private := GlobalPrivateConfig()
	require.NoError(t, os.WriteFile(private, []byte(`{"providers":{"copilot":{"API_KEY":"original"}}}`), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	update := APIKeyUpdate{Key: "replacement", BaseURL: new("https://relay.example.test")}
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", update))
	require.Equal(t, uint64(1), store.AuthGeneration("copilot"))
	pc, ok := store.Config().Providers.Get("copilot")
	require.True(t, ok)
	require.Equal(t, *update.BaseURL, pc.BaseURL)
	require.Equal(t, update.Key, pc.APIKey)
	shared, err := os.ReadFile(GlobalConfig())
	require.NoError(t, err)
	require.JSONEq(t, `{"providers":{"copilot":{"base_url":"https://relay.example.test"}}}`, string(shared))
	update.BaseURL = new("")
	update.Key = "next"
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", update))
	require.False(t, store.HasConfigField(ScopeGlobal, "providers.copilot.base_url"))
	require.Equal(t, uint64(2), store.AuthGeneration("copilot"))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(`{`), 0o600))
	update.Key = "not-loaded"
	require.Error(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", update))
	require.Equal(t, uint64(2), store.AuthGeneration("copilot"))
}

func TestIdenticalWriteAfterFailedReload(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	path := filepath.Join(project, "angela.json")
	require.NoError(t, os.WriteFile(path, []byte(`{`), 0o600))
	require.ErrorContains(t, store.SetConfigField(ScopeGlobal, "options.debug", true), "could not reload")
	require.False(t, store.Config().Options.Debug)
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	require.NoError(t, store.SetConfigField(ScopeGlobal, "options.debug", true))
	require.True(t, store.Config().Options.Debug)
	require.False(t, store.ConfigStaleness().Dirty)
}

func TestScopedWriteReconcilesPartialSuccess(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	private := GlobalPrivateConfig()
	require.NoError(t, os.WriteFile(private, []byte(`{"marker":"old"}`), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	err = store.editScope(ScopeGlobal, func(files scopeEdits) error {
		if err := files.set(map[string]any{"options.debug": true, "marker": "private-value"}); err != nil {
			return err
		}
		// NOTE: Simulate a destination becoming unwritable after validation.
		files[1].path = filepath.Join(t.TempDir(), "missing", ".angela.json")
		return nil
	})
	require.ErrorContains(t, err, "not attempted")
	require.ErrorContains(t, err, GlobalConfig())
	require.NotContains(t, err.Error(), "private-value")
	require.True(t, store.Config().Options.Debug)
	require.False(t, store.ConfigStaleness().Dirty)
	require.ErrorContains(t, store.SetConfigField(ScopeGlobal, "options.subagent_depth", -1), "could not reload")
	require.True(t, store.ConfigStaleness().Dirty)
}

func TestConcurrentGlobalWriters(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "angela.json")
	private := privateConfigPath(path)
	require.NoError(t, os.WriteFile(private, []byte(`{"private":0}`), 0o600))
	const writers = 8
	errs := make(chan error, writers)
	for i := range writers {
		go func() {
			store := &ConfigStore{globalDataPath: path}
			errs <- store.SetConfigFields(ScopeGlobal, map[string]any{fmt.Sprintf("shared%d", i): i, "private": i + 1})
		}()
	}
	for range writers {
		require.NoError(t, <-errs)
	}
	shared, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Len(t, gjson.ParseBytes(shared).Map(), writers)
	require.NotContains(t, string(shared), "private")
}
