package inferenceapitunnel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	tunnelv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// fakeGatewayStream is a controllable gRPC bidi stream.
type fakeGatewayStream struct {
	mu          sync.Mutex
	inbound     chan *tunnelv1.GatewayTunnelMessage // what the gateway sends
	sent        []*tunnelv1.NodeTunnelMessage       // what the node sent
	recvBlocked chan struct{}                       // closed when Recv should return EOF
}

func newFakeGatewayStream() *fakeGatewayStream {
	return &fakeGatewayStream{
		inbound:     make(chan *tunnelv1.GatewayTunnelMessage, 16),
		recvBlocked: make(chan struct{}),
	}
}

// Send records what the node sent. A live API gateway sends its own
// heartbeat every interval; the fake answers each of the node's heartbeats
// with one instead, so a scripted silence in a test is never read as a dead
// peer.
func (s *fakeGatewayStream) Send(message *tunnelv1.NodeTunnelMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, message)
	if beat := message.GetHeartbeat(); beat != nil {
		select {
		case s.inbound <- &tunnelv1.GatewayTunnelMessage{
			Payload: &tunnelv1.GatewayTunnelMessage_Heartbeat{Heartbeat: &tunnelv1.TunnelHeartbeat{Sequence: beat.GetSequence()}},
		}:
		default:
		}
	}
	return nil
}

func (s *fakeGatewayStream) Recv() (*tunnelv1.GatewayTunnelMessage, error) {
	select {
	case message := <-s.inbound:
		return message, nil
	case <-s.recvBlocked:
		return nil, fmt.Errorf("stream closed")
	}
}

func (s *fakeGatewayStream) send(message *tunnelv1.GatewayTunnelMessage) {
	s.inbound <- message
}

func (s *fakeGatewayStream) close() {
	close(s.recvBlocked)
}

func (s *fakeGatewayStream) sentMessages() []*tunnelv1.NodeTunnelMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*tunnelv1.NodeTunnelMessage(nil), s.sent...)
}

// waitForSent waits until the node has sent at least n messages.
func (s *fakeGatewayStream) waitForSent(t *testing.T, n int, description string) []*tunnelv1.NodeTunnelMessage {
	t.Helper()
	testwait.Eventually(t, func() bool { return len(s.sentMessages()) >= n }, description)
	return s.sentMessages()
}

func readyReplicaObservation() []ReplicaForRoutes {
	return []ReplicaForRoutes{{
		InferenceServiceID:        "svc-1",
		InferenceServiceReplicaID: "replica-1",
		RoutingModelID:            "my-model",
		Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_READY",
		PortAllocations:           gatewayLoopbackPort(19317),
	}}
}

func TestStreamHandlerHandshakeAndRouteAdvertisement(t *testing.T) {
	client := NewTunnelClient("node-1", "v1.0", readyReplicaObservation, nil, nil)
	stream := newFakeGatewayStream()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Run the handler in a goroutine; it will block on Recv after the
	// handshake and route advertisement.
	handlerDone := make(chan error, 1)
	go func() {
		handlerDone <- client.HandleStream(ctx, stream, readyReplicaObservation, GatewayEndpoint{}, nil)
	}()

	// The gateway sends the welcome.
	stream.send(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_Welcome{
			Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-1"},
		},
	})

	// The node sends: the hello, then the route set.
	messages := stream.waitForSent(t, 2, "hello + route set")

	// The first message is the hello.
	hello, ok := messages[0].Payload.(*tunnelv1.NodeTunnelMessage_Hello)
	if !ok {
		t.Fatalf("first message = %T, want the hello", messages[0].Payload)
	}
	if hello.Hello.GetInferenceNodeId() != "node-1" {
		t.Fatalf("node id = %q", hello.Hello.GetInferenceNodeId())
	}
	if hello.Hello.GetLifecycleManagerVersion() != "v1.0" {
		t.Fatalf("version = %q", hello.Hello.GetLifecycleManagerVersion())
	}

	// The second message is the route set.
	routeSet, ok := messages[1].Payload.(*tunnelv1.NodeTunnelMessage_RouteSet)
	if !ok {
		t.Fatalf("second message = %T, want the route set", messages[1].Payload)
	}
	if routeSet.RouteSet.GetRouteSetRevision() != 1 {
		t.Fatalf("revision = %d, want 1", routeSet.RouteSet.GetRouteSetRevision())
	}
	if len(routeSet.RouteSet.GetRoutes()) != 1 {
		t.Fatalf("routes = %d, want 1", len(routeSet.RouteSet.GetRoutes()))
	}
	route := routeSet.RouteSet.GetRoutes()[0]
	if route.GetInferenceServiceReplicaId() != "replica-1" {
		t.Fatalf("replica = %q", route.GetInferenceServiceReplicaId())
	}
	if route.GetRoutingModelId() != "my-model" {
		t.Fatalf("model = %q", route.GetRoutingModelId())
	}
	// The protocols and paths are fixed.
	if len(route.GetProtocols()) != 3 {
		t.Fatalf("protocols = %v", route.GetProtocols())
	}
	if len(route.GetPaths()) != 1 || route.GetPaths()[0] != "/" {
		t.Fatalf("paths = %v", route.GetPaths())
	}

	// The route status is REGISTERING until the gateway acknowledges it.
	state, _, ok := client.RouteStatus("replica-1")
	if !ok || state.SessionID != "session-1" {
		t.Fatalf("route status = %+v", state)
	}
	if state.Phase != int32(tunnelv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_REGISTERING) {
		t.Fatalf("route phase = %d, want REGISTERING (%d)", state.Phase,
			tunnelv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_REGISTERING)
	}

	// Clean up.
	stream.close()
	<-handlerDone
}

func TestStreamHandlerAcceptsRouteSetResult(t *testing.T) {
	client := NewTunnelClient("node-1", "v1", readyReplicaObservation, nil, nil)
	stream := newFakeGatewayStream()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	handlerDone := make(chan error, 1)
	go func() {
		handlerDone <- client.HandleStream(ctx, stream, readyReplicaObservation, GatewayEndpoint{}, nil)
	}()

	stream.send(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_Welcome{
			Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-1"},
		},
	})
	stream.waitForSent(t, 2, "hello + route set")

	// The gateway acknowledges the route as ROUTABLE — the phase the real
	// gateway's tunnel server acks an accepted route with.
	stream.send(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_RouteSetResult{
			RouteSetResult: &tunnelv1.InferenceGatewayRouteSetResult{
				RouteSetRevision: 1,
				Routes: []*tunnelv1.InferenceGatewayRouteResult{{
					InferenceServiceId:        "svc-1",
					InferenceServiceReplicaId: "replica-1",
					Phase:                     3, // INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE
				}},
			},
		},
	})

	// Wait for the acknowledgement's actual result.
	testwait.Eventually(t, func() bool {
		state, _, ok := client.RouteStatus("replica-1")
		return ok && state.Phase == 3
	}, "the route acknowledgement to become ROUTABLE")
	state, _, ok := client.RouteStatus("replica-1")
	if !ok || state.Phase != 3 {
		t.Fatalf("route status = %+v, want phase 3 (ROUTABLE)", state)
	}

	stream.close()
	<-handlerDone
}

// TestAServedStreamEndsWrappedAsServedSoTheRunLoopResetsItsBackoff: the
// run loop's backoff reset rides the served marker on the connection's
// end — a stream that completed its handshake resets the backoff to the
// floor, and one that never completed it does not. Without the wrapping,
// one outage would pin the maximum and every later reconnect, a gateway
// restart weeks later included, would pay the accumulated 24-36s window
// instead of reconnecting at the ~1s floor.
func TestAServedStreamEndsWrappedAsServedSoTheRunLoopResetsItsBackoff(t *testing.T) {
	client := NewTunnelClient("node-1", "v1.0", nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	servedStream := newFakeGatewayStream()
	handlerDone := make(chan error, 1)
	go func() {
		handlerDone <- client.HandleStream(ctx, servedStream, func() []ReplicaForRoutes { return nil }, GatewayEndpoint{}, nil)
	}()
	servedStream.send(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_Welcome{
			Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-1"},
		},
	})
	testwait.Eventually(t, func() bool { return len(servedStream.sentMessages()) >= 1 }, "the node sent its hello")
	servedStream.close()

	select {
	case err := <-handlerDone:
		var served *servedConnectionError
		if !errors.As(err, &served) {
			t.Fatalf("a served stream's end = %v (%T), want it wrapped as served so the run loop resets its backoff", err, err)
		}
		if served.err == nil {
			t.Fatal("the served wrap lost the underlying end's reason")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("HandleStream did not return after the gateway closed the served stream")
	}

	// A handshake that never completed is not a served connection: the
	// gateway closing before the welcome must stay unwrapped, or a flaky
	// handshake would reset the backoff like a served connection.
	unservedStream := newFakeGatewayStream()
	unservedDone := make(chan error, 1)
	go func() {
		unservedDone <- client.HandleStream(ctx, unservedStream, func() []ReplicaForRoutes { return nil }, GatewayEndpoint{}, nil)
	}()
	unservedStream.close()
	select {
	case err := <-unservedDone:
		var served *servedConnectionError
		if errors.As(err, &served) {
			t.Fatal("a stream that never completed its handshake must not count as served")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("HandleStream did not return after the gateway closed before the welcome")
	}
}

// TestUnacknowledgedRoutesConvertToMissingAckWithinTheBoundedWait pins the
// REGISTERING timeout: a route-set the gateway never acknowledged once sat
// REGISTERING forever — on a silently dead path the node reported
// CONNECTED and its routes unacknowledged for TCP's whole retransmission
// window. The bounded wait converts the revision's REGISTERING routes to
// the missing-ack failure (retryable), and a late acknowledgement still
// overwrites the failure with better news.
func TestUnacknowledgedRoutesConvertToMissingAckWithinTheBoundedWait(t *testing.T) {
	client := NewTunnelClient("node-1", "v1.0", readyReplicaObservation, nil, nil)
	stream := newFakeGatewayStream()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	handlerDone := make(chan error, 1)
	go func() {
		handlerDone <- client.HandleStream(ctx, stream, readyReplicaObservation, GatewayEndpoint{}, nil)
	}()
	stream.send(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_Welcome{
			Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-1"},
		},
	})
	// The route set is sent; the gateway stays silent — no
	// acknowledgement ever arrives.
	_ = stream.waitForSent(t, 2, "hello + the unacknowledged route set")

	// Within the bounded wait (plus a margin a loaded runner cannot
	// exceed against a 10s bound), the route converts: FAILED with the
	// missing-ack code, retryable.
	deadline := time.After(routeAckTimeout + 15*time.Second)
	for {
		state, _, ok := client.RouteStatus("replica-1")
		if ok && state.Phase == int32(tunnelv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_FAILED) {
			if state.ErrorCode != codeRouteAckMissing {
				t.Fatalf("the unacknowledged route's code = %q, want the missing-ack code", state.ErrorCode)
			}
			if !state.Retryable {
				t.Fatal("the missing-ack failure must be retryable; the next route-set revision retries it")
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("the unacknowledged route never converted: %+v", state)
		case <-time.After(50 * time.Millisecond):
		}
	}

	// A late acknowledgement still lands: the failure is overwritten with
	// the gateway's better news.
	stream.send(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_RouteSetResult{
			RouteSetResult: &tunnelv1.InferenceGatewayRouteSetResult{
				RouteSetRevision: 1,
				Routes: []*tunnelv1.InferenceGatewayRouteResult{{
					InferenceServiceReplicaId: "replica-1",
					Phase:                     3, // INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE
				}},
			},
		},
	})
	testwait.Eventually(t, func() bool {
		state, _, _ := client.RouteStatus("replica-1")
		return state.Phase == int32(tunnelv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE)
	}, "the late acknowledgement to overwrite the missing-ack failure")

	stream.close()
	<-handlerDone
}
