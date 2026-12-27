package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/invopop/jsonschema"
)

var errInvalidAgentPrompt = errors.New("invalid prompt")

type PromptAction string

const (
	PromptReplace PromptAction = "replace"
	PromptAppend  PromptAction = "append"
)

type AgentPrompt struct {
	Action  PromptAction `json:"action" jsonschema:"enum=replace,enum=append"`
	Content string       `json:"content"`
}

func (p *AgentPrompt) UnmarshalJSON(data []byte) error {
	if data[0] == '"' {
		var content string
		if err := json.Unmarshal(data, &content); err != nil {
			return err
		}
		*p = AgentPrompt{Action: PromptReplace, Content: content}
		return nil
	}
	var obj struct {
		Action  PromptAction `json:"action"`
		Content *string      `json:"content"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return fmt.Errorf("expected a string or prompt object: %w", err)
	}
	if obj.Action != PromptReplace && obj.Action != PromptAppend {
		return fmt.Errorf("prompt action must be %q or %q", PromptReplace, PromptAppend)
	}
	if obj.Content == nil {
		return fmt.Errorf("prompt content must be a string")
	}
	*p = AgentPrompt{Action: obj.Action, Content: *obj.Content}
	return nil
}

func (AgentPrompt) JSONSchemaExtend(schema *jsonschema.Schema) {
	object := *schema
	*schema = jsonschema.Schema{OneOf: []*jsonschema.Schema{&object, {Type: "string"}}}
}

func (p AgentPrompt) ApplyTo(base string) string {
	if p.Content == "" {
		return base
	}
	return AgentPrompt{Action: PromptReplace, Content: base}.overlaidBy(p).Content
}

func (p AgentPrompt) overlaidBy(closer AgentPrompt) AgentPrompt {
	if closer.Content == "" {
		if closer.Action == PromptReplace {
			// NOTE: Clearing JSON restores the Markdown or built-in prompt.
			return AgentPrompt{}
		}
		return p
	}
	if closer.Action == PromptReplace || p.Content == "" {
		return closer
	}
	// NOTE: Keep the first action until the built-in template is known.
	p.Content = strings.TrimRight(p.Content, "\r\n") + "\n\n" + closer.Content
	return p
}
