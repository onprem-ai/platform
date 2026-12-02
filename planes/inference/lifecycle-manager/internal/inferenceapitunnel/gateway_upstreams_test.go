package inferenceapitunnel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// namedEngine answers every request with its own name and the path it got.
func namedEngine(t *testing.T, name string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, name+" "+request.URL.EscapedPath())
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// sendTo sends one request to a container port of a replica.
func (f *reversedFixture) sendTo(t *testing.T, replica, container string, port uint32, path string) answer {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://inference-node"+transport.TunnelRequestPath(replica, container, port, path), strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	response, err := f.http.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	read, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer{status: response.StatusCode, header: response.Header, body: string(read)}
}

// A replica with two containers the API gateway reaches: each request goes
// to the container and port its path names, with the engine path as sent
// (#214).
func TestEachRequestReachesTheContainerPortItNames(t *testing.T) {
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	client.mu.Lock()
	client.localRoutes["replica-1"] = localRoute{
		InferenceServiceReplicaID: "replica-1",
		HTTPUpstreams: map[GatewayUpstream]string{
			{Container: "engine", Port: 8080}: namedEngine(t, "llm"),
			{Container: "parser", Port: 9000}: namedEngine(t, "parser"),
		},
		ByteStreamPorts:     map[uint32]string{5557: echoTarget(t)},
		ByteStreamUpstreams: map[GatewayUpstream]bool{{Container: "engine", Port: 5557}: true},
	}
	client.mu.Unlock()
	fixture := newReversedFixture(t, client)

	if got := fixture.sendTo(t, "replica-1", "engine", 8080, "/v1/chat/completions"); got.status != http.StatusOK || got.body != "llm /v1/chat/completions" {
		t.Fatalf("engine/8080 answered %d %q", got.status, got.body)
	}
	if got := fixture.sendTo(t, "replica-1", "parser", 9000, "/api/v2/parse"); got.body != "parser /api/v2/parse" {
		t.Fatalf("parser/9000 answered %q", got.body)
	}
	// An engine path that looks like a container and port, and an escaped
	// one, reach the engine as sent.
	if got := fixture.sendTo(t, "replica-1", "parser", 9000, "/engine/8080/x"); got.body != "parser /engine/8080/x" {
		t.Fatalf("answered %q, want the engine path /engine/8080/x", got.body)
	}
	if got := fixture.sendTo(t, "replica-1", "parser", 9000, "/files/a%2Fb"); got.body != "parser /files/a%2Fb" {
		t.Fatalf("answered %q, want the escaped engine path kept", got.body)
	}

	cases := map[string]struct {
		container    string
		port         uint32
		code, reason string
	}{
		"a port the gateway does not reach": {"engine", 8081, codeGatewayUpstreamUnknown, "engine/8081 is not a port the API gateway reaches on it; its ports for requests are engine/8080, parser/9000"},
		"a container the replica lacks":     {"other", 8080, codeGatewayUpstreamUnknown, "other/8080 is not a port the API gateway reaches on it"},
		"an engine event port":              {"engine", 5557, codeGatewayUpstreamNotHTTP, "engine/5557 is an engine event port"},
		"an encoded slash in the container": {"par%2Fser", 9000, codeGatewayUpstreamUnknown, "par%2Fser/9000 is not a port"},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			got := fixture.sendTo(t, "replica-1", testCase.container, testCase.port, "/v1/x")
			if got.status != http.StatusNotFound || got.header.Get(transport.TunnelRefusalHeader) != testCase.code {
				t.Fatalf("answered %d %q (%s), want 404 %q", got.status, got.header.Get(transport.TunnelRefusalHeader), got.body, testCase.code)
			}
			if !strings.Contains(got.body, testCase.reason) {
				t.Fatalf("reason = %q, want it to say %q", got.body, testCase.reason)
			}
		})
	}
}

// Every gateway port is reached by its container and port; an unnamed port
// beside others is refused rather than guessed.
func TestRoutesFromObservationReachesEachGatewayPortByItsContainer(t *testing.T) {
	port := func(containerPort uint32, container string) ReplicaPortAllocation {
		return ReplicaPortAllocation{ContainerPort: containerPort, HostPort: containerPort + 30000, HostAddress: "127.0.0.1",
			Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_GATEWAY", ContainerName: container}
	}
	ready := func(ports ...ReplicaPortAllocation) []ReplicaForRoutes {
		return []ReplicaForRoutes{{InferenceServiceReplicaID: "a", Phase: "INFERENCE_SERVICE_REPLICA_PHASE_READY", PortAllocations: ports}}
	}
	routes := routesFromObservation(nil, ready(port(8080, "engine"), port(9000, "parser")))
	if len(routes) != 1 || routes[0].HTTPUpstreams[GatewayUpstream{Container: "engine", Port: 8080}] != "http://127.0.0.1:38080" ||
		routes[0].HTTPUpstreams[GatewayUpstream{Container: "parser", Port: 9000}] != "http://127.0.0.1:39000" {
		t.Fatalf("routes = %+v, want both containers' ports", routes)
	}
	if routes := routesFromObservation(nil, ready(port(8080, "engine"), port(9000, ""))); len(routes) != 0 {
		t.Fatalf("an unnamed gateway port beside another: routes = %+v, want the replica not advertised", routes)
	}
}
