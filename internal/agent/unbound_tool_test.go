package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/stretchr/testify/require"
)

// newCountingTool builds a tool that counts how often it really runs.
func newCountingTool(name string, runs *atomic.Int32) fantasy.AgentTool {
	return tools.NewTool(name, "Counts its runs.",
		func(context.Context, struct{}, fantasy.ToolCall) tools.Result {
			runs.Add(1)
			return tools.Ok("ran")
		})
}

func TestBindToolsKeepsActualToolsAsTheyAre(t *testing.T) {
	t.Parallel()

	var runsA, runsB atomic.Int32
	a := newCountingTool("a", &runsA)
	b := newCountingTool("b", &runsB)

	ra := resolvedAgent{
		FormalTools: []fantasy.AgentTool{a, b},
		ActualTools: []fantasy.AgentTool{a, b},
	}
	bound := ra.bindTools()
	require.Len(t, bound, 2)
	require.Same(t, a, bound[0])
	require.Same(t, b, bound[1])

	resp, err := bound[0].Run(t.Context(), fantasy.ToolCall{ID: "call-a", Name: "a", Input: "{}"})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Equal(t, int32(1), runsA.Load())

	resp, err = bound[1].Run(t.Context(), fantasy.ToolCall{ID: "call-b", Name: "b", Input: "{}"})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Equal(t, int32(1), runsB.Load())
}

func TestBindToolsRefusesFormalOnlyTools(t *testing.T) {
	t.Parallel()

	var runsA, runsB atomic.Int32
	a := newCountingTool("a", &runsA)
	b := newCountingTool("b", &runsB)

	ra := resolvedAgent{
		FormalTools: []fantasy.AgentTool{a, b},
		ActualTools: []fantasy.AgentTool{a},
	}
	bound := ra.bindTools()
	require.Len(t, bound, 2)
	require.Equal(t, "a", bound[0].Info().Name)
	require.Equal(t, "b", bound[1].Info().Name)
	require.Same(t, a, bound[0])

	resp, err := bound[0].Run(t.Context(), fantasy.ToolCall{ID: "call-a", Name: "a", Input: "{}"})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Equal(t, int32(1), runsA.Load())

	resp, err = bound[1].Run(t.Context(), fantasy.ToolCall{ID: "call-b", Name: "b", Input: "{}"})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.False(t, resp.StopTurn, "the model must get to read the refusal and answer")
	require.Equal(t, unboundToolRefusal("b", []string{"a"}), resp.Content)
	require.Contains(t, resp.Content, "Available tools: a")
	require.Zero(t, runsB.Load(), "a formal-only tool must never execute")

	require.Equal(t, b.Info(), bound[1].Info(),
		"the definition sent to the provider must match the formal tool's, or the tools block stops being cached")

	opts := (&sessionAgent{}).getCacheControlOptions("")
	bound[1].SetProviderOptions(opts)
	require.Equal(t, opts, b.ProviderOptions())
	require.Equal(t, opts, bound[1].ProviderOptions())
}

func TestBindToolsWithNoActualToolsForbidsAllTools(t *testing.T) {
	t.Parallel()

	var runs atomic.Int32
	a := newCountingTool("counter", &runs)

	ra := resolvedAgent{
		FormalTools: []fantasy.AgentTool{a},
	}
	bound := ra.bindTools()
	require.Len(t, bound, 1)

	resp, err := bound[0].Run(t.Context(), fantasy.ToolCall{ID: "call-1", Name: "counter", Input: "{}"})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.False(t, resp.StopTurn)
	require.Equal(t, unboundToolRefusal("counter", nil), resp.Content)
	require.True(t, strings.HasSuffix(resp.Content, "You are not allowed to use tools in this request."))
	require.Zero(t, runs.Load())
}
