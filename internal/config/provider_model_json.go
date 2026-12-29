package config

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/invopop/jsonschema"
)

// NOTE: Method-free copy of ProviderModel, so encoding it cannot recurse into MarshalJSON.
type providerModelBody ProviderModel

// NOTE: The depth-0 default_* fields shadow the embedded catalog keys, so they never reach the wire and flag old configs on read.
type providerModelWire struct {
	providerModelBody

	MaxTokens       int64  `json:"max_tokens"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	OldMaxTokens       *int64          `json:"default_max_tokens,omitempty"`
	OldReasoningEffort *string         `json:"default_reasoning_effort,omitempty"`
	OldAudio           json.RawMessage `json:"supports_audio,omitempty"`
	OldVideo           json.RawMessage `json:"supports_video,omitempty"`
	OldInput           json.RawMessage `json:"cost_per_1m_in,omitempty"`
	OldOutput          json.RawMessage `json:"cost_per_1m_out,omitempty"`
	OldCacheWrite      json.RawMessage `json:"cost_per_1m_in_cached,omitempty"`
	OldCacheRead       json.RawMessage `json:"cost_per_1m_out_cached,omitempty"`
}

func (m ProviderModel) MarshalJSON() ([]byte, error) {
	return json.Marshal(providerModelWire{
		providerModelBody: providerModelBody(m),
		MaxTokens:         m.DefaultMaxTokens,
		ReasoningEffort:   m.DefaultReasoningEffort,
	})
}

func (m *ProviderModel) UnmarshalJSON(data []byte) error {
	wire := providerModelWire{
		providerModelBody: providerModelBody(*m),
		MaxTokens:         m.DefaultMaxTokens,
		ReasoningEffort:   m.DefaultReasoningEffort,
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.OldMaxTokens != nil {
		return fmt.Errorf("model %q: default_max_tokens was renamed to max_tokens", wire.ID)
	}
	if wire.OldReasoningEffort != nil {
		return fmt.Errorf("model %q: default_reasoning_effort was renamed to reasoning_effort", wire.ID)
	}
	if wire.OldAudio != nil || wire.OldVideo != nil {
		return fmt.Errorf("model %q: replace supports_audio and supports_video with supports_attachments listing all enabled types", wire.ID)
	}
	if wire.OldInput != nil || wire.OldOutput != nil || wire.OldCacheWrite != nil || wire.OldCacheRead != nil {
		return fmt.Errorf("model %q: replace cost_per_1m_* fields with cost containing input, output, cache_write and cache_read, or omit cost for automatic pricing", wire.ID)
	}

	*m = ProviderModel(wire.providerModelBody)
	m.resolveCost(m.Model)
	m.resolveImageSupport(m.SupportsImages)
	m.DefaultMaxTokens = wire.MaxTokens
	m.DefaultReasoningEffort = wire.ReasoningEffort
	return nil
}

func (types AttachmentTypes) MarshalJSON() ([]byte, error) {
	if len(types) == 0 {
		return json.Marshal(false)
	}
	if len(types) == 1 && types[0] == attachmentImage {
		return json.Marshal(true)
	}
	return json.Marshal([]string(types))
}

func (types *AttachmentTypes) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		*types = AttachmentTypes{attachmentImage}
	case "false":
		*types = AttachmentTypes{}
	default:
		var names []string
		if err := json.Unmarshal(data, &names); err != nil || names == nil {
			return fmt.Errorf("supports_attachments must be a boolean or an array of image, video, audio or pdf")
		}
		for i, name := range names {
			if name != attachmentImage && name != attachmentVideo && name != attachmentAudio && name != attachmentPDF {
				return fmt.Errorf("supports_attachments: unknown type %q, expected image, video, audio or pdf", name)
			}
			if slices.Contains(names[:i], name) {
				return fmt.Errorf("supports_attachments: duplicate type %q", name)
			}
		}
		*types = names
	}
	return nil
}

func (AttachmentTypes) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Description: "Omit for model defaults. Use true for images only, false for none, or list the exact input types. PDF and recording support depends on the provider adapter.",
		OneOf: []*jsonschema.Schema{
			{Type: "boolean"},
			{
				Type:        "array",
				UniqueItems: true,
				Items:       &jsonschema.Schema{Type: "string", Enum: []any{attachmentImage, attachmentVideo, attachmentAudio, attachmentPDF}},
			},
		},
	}
}

var providerModelSchemaRenames = map[string]string{
	"default_max_tokens":       "max_tokens",
	"default_reasoning_effort": "reasoning_effort",
}

func (ProviderModel) JSONSchemaExtend(schema *jsonschema.Schema) {
	if schema.Properties != nil {
		renamed := jsonschema.NewProperties()
		for pair := schema.Properties.Oldest(); pair != nil; pair = pair.Next() {
			if !strings.HasPrefix(pair.Key, "cost_per_1m_") {
				renamed.Set(cmp.Or(providerModelSchemaRenames[pair.Key], pair.Key), pair.Value)
			}
		}
		schema.Properties = renamed
	}
	// NOTE: Catalog prices and image support are not required in config.
	schema.Required = slices.DeleteFunc(schema.Required, func(name string) bool {
		return name == "supports_attachments" || strings.HasPrefix(name, "cost_per_1m_")
	})
	for i, name := range schema.Required {
		if wireName, ok := providerModelSchemaRenames[name]; ok {
			schema.Required[i] = wireName
		}
	}
}
