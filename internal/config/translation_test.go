package config

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTranslationPolicyDefaults(t *testing.T) {
	t.Parallel()
	for _, cfg := range []*Config{nil, {}, {Options: &Options{}}, {Options: &Options{Translation: &TranslationOptions{}}}} {
		store := NewTestStore(cfg)
		require.Equal(t, TranslationPolicy{WorkingLanguage: "English"}, store.TranslationPolicy())
		require.ErrorContains(t, store.SetTranslationEnabled(true), "options.translation.communication_language")
		require.Nil(t, store.Overrides().TranslationEnabled)
		require.False(t, store.TranslationPolicy().Enabled)
	}
}

func TestTranslationLanguages(t *testing.T) {
	t.Parallel()
	store := NewTestStore(&Config{Options: &Options{Translation: &TranslationOptions{
		WorkingLanguage: "  ", CommunicationLanguage: "French",
	}}})
	require.NoError(t, store.SetTranslationEnabled(true))
	require.Equal(t, TranslationPolicy{Enabled: true, WorkingLanguage: "English", CommunicationLanguage: "French"}, store.TranslationPolicy())

	for _, tc := range []struct {
		working, communication, invalid string
	}{
		{"French", "   ", "communication_language"},
		{"English", "", "communication_language"},
		{"English\nFrench", "zh-CN", "working_language"},
		{"English", "zh\x00CN", "communication_language"},
	} {
		opts := &TranslationOptions{WorkingLanguage: tc.working, CommunicationLanguage: tc.communication}
		cfg := &Config{Options: &Options{Translation: opts}}
		require.NoError(t, cfg.ValidateOptions(), "disabled translation requires no language pair")
		require.ErrorContains(t, NewTestStore(cfg).SetTranslationEnabled(true), "options.translation."+tc.invalid)
		opts.Enabled = true
		policy, err := cfg.ResolveTranslationPolicy(nil)
		require.ErrorContains(t, err, "options.translation."+tc.invalid)
		require.False(t, policy.Enabled)
	}
}

func TestTranslationIncompleteConfigWarns(t *testing.T) {
	warnings := captureWarnings(t)
	cfg := &Config{Options: &Options{Translation: &TranslationOptions{Enabled: true}}}
	require.NoError(t, cfg.ValidateOptions())
	require.Contains(t, warnings.String(), "options.translation.communication_language")
	require.False(t, NewTestStore(cfg).TranslationPolicy().Enabled)
}

func TestTranslationPolicyOverride(t *testing.T) {
	t.Parallel()
	cfg, err := loadFromBytes([][]byte{
		[]byte(`{"options":{"translation":{"working_language":" Portuguese ","communication_language":"French"}}}`),
		[]byte(`{"options":{"translation":{"enabled":true,"communication_language":" 简体中文 "}}}`),
	})
	require.NoError(t, err)
	require.NoError(t, cfg.ValidateOptions())
	store := NewTestStore(cfg)
	before := store.TranslationPolicy()
	require.Equal(t, TranslationPolicy{Enabled: true, WorkingLanguage: "Portuguese", CommunicationLanguage: "简体中文"}, before)
	require.NoError(t, store.SetTranslationEnabled(false))
	require.False(t, store.TranslationPolicy().Enabled)
	require.Equal(t, before, NewTestStore(cfg).TranslationPolicy(), "overrides are local to the store")
	require.True(t, cfg.Options.Translation.Enabled)
	require.NoError(t, store.SetTranslationEnabled(true))
	require.Equal(t, before, store.TranslationPolicy())
}

func TestTranslationDisabledInProjectOverridesGlobal(t *testing.T) {
	t.Parallel()
	cfg, err := loadFromBytes([][]byte{
		[]byte(`{"options":{"translation":{"enabled":true,"communication_language":"Chinese"}}}`),
		[]byte(`{"options":{"translation":{"enabled":false}}}`),
	})
	require.NoError(t, err)
	policy := NewTestStore(cfg).TranslationPolicy()
	require.False(t, policy.Enabled)
	require.Equal(t, "Chinese", policy.CommunicationLanguage)
}

func TestTranslationPolicyReload(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	write := func(language string) {
		t.Helper()
		data := `{
			"options":{"translation":{"working_language":"English","communication_language":"` + language + `"}},
			"providers":{"local":{"base_url":"http://localhost","models":[{"id":"test"}]}}
		}`
		require.NoError(t, os.WriteFile(GlobalConfig(), []byte(data), 0o600))
	}
	write("French")
	store, err := Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	require.NoError(t, store.SetTranslationEnabled(true))
	before := store.TranslationPolicy()
	write("Japanese")
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	after := store.TranslationPolicy()
	require.True(t, after.Enabled)
	require.Equal(t, "Japanese", after.CommunicationLanguage)
	require.Equal(t, "French", before.CommunicationLanguage)
	require.False(t, store.Config().Options.Translation.Enabled)

	write("")
	require.ErrorContains(t, store.ReloadFromDisk(t.Context()), "options.translation.communication_language")
	require.Equal(t, after, store.TranslationPolicy())
	require.NoError(t, store.SetTranslationEnabled(false))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.False(t, store.TranslationPolicy().Enabled)
}

func TestTranslationPolicyConcurrentAccess(t *testing.T) {
	t.Parallel()
	store := NewTestStore(&Config{Options: &Options{Translation: &TranslationOptions{
		WorkingLanguage: "English", CommunicationLanguage: "German",
	}}})
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			store.TranslationPolicy()
		}
	})
	for i := range 100 {
		require.NoError(t, store.SetTranslationEnabled(i%2 == 0))
	}
	wg.Wait()

	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	ready := make(chan TranslationPolicy, 1)
	go func() { ready <- store.TranslationPolicy() }()
	select {
	case policy := <-ready:
		require.False(t, policy.Enabled)
	case <-time.After(time.Second):
		t.Fatal("policy read blocked on reload I/O")
	}
}
