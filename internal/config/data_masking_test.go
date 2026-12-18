package config

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDataMaskingReload(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	global := `{"options":{"data_masking":true},"providers":{"local":{"base_url":"http://localhost","data_masking":false,"models":[{"id":"test","data_masking":true}]}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	store, err := Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	model := SelectedModel{Provider: "local", Model: "test"}
	policy := store.DataMaskingPolicy()
	require.True(t, policy.EnabledFor(model))
	require.False(t, policy.EnabledFor(SelectedModel{Provider: "local", Model: "other"}))
	require.True(t, policy.EnabledFor(SelectedModel{Provider: "other", Model: "test"}))
	store.Overrides().DataMasking = new(false)
	store.SetDataMaskingMode(MaskingOn)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			store.DataMaskingPolicy().EnabledFor(model)
		}
	})
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.True(t, store.DataMaskingPolicy().EnabledFor(model))
	store.SetDataMaskingMode(MaskingInherit)
	require.False(t, store.DataMaskingPolicy().EnabledFor(model))
	wg.Wait()
}

func TestDataMaskingPolicyDuringReload(t *testing.T) {
	t.Parallel()
	store := NewTestStore(activeTestConfig())
	store.Overrides().DataMasking = new(true)
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	ready := make(chan DataMaskingPolicy, 1)
	go func() { ready <- store.DataMaskingPolicy() }()
	select {
	case policy := <-ready:
		require.True(t, policy.EnabledFor(SelectedModel{}))
	case <-time.After(time.Second):
		t.Fatal("policy read blocked on config reload")
	}
}

func TestDataMaskingPolicy(t *testing.T) {
	t.Parallel()
	cfg := activeTestConfig()
	main, _ := cfg.ModelForSlot(SlotMain)
	other, _ := cfg.ModelForSlot(SlotChore)
	store := &ConfigStore{config: cfg}
	require.False(t, store.DataMaskingPolicy().EnabledFor(main))
	cfg.Options.DataMasking = new(true)
	provider, _ := cfg.Providers.Get(main.Provider)
	provider.DataMasking = new(false)
	provider.Models[0].DataMasking = new(true)
	cfg.Providers.Set(main.Provider, provider)
	missing := SelectedModel{Provider: main.Provider, Model: "unknown"}
	policy := store.DataMaskingPolicy()
	require.True(t, policy.EnabledFor(main))
	require.False(t, policy.EnabledFor(missing))
	require.True(t, policy.EnabledFor(other))
	store.overrides.DataMasking = new(true)
	require.True(t, store.DataMaskingPolicy().EnabledFor(missing))
	store.overrides.DataMasking = new(false)
	require.False(t, store.DataMaskingPolicy().EnabledFor(main))
	store.SetDataMaskingMode(MaskingOn)
	frozen := store.DataMaskingPolicy()
	store.setConfig(activeTestConfig())
	require.True(t, store.DataMaskingPolicy().EnabledFor(missing))
	store.SetDataMaskingMode(MaskingOff)
	require.Equal(t, MaskingOff, store.DataMaskingPolicy().Mode)
	require.False(t, store.DataMaskingPolicy().EnabledFor(main))
	require.True(t, frozen.EnabledFor(main))
	store.SetDataMaskingMode(MaskingInherit)
	require.Equal(t, MaskingInherit, store.DataMaskingPolicy().Mode)
	require.False(t, store.DataMaskingPolicy().EnabledFor(main))
}
