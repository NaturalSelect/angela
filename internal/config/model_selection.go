package config

import (
	"errors"

	"github.com/invopop/jsonschema"
)

type ModelSelection struct {
	Slot SlotName `json:"slot,omitempty" yaml:"slot,omitempty" jsonschema:"description=Named model configuration. An empty string is treated as omitted."`
	// NOTE: Only session and tree picks persist concrete model IDs.
	Provider  string `json:"provider,omitempty" yaml:"-" jsonschema:"-"`
	Model     string `json:"model,omitempty" yaml:"-" jsonschema:"-"`
	Inherited bool   `json:"inherited,omitempty" yaml:"inherited,omitempty" jsonschema:"description=Follow the dispatcher's current model"`
	// NOTE: An empty stack clears presets; nil leaves them alone.
	Variant *VariantStack `json:"variant,omitempty" yaml:"variant,omitempty" jsonschema:"description=Preset name or ordered list. Use [] to clear the presets."`
}

func (s ModelSelection) HasSource() bool {
	return s.Slot != "" || s.Inherited || s.Provider != "" || s.Model != ""
}

func (s ModelSelection) IsZero() bool {
	return !s.HasSource() && s.Variant == nil
}

func (s ModelSelection) NamesModel() bool {
	return s.Provider != "" && s.Model != ""
}

func (s ModelSelection) String() string {
	switch {
	case s.Inherited:
		return "inherited"
	case s.NamesModel():
		return s.Provider + "/" + s.Model
	case s.Slot == "inherited":
		return "slot:inherited"
	case s.Slot != "":
		return s.Slot.String()
	default:
		return SlotMain.String()
	}
}

func (s ModelSelection) clone() ModelSelection {
	s.Variant = cloneVariantPick(s.Variant)
	return s
}

func (s ModelSelection) overlaidBy(closer ModelSelection) ModelSelection {
	// NOTE: Presets belong to their source, even when reselecting it.
	if closer.HasSource() {
		return closer
	}
	if closer.Variant != nil {
		s.Variant = closer.Variant
	}
	return s
}

var errInlineAgentModel = errors.New("define provider and model in slots.<name> and reference it with model.slot")

func (s ModelSelection) validateAgentConfig() error {
	if s.Provider != "" || s.Model != "" {
		return errInlineAgentModel
	}
	if s.Slot != "" && s.Inherited {
		return errors.New("model must specify at most one source: a non-empty slot or inherited: true")
	}
	return nil
}

func (ModelSelection) JSONSchemaExtend(schema *jsonschema.Schema) {
	// NOTE: An empty slot or false inheritance does not select a source.
	conflict := jsonschema.NewProperties()
	conflict.Set("slot", &jsonschema.Schema{MinLength: new(uint64(1))})
	conflict.Set("inherited", &jsonschema.Schema{Const: true})
	schema.Not = &jsonschema.Schema{Required: []string{"slot", "inherited"}, Properties: conflict}
}

func (s ModelSelection) applyVariant(model SelectedModel) SelectedModel {
	if s.Variant != nil {
		model.Variant = s.Variant.Clone()
	}
	return model
}

func (c *Config) ModelForSelection(s ModelSelection) (SelectedModel, bool) {
	if s.NamesModel() {
		return s.applyVariant(SelectedModel{Provider: s.Provider, Model: s.Model}), true
	}
	if s.Slot == "" {
		return SelectedModel{}, false
	}
	model, ok := c.ModelForSlot(s.Slot)
	if !ok {
		return SelectedModel{}, false
	}
	return s.applyVariant(model), true
}
