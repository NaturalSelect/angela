package psec

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNetworkedPolicy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		support   Support
		wireMinor uint16
	}{
		{"baseline", Support{}, 0},
		{"old schema with ingress bit", Support{Features: FeatureNetworkIngress}, 0},
		{"no ingress bit", Support{Minor: 1}, 0},
		{"ingress", Support{Minor: 1, Features: FeatureNetworkIngress}, 1},
		{"unknown features", Support{Minor: 3, Features: 1 << 63}, 0},
		{"newer host", Support{Minor: 3, Features: 1<<63 | FeatureNetworkIngress}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			writes := []string{`C:\workspace`}
			reads := []string{`D:\附件.txt`}
			deny := []string{`C:\workspace\私有`, `C:\workspace\.env`}
			wire, err := tc.support.NetworkedPolicy(writes, reads, deny)
			require.ErrorIs(t, err, errors.ErrUnsupported)
			require.ErrorContains(t, err, "filesystem exclusions")
			require.Nil(t, wire)

			withDeny := tc.support
			withDeny.Features |= FeatureFilesystemDeny
			for _, host := range []Support{tc.support, withDeny} {
				wire, err := host.NetworkedPolicy(writes, reads, nil)
				require.NoError(t, err)
				checkNetworkedPolicy(t, wire, tc.wireMinor, nil)
			}
			wire, err = withDeny.NetworkedPolicy(writes, reads, deny)
			require.NoError(t, err)
			checkNetworkedPolicy(t, wire, tc.wireMinor, deny)
		})
	}
}

func checkNetworkedPolicy(t *testing.T, wire []byte, minor uint16, deny []string) {
	t.Helper()
	require.True(t, ProcessSecurityEnvironmentBufferHasIdentifier(wire))
	policy := GetRootAsProcessSecurityEnvironment(wire, 0)
	version := policy.Version(nil)
	require.NotNil(t, version)
	require.Equal(t, uint16(1), version.Major())
	require.Equal(t, minor, version.Minor())
	require.Equal(t, 1, policy.FsReadWriteLength())
	require.Equal(t, `C:\workspace`, string(policy.FsReadWrite(0)))
	require.Equal(t, 1, policy.FsReadOnlyLength())
	require.Equal(t, `D:\附件.txt`, string(policy.FsReadOnly(0)))
	require.Equal(t, len(deny), policy.FsDenyLength())
	for i, path := range deny {
		require.Equal(t, path, string(policy.FsDeny(i)))
	}
	require.Zero(t, policy.FsEnumerateLength())
	require.Equal(t, "internetClient,privateNetworkClientServer,networkLoopback", string(policy.Capabilities()))
	network := policy.NetworkPolicy(nil)
	require.NotNil(t, network)
	require.Nil(t, network.Proxy(nil))
	require.Equal(t, "MXC-Loopback", string(network.AllowedAppcontainerPeer()))
	egress := network.Egress(nil)
	require.NotNil(t, egress)
	require.Equal(t, FilterActionallow, egress.DefaultAction())
	require.Zero(t, egress.AllowLength())
	require.Zero(t, egress.DenyLength())
	ingress := network.Ingress(nil)
	if minor == 0 {
		require.Nil(t, ingress)
		return
	}
	require.NotNil(t, ingress)
	require.Equal(t, FilterActionallow, ingress.DefaultAction())
	require.Equal(t, FilterActionallow, ingress.HostLoopback())
}

func TestFilesystemPolicy(t *testing.T) {
	t.Parallel()

	writes := []string{`C:\workspace`, `D:\build output`}
	reads := []string{`C:\tools\angela.exe`, `D:\数据`}
	wire := FilesystemPolicy(writes, reads, []string{`C:\workspace\alias`})
	require.True(t, ProcessSecurityEnvironmentBufferHasIdentifier(wire))
	policy := GetRootAsProcessSecurityEnvironment(wire, 0)
	version := policy.Version(nil)
	require.NotNil(t, version)
	require.Equal(t, uint16(1), version.Major())
	require.Zero(t, version.Minor())
	require.Equal(t, len(writes), policy.FsReadWriteLength())
	for i, path := range writes {
		require.Equal(t, path, string(policy.FsReadWrite(i)))
	}
	require.Equal(t, len(reads), policy.FsReadOnlyLength())
	for i, path := range reads {
		require.Equal(t, path, string(policy.FsReadOnly(i)))
	}
	require.Equal(t, 1, policy.FsDenyLength())
	require.Equal(t, `C:\workspace\alias`, string(policy.FsDeny(0)))
	require.Empty(t, policy.Capabilities())
	require.Nil(t, policy.NetworkPolicy(nil))
}
