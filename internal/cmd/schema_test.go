package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/invopop/jsonschema"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/discover"
)

// TestSetProviderTypeEnum_PopulatesFromRegistry pins the schema generator's
// live source of truth: the "type" enum must list exactly the catwalk
// provider types plus any locally-registered discovery enrichers, in that
// order, rather than a hand-maintained list that can drift.
func TestSetProviderTypeEnum_PopulatesFromRegistry(t *testing.T) {
	t.Parallel()

	reflector := new(jsonschema.Reflector)
	schema := reflector.Reflect(&config.Config{})
	setProviderTypeEnum(schema)

	def, ok := schema.Definitions["ProviderConfig"]
	require.True(t, ok)
	typeProp, ok := def.Properties.Get("type")
	require.True(t, ok)

	var want []string
	for _, pt := range catwalk.KnownProviderTypes() {
		want = append(want, string(pt))
	}
	want = append(want, discover.RegisteredProviderTypes()...)
	want = append(want, string(config.ProviderTypeTypeSafe))

	got := make([]string, len(typeProp.Enum))
	for i, v := range typeProp.Enum {
		got[i] = v.(string)
	}
	require.Equal(t, want, got)
}

// TestSetProviderTypeEnum_MissingProviderConfigDefIsNoop covers a schema
// that never reflected a ProviderConfig definition: the function must
// return without touching anything rather than panic on a missing key.
func TestSetProviderTypeEnum_MissingProviderConfigDefIsNoop(t *testing.T) {
	t.Parallel()

	schema := &jsonschema.Schema{Definitions: jsonschema.Definitions{}}
	require.NotPanics(t, func() { setProviderTypeEnum(schema) })
}

// TestSetProviderTypeEnum_MissingTypePropertyIsNoop covers a
// ProviderConfig definition that lacks a "type" property.
func TestSetProviderTypeEnum_MissingTypePropertyIsNoop(t *testing.T) {
	t.Parallel()

	reflector := new(jsonschema.Reflector)
	schema := reflector.Reflect(&config.Config{})
	def, ok := schema.Definitions["ProviderConfig"]
	require.True(t, ok)
	def.Properties.Delete("type")

	require.NotPanics(t, func() { setProviderTypeEnum(schema) })
	_, stillMissing := def.Properties.Get("type")
	require.False(t, stillMissing)
}

func TestSchemaNoBrokenRefs(t *testing.T) {
	t.Parallel()

	reflector := new(jsonschema.Reflector)
	bts, err := json.Marshal(reflector.Reflect(&config.Config{}))
	require.NoError(t, err)

	var schema struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(bts, &schema))
	require.NotEmpty(t, schema.Defs, "schema should have definitions")

	for name := range schema.Defs {
		require.NotContains(t, name, "/", "schema $def key %q contains '/' which breaks JSON Pointer $ref resolution", name)
	}
}

func TestSchemaProvidersHasAdditionalProperties(t *testing.T) {
	t.Parallel()

	reflector := new(jsonschema.Reflector)
	bts, err := json.Marshal(reflector.Reflect(&config.Config{}))
	require.NoError(t, err)

	var schema struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(bts, &schema))

	var cfg struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(schema.Defs["Config"], &cfg))

	providersRaw, ok := cfg.Properties["providers"]
	require.True(t, ok, "Config should have a providers property")

	var providers struct {
		Type                 string          `json:"type"`
		AdditionalProperties json.RawMessage `json:"additionalProperties"`
	}
	require.NoError(t, json.Unmarshal(providersRaw, &providers))
	require.Equal(t, "object", providers.Type)
	require.True(t, strings.Contains(string(providers.AdditionalProperties), "ProviderConfig"),
		"providers should use additionalProperties with a ProviderConfig ref, got: %s", string(providers.AdditionalProperties))
}

// reflectSchemaDefs returns the $defs of a freshly reflected Config, so
// shape assertions read the types as they are now rather than whatever
// schema.json was last generated from.
func reflectSchemaDefs(t *testing.T) map[string]json.RawMessage {
	t.Helper()

	reflector := new(jsonschema.Reflector)
	bts, err := json.Marshal(reflector.Reflect(&config.Config{}))
	require.NoError(t, err)

	var schema struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(bts, &schema))
	return schema.Defs
}

// TestSchemaIncludesAgents pins what the committed schema.json was
// missing entirely: editors validating angela.json had no idea the
// agents section or agent_paths existed, so every key in them showed as
// an error.
func TestSchemaIncludesAgents(t *testing.T) {
	t.Parallel()

	defs := reflectSchemaDefs(t)
	require.Contains(t, defs, "Agent")

	var cfg struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(defs["Config"], &cfg))
	require.Contains(t, cfg.Properties, "agents")

	var options struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(defs["Options"], &options))
	require.Contains(t, options.Properties, "agent_paths")
}

func TestSchemaModelCost(t *testing.T) {
	t.Parallel()

	defs := new(jsonschema.Reflector).Reflect(&config.Config{}).Definitions
	model := defs["ProviderModel"]
	field, ok := model.Properties.Get("cost")
	require.True(t, ok)
	require.Equal(t, "#/$defs/ModelCost", field.Ref)
	require.NotContains(t, model.Required, "cost")
	for _, old := range []string{"cost_per_1m_in", "cost_per_1m_out", "cost_per_1m_in_cached", "cost_per_1m_out_cached"} {
		_, ok := model.Properties.Get(old)
		require.False(t, ok, old)
		require.NotContains(t, model.Required, old)
	}

	cost := defs["ModelCost"]
	require.Equal(t, "auto", cost.Default)
	require.Len(t, cost.OneOf, 3)
	require.Equal(t, "auto", cost.OneOf[1].Const)
	require.Equal(t, "free", cost.OneOf[2].Const)
	rates := cost.OneOf[0]
	require.Equal(t, "object", rates.Type)
	require.Equal(t, jsonschema.FalseSchema, rates.AdditionalProperties)
	require.Empty(t, rates.Required)
	for _, name := range []string{"input", "output", "cache_write", "cache_read"} {
		rate, ok := rates.Properties.Get(name)
		require.True(t, ok, name)
		require.Equal(t, "number", rate.Type)
		require.Equal(t, json.Number("0"), rate.Minimum)
	}
}

func TestSchemaRecordingOptions(t *testing.T) {
	t.Parallel()

	defs := new(jsonschema.Reflector).Reflect(&config.Config{}).Definitions
	model := defs["ProviderModel"]
	field, ok := model.Properties.Get("supports_attachments")
	require.True(t, ok)
	require.Equal(t, "#/$defs/AttachmentTypes", field.Ref)
	require.NotContains(t, model.Required, "supports_attachments")
	_, ok = defs["ProviderConfig"].Properties.Get("supports_attachments")
	require.False(t, ok)
	choices := defs["AttachmentTypes"].OneOf
	require.Len(t, choices, 2)
	require.Equal(t, "boolean", choices[0].Type)
	require.Equal(t, "array", choices[1].Type)
	require.True(t, choices[1].UniqueItems)
	require.ElementsMatch(t, []any{"image", "video", "audio", "pdf"}, choices[1].Items.Enum)
	for _, key := range []string{"supports_audio", "supports_video"} {
		_, ok := model.Properties.Get(key)
		require.False(t, ok, key)
	}
	limit, ok := defs["Options"].Properties.Get("max_recording_bytes")
	require.True(t, ok)
	require.Equal(t, "integer", limit.Type)
	require.Equal(t, json.Number("1"), limit.Minimum)
	require.Equal(t, json.Number("12582912"), limit.Default)
	require.NotContains(t, defs["Options"].Required, "max_recording_bytes")
}

func TestSchemaAgentModelSelection(t *testing.T) {
	t.Parallel()

	schema := new(jsonschema.Reflector).Reflect(&config.Config{})
	agent := schema.Definitions["Agent"]
	require.NotNil(t, agent)
	model, ok := agent.Properties.Get("model")
	require.True(t, ok)
	require.Equal(t, "#/$defs/ModelSelection", model.Ref)
	for _, key := range []string{"slot", "variant"} {
		_, ok := agent.Properties.Get(key)
		require.False(t, ok, "%s belongs under model", key)
	}

	selection := schema.Definitions["ModelSelection"]
	require.NotNil(t, selection)
	for _, key := range []string{"slot", "inherited", "variant"} {
		_, ok := selection.Properties.Get(key)
		require.True(t, ok, "missing model.%s", key)
	}
	require.Empty(t, selection.Required, "a variant alone is a valid selection")
	slot, _ := selection.Properties.Get("slot")
	require.Nil(t, slot.MinLength, "an empty slot is equivalent to an omitted slot")
	require.NotNil(t, selection.Not)
	require.ElementsMatch(t, []string{"slot", "inherited"}, selection.Not.Required)
	require.NotNil(t, selection.Not.Properties)
	conflictSlot, ok := selection.Not.Properties.Get("slot")
	require.True(t, ok)
	require.Equal(t, new(uint64(1)), conflictSlot.MinLength)
	conflictInherited, ok := selection.Not.Properties.Get("inherited")
	require.True(t, ok)
	require.Equal(t, true, conflictInherited.Const)
	for _, key := range []string{"provider", "model"} {
		_, ok := selection.Properties.Get(key)
		require.False(t, ok, "%s belongs in a slot definition", key)
		_, ok = schema.Definitions["SlotDefinition"].Properties.Get(key)
		require.True(t, ok)
	}
}

// TestSchemaAgentModeHasNoAll guards the enum against the removed mode
// reappearing: an editor still offering "all" would hand users a value
// the loader now rejects.
func TestSchemaAgentModeHasNoAll(t *testing.T) {
	t.Parallel()

	var agent struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(reflectSchemaDefs(t)["Agent"], &agent))
	require.ElementsMatch(t, []string{"primary", "subagent", "branch", "compact"}, agent.Properties["mode"].Enum)
	require.NotContains(t, agent.Properties["mode"].Enum, "all")
}

// TestSchemaAllowedSetsAcceptLiterals pins the tri-state unions. A plain
// array type would make an editor flag the perfectly valid
// `"allowed_tools": "inherited"`.
func TestSchemaAllowedSetsAcceptLiterals(t *testing.T) {
	t.Parallel()

	defs := reflectSchemaDefs(t)

	for _, tc := range []struct {
		def       string
		firstType string
	}{
		{"AllowedToolSet", "array"},
		{"AllowedMCPSet", "object"},
	} {
		t.Run(tc.def, func(t *testing.T) {
			t.Parallel()
			var union struct {
				OneOf []struct {
					Type  string `json:"type"`
					Const string `json:"const"`
				} `json:"oneOf"`
			}
			require.NoError(t, json.Unmarshal(defs[tc.def], &union))
			require.Len(t, union.OneOf, 3)

			var types, consts []string
			for _, alt := range union.OneOf {
				if alt.Type != "" {
					types = append(types, alt.Type)
				}
				if alt.Const != "" {
					consts = append(consts, alt.Const)
				}
			}
			require.Equal(t, []string{tc.firstType}, types)
			require.ElementsMatch(t, []string{"all", "inherited"}, consts)
		})
	}
}
