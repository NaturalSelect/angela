package psec

import (
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"
)

// NOTE: ProcessSecurityEnvironment.fbs comes from microsoft/mxc at
// 635879ac3d9c573280bc4b0d08bdc295e3c400c8, external/windows-sdk.
// Regenerate with flatc 25.2.10.
//go:generate flatc --go --gen-onefile --go-namespace psec --filename-suffix _generated ProcessSecurityEnvironment.fbs
//go:generate gofumpt -w ProcessSecurityEnvironment_generated.go

const (
	Major        = 1
	ingressMinor = 1

	FeatureFilesystemDeny uint64 = 0x1
	FeatureNetworkIngress uint64 = 0x8
)

type Support struct {
	Minor    uint32
	Features uint64
}

func (s Support) SupportsFilesystemDeny() bool {
	return s.Features&FeatureFilesystemDeny != 0
}

type networkMode uint8

const (
	filesystemOnly networkMode = iota
	baselineNetwork
	networkWithIngress
)

// NOTE: Filesystem-only probes need no network capabilities.
func FilesystemPolicy(readWrite, readOnly, deny []string) []byte {
	return encodePolicy(readWrite, readOnly, deny, filesystemOnly)
}

// NOTE: The shared environment must allow provider access.
func (s Support) NetworkedPolicy(readWrite, readOnly, deny []string) ([]byte, error) {
	if len(deny) > 0 && !s.SupportsFilesystemDeny() {
		return nil, fmt.Errorf("PSEC on this host cannot enforce filesystem exclusions: %w", errors.ErrUnsupported)
	}
	mode := baselineNetwork
	if s.Minor >= ingressMinor && s.Features&FeatureNetworkIngress != 0 {
		mode = networkWithIngress
	}
	return encodePolicy(readWrite, readOnly, deny, mode), nil
}

func encodePolicy(readWrite, readOnly, deny []string, mode networkMode) []byte {
	builder := flatbuffers.NewBuilder(512)
	writes := stringVector(builder, readWrite)
	reads := stringVector(builder, readOnly)
	denies := stringVector(builder, deny)

	var minor uint16
	var capabilities, policy flatbuffers.UOffsetT
	if mode == networkWithIngress {
		minor = ingressMinor
	}
	if mode != filesystemOnly {
		capabilities = builder.CreateString("internetClient,privateNetworkClientServer,networkLoopback")
		policy = allowNetwork(builder, mode)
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

func allowNetwork(builder *flatbuffers.Builder, mode networkMode) flatbuffers.UOffsetT {
	peer := builder.CreateString("MXC-Loopback")
	EndpointPolicyStart(builder)
	EndpointPolicyAddDefaultAction(builder, FilterActionallow)
	egress := EndpointPolicyEnd(builder)

	var ingress flatbuffers.UOffsetT
	if mode == networkWithIngress {
		IngressPolicyStart(builder)
		IngressPolicyAddDefaultAction(builder, FilterActionallow)
		IngressPolicyAddHostLoopback(builder, FilterActionallow)
		ingress = IngressPolicyEnd(builder)
	}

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
