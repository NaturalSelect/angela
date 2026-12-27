package mcp

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

// TestWaitForInit_BlocksUntilInitCompletes pins the contract the
// non-interactive path relies on: WaitForInit blocks while MCP initialization
// is still in flight and returns once it completes. Non-interactive runs
// (`angela run`) wait on it before reading the tool registry so slow-to-start
// servers (e.g. stdio Python via uv) have registered their tools first.
// Interactive runs deliberately do not gate on it (a slow server froze the
// TUI's first prompt); they build the tool palette from whatever is registered
// at send time and pick up late servers on later runs. See coordinator.run.
func TestWaitForInit_BlocksUntilInitCompletes(t *testing.T) {
	clients := NewClientSet()
	clients.ArmInit()

	// Init not done yet: WaitForInit must block until the context expires.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, clients.WaitForInit(ctx), context.DeadlineExceeded,
		"WaitForInit must block while initialization is in flight")

	// Once initialization completes (the gate closes), WaitForInit returns nil.
	close(clients.initDone)
	require.NoError(t, clients.WaitForInit(context.Background()),
		"WaitForInit must return once initialization has completed")
}

func TestWaitForInit_JoinsReinitialize(t *testing.T) {
	t.Parallel()
	const name = "early"
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: {Type: config.MCPStdio}}})
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	session, _ := liveSession(t, "early_tool")
	var calls atomic.Int32
	clients.stubNewSession(t, func() (*ClientSession, error) {
		if calls.Add(1) != 1 {
			return nil, context.Canceled
		}
		close(started)
		<-release
		return session, nil
	})
	clients.ArmInit()
	clients.Reinitialize(t.Context(), cfg)
	awaitSignal(t, started)
	attempt := clients.attemptDone(name)
	require.NotNil(t, attempt)
	go clients.Initialize(t.Context(), cfg)
	wait, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, clients.WaitForInit(wait), context.DeadlineExceeded)
	require.Equal(t, attempt, clients.attemptDone(name))
	unblock()
	ready, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	require.NoError(t, clients.WaitForInit(ready))
	require.EqualValues(t, 1, calls.Load())
	tools, _ := clients.allTools.Get(name)
	require.Len(t, tools, 1)
	require.Equal(t, "early_tool", tools[0].Name)
}

// TestWaitForInit_ReturnsWhenNotArmed is the regression test for callers
// outside app startup. Those paths never call Initialize (which is
// what arms the gate), so WaitForInit must return immediately instead of
// blocking on a channel that will never close. Before the fix it blocked
// until ctx was cancelled, hanging RunNonInteractive's gate forever.
func TestWaitForInit_ReturnsWhenNotArmed(t *testing.T) {
	clients := NewClientSet()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, clients.WaitForInit(ctx),
		"WaitForInit must return immediately when initialization was never armed")
}

// TestWaitForInit_ToolsVisibleAfterInit pins the visibility guarantee
// WaitForInit gives the non-interactive path: any tool registered before
// initialization completes must be visible once WaitForInit returns. The
// interactive coordinator deliberately no longer relies on this (it reads the
// registry ungated and picks up late tools on subsequent runs); this test
// keeps the guarantee for non-interactive runs, which still wait.
func TestWaitForInit_ToolsVisibleAfterInit(t *testing.T) {
	clients := NewClientSet()
	const name = "test-waitforinit-tools"
	clients.cleanupServer(t, name)

	sess, _ := liveSession(t, "slow_tool")
	clients.ArmInit()

	// A slow MCP server registers its tools, then initialization completes
	// (the gate closes). Closing the gate happens-after registration, and
	// WaitForInit returning happens-after observing the close, so the tools are
	// guaranteed visible once WaitForInit returns.
	go func() {
		clients.sessions.Set(name, sess)
		clients.allTools.Set(name, []*Tool{{Name: "slow_tool"}})
		clients.updateState(name, StateConnected, nil, sess, Counts{Tools: 1})
		close(clients.initDone)
	}()

	require.NoError(t, clients.WaitForInit(context.Background()))

	tools, ok := clients.allTools.Get(name)
	require.True(t, ok, "a slow server's tools must be visible after WaitForInit returns")
	require.Len(t, tools, 1)
	require.Equal(t, "slow_tool", tools[0].Name)
}
