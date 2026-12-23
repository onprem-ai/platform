package reconciliation

import (
	"net"
	"sort"
	"strconv"
)

// ReplicaEngineAddress is where one ready replica's engine answers on this
// machine: the published port of its main API, which also serves the
// engine's metrics.
type ReplicaEngineAddress struct {
	InferenceServiceID        string
	InferenceServiceReplicaID string
	RoutingModelID            string
	// Address is the host and port ("127.0.0.1:32770").
	Address string
}

// EngineAddresses returns every ready replica whose engine's port is known,
// sorted by replica.
func (r *ReplicaReconciler) EngineAddresses() []ReplicaEngineAddress {
	return readTelemetry(r, r.engineAddressesLocked,
		func(reads *replicaTelemetryReads) []ReplicaEngineAddress { return reads.engineAddresses })
}

// engineAddressesLocked builds the list. The caller holds the mutex.
func (r *ReplicaReconciler) engineAddressesLocked() []ReplicaEngineAddress {
	var addresses []ReplicaEngineAddress
	for _, tracked := range r.trackedReplicas {
		if tracked.phase != PhaseReady {
			continue
		}
		allocation := enginePortAllocation(tracked)
		if allocation == nil {
			continue
		}
		addresses = append(addresses, ReplicaEngineAddress{
			InferenceServiceID:        tracked.spec.InferenceServiceID,
			InferenceServiceReplicaID: tracked.spec.InferenceServiceReplicaID,
			RoutingModelID:            tracked.spec.RoutingModelID,
			Address:                   net.JoinHostPort(allocation.HostAddress, strconv.Itoa(allocation.HostPort)),
		})
	}
	sort.Slice(addresses, func(i, j int) bool {
		return addresses[i].InferenceServiceReplicaID < addresses[j].InferenceServiceReplicaID
	})
	return addresses
}

// enginePortAllocation returns the published port of a replica's main API, nil
// while it is not known. An engine that runs as a direct process has one port.
func enginePortAllocation(tracked *trackedReplica) *PortAllocationBoundary {
	if tracked.directProcess != nil {
		if tracked.runtime == nil || len(tracked.runtime.PortAllocations) == 0 {
			return nil
		}
		return &tracked.runtime.PortAllocations[0]
	}
	upstream := mainAPIUpstream(tracked.spec)
	if upstream == nil {
		return nil
	}
	allocations := tracked.portAllocationsByContainer[upstream.Container]
	for index := range allocations {
		if uint32(allocations[index].ContainerPort) == upstream.Port { //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
			return &allocations[index]
		}
	}
	return nil
}

// mainAPIUpstream is the port of the replica's main API, by the API gateway's
// own rule (main_upstream in api_gateway/tunnel.py): OpenAI's, else
// Anthropic's, else the first passthrough path prefix's.
func mainAPIUpstream(spec *ReplicaSpec) *GatewayUpstream {
	for _, protocol := range []string{"API_PROTOCOL_OPENAI", "API_PROTOCOL_ANTHROPIC"} {
		for index := range spec.APIFamilyUpstreams {
			if spec.APIFamilyUpstreams[index].APIProtocol == protocol {
				return &spec.APIFamilyUpstreams[index].GatewayUpstream
			}
		}
	}
	if len(spec.GatewayPathPrefixes) > 0 {
		return &spec.GatewayPathPrefixes[0].GatewayUpstream
	}
	return nil
}
