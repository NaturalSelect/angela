package config

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/env"
)

func TestModelCostRoundTrip(t *testing.T) {
	t.Parallel()

	catalog := catwalk.Model{ID: "m", CostPer1MIn: 2, CostPer1MOut: 10, CostPer1MInCached: 2.5, CostPer1MOutCached: 0.2}
	for _, tc := range []struct {
		cost string
		want catwalk.Model
	}{
		{"", catalog},
		{`"auto"`, catalog},
		{`"free"`, catwalk.Model{ID: "m"}},
		{`{}`, catwalk.Model{ID: "m"}},
		{`{"input":0,"output":4}`, catwalk.Model{ID: "m", CostPer1MOut: 4}},
		{`{"input":1,"output":3,"cache_write":1.25,"cache_read":0.1}`, catwalk.Model{
			ID: "m", CostPer1MIn: 1, CostPer1MOut: 3, CostPer1MInCached: 1.25, CostPer1MOutCached: 0.1,
		}},
	} {
		input := `{"id":"m"}`
		if tc.cost != "" {
			input = `{"id":"m","cost":` + tc.cost + `}`
		}
		var model ProviderModel
		require.NoError(t, json.Unmarshal([]byte(input), &model))
		wrapped := wrapCatwalkModels([]catwalk.Model{catalog}, []ProviderModel{model})
		require.Equal(t, tc.want, wrapped[0].Model, input)

		out, err := json.Marshal(wrapped[0].clone())
		require.NoError(t, err)
		require.NotContains(t, string(out), "cost_per_1m_")
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(out, &fields))
		if tc.cost == "" {
			require.NotContains(t, fields, "cost")
		} else {
			require.JSONEq(t, tc.cost, string(fields["cost"]))
		}
	}
}

func TestModelCostRejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	for _, cost := range []string{`null`, `false`, `3`, `[]`, `""`, `"cheap"`, `{"unknown":1}`, `{"input":"1"}`, `{"cache_read":null}`, `{"output":-0.1}`} {
		_, err := loadFromBytes([][]byte{[]byte(`{"providers":{"acme":{"models":[{"id":"m","cost":` + cost + `}]}}}`)})
		require.ErrorContains(t, err, "cost", cost)
	}
	for _, old := range []string{"cost_per_1m_in", "cost_per_1m_out", "cost_per_1m_in_cached", "cost_per_1m_out_cached"} {
		var model ProviderModel
		err := json.Unmarshal([]byte(`{"id":"m","`+old+`":0}`), &model)
		require.ErrorContains(t, err, `model "m": replace cost_per_1m_`, old)
	}
}

func TestModelCostCatalogLookup(t *testing.T) {
	t.Parallel()

	cfg, err := loadFromBytes([][]byte{[]byte(`{"providers":{
		"native":{"models":[{"id":"same","name":"Mine"},{"id":"free","cost":"free"},{"id":"manual","cost":{"input":3}}]},
		"gateway":{"base_url":"https://example.invalid","models":[
			{"id":"same"},{"id":"free","cost":"auto"},{"id":"manual","cost":{"input":0}},{"id":"unknown"}
		]}
	}}`)})
	require.NoError(t, err)
	catalog := []catwalk.Provider{
		{ID: "other", Models: []catwalk.Model{{ID: "same", CostPer1MIn: 5}}},
		{ID: "native", APIEndpoint: "https://example.invalid", APIKey: "test", Models: []catwalk.Model{
			{ID: "same", CostPer1MIn: 2, ContextWindow: 8192},
			{ID: "free", CostPer1MOut: 8},
			{ID: "manual", CostPer1MIn: 7, CostPer1MOut: 10},
			{ID: "untouched", CostPer1MInCached: 1.5},
		}},
	}
	cfg.setDefaults(t.TempDir(), "")
	environment := env.NewFromMap(map[string]string{})
	require.NoError(t, cfg.configureProviders(t.Context(), testStore(cfg), environment, NewShellVariableResolver(environment), catalog))

	native, ok := cfg.Providers.Get("native")
	require.True(t, ok)
	require.Len(t, native.Models, 4)
	require.Equal(t, "Mine", native.Models[0].Name)
	require.Zero(t, native.Models[0].ContextWindow)
	require.Equal(t, 2.0, native.Models[0].CostPer1MIn)
	require.Zero(t, native.Models[1].CostPer1MOut)
	require.Equal(t, 3.0, native.Models[2].CostPer1MIn)
	require.Zero(t, native.Models[2].CostPer1MOut)
	require.Equal(t, 1.5, native.Models[3].CostPer1MInCached)

	gateway, ok := cfg.Providers.Get("gateway")
	require.True(t, ok)
	require.Len(t, gateway.Models, 4)
	require.Equal(t, 5.0, gateway.Models[0].CostPer1MIn)
	require.Equal(t, 8.0, gateway.Models[1].CostPer1MOut)
	require.Zero(t, gateway.Models[2].CostPer1MIn)
	require.Zero(t, gateway.Models[2].CostPer1MOut)
	require.Zero(t, gateway.Models[3].CostPer1MIn)
}

func TestModelCostWithCustomProviderDiscovery(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/model/info" {
			_, _ = io.WriteString(w, `{"data":[
				{"model_name":"free","model_info":{"input_cost_per_token":0.000002}},
				{"model_name":"manual","model_info":{"output_cost_per_token":0.000003}},
				{"model_name":"discovered","model_info":{"input_cost_per_token":0.000004}}
			]}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"discovered"},{"id":"gpt-4o"}]}`)
	}))
	defer server.Close()

	cfg, err := loadFromBytes([][]byte{[]byte(`{
		"options":{"disable_default_providers":true},
		"providers":{"gateway":{
			"type":"litellm","base_url":"` + server.URL + `/v1","discover_models":true,
			"models":[{"id":"free","cost":"free"},{"id":"manual","cost":{"input":5}}]
		}}
	}`)})
	require.NoError(t, err)
	cfg.setDefaults(t.TempDir(), "")
	environment := env.NewFromMap(map[string]string{})
	require.NoError(t, cfg.configureProviders(t.Context(), testStore(cfg), environment, NewShellVariableResolver(environment), nil))
	require.Equal(t, 1, cfg.Providers.Len())
	gateway, ok := cfg.Providers.Get("gateway")
	require.True(t, ok)
	require.Len(t, gateway.Models, 4)
	require.Zero(t, gateway.Models[0].CostPer1MIn)
	require.Equal(t, 5.0, gateway.Models[1].CostPer1MIn)
	require.Zero(t, gateway.Models[1].CostPer1MOut)
	require.Equal(t, 4.0, gateway.Models[2].CostPer1MIn)
	require.Positive(t, gateway.Models[3].CostPer1MIn)
}
