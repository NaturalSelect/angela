package psec

import flatbuffers "github.com/google/flatbuffers/go"

// NOTE: ProcessSecurityEnvironment.fbs comes from microsoft/mxc at
// 635879ac3d9c573280bc4b0d08bdc295e3c400c8, external/windows-sdk.
// Regenerate with flatc 25.2.10.
//go:generate flatc --go --gen-onefile --go-namespace psec --filename-suffix _generated ProcessSecurityEnvironment.fbs
//go:generate gofumpt -w ProcessSecurityEnvironment_generated.go

const (
	Major = 1
	Minor = 1
)

// NOTE: Filesystem-only probes need no network capabilities.
func FilesystemPolicy(readWrite, readOnly, deny []string) []byte {
	return encodePolicy(readWrite, readOnly, deny, false)
}

// NOTE: The shared environment must allow provider access.
func NetworkedPolicy(readWrite, readOnly, deny []string) []byte {
	return encodePolicy(readWrite, readOnly, deny, true)
}

func encodePolicy(readWrite, readOnly, deny []string, network bool) []byte {
	builder := flatbuffers.NewBuilder(512)
	writes := stringVector(builder, readWrite)
	reads := stringVector(builder, readOnly)
	denies := stringVector(builder, deny)

	var minor uint16
	var capabilities, policy flatbuffers.UOffsetT
	if network {
		minor = Minor
		capabilities = builder.CreateString("internetClient,privateNetworkClientServer,networkLoopback")
		policy = allowNetwork(builder)
	}

	ProcessSecurityEnvironmentStart(builder)
	ProcessSecurityEnvironmentAddCapabilities(builder, capabilities)
	ProcessSecurityEnvironmentAddNetworkPolicy(builder, policy)
	ProcessSecurityEnvironmentAddFsReadWrite(builder, writes)
	ProcessSecurityEnvironmentAddFsReadOnly(builder, reads)
	ProcessSecurityEnvironmentAddFsDeny(builder, denies)
	ProcessSecurityEnvironmentAddVersion(builder, CreateSchemaVersion(builder, Major, minor))
	FinishProcessSecurityEnvironmentBuffer(builder, ProcessSecurityEnvironmentEnd(builder))
	return builder.FinishedBytes()
}

func allowNetwork(builder *flatbuffers.Builder) flatbuffers.UOffsetT {
	peer := builder.CreateString("MXC-Loopback")
	EndpointPolicyStart(builder)
	EndpointPolicyAddDefaultAction(builder, FilterActionallow)
	egress := EndpointPolicyEnd(builder)

	IngressPolicyStart(builder)
	IngressPolicyAddDefaultAction(builder, FilterActionallow)
	IngressPolicyAddHostLoopback(builder, FilterActionallow)
	ingress := IngressPolicyEnd(builder)

	NetworkPolicyStart(builder)
	NetworkPolicyAddEgress(builder, egress)
	NetworkPolicyAddAllowedAppcontainerPeer(builder, peer)
	NetworkPolicyAddIngress(builder, ingress)
	return NetworkPolicyEnd(builder)
}

func stringVector(builder *flatbuffers.Builder, values []string) flatbuffers.UOffsetT {
	if len(values) == 0 {
		return 0
	}
	offsets := make([]flatbuffers.UOffsetT, len(values))
	for i, value := range values {
		offsets[i] = builder.CreateString(value)
	}
	return builder.CreateVectorOfTables(offsets)
}
