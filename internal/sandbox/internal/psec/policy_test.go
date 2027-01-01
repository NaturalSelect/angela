package psec

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNetworkedPolicy(t *testing.T) {
	t.Parallel()

	deny := []string{`C:\workspace\private`, `C:\workspace\.env`}
	wire := NetworkedPolicy([]string{`C:\workspace`}, []string{`D:\附件.txt`}, deny)
	require.True(t, ProcessSecurityEnvironmentBufferHasIdentifier(wire))
	policy := GetRootAsProcessSecurityEnvironment(wire, 0)
	version := policy.Version(nil)
	require.NotNil(t, version)
	require.Equal(t, uint16(1), version.Major())
	require.Equal(t, uint16(1), version.Minor())
	require.Equal(t, 1, policy.FsReadWriteLength())
	require.Equal(t, `C:\workspace`, string(policy.FsReadWrite(0)))
	require.Equal(t, 1, policy.FsReadOnlyLength())
	require.Equal(t, `D:\附件.txt`, string(policy.FsReadOnly(0)))
	require.Equal(t, len(deny), policy.FsDenyLength())
	for i, path := range deny {
		require.Equal(t, path, string(policy.FsDeny(i)))
	}
	withoutDeny := GetRootAsProcessSecurityEnvironment(NetworkedPolicy(nil, nil, nil), 0)
	require.Zero(t, withoutDeny.FsDenyLength())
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
