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
		{Required: []string{"alias"}, MaxProperties: new(uint64(1))},
		{Required: []string{"provider", "model"}, Not: &jsonschema.Schema{Required: []string{"alias"}}},
	}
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

func mergeSlot(base SelectedModel, entry gjson.Result) (SelectedModel, error) {
	if alias := entry.Get("alias"); alias.Exists() {
		if alias.Type != gjson.String || strings.TrimSpace(alias.Str) == "" {
			return SelectedModel{}, fmt.Errorf("%w: expected a non-empty slot name", errInvalidSlotAlias)
		}
		if len(entry.Map()) != 1 {
			return SelectedModel{}, fmt.Errorf("%w: alias cannot be combined with other fields", errInvalidSlotAlias)
		}
		return SelectedModel{Alias: SlotName(alias.Str)}, nil
	}
	if base.Alias != "" && entry.IsObject() {
		if len(entry.Map()) == 0 {
			return base, nil
		}
		if !entry.Get("provider").Exists() || !entry.Get("model").Exists() {
			return SelectedModel{}, fmt.Errorf("%w: replacing an alias requires provider and model", errInvalidSlotAlias)
		}
	}
	base.Alias = ""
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
		if _, err := c.slotTarget(name); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) slotTarget(slot SlotName) (SlotName, error) {
	name := slot
	// NOTE: A longer chain must revisit a slot. Reads never mutate a snapshot.
	for range len(c.Slots) + 1 {
		entry, ok := c.Slots[name]
		if !ok && name != slot && name != SlotMain && name != SlotChore {
			return "", fmt.Errorf("slot %q: alias refers to unknown slot %q", slot, name)
		}
		if entry.Alias == "" {
			return name, nil
		}
		if entry.Alias == SlotInherited {
			return "", fmt.Errorf("slot %q: alias cannot target reserved slot %q", name, SlotInherited)
		}
		name = entry.Alias
	}
	return "", fmt.Errorf("slot %q: alias cycle involving %q", slot, name)
}

func (c *Config) ModelForSlot(slot SlotName) (SelectedModel, bool) {
	target, err := c.slotTarget(slot)
	if err != nil {
		return SelectedModel{}, false
	}
	model, ok := c.Slots[target]
	return model, ok
}
