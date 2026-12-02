package telemetry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
)

type relayIdentity struct {
	certificate *tls.Certificate
	roots       *x509.CertPool
}

func (r relayIdentity) Certificate() (*tls.Certificate, error) { return r.certificate, nil }
func (r relayIdentity) InferenceNodeRoots() *x509.CertPool     { return r.roots }

// receivedWrite is one write the fake machine's metrics service received.
type receivedWrite struct {
	path       string
	connection transport.Connection
	nodeID     string
	encoding   string
	body       string
}

// metricsMachine is a control-plane machine's inference port for the
// metrics connection: the edge's TLS, the transport endpoint, and an
// HTTP/2 service standing in for VictoriaMetrics' write path, recording
// every write with the node the inner TLS authenticated. It answers the
// machine's address and the node identity it issued.
func metricsMachine(t *testing.T) (string, nodeidentity.Directory, <-chan receivedWrite) {
	t.Helper()
	dataDirectory := t.TempDir()
	identity, authority := nodeIdentity(t, dataDirectory)
	edgeCertificate, err := authority.ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	endpointCertificate, err := authority.ServerCertificate(transport.TransportEndpointURI)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(authority.Certificate)
	acceptor := &transport.Acceptor{Identity: relayIdentity{certificate: &endpointCertificate, roots: roots}}
	writes := make(chan receivedWrite, 4)
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	var mu sync.Mutex
	var accepted []*transport.AcceptedConn
	edge := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := acceptor.Accept(writer, request)
		if err != nil {
			return
		}
		mu.Lock()
		accepted = append(accepted, conn)
		mu.Unlock()
		service := &http.Server{
			Protocols:         protocols,
			ReadHeaderTimeout: 5 * time.Second,
			Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				body, _ := io.ReadAll(request.Body)
				writes <- receivedWrite{path: request.URL.Path, connection: conn.Connection(), nodeID: conn.InferenceNodeID,
					encoding: request.Header.Get("Content-Encoding"), body: string(body)}
				writer.WriteHeader(http.StatusNoContent)
			}),
		}
		go func() { _ = service.Serve(&singleConn{conn: conn, done: conn.Done()}) }()
	}))
	edge.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{edgeCertificate},
		NextProtos: []string{"http/1.1"}}
	edge.StartTLS()
	t.Cleanup(func() {
		edge.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range accepted {
			_ = conn.Close()
		}
	})
	return strings.TrimPrefix(edge.URL, "https://"), identity, writes
}

// singleConn hands one connection to a server, then waits for it to end.
type singleConn struct {
	conn  net.Conn
	done  <-chan struct{}
	taken bool
	mu    sync.Mutex
}

func (s *singleConn) Accept() (net.Conn, error) {
	s.mu.Lock()
	if !s.taken {
		s.taken = true
		s.mu.Unlock()
		return s.conn, nil
	}
	s.mu.Unlock()
	<-s.done
	return nil, net.ErrClosed
}

func (s *singleConn) Close() error   { return nil }
func (s *singleConn) Addr() net.Addr { return s.conn.LocalAddr() }

// A write vmagent sends to the relay reaches the control-plane machine's
// metrics service over the inference node transport's metrics connection,
// with the node authenticated inside, the body and its encoding intact.
func TestTheRelayCarriesAWriteOverTheMetricsConnection(t *testing.T) {
	address, identity, writes := metricsMachine(t)
	relay := NewMetricsRelay(identity, nil)
	relay.FollowControlPlaneMachine(address)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serveMetricsRelay(ctx, relay, listener) }()
	t.Cleanup(func() {
		cancel()
		<-served
		relay.RefreshCredentials()
	})

	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+listener.Addr().String()+metricsWritePath, strings.NewReader("___probe___ samples"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Encoding", "snappy")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("the relay answered %d, want the service's 204", response.StatusCode)
	}
	write := <-writes
	if write.path != metricsWritePath || write.connection != transport.ConnectionMetrics ||
		write.nodeID != "00000000-0000-4000-8000-0000000000f2" || write.encoding != "snappy" ||
		write.body != "___probe___ samples" {
		t.Fatalf("the machine received %+v", write)
	}
}

// Before the node reached a control-plane machine, a write is refused with
// a status vmagent retries on; any other path is not the relay's.
func TestTheRelayRefusesUntilItKnowsAMachine(t *testing.T) {
	relay := NewMetricsRelay(nodeidentity.In(t.TempDir()), nil)
	recorder := httptest.NewRecorder()
	relay.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodPost, metricsWritePath, nil))
	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "not connected") {
		t.Fatalf("answered %d %q", recorder.Code, recorder.Body.String())
	}
	recorder = httptest.NewRecorder()
	relay.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/query", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("a query answered %d", recorder.Code)
	}
}

// A machine that cannot be reached is answered 502 with the reason, which
// vmagent logs and retries.
func TestTheRelayNamesAnUnreachableMachine(t *testing.T) {
	dataDirectory := t.TempDir()
	identity, _ := nodeIdentity(t, dataDirectory)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	_ = listener.Close()
	relay := NewMetricsRelay(identity, nil)
	relay.FollowControlPlaneMachine(closed)
	recorder := httptest.NewRecorder()
	relay.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodPost, metricsWritePath,
		strings.NewReader("x")))
	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), closed) {
		t.Fatalf("answered %d %q", recorder.Code, recorder.Body.String())
	}
}
