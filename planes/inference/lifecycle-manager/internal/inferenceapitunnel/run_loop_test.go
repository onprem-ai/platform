// The run loop's tests: the phases connect → advertise → serve → reconnect
// → reconfigure → disable, over a real gRPC transport against the fake API
// gateway. The stream's own handshake and forwarding behavior is covered by
// stream_test.go; these tests cover what the landed code was missing — the
// loop that drives it.

package inferenceapitunnel

import (
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel/fakegateway"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// gatewaySocketPath is a unix socket path in a temporary directory nothing
// listens on: a dial target that fails at once.
func gatewaySocketPath(t *testing.T) string {
	t.Helper()
	// Avoid embedding the full test name in a sockaddr_un path.
	directory, err := os.MkdirTemp("", "sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	return filepath.Join(directory, "gateway.sock")
}

// startFakeGateway starts a fake API gateway on loopback TCP behind a fake
// machine's inference port, serving the inference node transport from the
// test root the way a control-plane machine does.
func startFakeGateway(t *testing.T, options ...fakegateway.Option) *fakegateway.Server {
	t.Helper()
	fake, err := fakegateway.Start("tcp", "127.0.0.1:0", gatewayMachine(t, nil), options...)
	if err != nil {
		t.Fatalf("could not start the fake API gateway: %v", err)
	}
	t.Cleanup(fake.Stop)
	return fake
}

// endpointFor builds the endpoint the loop dials: the URL is what the
// connection status reports, the target is what the gRPC client dials.
func endpointFor(fake *fakegateway.Server, name string) *GatewayEndpoint {
	return &GatewayEndpoint{URL: "grpcs://" + name + ":8452", GRPCTarget: fake.Target()}
}

// runTunnel starts the run loop in the background and stops it at cleanup.
func runTunnel(t *testing.T, client *TunnelClient) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// stopped closes when Run returns, whoever reads its result from done:
	// a test that receives the result itself must not leave the cleanup
	// waiting on a drained channel.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		done <- client.Run(ctx)
	}()
	t.Cleanup(func() {
		client.Stop()
		cancel()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Error("the tunnel's run loop did not end within 5 seconds of Stop")
		}
	})
	return cancel, done
}

func TestRunLoopConnectsAdvertisesAndServesThroughTheRealTransport(t *testing.T) {
	// A real HTTP server as the replica's engine.
	var receivedPath, receivedBody string
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		buffer := make([]byte, 4096)
		read, _ := r.Body.Read(buffer)
		receivedBody = string(buffer[:read])
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"answer":42}`))
	}))
	t.Cleanup(engine.Close)
	var enginePort uint32
	if _, err := fmt.Sscanf(engine.Listener.Addr().String(), "127.0.0.1:%d", &enginePort); err != nil {
		t.Fatalf("could not parse the engine port from %q", engine.Listener.Addr().String())
	}

	fake := startFakeGateway(t, fakegateway.WithRouteAcknowledgement(
		platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE))
	client := NewTunnelClient("node-run-1", "v1.0", func() []ReplicaForRoutes {
		return []ReplicaForRoutes{{
			InferenceServiceID:        "svc-1",
			InferenceServiceReplicaID: "replica-1",
			RoutingModelID:            "my-model",
			Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_READY",
			PortAllocations:           gatewayLoopbackPort(enginePort),
		}}
	}, nil, nodeCredentials(t))
	runTunnel(t, client)

	// The endpoint arrives through Reconcile, the only path that ever
	// configures the tunnel.
	client.Reconcile(endpointFor(fake, "gateway-a"))

	// Connect: the status reaches CONNECTED on the endpoint's URL.
	testwait.Eventually(t, func() bool {
		status := client.ConnectionStatus()
		return status.GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED &&
			status.GetEndpoint() == "grpcs://gateway-a:8452"
	}, "the connection to reach CONNECTED")

	// Advertise: the hello and the route set reach the gateway.
	testwait.Eventually(t, func() bool {
		hellos := fake.Hellos()
		return len(hellos) == 1 && hellos[0].GetInferenceNodeId() == "node-run-1" &&
			hellos[0].GetLifecycleManagerVersion() == "v1.0"
	}, "the hello to reach the gateway")
	testwait.Eventually(t, func() bool {
		routeSets := fake.RouteSets()
		return len(routeSets) == 1 && len(routeSets[0].GetRoutes()) == 1 &&
			routeSets[0].GetRoutes()[0].GetRoutingModelId() == "my-model"
	}, "the route set to reach the gateway")

	// The gateway's acknowledgement flips the route to ROUTABLE — what the
	// node reports on the replica's status, and what the panel reads.
	testwait.Eventually(t, func() bool {
		state, _, advertised := client.RouteStatus("replica-1")
		return advertised && state.Phase == int32(
			platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE)
	}, "the route to be acknowledged ROUTABLE")
	state, _, _ := client.RouteStatus("replica-1")
	if state.SessionID != "fake-session-1" {
		t.Fatalf("session id = %q, want the gateway's first session", state.SessionID)
	}

	// Serve: a request the gateway forwards reaches the engine and its
	// answer streams back over the tunnel.
	response, err := fake.SendRequest(context.Background(), testNodeID, "replica-1", DirectProcessContainer, testEnginePort, "POST",
		"/v1/chat/completions", []byte(`{"model":"my-model"}`), time.Time{})
	if err != nil {
		t.Fatalf("could not send the request through the fake gateway: %v", err)
	}
	if response.StatusCode != 200 {
		t.Fatalf("status code = %d (%s), want 200", response.StatusCode, response.Body)
	}
	if string(response.Body) != `{"answer":42}` {
		t.Fatalf("response body = %q, want the engine's answer", response.Body)
	}
	if receivedPath != "/v1/chat/completions" {
		t.Fatalf("the engine received path %q", receivedPath)
	}
	if !strings.Contains(receivedBody, "my-model") {
		t.Fatalf("the engine received body %q", receivedBody)
	}
}

func TestRunLoopIdlesDisconnectedUntilTheEndpointArrives(t *testing.T) {
	fake := startFakeGateway(t)
	client := NewTunnelClient("node-run-2", "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)

	// No endpoint: DISCONNECTED, and nothing dials the gateway. Both hold
	// by construction at any instant before the endpoint arrives -- the
	// status answers DISCONNECTED before the loop's first pass (its
	// no-endpoint answer), and the loop dials only when an endpoint exists
	// -- so the test waits on nothing here: a sleep could only have added
	// the window a slow runner sometimes exceeds.
	if status := client.ConnectionStatus(); status.GetPhase() !=
		platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED {
		t.Fatalf("phase = %v, want DISCONNECTED before any endpoint", status.GetPhase())
	}
	if opened := fake.StreamsOpened(); opened != 0 {
		t.Fatalf("streams opened = %d, want 0 while no endpoint is configured", opened)
	}

	// The endpoint arrives through Reconcile and the loop connects.
	client.Reconcile(endpointFor(fake, "gateway-late"))
	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() ==
			platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED
	}, "the connection to reach CONNECTED after the late endpoint")
}

func TestRunLoopReconfiguresOnEndpointChange(t *testing.T) {
	fakeA := startFakeGateway(t, fakegateway.WithRouteAcknowledgement(
		platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE))
	fakeB := startFakeGateway(t, fakegateway.WithRouteAcknowledgement(
		platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE))
	client := NewTunnelClient("node-run-3", "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)

	client.Reconcile(endpointFor(fakeA, "gateway-a"))
	testwait.Eventually(t, func() bool {
		return len(fakeA.SessionIDs()) == 1
	}, "the first endpoint to connect")

	// The endpoint changes: the loop drops the first connection at once and
	// connects to the new endpoint without waiting out a backoff — the
	// reconfigure branch.
	client.Reconcile(endpointFor(fakeB, "gateway-b"))
	testwait.Eventually(t, func() bool {
		return len(fakeB.SessionIDs()) == 1
	}, "the second endpoint to connect")
	if status := client.ConnectionStatus(); status.GetEndpoint() != "grpcs://gateway-b:8452" {
		t.Fatalf("endpoint = %q, want the second gateway's URL", status.GetEndpoint())
	}

	// The first gateway saw exactly one connection: the reconfigure ended
	// it, and the loop never went back. Once the second endpoint is
	// connected and current, no path reopens the first -- the loop retries
	// the endpoint it holds, which the status above says is the second --
	// so the count is asserted the moment that state is observed, not after
	// a sleep sized to hope.
	if sessions := len(fakeA.SessionIDs()); sessions != 1 {
		t.Fatalf("the first gateway saw %d sessions, want 1 (no reconnect after the reconfigure)", sessions)
	}
	if sessions := len(fakeB.SessionIDs()); sessions != 1 {
		t.Fatalf("the second gateway saw %d sessions, want 1", sessions)
	}
}

func TestRunLoopReconnectsWhenTheStreamBreaks(t *testing.T) {
	// The gateway closes the tunnel right after the welcome, and holds the
	// next session before its welcome: the loop reconnects at once (a
	// served connection resets the backoff), and the status the break left
	// is read while the reconnect waits on the held session. Polling for the
	// FAILED phase while every session closed at once raced the loop, which
	// leaves FAILED for CONNECTING within microseconds (#172).
	fake := startFakeGateway(t, fakegateway.WithCloseAfterWelcome(), fakegateway.WithSessionsHeldFrom(2))
	client := NewTunnelClient("node-run-4", "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)

	client.Reconcile(endpointFor(fake, "gateway-break"))

	// The second session is the reconnect.
	testwait.Eventually(t, func() bool {
		return len(fake.SessionIDs()) >= 2
	}, "the loop to reconnect after the break")

	// The reconnect is held before its welcome, so the loop waits in
	// CONNECTING on it, and the status still names why it is reconnecting:
	// the break, reported honestly with its complete reason.
	testwait.Eventually(t, func() bool {
		status := client.ConnectionStatus()
		return status.GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTING &&
			strings.Contains(status.GetError().GetMessage(), "API gateway closed the inference API tunnel")
	}, "the reconnect to carry the reason of the break")
	status := client.ConnectionStatus()
	if status.GetError().GetCode() != codeConnectionFailed {
		t.Fatalf("error code = %q, want %q", status.GetError().GetCode(), codeConnectionFailed)
	}
	if !status.GetError().GetRetryable() {
		t.Fatal("the connection-failed error should be retryable")
	}
}

func TestRunLoopMarksRoutesNotRoutableWhenTheConnectionBreaks(t *testing.T) {
	fake := startFakeGateway(t, fakegateway.WithRouteAcknowledgement(
		platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE))
	client := NewTunnelClient("node-run-5", "v1", func() []ReplicaForRoutes {
		return []ReplicaForRoutes{{
			InferenceServiceID:        "svc-1",
			InferenceServiceReplicaID: "replica-1",
			Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_READY",
			PortAllocations:           gatewayLoopbackPort(19317),
		}}
	}, nil, nodeCredentials(t))
	runTunnel(t, client)

	client.Reconcile(endpointFor(fake, "gateway-lost"))
	testwait.Eventually(t, func() bool {
		state, _, advertised := client.RouteStatus("replica-1")
		return advertised && state.Phase == int32(
			platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE)
	}, "the route to be acknowledged ROUTABLE")

	// The gateway dies: the loop marks the advertised route not routable
	// with the connection-lost reason and reports the failure.
	fake.Stop()
	// The whole state the test means, waited as one: the phase flips
	// NOT_ROUTABLE the instant the loop notices the break, but the
	// connection-lost code and message land with the stream's own error
	// handling -- a moment later on a fast runner. Waiting for the phase
	// alone asserted the intermediate state where the message was still
	// the re-advertise attempt's "not connected" wording.
	testwait.Eventually(t, func() bool {
		state, _, advertised := client.RouteStatus("replica-1")
		return advertised &&
			state.Phase == int32(platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ROUTABLE) &&
			state.ErrorCode == codeConnectionLost &&
			strings.Contains(state.ErrorMessage, "connection to the API gateway ended")
	}, "the route to become NOT_ROUTABLE with the connection-lost reason")
	state, _, _ := client.RouteStatus("replica-1")
	if state.ErrorCode != codeConnectionLost {
		t.Fatalf("error code = %q, want %q", state.ErrorCode, codeConnectionLost)
	}
	if !strings.Contains(state.ErrorMessage, "connection to the API gateway ended") {
		t.Fatalf("error message = %q, want the connection-lost reason", state.ErrorMessage)
	}
	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED
	}, "the FAILED status after the connection broke")
}

func TestRunLoopDisablesWhenTheEndpointIsRemoved(t *testing.T) {
	fake := startFakeGateway(t, fakegateway.WithRouteAcknowledgement(
		platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE))
	client := NewTunnelClient("node-run-6", "v1", func() []ReplicaForRoutes {
		return []ReplicaForRoutes{{
			InferenceServiceID:        "svc-1",
			InferenceServiceReplicaID: "replica-1",
			Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_READY",
			PortAllocations:           gatewayLoopbackPort(19317),
		}}
	}, nil, nodeCredentials(t))
	runTunnel(t, client)

	client.Reconcile(endpointFor(fake, "gateway-disabled"))
	testwait.Eventually(t, func() bool {
		state, _, advertised := client.RouteStatus("replica-1")
		return advertised && state.Phase == int32(
			platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE)
	}, "the route to be acknowledged ROUTABLE")

	// First the gateway dies, so the loop is between attempts holding its
	// advertised routes: the break marks them not routable with the
	// connection-lost reason.
	fake.Stop()
	testwait.Eventually(t, func() bool {
		state, _, advertised := client.RouteStatus("replica-1")
		return advertised && state.Phase == int32(
			platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ROUTABLE) &&
			state.ErrorCode == codeConnectionLost
	}, "the route to become NOT_ROUTABLE after the connection broke")

	// Then the control plane disables the API gateway connection: the
	// endpoint reaches the tunnel as nil, the routes flip to the
	// gateway-disabled reason, and the loop idles disconnected instead of
	// retrying the dead gateway.
	client.Reconcile(nil)
	testwait.Eventually(t, func() bool {
		state, _, advertised := client.RouteStatus("replica-1")
		return advertised && state.Phase == int32(
			platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ROUTABLE) &&
			state.ErrorCode == codeGatewayDisabled
	}, "the route to carry the gateway-disabled reason")
	state, _, _ := client.RouteStatus("replica-1")
	if state.ErrorMessage != "The control plane disabled the API gateway connection" {
		t.Fatalf("error message = %q", state.ErrorMessage)
	}
	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() ==
			platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED
	}, "the status to reach DISCONNECTED after the disable")

	// The disabled endpoint is the invariant preventing another dial. The
	// snapshot/wakeup ordering is exercised directly in the tests below.
}

func TestEndpointSnapshotPreservesAChangeBeforeTheWait(t *testing.T) {
	client := NewTunnelClient("___probe___node", "v1", nil, nil, nodeCredentials(t))
	client.configurationChange <- struct{}{} // a stale notification
	if endpoint := client.takeEndpoint(); endpoint != nil {
		t.Fatalf("initial endpoint = %v, want nil", endpoint)
	}
	next := &GatewayEndpoint{URL: "grpcs://___probe___.invalid:8452", GRPCTarget: "___probe___.invalid:8452"}
	// Force a reconfigure between the disconnected snapshot and its wait.
	client.Reconcile(next)
	select {
	case <-client.configurationChange:
	default:
		t.Fatal("the endpoint change lost its wakeup before the loop could wait")
	}
	if got := client.takeEndpoint(); !endpointsEqual(got, next) {
		t.Fatalf("next endpoint = %v, want %v", got, next)
	}
	select {
	case <-client.configurationChange:
		t.Fatal("a notification already represented by the snapshot remained queued")
	default:
	}
}

func TestAnObsoleteEndpointIsCancelledBeforeDialing(t *testing.T) {
	client := NewTunnelClient("___probe___node", "v1", nil, nil, nodeCredentials(t))
	endpoint := &GatewayEndpoint{URL: "grpcs://___probe___.invalid:8452", GRPCTarget: "___probe___.invalid:8452"}
	client.Reconcile(endpoint)
	selected := client.takeEndpoint()
	client.Reconcile(nil) // force removal between selection and connection setup
	if err := client.connectOnce(t.Context(), selected); !errors.Is(err, context.Canceled) {
		t.Fatalf("obsolete attempt = %v, want cancellation before any network call", err)
	}
	if phase := client.ConnectionStatus().GetPhase(); phase == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTING {
		t.Fatal("an obsolete attempt advertised CONNECTING")
	}
}

func TestRunLoopReportsTheCompleteReasonWhenTheGatewayIsUnreachable(t *testing.T) {
	// A socket path nothing listens on: every attempt fails at the dial.
	deadTarget := "unix:" + gatewaySocketPath(t)
	client := NewTunnelClient("node-run-7", "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)

	client.Reconcile(&GatewayEndpoint{URL: "grpcs://dead-gateway:8452", GRPCTarget: deadTarget})

	testwait.Eventually(t, func() bool {
		status := client.ConnectionStatus()
		return status.GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED
	}, "the FAILED status for the unreachable gateway")
	status := client.ConnectionStatus()
	if status.GetError().GetCode() != codeConnectionFailed {
		t.Fatalf("error code = %q, want %q", status.GetError().GetCode(), codeConnectionFailed)
	}
	if !status.GetError().GetRetryable() {
		t.Fatal("the connection-failed error should be retryable")
	}
	// The endpoint the node was attempting rides the status, so the
	// operator can name which gateway is unreachable.
	if status.GetEndpoint() != "grpcs://dead-gateway:8452" {
		t.Fatalf("endpoint = %q, want the unreachable gateway's URL", status.GetEndpoint())
	}
	// The complete reason survives the boundary: the operation the node was
	// attempting and the operating system's own refusal, never a bare error
	// class.
	message := status.GetError().GetMessage()
	if !strings.Contains(message, "the inference API tunnel to the API gateway") {
		t.Fatalf("error message = %q, want the operation the node was attempting", message)
	}
	if !strings.Contains(message, "no such file or directory") {
		t.Fatalf("error message = %q, want the dial failure's own reason preserved", message)
	}
	if !strings.Contains(message, ": ") {
		t.Fatalf("error message = %q, want the exception class and detail preserved", message)
	}
}

func TestRunLoopCountsEachServedConnectionEndByItsCode(t *testing.T) {
	// The gateway closes every stream right after the welcome: each connection
	// is served and ends, and the node's counter must move once per end with
	// the clean close's own code -- a disruption between two scrapes must not
	// be able to hide the way it could in a sampled gauge.
	fake := startFakeGateway(t, fakegateway.WithCloseAfterWelcome())
	client := NewTunnelClient("node-ends-1", "v1.0", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)
	client.Reconcile(endpointFor(fake, "gateway-a"))

	testwait.Eventually(t, func() bool {
		return client.ConnectionEnds()["gateway_closed"] >= 2
	}, "two served connection ends to be counted as gateway_closed")
	for code := range client.ConnectionEnds() {
		if code != "gateway_closed" {
			t.Fatalf("a clean close was counted under code %q", code)
		}
	}
}

func TestTheNodeAbandonsAnEngineRequestAtTheGatewaysDeadline(t *testing.T) {
	// An engine that never answers: without the deadline the node would wait
	// for it for as long as the connection lived, generating for a client the
	// gateway had already given up on.
	release := make(chan struct{})
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); engine.Close() })
	var enginePort uint32
	if _, err := fmt.Sscanf(engine.Listener.Addr().String(), "127.0.0.1:%d", &enginePort); err != nil {
		t.Fatalf("could not parse the engine port from %q", engine.Listener.Addr().String())
	}
	fake := startFakeGateway(t, fakegateway.WithRouteAcknowledgement(
		platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE))
	client := NewTunnelClient("node-deadline-1", "v1.0", func() []ReplicaForRoutes {
		return []ReplicaForRoutes{{
			InferenceServiceID:        "svc-1",
			InferenceServiceReplicaID: "replica-1",
			RoutingModelID:            "my-model",
			Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_READY",
			PortAllocations:           gatewayLoopbackPort(enginePort),
		}}
	}, nil, nodeCredentials(t))
	runTunnel(t, client)
	client.Reconcile(endpointFor(fake, "gateway-a"))
	testwait.Eventually(t, func() bool {
		state, _, advertised := client.RouteStatus("replica-1")
		return advertised && state.Phase == int32(
			platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE)
	}, "the route to be acknowledged ROUTABLE")

	response, err := fake.SendRequest(context.Background(), testNodeID, "replica-1", DirectProcessContainer, testEnginePort, "POST",
		"/v1/chat/completions", []byte(`{}`), time.Now().Add(200*time.Millisecond))
	if err != nil {
		t.Fatalf("could not send the request: %v", err)
	}
	if response.Refusal != codeRequestDeadlineExceeded {
		t.Fatalf("answer = %d %q (refusal %q), want the request abandoned at its deadline",
			response.StatusCode, response.Body, response.Refusal)
	}
}

// TestARemovedNodesTunnelStopsReconnectingAndSaysSo: the API gateway refuses
// the tunnel with the reason INFERENCE_NODE_REMOVED; the run loop ends with
// ErrInferenceNodeRemoved after that one attempt instead of retrying, and
// the connection status and the routes carry the removal in the operator's
// words.
func TestARemovedNodesTunnelStopsReconnectingAndSaysSo(t *testing.T) {
	fake := startFakeGateway(t, fakegateway.WithRefusal(nodeidentity.RefusalStatus(
		codes.PermissionDenied, nodeidentity.ReasonInferenceNodeRemoved,
		"This inference node (node-removed-1) was removed from the control plane.",
		map[string]string{"inference_node_id": "node-removed-1"})))
	client := NewTunnelClient("node-removed-1", "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	_, done := runTunnel(t, client)

	client.Reconcile(endpointFor(fake, "gateway-removed"))

	select {
	case err := <-done:
		if !errors.Is(err, ErrInferenceNodeRemoved) {
			t.Fatalf("Run() = %v, want ErrInferenceNodeRemoved", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run loop kept going after the removal")
	}
	if opened := fake.StreamsOpened(); opened != 1 {
		t.Fatalf("the node opened %d tunnels, want exactly 1: a removal is not retried", opened)
	}
	status := client.ConnectionStatus()
	if status.GetPhase() != platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED {
		t.Fatalf("phase = %s, want FAILED", status.GetPhase())
	}
	if status.GetError().GetCode() != codeInferenceNodeRemoved || status.GetError().GetRetryable() {
		t.Fatalf("error = %+v, want the non-retryable removal", status.GetError())
	}
	if !strings.Contains(status.GetError().GetMessage(), "run onprem-ai-node connect with a new join token") {
		t.Fatalf("error message = %q, want the way back", status.GetError().GetMessage())
	}
}

// TestATunnelRefusalMessageAloneIsNotReadAsARemoval: a status whose message
// starts with the removal's old code spelling, and carries no ErrorInfo, is
// not the removal: the loop keeps reconnecting. Reading the code back out
// of the message fails this test.
func TestATunnelRefusalMessageAloneIsNotReadAsARemoval(t *testing.T) {
	fake := startFakeGateway(t, fakegateway.WithRefusal(
		status.Error(codes.PermissionDenied, "inference-node-removed: inference node removed")))
	client := NewTunnelClient("node-removed-2", "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)

	client.Reconcile(endpointFor(fake, "gateway-message-only"))

	// The wait observes exactly what the assertion reads: the second
	// stream opening does not imply the second refusal was recorded yet (the
	// CONNECTING write that clears the error lands between them, and a read
	// racing that gap sees no error at all), so both facts -- the loop
	// reconnected AND the refusal is recorded as a connection failure -- are
	// one condition, and the observed value is the asserted value. The
	// backoff window between the refusal and the next retry keeps the pair
	// observably true for the wait to find.
	var code string
	testwait.Eventually(t, func() bool {
		code = client.ConnectionStatus().GetError().GetCode()
		return fake.StreamsOpened() >= 2 && code == codeConnectionFailed
	},
		"the loop to reconnect after a refusal that carries no reason, and record it as a connection failure")
	if code != codeConnectionFailed {
		t.Fatalf("error code = %q, want %q: the message alone is not a removal", code, codeConnectionFailed)
	}
}

// The hello says which machine the node meant to reach (the topology's id
// for the address it dialled), and the welcome's API gateway reaches the
// statuses: one entry for it in the connection status and in each route's
// status, equal to the combined status the older readers read.
func TestTheTunnelNamesTheMachineItDialledAndReportsTheAPIGatewayThatAnswered(t *testing.T) {
	const machine = "4cbf4a5d-a831-4ed5-8d0f-7f5738559e13"
	fake := startFakeGateway(t, fakegateway.WithAPIGatewayMachine(machine),
		fakegateway.WithRouteAcknowledgement(platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE))
	client := NewTunnelClient("node-gateway-1", "v1", readyReplicaObservation, nil, nodeCredentials(t))
	runTunnel(t, client)

	endpoint := endpointFor(fake, "gateway-named")
	endpoint.DialedControlPlaneNodeID = machine
	client.Reconcile(endpoint)

	testwait.Eventually(t, func() bool {
		hellos := fake.Hellos()
		return len(hellos) == 1 && hellos[0].GetDialedControlPlaneNodeId() == machine
	}, "the hello to name the machine the node dialled")
	testwait.Eventually(t, func() bool {
		status := client.ConnectionStatus()
		entries := status.GetInferenceGatewayConnections()
		return status.GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED &&
			len(entries) == 1 && entries[0].GetApiGatewayControlPlaneNodeId() == machine &&
			entries[0].GetPhase() == status.GetPhase() && entries[0].GetEndpoint() == status.GetEndpoint()
	}, "the connection status to carry the API gateway's entry")
	if status := client.ConnectionStatus(); status.GetApiGatewayControlPlaneNodeId() != "" {
		t.Fatalf("the combined connection status names an API gateway: %+v", status)
	}
	testwait.Eventually(t, func() bool {
		state, apiGateway, advertised := client.RouteStatus("replica-1")
		return advertised && apiGateway == machine && state.Phase == int32(
			platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE)
	}, "the route to be acknowledged by the named API gateway")
}

// A node that dialled an address it knows no machine for names none, and an
// API gateway that names none leaves both lists empty: the statuses read as
// with one API gateway.
func TestATunnelWithNoMachineOnEitherSideReportsNoEntries(t *testing.T) {
	fake := startFakeGateway(t,
		fakegateway.WithRouteAcknowledgement(platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE))
	client := NewTunnelClient("node-gateway-2", "v1", readyReplicaObservation, nil, nodeCredentials(t))
	runTunnel(t, client)
	client.Reconcile(endpointFor(fake, "gateway-unnamed"))

	testwait.Eventually(t, func() bool {
		state, _, advertised := client.RouteStatus("replica-1")
		return advertised && state.Phase == int32(
			platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE)
	}, "the route to be acknowledged")
	if hello := fake.Hellos()[0]; hello.GetDialedControlPlaneNodeId() != "" {
		t.Fatalf("the hello names a machine: %+v", hello)
	}
	if entries := client.ConnectionStatus().GetInferenceGatewayConnections(); len(entries) != 0 {
		t.Fatalf("entries = %+v, want none", entries)
	}
	if _, apiGateway, _ := client.RouteStatus("replica-1"); apiGateway != "" {
		t.Fatalf("the route names API gateway %q, want none", apiGateway)
	}
}

// The address led to another machine's API gateway: the refusal is reported
// with its own code and the API gateway's message, and the loop keeps
// retrying, unlike a removal.
func TestATunnelThatReachedAnotherAPIGatewayIsReportedAndRetried(t *testing.T) {
	const message = "An inference node dialled an address the control plane announced for " +
		"control-plane machine ___probe___-b, but the connection reached the API gateway on " +
		"control-plane machine ___probe___-a."
	fake := startFakeGateway(t, fakegateway.WithRefusal(nodeidentity.RefusalStatus(
		codes.FailedPrecondition, nodeidentity.ReasonInferenceAPITunnelReachedAnotherAPIGateway,
		message, map[string]string{
			"api_gateway_control_plane_node_id": "___probe___-a",
			"dialed_control_plane_node_id":      "___probe___-b",
		})))
	client := NewTunnelClient("node-gateway-3", "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)
	elsewhere := endpointFor(fake, "gateway-elsewhere")
	elsewhere.DialedControlPlaneNodeID = "___probe___-b"
	client.Reconcile(elsewhere)

	var detail *platformv1.ErrorDetail
	testwait.Eventually(t, func() bool {
		detail = client.ConnectionStatus().GetError()
		return fake.StreamsOpened() >= 2 && detail.GetCode() == codeReachedAnotherAPIGateway
	}, "the loop to retry the refused address and report the refusal with its code")
	want := message + " (the inference node dialled grpcs://gateway-elsewhere:8452, " +
		"announced for control-plane machine ___probe___-b)"
	if !detail.GetRetryable() || detail.GetMessage() != want {
		t.Fatalf("error = %+v, want the API gateway's message and the address dialled, retryable", detail)
	}
}

// A welcome's API gateway belongs to the address it answered on: moving the
// tunnel to another address forgets it until that address answers.
func TestMovingToAnotherAddressForgetsTheAPIGatewayTheOldOneNamed(t *testing.T) {
	const machine = "4cbf4a5d-a831-4ed5-8d0f-7f5738559e13"
	named := startFakeGateway(t, fakegateway.WithAPIGatewayMachine(machine))
	held := startFakeGateway(t, fakegateway.WithSessionsHeldFrom(1))
	client := NewTunnelClient("node-gateway-4", "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)
	client.Reconcile(endpointFor(named, "gateway-named"))
	testwait.Eventually(t, func() bool {
		return len(client.ConnectionStatus().GetInferenceGatewayConnections()) == 1
	}, "the named API gateway's entry")

	client.Reconcile(endpointFor(held, "gateway-held"))
	if entries := client.ConnectionStatus().GetInferenceGatewayConnections(); len(entries) != 0 {
		t.Fatalf("entries = %+v after moving to another address, want none", entries)
	}
}
