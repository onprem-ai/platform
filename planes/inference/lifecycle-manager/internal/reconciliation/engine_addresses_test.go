package reconciliation

import "testing"

func engineAddressReconciler() *ReplicaReconciler {
	spec := func(id string) *ReplicaSpec {
		return &ReplicaSpec{
			InferenceServiceID: "___probe___service", InferenceServiceReplicaID: id, RoutingModelID: "___probe___model",
			GatewayPathPrefixes: []GatewayPathPrefix{{PathPrefix: "/x", GatewayUpstream: GatewayUpstream{Container: "proxy", Port: 9000}}},
			APIFamilyUpstreams: []APIFamilyUpstream{
				{APIProtocol: "API_PROTOCOL_ANTHROPIC", GatewayUpstream: GatewayUpstream{Container: "proxy", Port: 9000}},
				{APIProtocol: "API_PROTOCOL_OPENAI", GatewayUpstream: GatewayUpstream{Container: "inference", Port: 8080}},
			},
		}
	}
	ports := map[string][]PortAllocationBoundary{
		"proxy": {{ContainerPort: 9000, HostPort: 31000, HostAddress: "127.0.0.1"}},
		"inference": {
			{ContainerPort: 5557, HostPort: 31001, HostAddress: "127.0.0.1"},
			{ContainerPort: 8080, HostPort: 31002, HostAddress: "127.0.0.1"},
		},
	}
	return &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{
		"b": {spec: spec("b"), phase: PhaseReady, portAllocationsByContainer: ports},
		"a": {
			spec: spec("a"), phase: PhaseReady, directProcess: &directProcessExecutorAdapter{},
			runtime: &ContainerRuntime{PortAllocations: []PortAllocationBoundary{{HostPort: 31003, HostAddress: "127.0.0.1"}}},
		},
		"not-observed-yet": {spec: spec("not-observed-yet"), phase: PhaseReady},
		"stopped":          {spec: spec("stopped"), phase: phaseStopped, portAllocationsByContainer: ports},
	}}
}

func TestEngineAddressesNameTheMainAPIPortOfEveryReadyReplica(t *testing.T) {
	addresses := engineAddressReconciler().EngineAddresses()
	if len(addresses) != 2 {
		t.Fatalf("EngineAddresses() = %+v, want the two ready replicas with a known port", addresses)
	}
	if addresses[0].InferenceServiceReplicaID != "a" || addresses[0].Address != "127.0.0.1:31003" {
		t.Fatalf("addresses[0] = %+v, want the direct process at its own port", addresses[0])
	}
	if addresses[1].InferenceServiceReplicaID != "b" || addresses[1].Address != "127.0.0.1:31002" {
		t.Fatalf("addresses[1] = %+v, want the OpenAI API's published port", addresses[1])
	}
}

func TestEngineAddressesAnswerThePublishedValuesWhileTheMutexIsHeld(t *testing.T) {
	reconciler := engineAddressReconciler()
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()
	reconciler.publishTelemetryReadsLocked(gpuAttributionJoin{})
	if addresses := reconciler.EngineAddresses(); len(addresses) != 2 {
		t.Fatalf("EngineAddresses() = %+v, want the two published ones", addresses)
	}
}
