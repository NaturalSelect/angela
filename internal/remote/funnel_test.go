//go:build !android

package remote

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAllocateFunnelNodeUsesIndependentDirectories(t *testing.T) {
	stateDir := t.TempDir()

	node0, release0, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	node1, release1, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	require.NotEqual(t, node0, node1)

	release0()
	node0Again, release0Again, err := allocateFunnelNode(stateDir)
	require.NoError(t, err)
	require.Equal(t, node0, node0Again)

	release0Again()
	release1()
}
