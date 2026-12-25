package config

import (
	"errors"

	"github.com/invopop/jsonschema"
)

type ModelSelection struct {
	Slot      SlotName `json:"slot,omitempty" yaml:"slot,omitempty" jsonschema:"minLength=1,description=Named model configuration"`
	Provider  string   `json:"provider,omitempty" yaml:"provider,omitempty" jsonschema:"minLength=1,description=Provider of the selected model"`
	Model     string   `json:"model,omitempty" yaml:"model,omitempty" jsonschema:"minLength=1,description=Model ID on the selected provider"`
	Inherited bool     `json:"inherited,omitempty" yaml:"inherited,omitempty" jsonschema:"description=Follow the dispatcher's current model"`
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

func (s ModelSelection) validate() error {
	if (s.Provider == "") != (s.Model == "") {
		return errors.New("model.provider and model.model must be set together")
	}
	if (s.Slot != "" && s.Inherited) || (s.NamesModel() && (s.Slot != "" || s.Inherited)) {
		return errors.New("model must specify at most one of slot, inherited, or provider and model")
	}
	return nil
}

func (ModelSelection) JSONSchemaExtend(schema *jsonschema.Schema) {
	schema.DependentRequired = map[string][]string{"provider": {"model"}, "model": {"provider"}}
	schema.Not = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
		{Required: []string{"slot", "inherited"}},
		{Required: []string{"slot", "provider"}},
		{Required: []string{"inherited", "provider"}},
	}}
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
