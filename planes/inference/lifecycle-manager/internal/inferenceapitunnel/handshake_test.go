package inferenceapitunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"google.golang.org/protobuf/proto"

	tunnelv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// shortHandshake shortens the handshake deadline for one test.
func shortHandshake(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := handshakeTimeout
	handshakeTimeout = timeout
	t.Cleanup(func() { handshakeTimeout = previous })
}

// serveOverPipe serves one connection over an in-memory pipe and answers
// the control plane's end of it and the serve's result.
func serveOverPipe(t *testing.T, client *TunnelClient) (net.Conn, <-chan error) {
	t.Helper()
	nodeSide, controlPlaneSide := net.Pipe()
	served := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		served <- client.ServeConnection(context.Background(), nodeSide,
			func() []ReplicaForRoutes { return nil }, GatewayEndpoint{URL: "grpcs://gateway.example.com:443"})
	}()
	// Registered after the test's overrides of the package's timings, so it
	// runs before they are restored: the serve has returned by then and
	// reads none of them again.
	t.Cleanup(func() {
		_ = controlPlaneSide.Close()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("ServeConnection did not return after its connection was closed")
		}
	})
	return controlPlaneSide, served
}

// awaitServeEnd joins the serve; the bound only turns a hang into a failure.
func awaitServeEnd(t *testing.T, served <-chan error) error {
	t.Helper()
	select {
	case err := <-served:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("ServeConnection did not return: the handshake deadline did not end the connection")
		return nil
	}
}

// A connection that is up but never gets its control stream ends at the
// handshake deadline with a reason naming it, so the run loop connects again
// (issue 95: the tunnel logged "retrying" once and then waited forever).
func TestAConnectionWithoutAControlStreamEndsAtTheHandshakeDeadline(t *testing.T) {
	shortHandshake(t, 50*time.Millisecond)
	_, served := serveOverPipe(t, NewTunnelClient("node-1", "v1", nil, nil, nil))
	err := awaitServeEnd(t, served)
	var timedOut *handshakeTimeoutError
	if !errors.As(err, &timedOut) {
		t.Fatalf("ServeConnection() = %v, want the handshake deadline's reason", err)
	}
	if timedOut.endpoint != "grpcs://gateway.example.com:443" {
		t.Fatalf("the reason names %q, want the endpoint", timedOut.endpoint)
	}
}

// openTestControlStream opens the control stream as the API gateway does,
// through the control plane's HTTP/2 client.
func openTestControlStream(t *testing.T, controlPlaneSide net.Conn) (*io.PipeWriter, io.Reader) {
	t.Helper()
	tunnel := transport.NewTunnelTransport(controlPlaneSide)
	t.Cleanup(tunnel.CloseIdleConnections)
	return openControlStreamOn(t, tunnel)
}

// openControlStreamOn opens the control stream on a transport the test
// also sends requests through.
func openControlStreamOn(t *testing.T, tunnel *transport.TunnelTransport) (*io.PipeWriter, io.Reader) {
	t.Helper()
	body, toNode := io.Pipe()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://inference-node"+transport.TunnelControlPath, body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := tunnel.RoundTrip(request) //nolint:bodyclose // closed by the cleanup below
	if err != nil {
		t.Fatalf("the node did not open the tunnel's control stream: %v", err)
	}
	t.Cleanup(func() {
		_ = toNode.Close()
		_ = response.Body.Close()
	})
	return toNode, response.Body
}

func readNodeMessage(t *testing.T, fromNode io.Reader) *tunnelv1.NodeTunnelMessage {
	t.Helper()
	frame, err := transport.ReadTunnelFrame(fromNode)
	if err != nil {
		t.Fatalf("the tunnel's control stream ended: %v", err)
	}
	message := &tunnelv1.NodeTunnelMessage{}
	if err := proto.Unmarshal(frame, message); err != nil {
		t.Fatal(err)
	}
	return message
}

// A control stream that opens but never carries the welcome ends at the
// deadline too: the node's heartbeat starts only with the welcome, so
// nothing else would ever end it.
func TestAControlStreamWithoutAWelcomeEndsAtTheHandshakeDeadline(t *testing.T) {
	shortHandshake(t, 200*time.Millisecond)
	controlPlaneSide, served := serveOverPipe(t, NewTunnelClient("node-1", "v1", nil, nil, nil))
	_, fromNode := openTestControlStream(t, controlPlaneSide)
	if hello := readNodeMessage(t, fromNode).GetHello(); hello == nil {
		t.Fatal("the node's first message was not its hello")
	}
	err := awaitServeEnd(t, served)
	var timedOut *handshakeTimeoutError
	if !errors.As(err, &timedOut) {
		t.Fatalf("ServeConnection() = %v, want the handshake deadline's reason", err)
	}
}

// A welcomed connection outlives the handshake deadline: the deadline
// bounds the handshake only, never a serving connection.
func TestAWelcomedConnectionOutlivesTheHandshakeDeadline(t *testing.T) {
	shortHandshake(t, 50*time.Millisecond)
	previousInterval := heartbeatInterval
	heartbeatInterval = 40 * time.Millisecond
	t.Cleanup(func() { heartbeatInterval = previousInterval })
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	controlPlaneSide, served := serveOverPipe(t, client)
	toNode, fromNode := openTestControlStream(t, controlPlaneSide)
	readNodeMessage(t, fromNode) // the hello
	welcome, err := proto.Marshal(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_Welcome{
			Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-1"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.WriteTunnelFrame(toNode, welcome); err != nil {
		t.Fatal(err)
	}
	// Past the deadline the stream still carries the node's messages: its
	// heartbeats arrive every interval, from a connection still serving.
	for range 2 {
		for readNodeMessage(t, fromNode).GetHeartbeat() == nil {
		}
	}
	select {
	case err := <-served:
		t.Fatalf("a welcomed connection ended: %v", err)
	default:
	}
}
