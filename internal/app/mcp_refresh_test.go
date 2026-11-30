package app

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
)

func TestMCPListRefreshesRunOneAtATimePerList(t *testing.T) {
	t.Parallel()

	var refreshes mcpListRefreshes
	tools := mcpListKey{server: "a", kind: mcp.EventToolsListChanged}
	prompts := mcpListKey{server: "a", kind: mcp.EventPromptsListChanged}
	otherServer := mcpListKey{server: "b", kind: mcp.EventToolsListChanged}

	require.False(t, refreshes.finished(tools), "nothing was running")

	require.True(t, refreshes.request(tools), "the first request runs")
	require.False(t, refreshes.request(tools), "a request during a run waits")
	require.False(t, refreshes.request(tools), "so does every one after it")
	require.True(t, refreshes.request(prompts), "another kind of list is independent")
	require.True(t, refreshes.request(otherServer), "another server is independent")

	require.True(t, refreshes.finished(tools), "the waiting requests cost one more run")
	require.False(t, refreshes.finished(tools), "and no more than one")
	require.False(t, refreshes.finished(prompts), "nothing waited for the prompts")

	require.True(t, refreshes.request(tools), "a free list runs again")
	require.True(t, refreshes.request(prompts), "so does a freed one of another kind")
}

// NOTE: Whichever refresh commits last wins, so two of them must never be in
// flight for one list. Changes announced during a run are covered by one more
// run that starts after it, because that run reads a list newer than theirs.
func TestApp_MCPListRefreshesOfOneListNeverOverlap(t *testing.T) {
	t.Parallel()

	app := &App{serviceEventsWG: &sync.WaitGroup{}}
	event := mcp.Event{Type: mcp.EventToolsListChanged, Name: mcpEventsServerName}

	var running, overlaps, runs atomic.Int32
	started := make(chan struct{}, 8)
	gate := make(chan struct{})
	refresh := func(context.Context) {
		if running.Add(1) > 1 {
			overlaps.Add(1)
		}
		runs.Add(1)
		started <- struct{}{}
		<-gate
		running.Add(-1)
	}

	app.refreshMCPListAsync(t.Context(), event, refresh)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first refresh never started")
	}
	for range 3 {
		app.refreshMCPListAsync(t.Context(), event, refresh)
	}
	close(gate)
	app.serviceEventsWG.Wait()

	require.Zero(t, overlaps.Load(), "refreshes of one list ran at the same time")
	require.Equal(t, int32(2), runs.Load(), "the three later requests share one more run")
}
