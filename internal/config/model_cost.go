package config

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/catwalk/pkg/embedded"
	"github.com/invopop/jsonschema"
)

// NOTE: Keep the user's selection separate from resolved catalog prices.
type ModelCost struct {
	keyword string
	rates   map[string]float64
}

const (
	costAuto = "auto"
	costFree = "free"
)

var costFields = []string{"input", "output", "cache_write", "cache_read"}

func (c ModelCost) IsFree() bool {
	return c.keyword == costFree
}

func (c ModelCost) automatic() bool {
	return !c.IsFree() && c.rates == nil
}

func (c ModelCost) MarshalJSON() ([]byte, error) {
	if c.rates != nil {
		return json.Marshal(c.rates)
	}
	return json.Marshal(cmp.Or(c.keyword, costAuto))
}

func (c *ModelCost) UnmarshalJSON(data []byte) error {
	var keyword string
	if err := json.Unmarshal(data, &keyword); err == nil {
		if keyword != costAuto && keyword != costFree {
			return fmt.Errorf(`cost: expected "auto", "free" or a pricing object, got %s`, data)
		}
		*c = ModelCost{keyword: keyword}
		return nil
	}

	var fields map[string]*float64
	if err := json.Unmarshal(data, &fields); err != nil {
		return fmt.Errorf(`cost: expected "auto", "free" or a pricing object: %w`, err)
	}
	rates := make(map[string]float64, len(fields))
	for name, rate := range fields {
		if !slices.Contains(costFields, name) {
			return fmt.Errorf("cost: unknown rate %q, expected input, output, cache_write or cache_read", name)
		}
		if rate == nil || *rate < 0 {
			return fmt.Errorf("cost.%s must be a non-negative number", name)
		}
		rates[name] = *rate
	}
	*c = ModelCost{rates: rates}
	return nil
}

func (ModelCost) JSONSchema() *jsonschema.Schema {
	properties := jsonschema.NewProperties()
	for _, field := range costFields {
		properties.Set(field, &jsonschema.Schema{Type: "number", Minimum: "0"})
	}
	schema := unionSchema(&jsonschema.Schema{
		Type:                 "object",
		Properties:           properties,
		AdditionalProperties: jsonschema.FalseSchema,
	}, costAuto, costFree)
	schema.Default = costAuto
	schema.Description = "Use automatic pricing, count no cost, or set USD per million tokens. Omitted rates in an object are zero."
	return schema
}

func (m *ProviderModel) resolveCost(defaults catwalk.Model) {
	if m.Cost.automatic() {
		m.CostPer1MIn = defaults.CostPer1MIn
		m.CostPer1MOut = defaults.CostPer1MOut
		m.CostPer1MInCached = defaults.CostPer1MInCached
		m.CostPer1MOutCached = defaults.CostPer1MOutCached
		return
	}
	m.CostPer1MIn = m.Cost.rates["input"]
	m.CostPer1MOut = m.Cost.rates["output"]
	m.CostPer1MInCached = m.Cost.rates["cache_write"]
	m.CostPer1MOutCached = m.Cost.rates["cache_read"]
}

func hasPrices(m catwalk.Model) bool {
	return m.CostPer1MIn != 0 || m.CostPer1MOut != 0 || m.CostPer1MInCached != 0 || m.CostPer1MOutCached != 0
}

type modelPrices map[string]*catwalk.Model

// NOTE: Pricing remains available offline without enabling default providers.
var embeddedPrices = sync.OnceValue(func() modelPrices {
	return indexModelPrices(embedded.GetAll())
})

func modelPricesFor(catalog []catwalk.Provider) modelPrices {
	if len(catalog) == 0 {
		return embeddedPrices()
	}
	return indexModelPrices(catalog)
}

func indexModelPrices(catalog []catwalk.Provider) modelPrices {
	prices := make(modelPrices)
	for _, provider := range catalog {
		for i := range provider.Models {
			m := &provider.Models[i]
			if prices[m.ID] == nil && hasPrices(*m) {
				prices[m.ID] = m
			}
		}
	}
	return prices
}

func (prices modelPrices) apply(models []ProviderModel) {
	for i := range models {
		m := &models[i]
		if !m.Cost.automatic() || hasPrices(m.Model) {
			continue
		}
		if match := prices[m.ID]; match != nil {
			m.resolveCost(*match)
		}
	}
}
