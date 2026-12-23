//go:build !android

package remote

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFunnelProgressOnlyOffersTailscaleHTTPSLinks(t *testing.T) {
	t.Parallel()
	var got Progress
	report := func(p Progress) { got = p }
	for _, raw := range []string{"file://local/path", "https://tailscale.com.invalid/login", "https://evil@tailscale.com/", "http://tailscale.com/"} {
		reportProgress(report, "login", raw)
		require.Empty(t, got.URL)
	}
	const login = "https://login.tailscale.com/a/test"
	reportLogf(report, "Login: (%s)", login)
	reportLogf(report, "Waiting for authentication")
	require.Equal(t, login, got.URL)
}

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
