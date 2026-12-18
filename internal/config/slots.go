package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/invopop/jsonschema"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (SelectedModel) JSONSchemaExtend(schema *jsonschema.Schema) {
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

func (m SelectedModel) MarshalJSON() ([]byte, error) {
	type plain SelectedModel
	if m.Alias != "" && m.Variant != nil && len(m.Variant) == 0 {
		// NOTE: The workspace merge must not turn a reset into inheritance.
		return json.Marshal(struct {
			plain
			Variant []string `json:"variant"`
		}{plain(m), m.Variant})
	}
	return json.Marshal(plain(m))
}

var errInvalidSlotAlias = errors.New("invalid slot alias")

// NOTE: A slot changes as a unit when switching between a model and an alias.
func mergeSlotLayers(layers [][]byte) (map[SlotName]SelectedModel, error) {
	var slots map[SlotName]SelectedModel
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
			slots = make(map[SlotName]SelectedModel, len(entries))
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

func parseSlotAlias(fields map[string]gjson.Result) (SelectedModel, error) {
	alias := fields["alias"]
	if alias.Type != gjson.String || strings.TrimSpace(alias.Str) == "" {
		return SelectedModel{}, fmt.Errorf("%w: expected a non-empty slot name", errInvalidSlotAlias)
	}
	for key := range fields {
		if key != "alias" && key != "variant" {
			return SelectedModel{}, fmt.Errorf("%w: alias cannot be combined with %q", errInvalidSlotAlias, key)
		}
	}
	slot := SelectedModel{Alias: SlotName(alias.Str)}
	variant, ok := fields["variant"]
	if !ok {
		return slot, nil
	}
	// NOTE: JSON null would otherwise decode as an empty string and reset the stack.
	if variant.Type == gjson.Null {
		return SelectedModel{}, fmt.Errorf("%w: variant cannot be null", errInvalidSlotAlias)
	}
	for _, name := range variant.Array() {
		if name.Type == gjson.Null {
			return SelectedModel{}, fmt.Errorf("%w: variant names cannot be null", errInvalidSlotAlias)
		}
	}
	if err := json.Unmarshal([]byte(variant.Raw), &slot.Variant); err != nil {
		return SelectedModel{}, fmt.Errorf("%w: %w", errInvalidSlotAlias, err)
	}
	if slot.Variant == nil {
		slot.Variant = VariantStack{}
	}
	return slot, nil
}

func mergeSlot(base SelectedModel, entry gjson.Result) (SelectedModel, error) {
	if entry.Get("alias").Exists() {
		return parseSlotAlias(entry.Map())
	}
	if base.Alias != "" {
		if entry.IsObject() && len(entry.Map()) == 0 {
			return base, nil
		}
		if !entry.Get("provider").Exists() || !entry.Get("model").Exists() {
			return SelectedModel{}, fmt.Errorf("%w: repeat alias to set variant; replacing an alias requires provider and model", errInvalidSlotAlias)
		}
		base = SelectedModel{}
	}
	if err := json.Unmarshal([]byte(entry.Raw), &base); err != nil {
		return SelectedModel{}, err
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

func (c *Config) slotTarget(slot SlotName) (SlotName, VariantStack, error) {
	name := slot
	var override VariantStack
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
	model, ok := c.Slots[target]
	if ok && override != nil {
		model.Variant = override
	}
	return model, ok
}
