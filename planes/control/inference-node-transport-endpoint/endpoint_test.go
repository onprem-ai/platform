package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const testNodeID = "6f1f2a2e-4c4e-4b8e-9d55-0c0d2c1f9a11"

var serial atomic.Int64

type authority struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
}

func newAuthority(t *testing.T) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial.Add(1)), Subject: pkix.Name{CommonName: "root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &authority{certificate: certificate, key: key}
}

// issue returns a leaf with one URI name, its PEM and its key's PEM.
func (a *authority) issue(t *testing.T, uri string, usage x509.ExtKeyUsage) (*tls.Certificate, []byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial.Add(1)), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		URIs: []*url.URL{parsed},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.certificate, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// recorded is what an upstream service saw of one call.
type recorded struct {
	path         string
	certificate  string
	forwardedFor string
	proto        string
}

// h2cService is an upstream speaking plaintext HTTP/2, like the backend's
// gRPC servers, recording every call.
func h2cService(t *testing.T, calls chan<- recorded, connections *atomic.Int64) string {
	t.Helper()
	// Both protocols, as the stack needs them: plain HTTP/2 for the gRPC
	// services, HTTP/1.1 for VictoriaMetrics' write path.
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	protocols.SetHTTP1(true)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls <- recorded{
			path: request.URL.Path, certificate: request.Header.Get(certificateHeader),
			forwardedFor: request.Header.Get(forwardedForHeader), proto: request.Proto,
		}
		_, _ = io.WriteString(writer, "served")
	}))
	server.Config.Protocols = protocols
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

type stack struct {
	hub                 *transport.TunnelHub
	upstreamConnections *atomic.Int64
	root                *authority
	node                *tls.Certificate
	nodePEM             []byte
	address             string
	calls               chan recorded
	identity            *fileIdentity
	dir                 string
}

func newStack(t *testing.T, upstreamOverride ...string) *stack {
	t.Helper()
	root := newAuthority(t)
	_, endpointPEM, endpointKey := root.issue(t, transport.TransportEndpointURI, x509.ExtKeyUsageServerAuth)
	node, nodePEM, _ := root.issue(t, transport.InferenceNodeURIPrefix+testNodeID, x509.ExtKeyUsageClientAuth)
	dir := t.TempDir()
	write := func(name string, content []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(certificateFile, endpointPEM)
	write(keyFile, endpointKey)
	write(trustBundleFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.certificate.Raw}))
	write(revokedSerialsFile, nil)
	write(readyFile, []byte("1\n"))

	calls := make(chan recorded, 16)
	upstreamConnections := &atomic.Int64{}
	upstream := h2cService(t, calls, upstreamConnections)
	if len(upstreamOverride) == 1 {
		upstream = upstreamOverride[0]
	}
	identity := newFileIdentity(dir)
	e := &endpoint{
		identity:        identity,
		upstreams:       Upstreams{Enrollment: upstream, Management: upstream, InferenceAPITunnel: upstream, Metrics: upstream},
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		hub:             transport.NewTunnelHub(),
		requestListener: "___probe___-endpoint:8461",
	}
	e.acceptor = &transport.Acceptor{Identity: identity}
	// The edge proxy in front: TLS on the inference port, HTTP/1.1, the node's
	// address written into X-Forwarded-For.
	edge := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		request.Header.Set(forwardedForHeader, "198.51.100.23")
		e.routes().ServeHTTP(writer, request)
	}))
	edge.TLS = &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}
	edge.StartTLS()
	t.Cleanup(edge.Close)
	return &stack{hub: e.hub, upstreamConnections: upstreamConnections, root: root, node: node, nodePEM: nodePEM, address: strings.TrimPrefix(edge.URL, "https://"),
		calls: calls, identity: identity, dir: dir}
}

// dial opens a node connection and an HTTP/2 client over it.
func (s *stack) dial(t *testing.T, connection transport.Connection) (*transport.Conn, *http.Transport) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dialer := &transport.Dialer{
		Address: s.address,
		DialContext: func(ctx context.Context, address string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", address)
		},
		OuterTLS: &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}, //nolint:gosec // the test edge's certificate; the inner TLS is what is tested
		Credentials: func() (transport.Credentials, error) {
			roots := x509.NewCertPool()
			roots.AddCert(s.root.certificate)
			return transport.Credentials{Certificate: s.node, ControlPlaneRoots: roots}, nil
		},
	}
	conn, err := dialer.Dial(ctx, connection)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	client := &http.Transport{Protocols: protocols, DialContext: func(context.Context, string, string) (net.Conn, error) {
		return conn, nil
	}}
	t.Cleanup(client.CloseIdleConnections)
	return conn, client
}

// answer is what a call received.
type answer struct {
	status int
	header http.Header
	body   string
}

func call(t *testing.T, client *http.Transport, method, path string, header http.Header) answer {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), method, "http://control-plane"+path, strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		request.Header[name] = values
	}
	response, err := client.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer{status: response.StatusCode, header: response.Header, body: string(body)}
}

func TestACallReachesItsServiceWithTheVerifiedCertificateAndAddress(t *testing.T) {
	s := newStack(t)
	_, client := s.dial(t, transport.ConnectionManagement)
	// A node that writes the metadata itself is overridden.
	forged := http.Header{certificateHeader: {"forged"}, forwardedForHeader: {"10.0.0.1"}}
	response := call(t, client, http.MethodPost, "/onprem_ai.platform.v1.InferenceManagementService/Connect", forged)
	if response.status != http.StatusOK {
		t.Fatalf("status %d", response.status)
	}
	seen := <-s.calls
	if seen.path != "/onprem_ai.platform.v1.InferenceManagementService/Connect" || seen.proto != "HTTP/2.0" {
		t.Fatalf("the service saw %+v", seen)
	}
	// Both decoders the services use read it back exactly.
	for name, unescape := range map[string]func(string) (string, error){
		"path": url.PathUnescape, "query": url.QueryUnescape,
	} {
		certificate, err := unescape(seen.certificate)
		if err != nil || certificate != string(s.nodePEM) {
			t.Fatalf("the service's %s decoder read certificate %q, want the node's verified certificate", name, seen.certificate)
		}
	}
	if seen.forwardedFor != "198.51.100.23" {
		t.Fatalf("the service received address %q, want the edge's", seen.forwardedFor)
	}
}

func TestEveryStreamOfOneConnectionTakesOneUpstreamConnection(t *testing.T) {
	s := newStack(t)
	_, client := s.dial(t, transport.ConnectionManagement)
	for range 3 {
		call(t, client, http.MethodPost, "/onprem_ai.platform.v1.InferenceManagementService/Connect", nil)
		<-s.calls
	}
	if got := s.upstreamConnections.Load(); got != 1 {
		t.Fatalf("three calls of one node connection opened %d upstream connections, want 1", got)
	}
	// A second node connection gets its own.
	_, second := s.dial(t, transport.ConnectionManagement)
	call(t, second, http.MethodPost, "/onprem_ai.platform.v1.InferenceManagementService/Connect", nil)
	<-s.calls
	if got := s.upstreamConnections.Load(); got != 2 {
		t.Fatalf("two node connections opened %d upstream connections, want 2", got)
	}
}

func TestTheMetricsConnectionReachesOnlyTheWritePath(t *testing.T) {
	s := newStack(t)
	_, client := s.dial(t, transport.ConnectionMetrics)
	if got := call(t, client, http.MethodGet, "/api/v1/query", nil).status; got != http.StatusNotFound {
		t.Fatalf("a query answered %d", got)
	}
	if got := call(t, client, http.MethodGet, metricsWritePath, nil).status; got != http.StatusMethodNotAllowed {
		t.Fatalf("a GET of the write path answered %d", got)
	}
	if got := call(t, client, http.MethodPost, metricsWritePath, nil).status; got != http.StatusOK {
		t.Fatalf("a write answered %d", got)
	}
	<-s.calls
}

// VictoriaMetrics speaks HTTP/1.1 only: a write reaches it as HTTP/1.1, not
// as the plain HTTP/2 the gRPC services take.
func TestAMetricsWriteReachesAnHTTP1OnlyServiceAsHTTP1(t *testing.T) {
	calls := make(chan recorded, 4)
	victoriaMetrics := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls <- recorded{path: request.URL.Path, proto: request.Proto}
		writer.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(victoriaMetrics.Close)
	s := newStack(t, strings.TrimPrefix(victoriaMetrics.URL, "http://"))
	_, client := s.dial(t, transport.ConnectionMetrics)
	if got := call(t, client, http.MethodPost, metricsWritePath, nil).status; got != http.StatusNoContent {
		t.Fatalf("a write answered %d", got)
	}
	if write := <-calls; write.path != metricsWritePath || write.proto != "HTTP/1.1" {
		t.Fatalf("VictoriaMetrics received %+v", write)
	}
}

func TestARevokedNodeCannotWriteMetrics(t *testing.T) {
	s := newStack(t)
	_, client := s.dial(t, transport.ConnectionMetrics)
	if err := os.WriteFile(filepath.Join(s.dir, revokedSerialsFile),
		[]byte(serialInNginxSpelling(s.node.Leaf)+" 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The writer renames certificates.ready after every change.
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(s.dir, readyFile), later, later); err != nil {
		t.Fatal(err)
	}
	response := call(t, client, http.MethodPost, metricsWritePath, nil)
	if response.status != http.StatusForbidden {
		t.Fatalf("a revoked node's write answered %d", response.status)
	}
	if !strings.Contains(response.body, "join it again") {
		t.Fatalf("the refusal names no next step: %q", response.body)
	}
}

func TestAnUnreachableServiceIsAnsweredInGRPC(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	_ = listener.Close()
	s := newStack(t, closed)
	_, client := s.dial(t, transport.ConnectionManagement)
	response := call(t, client, http.MethodPost, "/onprem_ai.platform.v1.InferenceManagementService/Connect", nil)
	if response.header.Get("Grpc-Status") != "14" {
		t.Fatalf("an unreachable service answered %d with headers %v", response.status, response.header)
	}
	message, err := url.PathUnescape(response.header.Get("Grpc-Message"))
	if err != nil || !strings.Contains(message, "retries on its own") {
		t.Fatalf("message %q", message)
	}
}

func TestTheHealthPathNeedsTheCertificates(t *testing.T) {
	s := newStack(t)
	e := &endpoint{identity: s.identity, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	recorder := httptest.NewRecorder()
	e.routes().ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, healthPath, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("health %d", recorder.Code)
	}
	missing := &endpoint{identity: newFileIdentity(t.TempDir()), logger: e.logger}
	recorder = httptest.NewRecorder()
	missing.routes().ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, healthPath, nil))
	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "edge-certificate-writer") {
		t.Fatalf("without certificates the health check answered %d %q", recorder.Code, recorder.Body.String())
	}
}

func TestACertificateEscapesSoBothDecodersReadIt(t *testing.T) {
	text := "-----BEGIN CERTIFICATE-----\nab+/c=\n-----END CERTIFICATE-----\n"
	escaped := escapeCertificate([]byte(text))
	if strings.ContainsAny(escaped, "+ /=\n") {
		t.Fatalf("escaped %q still holds a reserved byte", escaped)
	}
	for _, unescape := range []func(string) (string, error){url.PathUnescape, url.QueryUnescape} {
		if got, err := unescape(escaped); err != nil || got != text {
			t.Fatalf("read back %q (%v)", got, err)
		}
	}
}

func TestRevokedSerialsAreReadAsTheWriterSpellsThem(t *testing.T) {
	revoked := parseRevokedSerials("0A1B 1;\nFF 1;\n\n")
	if !revoked["0A1B"] || !revoked["FF"] || len(revoked) != 2 {
		t.Fatalf("%v", revoked)
	}
	certificate := &x509.Certificate{SerialNumber: big.NewInt(0xA1B)}
	if serialInNginxSpelling(certificate) != "0A1B" {
		t.Fatal(serialInNginxSpelling(certificate))
	}
}

// rawFrames carries gRPC messages as their bytes, so the test needs no
// generated service.
type rawFrames struct{}

func (rawFrames) Marshal(value any) ([]byte, error) { return *(value.(*[]byte)), nil }
func (rawFrames) Unmarshal(data []byte, value any) error {
	*(value.(*[]byte)) = append([]byte(nil), data...)
	return nil
}
func (rawFrames) Name() string { return "proto" }

// A real gRPC bidirectional stream crosses the endpoint both ways, message by
// message, and the service's status (a trailer) reaches the node.
func TestAGRPCStreamCrossesBothWaysWithItsStatus(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.ForceServerCodec(rawFrames{}), grpc.UnknownServiceHandler(
		func(_ any, stream grpc.ServerStream) error {
			for {
				var frame []byte
				if err := stream.RecvMsg(&frame); err != nil {
					return status.Error(codes.Aborted, "___probe___ the service ended the stream")
				}
				reply := append([]byte("echo "), frame...)
				if err := stream.SendMsg(&reply); err != nil {
					return err
				}
			}
		}))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	s := newStack(t, listener.Addr().String())
	conn, _ := s.dial(t, transport.ConnectionManagement)
	client, err := grpc.NewClient("passthrough:///control-plane",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return conn, nil }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := client.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true},
		"/onprem_ai.platform.v1.InferenceManagementService/Connect", grpc.ForceCodec(rawFrames{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"hello", "snapshot", "heartbeat"} {
		frame := []byte(text)
		if err := stream.SendMsg(&frame); err != nil {
			t.Fatal(err)
		}
		var reply []byte
		if err := stream.RecvMsg(&reply); err != nil {
			t.Fatalf("no echo of %q: %v", text, err)
		}
		if string(reply) != "echo "+text {
			t.Fatalf("echo %q", reply)
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	var none []byte
	err = stream.RecvMsg(&none)
	if status.Code(err) != codes.Aborted || !strings.Contains(status.Convert(err).Message(), "___probe___ the service ended") {
		t.Fatalf("the stream ended with %v, want the service's status", err)
	}
}
