package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/invopop/jsonschema"
	"gopkg.in/yaml.v3"
)

// NOTE: The order is part of the value, since a later variant wins on every key it shares with an earlier one.
type VariantStack []string

const variantStackSeparator = " + "

// NOTE: A repeated name keeps only its last place, the one that decides what it overrides.
func (s VariantStack) Normalize() VariantStack {
	var out VariantStack
	for i, name := range s {
		if name == "" || slices.Contains(s[i+1:], name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

func (s VariantStack) Equal(other VariantStack) bool {
	return slices.Equal(s, other)
}

func (s VariantStack) Clone() VariantStack {
	if len(s) == 0 {
		return nil
	}
	return slices.Clone(s)
}

func (s VariantStack) String() string {
	return strings.Join(s, variantStackSeparator)
}

// NOTE: Inverse of String, so a single name that contains the separator cannot round-trip.
func ParseVariantStack(label string) VariantStack {
	return VariantStack(strings.Split(label, variantStackSeparator)).Normalize()
}

// NOTE: Zero or one name stays a bare string so older readers still parse the file.
func (s VariantStack) MarshalJSON() ([]byte, error) {
	switch len(s) {
	case 0:
		return json.Marshal("")
	case 1:
		return json.Marshal(s[0])
	default:
		return json.Marshal([]string(s))
	}
}

func (s *VariantStack) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*s = VariantStack{single}.Normalize()
		return nil
	}
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		return fmt.Errorf("variant: expected a variant name or an array of names: %w", err)
	}
	*s = VariantStack(names).Normalize()
	return nil
}

func (s VariantStack) MarshalYAML() (any, error) {
	switch len(s) {
	case 0:
		return "", nil
	case 1:
		return s[0], nil
	default:
		return []string(s), nil
	}
}

func (s *VariantStack) UnmarshalYAML(value *yaml.Node) error {
	var single string
	if err := value.Decode(&single); err == nil {
		*s = VariantStack{single}.Normalize()
		return nil
	}
	var names []string
	if err := value.Decode(&names); err != nil {
		return fmt.Errorf("variant: expected a variant name or an array of names: %w", err)
	}
	*s = VariantStack(names).Normalize()
	return nil
}

func (VariantStack) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			{Type: "string"},
			{Type: "array", Items: &jsonschema.Schema{Type: "string"}},
		},
	}
}
