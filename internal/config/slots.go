package config

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/invopop/jsonschema"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (SlotDefinition) JSONSchemaExtend(schema *jsonschema.Schema) {
	schema.OneOf = []*jsonschema.Schema{
		{
			Required: []string{"alias"},
			Not: &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
				{Required: []string{"provider"}},
				{Required: []string{"model"}},
			}},
		},
		{Required: []string{"provider", "model"}, Not: &jsonschema.Schema{Required: []string{"alias"}}},
	}
}

func (s SlotDefinition) MarshalJSON() ([]byte, error) {
	type plain SlotDefinition
	if s.Variant != nil && len(*s.Variant) == 0 {
		// NOTE: Slots spell a reset as [] rather than VariantStack's empty string.
		return json.Marshal(struct {
			plain
			Variant []string `json:"variant"`
		}{plain(s), []string{}})
	}
	return json.Marshal(plain(s))
}

var errInvalidSlotAlias = errors.New("invalid slot alias")

// NOTE: A slot changes as a unit when switching between a model and an alias.
func mergeSlotLayers(layers [][]byte) (map[SlotName]SlotDefinition, error) {
	var slots map[SlotName]SlotDefinition
	for i, layer := range layers {
		section := gjson.GetBytes(layer, "slots")
		if !section.Exists() {
			continue
		}
		if !section.IsObject() {
			return nil, fmt.Errorf("slots must be an object")
		}
		entries := section.Map()
		if slots == nil {
			slots = make(map[SlotName]SlotDefinition, len(entries))
		}
		for id, entry := range entries {
			name := SlotName(id)
			slot, err := mergeSlot(slots[name], entry)
			if err != nil {
				return nil, fmt.Errorf("slot %q: %w", name, err)
			}
			slots[name] = slot
		}
		var err error
		layers[i], err = sjson.DeleteBytes(layer, "slots")
		if err != nil {
			return nil, fmt.Errorf("failed to isolate slots: %w", err)
		}
	}
	return slots, nil
}

func (s *SlotDefinition) UnmarshalJSON(data []byte) error {
	fields := gjson.ParseBytes(data).Map()
	alias, ok := fields["alias"]
	if !ok {
		type plain SlotDefinition
		return json.Unmarshal(data, (*plain)(s))
	}
	if alias.Type != gjson.String || strings.TrimSpace(alias.Str) == "" {
		return fmt.Errorf("%w: expected a non-empty slot name", errInvalidSlotAlias)
	}
	for key := range fields {
		if key != "alias" && key != "variant" {
			return fmt.Errorf("%w: alias cannot be combined with %q", errInvalidSlotAlias, key)
		}
	}
	*s = SlotDefinition{Alias: SlotName(alias.Str)}
	variant, ok := fields["variant"]
	if !ok {
		return nil
	}
	// NOTE: JSON null would otherwise decode as an empty string and reset the stack.
	if variant.Type == gjson.Null {
		return fmt.Errorf("%w: variant cannot be null", errInvalidSlotAlias)
	}
	for _, name := range variant.Array() {
		if name.Type == gjson.Null {
			return fmt.Errorf("%w: variant names cannot be null", errInvalidSlotAlias)
		}
	}
	if err := json.Unmarshal([]byte(variant.Raw), &s.Variant); err != nil {
		return fmt.Errorf("%w: %w", errInvalidSlotAlias, err)
	}
	return nil
}

func mergeSlot(base SlotDefinition, entry gjson.Result) (SlotDefinition, error) {
	if base.Alias != "" && !entry.Get("alias").Exists() {
		if entry.IsObject() && len(entry.Map()) == 0 {
			return base, nil
		}
		if !entry.Get("provider").Exists() || !entry.Get("model").Exists() {
			return SlotDefinition{}, fmt.Errorf("%w: repeat alias to set variant; replacing an alias requires provider and model", errInvalidSlotAlias)
		}
		base = SlotDefinition{}
	}
	if err := json.Unmarshal([]byte(entry.Raw), &base); err != nil {
		return SlotDefinition{}, err
	}
	return base, nil
}

func (c *Config) validateSlotAliases() error {
	for name, slot := range c.Slots {
		if slot.Alias == "" || name == SlotInherited {
			continue
		}
		if _, _, err := c.slotTarget(name); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) slotTarget(slot SlotName) (SlotName, *VariantStack, error) {
	name := slot
	var override *VariantStack
	// NOTE: A longer chain must revisit a slot. Reads never mutate a snapshot.
	for range len(c.Slots) + 1 {
		entry, ok := c.Slots[name]
		if !ok && name != slot && name != SlotMain && name != SlotChore {
			return "", nil, fmt.Errorf("slot %q: alias refers to unknown slot %q", slot, name)
		}
		if entry.Alias == "" {
			return name, override, nil
		}
		if entry.Alias == SlotInherited {
			return "", nil, fmt.Errorf("slot %q: alias cannot target reserved slot %q", name, SlotInherited)
		}
		if override == nil {
			override = entry.Variant
		}
		name = entry.Alias
	}
	return "", nil, fmt.Errorf("slot %q: alias cycle involving %q", slot, name)
}

func (c *Config) ModelForSlot(slot SlotName) (SelectedModel, bool) {
	target, override, err := c.slotTarget(slot)
	if err != nil {
		return SelectedModel{}, false
	}
	definition, ok := c.Slots[target]
	if !ok {
		return SelectedModel{}, false
	}
	return definition.selectedModel(override), true
}

func (s SlotDefinition) selectedModel(override *VariantStack) SelectedModel {
	model := SelectedModel{Provider: s.Provider, Model: s.Model}
	if variants := cmp.Or(override, s.Variant); variants != nil {
		model.Variant = append(VariantStack{}, (*variants)...)
	}
	return model
}

func slotForModel(model SelectedModel) SlotDefinition {
	slot := SlotDefinition{Provider: model.Provider, Model: model.Model}
	if len(model.Variant) != 0 {
		slot.Variant = cloneVariantPick(&model.Variant)
	}
	return slot
}
