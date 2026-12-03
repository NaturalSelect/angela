package agent

import (
	"context"
	"fmt"
	"strings"

	"charm.land/fantasy"
)

// unboundTool advertises a formal tool's definition and refuses to run it.
// Formal tools without a matching actual tool are wrapped in unboundTool so
// the provider sees the same tool schema for prompt caching, while any call
// returns an error tool result without stopping the turn.
type unboundTool struct {
	formal      fantasy.AgentTool
	actualNames []string
}

func (t *unboundTool) Info() fantasy.ToolInfo {
	return t.formal.Info()
}

func (t *unboundTool) ProviderOptions() fantasy.ProviderOptions {
	return t.formal.ProviderOptions()
}

func (t *unboundTool) SetProviderOptions(opts fantasy.ProviderOptions) {
	t.formal.SetProviderOptions(opts)
}

func (t *unboundTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextErrorResponse(unboundToolRefusal(t.formal.Info().Name, t.actualNames)), nil
}

// unboundToolRefusal formats the refusal returned when a model calls a
// formal tool that has no matching actual tool in this request.
func unboundToolRefusal(name string, actualNames []string) string {
	if len(actualNames) == 0 {
		return fmt.Sprintf("Tool %s is not available in this request. You are not allowed to use tools in this request.", name)
	}
	return fmt.Sprintf("Tool %s is not available in this request. Available tools: %s.", name, strings.Join(actualNames, ", "))
}
