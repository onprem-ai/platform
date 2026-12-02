package inferenceapitunnel

import (
	"strings"
	"testing"
)

func TestEndpointAtDialsTheControlPlaneMachine(t *testing.T) {
	for address, url := range map[string]string{
		"192.168.0.250:443": "grpcs://192.168.0.250:443",
		"[fd00::250]:443":   "grpcs://[fd00::250]:443",
	} {
		endpoint := EndpointAt(address, "")
		if endpoint.GRPCTarget != address || endpoint.URL != url {
			t.Fatalf("EndpointAt(%q) = %+v, want target %q and URL %q", address, endpoint, address, url)
		}
	}
}

// gatewayLoopbackPort is one observed gateway-exposure loopback TCP port
// allocation, the shape both execution paths report.
// testEnginePort is the engine's port inside its container in these tests,
// and testEngineUpstream the one gateway port a single-port replica has.
const testEnginePort uint32 = 8080

var testEngineUpstream = GatewayUpstream{Container: DirectProcessContainer, Port: testEnginePort}

func gatewayLoopbackPort(hostPort uint32) []ReplicaPortAllocation {
	return []ReplicaPortAllocation{{
		ContainerPort: 8080,
		HostPort:      hostPort,
		HostAddress:   "127.0.0.1",
		Protocol:      "TRANSPORT_PROTOCOL_TCP",
		Exposure:      "INGRESS_EXPOSURE_GATEWAY",
	}}
}

func TestRoutesFromObservationOnlyReadyReplicas(t *testing.T) {
	replicas := []ReplicaForRoutes{
		{InferenceServiceReplicaID: "a", InferenceServiceID: "svc", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY", PortAllocations: gatewayLoopbackPort(19317)},
		{InferenceServiceReplicaID: "b", InferenceServiceID: "svc", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING", PortAllocations: gatewayLoopbackPort(19318)},
		{InferenceServiceReplicaID: "c", InferenceServiceID: "svc", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_FAILED", PortAllocations: gatewayLoopbackPort(19319)},
		{InferenceServiceReplicaID: "d", InferenceServiceID: "svc", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY"},
	}
	routes := routesFromObservation(nil, replicas)
	if len(routes) != 1 {
		t.Fatalf("routes = %d, want 1 (only the READY replica with a port)", len(routes))
	}
	if routes[0].InferenceServiceReplicaID != "a" {
		t.Fatalf("route = %+v, want replica a", routes[0])
	}
	if got := routes[0].HTTPUpstreams[testEngineUpstream]; got != "http://127.0.0.1:19317" {
		t.Fatalf("http upstreams = %v, want the one gateway port as %v", routes[0].HTTPUpstreams, testEngineUpstream)
	}
}

// A replica replacing itself is routed while the runtime it replaces still
// serves, whatever phase the replacement is in; without that, only READY
// replicas are.
func TestRoutesFromObservationRoutesAReplacedRuntimeThatStillServes(t *testing.T) {
	replicas := []ReplicaForRoutes{
		{InferenceServiceReplicaID: "restarting", InferenceServiceID: "svc", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
			PreviousRuntimeServing: true, PortAllocations: gatewayLoopbackPort(19317)},
		{InferenceServiceReplicaID: "first-deploy", InferenceServiceID: "svc", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
			PortAllocations: gatewayLoopbackPort(19318)},
	}
	routes := routesFromObservation(nil, replicas)
	if len(routes) != 1 || routes[0].InferenceServiceReplicaID != "restarting" {
		t.Fatalf("routes = %+v, want only the replica whose replaced runtime still serves", routes)
	}
	if got := routes[0].HTTPUpstreams[testEngineUpstream]; got != "http://127.0.0.1:19317" {
		t.Fatalf("http upstreams = %v, want the replaced runtime's port", routes[0].HTTPUpstreams)
	}
}

func TestRoutesFromObservationAcceptsOnlyGatewayLoopbackTCPPorts(t *testing.T) {
	// The route filter: TCP protocol, gateway exposure, loopback host
	// address — each refusal skips the replica.
	cases := map[string]ReplicaPortAllocation{
		"non-loopback host":    {HostPort: 1, HostAddress: "0.0.0.0", Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_GATEWAY"},
		"non-gateway exposure": {HostPort: 2, HostAddress: "127.0.0.1", Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_NODE"},
		"non-TCP protocol":     {HostPort: 3, HostAddress: "127.0.0.1", Protocol: "TRANSPORT_PROTOCOL_UDP", Exposure: "INGRESS_EXPOSURE_GATEWAY"},
	}
	for name, allocation := range cases {
		replicas := []ReplicaForRoutes{{
			InferenceServiceReplicaID: "a", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY",
			PortAllocations: []ReplicaPortAllocation{allocation},
		}}
		if routes := routesFromObservation(nil, replicas); len(routes) != 0 {
			t.Fatalf("%s: routes = %v, want none", name, routes)
		}
	}
	// IPv6 loopback is bracketed in the local URL.
	replicas := []ReplicaForRoutes{{
		InferenceServiceReplicaID: "a", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY",
		PortAllocations: []ReplicaPortAllocation{{HostPort: 9000, HostAddress: "::1", Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_GATEWAY"}},
	}}
	routes := routesFromObservation(nil, replicas)
	if len(routes) != 1 || routes[0].HTTPUpstreams[GatewayUpstream{Container: DirectProcessContainer}] != "http://[::1]:9000" {
		t.Fatalf("routes = %v, want the bracketed IPv6 loopback URL", routes)
	}
}

func TestRoutesFromObservationRefusesAmbiguousPorts(t *testing.T) {
	// Two loopback TCP gateway ports: the replica is refused, not silently
	// routed to an arbitrary one.
	replicas := []ReplicaForRoutes{{
		InferenceServiceReplicaID: "a", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY",
		PortAllocations: append(gatewayLoopbackPort(19317), gatewayLoopbackPort(19318)...),
	}}
	if routes := routesFromObservation(nil, replicas); len(routes) != 0 {
		t.Fatalf("routes = %v, want none for an ambiguous port set", routes)
	}
}

func TestRoutesFromObservationSortsByReplicaID(t *testing.T) {
	replicas := []ReplicaForRoutes{
		{InferenceServiceReplicaID: "z", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY", PortAllocations: gatewayLoopbackPort(1)},
		{InferenceServiceReplicaID: "a", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY", PortAllocations: gatewayLoopbackPort(2)},
		{InferenceServiceReplicaID: "m", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY", PortAllocations: gatewayLoopbackPort(3)},
	}
	routes := routesFromObservation(nil, replicas)
	if len(routes) != 3 {
		t.Fatalf("routes = %d", len(routes))
	}
	if routes[0].InferenceServiceReplicaID != "a" || routes[1].InferenceServiceReplicaID != "m" || routes[2].InferenceServiceReplicaID != "z" {
		t.Fatalf("routes are not sorted: %v", routes)
	}
}

func TestRoutesFromObservationCarriesRoutingModelID(t *testing.T) {
	replicas := []ReplicaForRoutes{
		{InferenceServiceReplicaID: "a", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY", PortAllocations: gatewayLoopbackPort(19317), RoutingModelID: "my-model"},
	}
	routes := routesFromObservation(nil, replicas)
	if routes[0].RoutingModelID != "my-model" {
		t.Fatalf("routing_model_id = %q, want my-model", routes[0].RoutingModelID)
	}
}

func TestRouteFingerprintChangesWhenRoutesChange(t *testing.T) {
	routesA := []localRoute{{InferenceServiceReplicaID: "a", HTTPUpstreams: map[GatewayUpstream]string{testEngineUpstream: "http://127.0.0.1:1"}}}
	routesB := []localRoute{{InferenceServiceReplicaID: "a", HTTPUpstreams: map[GatewayUpstream]string{testEngineUpstream: "http://127.0.0.1:2"}}}
	if fingerprint(routesA) == fingerprint(routesB) {
		t.Fatal("different routes produced the same fingerprint")
	}
	sameA := []localRoute{{InferenceServiceReplicaID: "a", HTTPUpstreams: map[GatewayUpstream]string{testEngineUpstream: "http://127.0.0.1:1"}}}
	if fingerprint(routesA) != fingerprint(sameA) {
		t.Fatal("identical routes produced different fingerprints")
	}
}

func TestRedactTextRemovesBearerTokens(t *testing.T) {
	text := "failed with Bearer eyJhbGciOiJIUzI1NiJ9.secret-token"
	redacted := redactText(text)
	if strings.Contains(redacted, "secret-token") {
		t.Fatalf("redacted = %q, want the bearer token removed", redacted)
	}
	if !strings.Contains(redacted, "Bearer [REDACTED]") {
		t.Fatalf("redacted = %q, want Bearer [REDACTED]", redacted)
	}
}

func TestRedactTextLeavesPlainText(t *testing.T) {
	text := "connection refused to gateway.example.com:8443"
	if redacted := redactText(text); redacted != text {
		t.Fatalf("redacted = %q, want unchanged", redacted)
	}
}

func TestRoutesFromObservationKeepOnlyLoopbackByteStreamPorts(t *testing.T) {
	routes := routesFromObservation(nil, []ReplicaForRoutes{{
		InferenceServiceID:        "svc-1",
		InferenceServiceReplicaID: "replica-1",
		Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_READY",
		PortAllocations: []ReplicaPortAllocation{
			{ContainerPort: 8000, HostPort: 18000, HostAddress: "127.0.0.1", Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_GATEWAY"},
			{ContainerPort: 5557, HostPort: 15557, HostAddress: "127.0.0.1", Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_BYTE_STREAM"},
			{ContainerPort: 5558, HostPort: 15558, HostAddress: "0.0.0.0", Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_BYTE_STREAM"},
			{ContainerPort: 9000, HostPort: 19000, HostAddress: "127.0.0.1", Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_HOST_LOCAL"},
		},
	}})
	if len(routes) != 1 {
		t.Fatalf("routes = %+v, want the one replica", routes)
	}
	want := map[uint32]string{5557: "127.0.0.1:15557"}
	if len(routes[0].ByteStreamPorts) != 1 || routes[0].ByteStreamPorts[5557] != want[5557] {
		t.Fatalf("byte stream ports = %v, want only the loopback one %v", routes[0].ByteStreamPorts, want)
	}
}
