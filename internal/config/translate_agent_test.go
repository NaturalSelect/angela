package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuiltinTranslateAgentUsesChoreSlotWithoutTools(t *testing.T) {
	t.Parallel()

	agent, ok := builtinAgents(nil, nil)[AgentTranslate]
	require.True(t, ok)
	require.Equal(t, AgentTranslate, agent.ID)
	require.Equal(t, "Translate", agent.Name)
	require.Equal(t, AgentModeSubagent, agent.Mode)
	require.True(t, agent.IsHidden())
	require.Equal(t, SlotChore, agent.Model.Slot)
	require.Equal(t, ToolSetScope, agent.AllowedTools.Kind)
	require.Empty(t, agent.AllowedTools.Tools)
	require.Equal(t, ToolSetScope, agent.AllowedMCP.Kind)
	require.Empty(t, agent.AllowedMCP.Servers)
}
