package mcp

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/containermcp"
)

// Connects name to an in-memory container server and registers it as running.
func (clients *ClientSet) connectContainerServer(t *testing.T, name string) (*fakeContainerSession, config.MCPConfig) {
	t.Helper()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := mcp.NewServer(&mcp.Implementation{Name: "in-container"}, nil)
	serverSession, err := server.Connect(t.Context(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })

	fake := newFakeContainerSession(clientTransport, nil)
	clients.stubOpenContainer(func(containermcp.Endpoint, containermcp.Group) (containerSession, error) {
		return fake, nil
	})
	clients.cleanupServer(t, name)

	sock := filepath.Join(t.TempDir(), "test-engine.sock")
	t.Setenv("DOCKER_HOST", "unix://"+sock)
	m := config.MCPConfig{Type: config.MCPContainer, Image: "img"}
	sess, err := clients.createSession(t.Context(), nil, name, m, clients.currentGen(name), shellResolverWithPath(t, nil), false)
	require.NoError(t, err)
	clients.sessions.Set(name, sess)
	clients.updateState(name, StateConnected, nil, sess, Counts{}, withConfig(m))
	return fake, m
}

func onlyFor(name string, err error) func(string) error {
	return func(got string) error {
		if got == name {
			return err
		}
		return nil
	}
}

func TestStopContainerServers_StopsAConnectedServerAndKeepsTheReason(t *testing.T) {
	clients := NewClientSet()
	const name = "box-stop-connected"
	fake, _ := clients.connectContainerServer(t, name)
	reason := errors.New("needs the container engine socket")
	genBefore := clients.currentGen(name)

	stopped := clients.StopContainerServers(config.NewTestStore(&config.Config{}), onlyFor(name, reason))

	require.Equal(t, []string{name}, stopped)
	fake.waitClosed(t)
	info, ok := clients.GetState(name)
	require.True(t, ok)
	require.Equal(t, StateError, info.State)
	require.Equal(t, reason, info.Error)
	require.Greater(t, clients.currentGen(name), genBefore, "an attempt still in flight reads as stale")
	_, running := clients.sessions.Get(name)
	require.False(t, running)
}

func TestStopContainerServers_LeavesAServerTheSandboxDoesNotBlock(t *testing.T) {
	clients := NewClientSet()
	const name = "box-stop-allowed"
	fake, _ := clients.connectContainerServer(t, name)

	stopped := clients.StopContainerServers(config.NewTestStore(&config.Config{}), onlyFor("another", errors.New("blocked")))

	require.Empty(t, stopped)
	require.False(t, fake.isClosed())
	info, _ := clients.GetState(name)
	require.Equal(t, StateConnected, info.State)
}

func TestStopContainerServers_StopsAServerThatIsStillStarting(t *testing.T) {
	clients := NewClientSet()
	const name = "box-stop-starting"
	m := config.MCPConfig{Type: config.MCPContainer, Image: "img"}
	clients.updateState(name, StateStarting, nil, nil, Counts{}, withPending(m, nil))
	genBefore := clients.currentGen(name)

	reason := errors.New("blocked")
	stopped := clients.StopContainerServers(config.NewTestStore(&config.Config{}), onlyFor(name, reason))

	require.Equal(t, []string{name}, stopped)
	info, _ := clients.GetState(name)
	require.Equal(t, StateError, info.State)
	require.Equal(t, reason, info.Error)
	require.Greater(t, clients.currentGen(name), genBefore)
}

func TestStopContainerServers_IgnoresOtherTypesAndStates(t *testing.T) {
	clients := NewClientSet()
	blocked := errors.New("blocked")
	always := func(string) error { return blocked }

	const stdio = "box-stop-stdio"
	clients.updateState(stdio, StateConnected, nil, nil, Counts{}, withConfig(config.MCPConfig{Type: config.MCPStdio, Command: "x"}))

	const disabled = "box-stop-disabled"
	clients.updateState(disabled, StateDisabled, nil, nil, Counts{})

	const failed = "box-stop-failed"
	clients.updateState(failed, StateError, errors.New("earlier failure"), nil, Counts{}, withConfig(config.MCPConfig{Type: config.MCPContainer, Image: "img"}))

	stopped := clients.StopContainerServers(config.NewTestStore(&config.Config{}), always)

	require.NotContains(t, stopped, stdio)
	require.NotContains(t, stopped, disabled)
	require.NotContains(t, stopped, failed)
	info, _ := clients.GetState(stdio)
	require.Equal(t, StateConnected, info.State)
	info, _ = clients.GetState(failed)
	require.ErrorContains(t, info.Error, "earlier failure")
}

func TestStopContainerServers_NoReasonStopsNothing(t *testing.T) {
	clients := NewClientSet()
	const name = "box-stop-no-reason"
	fake, _ := clients.connectContainerServer(t, name)

	require.Empty(t, clients.StopContainerServers(config.NewTestStore(&config.Config{}), nil))
	require.False(t, fake.isClosed())
}
