package inferenceapitunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// reversedFixture is this node's side of one tunnel connection, served over
// an in-memory pipe, and the control plane's HTTP/2 client over the other end.
type reversedFixture struct {
	client *TunnelClient
	http   *transport.TunnelTransport
}

func newReversedFixture(t *testing.T, client *TunnelClient) *reversedFixture {
	t.Helper()
	nodeSide, controlPlaneSide := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- client.ServeConnection(ctx, nodeSide, func() []ReplicaForRoutes { return nil }, GatewayEndpoint{})
	}()
	t.Cleanup(func() {
		cancel()
		<-served
	})
	tunnel := transport.NewTunnelTransport(controlPlaneSide)
	t.Cleanup(tunnel.CloseIdleConnections)
	return &reversedFixture{client: client, http: tunnel}
}

// answer is one request's answer, its body read to the end.
type answer struct {
	status int
	header http.Header
	body   string
}

func (f *reversedFixture) send(t *testing.T, ctx context.Context, replica, path, body string, header http.Header) answer {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://inference-node"+transport.TunnelRequestPath(replica, DirectProcessContainer, testEnginePort, path), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		request.Header[name] = values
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

func routeTo(client *TunnelClient, replica, localURL string) {
	client.mu.Lock()
	defer client.mu.Unlock()
	client.localRoutes[replica] = localRoute{InferenceServiceReplicaID: replica, HTTPUpstreams: map[GatewayUpstream]string{testEngineUpstream: localURL}}
}

func TestARequestReachesTheReplicaWithItsPathQueryHeadersAndBody(t *testing.T) {
	var receivedPath, receivedQuery, receivedBody, receivedHeader string
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath, receivedQuery = r.URL.Path, r.URL.RawQuery
		receivedHeader = r.Header.Get("Content-Type") + "|" + r.Header.Get(transport.TunnelDeadlineHeader)
		body, _ := io.ReadAll(r.Body)
		receivedBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answer":42}`))
	}))
	t.Cleanup(engine.Close)
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	routeTo(client, "replica-1", engine.URL)
	fixture := newReversedFixture(t, client)

	response := fixture.send(t, context.Background(), "replica-1", "/v1/chat/completions?verbose=1", `{"model":"m"}`,
		http.Header{"Content-Type": {"application/json"},
			transport.TunnelDeadlineHeader: {time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}})
	if response.status != http.StatusOK || response.body != `{"answer":42}` {
		t.Fatalf("answered %d %q", response.status, response.body)
	}
	// The deadline header is the node's, never the engine's.
	if receivedPath != "/v1/chat/completions" || receivedQuery != "verbose=1" ||
		receivedBody != `{"model":"m"}` || receivedHeader != "application/json|" {
		t.Fatalf("the engine received %q ? %q, body %q, headers %q", receivedPath, receivedQuery, receivedBody, receivedHeader)
	}
}

func TestARequestForAReplicaThisNodeDoesNotServeIsRefusedWithTheReason(t *testing.T) {
	fixture := newReversedFixture(t, NewTunnelClient("node-1", "v1", nil, nil, nil))
	response := fixture.send(t, context.Background(), "replica-gone", "/v1/models", "", nil)
	if response.header.Get(transport.TunnelRefusalHeader) != codeReplicaNotRoutable ||
		!strings.Contains(response.body, "replica-gone is not routable on this inference node") {
		t.Fatalf("answered %d %v %q", response.status, response.header, response.body)
	}
}

// The API gateway's bound, stated in its welcome: a request beyond it is
// refused with a retryable reason naming the bound, and holds no slot.
func TestTheConcurrencyBoundRefusesTheExcessRequest(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); engine.Close() })
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	client.setRequestBound(1)
	routeTo(client, "replica-1", engine.URL)
	fixture := newReversedFixture(t, client)

	held := make(chan answer, 1)
	go func() { held <- fixture.send(t, context.Background(), "replica-1", "/v1/completions", "{}", nil) }()
	<-entered

	response := fixture.send(t, context.Background(), "replica-1", "/v1/completions", "{}", nil)
	if response.header.Get(transport.TunnelRefusalHeader) != codeRequestFailed ||
		!strings.Contains(response.body, fmt.Sprintf("maximum of %d concurrent requests", 1)) {
		t.Fatalf("the excess request answered %d %q", response.status, response.body)
	}
	release <- struct{}{}
	// The admitted answer read to its end: the node gave the slot back before
	// it ended.
	if first := <-held; first.status != http.StatusOK {
		t.Fatalf("the admitted request answered %d", first.status)
	}
	if _, admitted, _ := client.takeRequestSlot(); !admitted {
		t.Fatal("the slot was not given back after the admitted request ended")
	}
}

// A stream the control plane resets (the API gateway's client left) ends
// the engine request.
func TestAResetStreamStopsTheEngineRequest(t *testing.T) {
	entered := make(chan struct{})
	stopped := make(chan struct{})
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Answer the headers and keep the response open, as a streaming
		// engine does, until the node ends the request.
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		close(entered)
		<-r.Context().Done()
		close(stopped)
	}))
	t.Cleanup(engine.Close)
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	routeTo(client, "replica-1", engine.URL)
	fixture := newReversedFixture(t, client)

	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://inference-node"+transport.TunnelRequestPath("replica-1", DirectProcessContainer, testEnginePort, "/v1/completions"), strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	response, err := fixture.http.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("answered %d", response.StatusCode)
	}
	<-entered
	cancel()
	// The engine's request context is the join: the node ended the engine
	// request when its stream was reset.
	<-stopped
}

// echoTarget is a replica's byte-stream port: it echoes every line it reads
// back, prefixed.
func echoTarget(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				buffer := make([]byte, 1024)
				for {
					read, err := conn.Read(buffer)
					if read > 0 {
						if _, err := conn.Write(append([]byte("echo "), buffer[:read]...)); err != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return listener.Addr().String()
}

func TestAByteStreamReachesAPortDeclaredForThem(t *testing.T) {
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	client.mu.Lock()
	client.localRoutes["replica-1"] = localRoute{
		InferenceServiceReplicaID: "replica-1",
		ByteStreamPorts:           map[uint32]string{5557: echoTarget(t)},
	}
	client.mu.Unlock()
	fixture := newReversedFixture(t, client)

	stream, err := transport.OpenByteStream(context.Background(), fixture.http, "replica-1", 5557)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for _, word := range []string{"kv-event-1", "kv-event-2"} {
		if _, err := stream.Write([]byte(word)); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, len("echo ")+len(word))
		if _, err := io.ReadFull(stream, reply); err != nil {
			t.Fatal(err)
		}
		if string(reply) != "echo "+word {
			t.Fatalf("the target answered %q", reply)
		}
	}
}

func TestAByteStreamToAnyOtherTargetIsRefusedWithTheReason(t *testing.T) {
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	client.mu.Lock()
	client.localRoutes["replica-1"] = localRoute{
		InferenceServiceReplicaID: "replica-1",
		HTTPUpstreams:             map[GatewayUpstream]string{testEngineUpstream: "http://" + echoTarget(t)},
		ByteStreamPorts:           map[uint32]string{5557: echoTarget(t)},
	}
	client.mu.Unlock()
	fixture := newReversedFixture(t, client)

	cases := []struct {
		name    string
		replica string
		port    uint32
		want    string
	}{
		{"a port the replica does not declare for byte streams", "replica-1", 8000, "declares no port 8000 for byte streams"},
		{"a replica this node does not run", "replica-gone", 5557, "replica-gone on this inference node declares no port 5557"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := transport.OpenByteStream(context.Background(), fixture.http, testCase.replica, testCase.port)
			var refused *transport.ByteStreamRefusedError
			if !errors.As(err, &refused) || refused.Code != transport.ByteStreamTargetRefusedCode ||
				!strings.Contains(refused.Reason, testCase.want) {
				t.Fatalf("got %v, want the refusal naming %q", err, testCase.want)
			}
		})
	}

	// A target kind this node does not know.
	request, err := http.NewRequestWithContext(context.Background(), http.MethodConnect, "", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	request.URL = &url.URL{Scheme: "http", Host: "inference-node"}
	request.Host = "inference-node"
	request.Header.Set(transport.TunnelTargetKindHeader, "inference-node-service")
	response, err := fixture.http.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusForbidden ||
		response.Header.Get(transport.TunnelRefusalHeader) != transport.ByteStreamTargetUnknownCode {
		t.Fatalf("an unknown target kind answered %d %v", response.StatusCode, response.Header)
	}
}

// TestAConnectionThatEndsBeforeItsControlStreamEndsTheServe: the peer closes
// the connection before it opens the control stream, and ServeConnection
// returns with the reason. Which of the server's return and the connection's
// end the select sees first is the scheduler's choice; the run repeats so the
// order where the server's return wins, which once made ServeConnection wait
// for that return a second time and hang, is likely to occur.
func TestAConnectionThatEndsBeforeItsControlStreamEndsTheServe(t *testing.T) {
	for range 50 {
		client := NewTunnelClient("node-1", "v1", nil, nil, nil)
		nodeSide, controlPlaneSide := net.Pipe()
		served := make(chan error, 1)
		go func() {
			served <- client.ServeConnection(context.Background(), nodeSide, func() []ReplicaForRoutes { return nil }, GatewayEndpoint{})
		}()
		_ = controlPlaneSide.Close()
		select {
		case err := <-served:
			if err == nil || !strings.Contains(err.Error(), "before its control stream") {
				t.Fatalf("ServeConnection() = %v, want the connection's end before its control stream", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("ServeConnection did not return after its connection ended")
		}
	}
}
