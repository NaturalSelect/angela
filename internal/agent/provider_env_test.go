package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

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
