package agent

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

func TestModelBuildReloadsProviderDuringKeyExpansion(t *testing.T) {
	for _, kind := range []string{"chat", "decision"} {
		t.Run(kind, func(t *testing.T) {
			coord := newTrustedGateTestCoordinator(t, false)
			factory := coord.models()
			active := instantiate(t, coord, config.AgentCoder)
			old, ok := factory.snapshot.Providers.Get("mock")
			require.True(t, ok)
			dir := t.TempDir()
			started, resume := filepath.Join(dir, "started"), filepath.Join(dir, "resume")
			t.Setenv("TEST_STARTED", started)
			t.Setenv("TEST_RESUME", resume)
			t.Setenv("TEST_NEW_KEY", "new-key")
			old.APIKey = `$(printf x > "$TEST_STARTED"; while [ ! -f "$TEST_RESUME" ]; do sleep 0.01; done; printf old-key)`
			if kind == "decision" {
				old.Type = config.ProviderTypeTypeSafe
				setDecisionSlot(coord, old, "jev-latest")
			} else {
				factory.snapshot.Providers.Set(old.ID, old)
			}

			var requests []*http.Request
			stubProviderTransport(t, func(req *http.Request) *http.Response {
				requests = append(requests, req)
				if kind == "decision" {
					return providerJSON(`{"model":"jev-latest","usage":{"input_tokens":3,"output_tokens":1},"answers":{"verdict":{"type":"choice","choice":"allow","confidence":1,"probabilities":{"allow":1,"deny":0,"ask":0}}}}`)
				}
				return providerJSON(chatCompletion)
			})
			generate := func() error {
				if kind == "decision" {
					_, err := coord.Decide(t.Context(), allowDenyAskCall())
					return err
				}
				model, err := factory.buildModel(t.Context(), active, false)
				if err != nil {
					return err
				}
				_, err = model.Model.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
				return err
			}
			done := make(chan error, 1)
			go func() { done <- generate() }()
			defer func() {
				if done != nil {
					_ = os.WriteFile(resume, nil, 0o600)
					<-done
				}
			}()
			require.Eventually(t, func() bool {
				_, err := os.Stat(started)
				return err == nil
			}, 5*time.Second, time.Millisecond)
			const next = `{
				"options":{"disable_default_providers":true,"disable_provider_auto_update":true},
				"providers":{
					"mock":{"type":"openai","base_url":"https://new.invalid/v1","api_key":"$TEST_NEW_KEY",
						"models":[{"id":"mock-model"}],"extra_headers":{"X-Route":"chat"}},
					"judge":{"type":"typesafe","base_url":"https://new.invalid","api_key":"$TEST_NEW_KEY",
						"extra_headers":{"X-Route":"decision"}}
				},
				"slots":{"decision":{"provider":"judge","model":"jev-latest"}}
			}`
			require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(next), 0o600))
			require.NoError(t, coord.cfg.ReloadFromDisk(t.Context()))
			require.NoError(t, os.WriteFile(resume, nil, 0o600))
			err := <-done
			done = nil
			require.NoError(t, err)
			require.Len(t, requests, 1)
			require.Equal(t, "new.invalid", requests[0].URL.Host)
			require.Equal(t, kind, requests[0].Header.Get("X-Route"))
			require.Equal(t, "Bearer new-key", requests[0].Header.Get("Authorization"))

			t.Setenv("TEST_NEW_KEY", "rotated-key")
			require.NoError(t, generate())
			require.Len(t, requests, 2)
			require.Equal(t, "Bearer rotated-key", requests[1].Header.Get("Authorization"))
		})
	}
}

func TestBuildProvidersWithLiveLocalEndpoint(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	t.Setenv("TEST_LOCAL_ENDPOINT", "https://initial.example.test/v1")
	project := t.TempDir()
	const local = `{
		"providers":{
			"gateway":{"type":"openai", "base_url":"$TEST_LOCAL_ENDPOINT", "api_key":"fixture",
				"models":[{"id":"m"}], "use_responses":true, "continuation":"http"},
			"decider":{"type":"typesafe", "base_url":"$TEST_LOCAL_ENDPOINT", "api_key":"fixture"}
		},
		"slots":{"image":{"provider":"gateway", "model":"m"}}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := config.Load(project, t.TempDir(), false)
	require.NoError(t, err)
	coord := &coordinator{cfg: store}
	factory := coord.models()
	image := coord.newImageClient(nil)
	gateway, ok := store.Config().Providers.Get("gateway")
	require.True(t, ok)
	decider, ok := store.Config().Providers.Get("decider")
	require.True(t, ok)
	model := gateway.Models[0]
	first, err := factory.buildProvider(gateway, model, false, false)
	require.NoError(t, err)
	cached, err := factory.buildProvider(gateway, model, false, false)
	require.NoError(t, err)
	require.Same(t, first, cached)

	t.Setenv("TEST_LOCAL_ENDPOINT", "https://changed.example.test/v1")
	changed, err := factory.buildProvider(gateway, model, false, false)
	require.NoError(t, err)
	require.NotSame(t, first, changed)

	t.Setenv("TEST_LOCAL_ENDPOINT", "")
	_, err = factory.buildProvider(gateway, model, false, false)
	require.ErrorContains(t, err, "base_url")
	_, err = image(t.Context())
	require.ErrorContains(t, err, "base_url")
	_, err = factory.buildDecisionModel(t.Context(), config.SelectedModel{Provider: "decider", Model: "jev-latest"}, decider)
	require.ErrorContains(t, err, "base_url")
}
