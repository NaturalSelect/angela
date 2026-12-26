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
