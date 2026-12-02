package transport

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// echoNode is an inference node's side of a tunnel connection that serves
// one byte stream target, replica-1's port 5557, echoing what it reads; any
// other target is refused the way the lifecycle manager refuses it.
func echoNode(t *testing.T) *TunnelTransport {
	t.Helper()
	nodeSide, controlPlaneSide := net.Pipe()
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Protocols: protocols, Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodConnect || request.Header.Get(TunnelTargetReplicaHeader) != "replica-1" ||
			request.Header.Get(TunnelTargetPortHeader) != "5557" {
			writer.Header().Set(TunnelRefusalHeader, ByteStreamTargetRefusedCode)
			http.Error(writer, "___probe___ not declared for byte streams", http.StatusForbidden)
			return
		}
		writer.WriteHeader(http.StatusOK)
		controller := http.NewResponseController(writer)
		_ = controller.Flush()
		_ = controller.EnableFullDuplex()
		buffer := make([]byte, 1024)
		for {
			read, err := request.Body.Read(buffer)
			if read > 0 {
				_, _ = writer.Write(append([]byte("echo "), buffer[:read]...))
				_ = controller.Flush()
			}
			if err != nil {
				return
			}
		}
	})}
	listener := &pipeListener{conn: nodeSide, next: make(chan net.Conn, 1), done: make(chan struct{})}
	listener.next <- nodeSide
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	tunnel := NewTunnelTransport(controlPlaneSide)
	t.Cleanup(tunnel.CloseIdleConnections)
	return tunnel
}

type pipeListener struct {
	conn net.Conn
	next chan net.Conn
	done chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.next:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}
func (l *pipeListener) Addr() net.Addr { return l.conn.LocalAddr() }

// connectThroughHub opens a byte stream the way a control-plane component
// does: an HTTP/2 CONNECT to the transport endpoint's request listener.
// hubStream is a byte stream as its opener holds it.
type hubStream struct {
	status int
	header http.Header
	body   io.Reader
	toNode *io.PipeWriter
}

func connectThroughHub(t *testing.T, hubURL, node, replica, port string) hubStream {
	t.Helper()
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	client := &http.Transport{Protocols: protocols}
	t.Cleanup(client.CloseIdleConnections)
	body, writer := io.Pipe()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodConnect, hubURL, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(TunnelNodeHeader, node)
	request.Header.Set(TunnelTargetKindHeader, string(TargetKindReplicaPort))
	request.Header.Set(TunnelTargetReplicaHeader, replica)
	request.Header.Set(TunnelTargetPortHeader, port)
	response, err := client.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return hubStream{status: response.StatusCode, header: response.Header, body: response.Body, toNode: writer}
}

func hubServer(t *testing.T, hub *TunnelHub) string {
	t.Helper()
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	server := httptest.NewUnstartedServer(hub)
	server.Config.Protocols = protocols
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

func TestAByteStreamCrossesTheHubToTheNodesTarget(t *testing.T) {
	hub := NewTunnelHub()
	hub.Register("node-1", echoNode(t))
	stream := connectThroughHub(t, hubServer(t, hub), "node-1", "replica-1", "5557")
	if stream.status != http.StatusOK {
		t.Fatalf("the byte stream answered %d", stream.status)
	}
	for _, word := range []string{"kv-event-1", "kv-event-2"} {
		if _, err := stream.toNode.Write([]byte(word)); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, len("echo ")+len(word))
		if _, err := io.ReadFull(stream.body, reply); err != nil {
			t.Fatal(err)
		}
		if string(reply) != "echo "+word {
			t.Fatalf("the target answered %q", reply)
		}
	}
	_ = stream.toNode.Close()
}

func TestTheHubPassesTheNodesRefusalOfAByteStream(t *testing.T) {
	hub := NewTunnelHub()
	hub.Register("node-1", echoNode(t))
	url := hubServer(t, hub)

	refused := connectThroughHub(t, url, "node-1", "replica-1", "8000")
	body, _ := io.ReadAll(refused.body)
	if refused.status != http.StatusForbidden || refused.header.Get(TunnelRefusalHeader) != ByteStreamTargetRefusedCode ||
		!strings.Contains(string(body), "not declared for byte streams") {
		t.Fatalf("an undeclared port answered %d %v %q", refused.status, refused.header, body)
	}
	absent := connectThroughHub(t, url, "node-2", "replica-1", "5557")
	if absent.status != http.StatusServiceUnavailable || absent.header.Get(TunnelRefusalHeader) != TunnelNotConnectedCode {
		t.Fatalf("a node with no tunnel answered %d %v", absent.status, absent.header)
	}
}
