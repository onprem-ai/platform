package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// gatewayCall is what the fake API gateway's tunnel service saw.
type gatewayCall struct {
	method      string
	certificate string
	endpoint    string
	frames      []string
}

// fakeTunnelGateway is the API gateway's tunnel service: it answers the
// node's first frame with "welcome", records what it read, and ends the call
// with the scripted status once the node sends "bye".
func fakeTunnelGateway(t *testing.T, end error) (string, <-chan gatewayCall) {
	t.Helper()
	calls := make(chan gatewayCall, 1)
	server := grpc.NewServer(grpc.ForceServerCodec(rawFrames{}), grpc.UnknownServiceHandler(
		func(_ any, stream grpc.ServerStream) error {
			method, _ := grpc.MethodFromServerStream(stream)
			incoming, _ := metadata.FromIncomingContext(stream.Context())
			call := gatewayCall{method: method}
			if values := incoming.Get(certificateHeader); len(values) > 0 {
				call.certificate = values[0]
			}
			if values := incoming.Get(transport.TunnelEndpointMetadata); len(values) > 0 {
				call.endpoint = values[0]
			}
			defer func() { calls <- call }()
			for {
				var frame []byte
				if err := stream.RecvMsg(&frame); err != nil {
					return err
				}
				call.frames = append(call.frames, string(frame))
				if string(frame) == "bye" {
					return end
				}
				reply := []byte("welcome")
				if err := stream.SendMsg(&reply); err != nil {
					return err
				}
			}
		}))
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String(), calls
}

// nodeTunnelServer is the inference node's side of a tunnel connection: the
// HTTP/2 server. The control stream sends "hello", reads one frame and sends
// "bye", then reads the status in the trailers; a request to a replica is
// answered with what it asked for.
type nodeTunnelServer struct {
	mu       sync.Mutex
	received []string
	trailer  http.Header
	done     chan struct{}
}

func (n *nodeTunnelServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path != transport.TunnelControlPath {
		tunnelRequest, _ := transport.TunnelRequestOfPath(request.URL.EscapedPath())
		body, _ := io.ReadAll(request.Body)
		_, _ = io.WriteString(writer, fmt.Sprintf("replica %s container %s port %d answered %s %s %s",
			tunnelRequest.InferenceServiceReplicaID, tunnelRequest.Container, tunnelRequest.Port,
			request.Method, tunnelRequest.EnginePath, body))
		return
	}
	defer close(n.done)
	writer.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(writer)
	_ = controller.EnableFullDuplex()
	for _, frame := range []string{"hello", "bye"} {
		if err := transport.WriteTunnelFrame(writer, []byte(frame)); err != nil {
			return
		}
		_ = controller.Flush()
		if frame == "bye" {
			break
		}
		got, err := transport.ReadTunnelFrame(request.Body)
		if err != nil {
			return
		}
		n.mu.Lock()
		n.received = append(n.received, string(got))
		n.mu.Unlock()
	}
	_, _ = io.Copy(io.Discard, request.Body)
	n.mu.Lock()
	n.trailer = request.Trailer.Clone()
	n.mu.Unlock()
}

// serveNode serves the node's side on a dialled tunnel connection.
func serveNode(t *testing.T, conn *transport.Conn, node *nodeTunnelServer) {
	t.Helper()
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Handler: node, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(newOneConnListener(conn)) }()
	t.Cleanup(func() { _ = server.Close() })
}

func TestTheTunnelsControlStreamReachesTheGatewayAndItsStatusReachesTheNode(t *testing.T) {
	gateway, calls := fakeTunnelGateway(t, status.Error(codes.PermissionDenied, "___probe___ removed"))
	s := newStack(t, gateway)
	conn, _ := s.dial(t, transport.ConnectionInferenceAPITunnel)
	node := &nodeTunnelServer{done: make(chan struct{})}
	serveNode(t, conn, node)

	call := <-calls
	<-node.done
	if call.method != transport.TunnelGatewayMethod {
		t.Fatalf("the gateway was called at %q", call.method)
	}
	if strings.Join(call.frames, ",") != "hello,bye" {
		t.Fatalf("the gateway read %v", call.frames)
	}
	if call.endpoint != "___probe___-endpoint:8461" || !strings.Contains(call.certificate, "BEGIN%20CERTIFICATE") {
		t.Fatalf("the gateway call carried endpoint %q, certificate %q", call.endpoint, call.certificate)
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	if strings.Join(node.received, ",") != "welcome" {
		t.Fatalf("the node read %v", node.received)
	}
	if node.trailer.Get(transport.TunnelStatusTrailer) != "7" ||
		!strings.Contains(node.trailer.Get(transport.TunnelMessageTrailer), "removed") {
		t.Fatalf("the node read the status %v", node.trailer)
	}
}

func TestARequestFromTheGatewayReachesTheNodesReplica(t *testing.T) {
	gateway, _ := fakeTunnelGateway(t, nil)
	s := newStack(t, gateway)
	conn, _ := s.dial(t, transport.ConnectionInferenceAPITunnel)
	node := &nodeTunnelServer{done: make(chan struct{})}
	serveNode(t, conn, node)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.hub.Connected(ctx, testNodeID); err != nil {
		t.Fatalf("the node's tunnel never registered: %v", err)
	}
	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost,
		transport.TunnelRequestPath("replica-7", "engine", 8080, "/v1/chat/completions"), strings.NewReader("{}"))
	request.Header.Set(transport.TunnelNodeHeader, testNodeID)
	recorder := httptest.NewRecorder()
	s.hub.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || recorder.Body.String() != "replica replica-7 container engine port 8080 answered POST /v1/chat/completions {}" {
		t.Fatalf("answered %d %q", recorder.Code, recorder.Body.String())
	}

	request = httptest.NewRequestWithContext(context.Background(), http.MethodPost,
		transport.TunnelRequestPath("replica-7", "engine", 8080, "/v1/chat/completions"), nil)
	request.Header.Set(transport.TunnelNodeHeader, "___probe___-another-node")
	other := httptest.NewRecorder()
	s.hub.ServeHTTP(other, request)
	if other.Code != http.StatusServiceUnavailable || other.Header().Get(transport.TunnelRefusalHeader) != transport.TunnelNotConnectedCode {
		t.Fatalf("a request for an unconnected node answered %d %v", other.Code, other.Header())
	}
}
