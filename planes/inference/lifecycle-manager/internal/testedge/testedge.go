// Package testedge is the control plane's inference port as tests run it:
// the edge proxy and the inference node transport endpoint in one listener
// (contracts/inference-node-transport.md). It terminates the outer TLS 1.3
// with the machine's certificate, accepts the WebSocket upgrade at
// /inference-node/v1/connect/<connection>, ends the inner TLS with the
// endpoint's certificate (urn:onprem-ai:inference-node-transport-endpoint,
// from the control plane's root) and the node's certificate, and routes
// every gRPC call by its path to a plain HTTP/2 (h2c) backend, passing the
// verified certificate in a header it always overwrites
// (x-inference-node-certificate, the URL-escaped PEM) with the caller's
// address in x-forwarded-for. The inner TLS checks the certificate the way
// the endpoint does: required on every connection but enrollment, chained to
// the client roots. It records the TLS server name (SNI) every outer
// ClientHello carried and every inner handshake, so a test asserts what the
// node sent. It is test infrastructure, never a deployment mode.
package testedge

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// certificateHeader is the metadata key the endpoint passes the verified
// inference node certificate in, URL-escaped PEM; it removes any value the
// caller sent.
const certificateHeader = "x-inference-node-certificate"

// forwardedForHeader is the metadata key the endpoint passes the caller's
// address in.
const forwardedForHeader = "x-forwarded-for"

// The gRPC paths a control-plane machine routes, by prefix.
const (
	PathEnrollInferenceNode = "/onprem_ai.platform.v1.InferenceNodeEnrollmentService/EnrollInferenceNode"
	PathLeaveInferenceNode  = "/onprem_ai.platform.v1.InferenceNodeEnrollmentService/LeaveInferenceNode"
	PathManagement          = "/onprem_ai.platform.v1.InferenceManagementService/"
	PathByteStream          = "/google.bytestream.ByteStream/"
	PathInferenceAPITunnel  = "/onprem_ai.platform.v1.InferenceTunnelService/"
)

// Config is one edge.
type Config struct {
	// Address to listen on; empty picks a free loopback port.
	Address string
	// Certificate is the edge proxy's certificate (the outer TLS), its chain
	// after the leaf.
	Certificate tls.Certificate
	// EndpointCertificate is the transport endpoint's certificate (the inner
	// TLS), the control plane's root after the leaf.
	EndpointCertificate tls.Certificate
	// ClientRoots verify a presented inference node certificate.
	ClientRoots *x509.CertPool
	// OnHandshake, when set, is called for every connection the edge
	// accepted: the outer handshake's facts and the inner TLS's.
	OnHandshake func(Handshake)
}

// Handshake is one connection the edge accepted, read from its own side.
type Handshake struct {
	// ServerName is the outer TLS server name the node sent.
	ServerName string
	// Version and CurveID are the inner TLS's: the encryption the node's
	// traffic actually travels under.
	Version uint16
	CurveID tls.CurveID
	// Connection is the logical connection the node opened.
	Connection transport.Connection
	// ClientCertificate is the verified inference node certificate, nil for
	// enrollment.
	ClientCertificate *x509.Certificate
}

type route struct {
	backend                  string
	requireClientCertificate bool
}

// Edge is one running edge.
type Edge struct {
	listener    net.Listener
	server      *http.Server
	acceptor    *transport.Acceptor
	onHandshake func(Handshake)

	mu          sync.Mutex
	routes      map[string]route
	serverNames []string
	upstreams   map[string]*grpc.ClientConn
	accepted    map[*transport.AcceptedConn]struct{}
	closed      bool
	hub         *transport.TunnelHub
}

type staticIdentity struct {
	certificate *tls.Certificate
	roots       *x509.CertPool
}

func (s staticIdentity) Certificate() (*tls.Certificate, error) { return s.certificate, nil }
func (s staticIdentity) InferenceNodeRoots() *x509.CertPool     { return s.roots }

// Start starts an edge with no routes.
func Start(config Config) (*Edge, error) {
	address := config.Address
	if address == "" {
		address = "127.0.0.1:0"
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("could not listen for the test edge: %w", err)
	}
	endpointCertificate := config.EndpointCertificate
	edge := &Edge{
		listener:    listener,
		onHandshake: config.OnHandshake,
		acceptor: &transport.Acceptor{Identity: staticIdentity{
			certificate: &endpointCertificate, roots: config.ClientRoots,
		}},
		routes:    map[string]route{},
		upstreams: map[string]*grpc.ClientConn{},
		accepted:  map[*transport.AcceptedConn]struct{}{},
		hub:       transport.NewTunnelHub(),
	}
	outer := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{config.Certificate},
		NextProtos:   []string{"http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			edge.mu.Lock()
			edge.serverNames = append(edge.serverNames, hello.ServerName)
			edge.mu.Unlock()
			return nil, nil
		},
	}
	edge.server = &http.Server{
		Handler:           http.HandlerFunc(edge.accept),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         outer,
	}
	go func() { _ = edge.server.ServeTLS(listener, "", "") }()
	return edge, nil
}

// Address is the edge's dialable address: the control-plane machine's
// address and inference port, as an inference node dials it.
func (e *Edge) Address() string { return e.listener.Addr().String() }

// Route passes calls whose path starts with pathPrefix to backend (a plain
// HTTP/2 gRPC host:port); requireClientCertificate refuses a call that came
// without a verified inference node certificate. The longest matching prefix
// wins.
func (e *Edge) Route(pathPrefix, backend string, requireClientCertificate bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.routes[pathPrefix] = route{backend: backend, requireClientCertificate: requireClientCertificate}
}

// ServerNames are the outer TLS server names of every ClientHello the edge
// read, in order ("" for a connection that sent none).
func (e *Edge) ServerNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.serverNames...)
}

// bridgeTunnel serves an inference API tunnel connection the way the
// transport endpoint does: the reversed roles, and the control stream passed
// to the routed gateway. The node's requests are registered in the hub the
// endpoint serves the API gateway from.
func (e *Edge) bridgeTunnel(accepted *transport.AcceptedConn) {
	defer func() {
		e.mu.Lock()
		delete(e.accepted, accepted)
		e.mu.Unlock()
		_ = accepted.Close()
	}()
	target, ok := e.match(transport.TunnelGatewayMethod)
	if !ok || accepted.InferenceNodeCertificate == nil {
		return
	}
	node := transport.NewTunnelTransport(accepted)
	defer node.CloseIdleConnections()
	withdraw := e.hub.Register(accepted.InferenceNodeID, node)
	defer withdraw()
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	gateway := &http.Transport{Protocols: protocols}
	defer gateway.CloseIdleConnections()
	metadata := http.Header{}
	metadata.Set(certificateHeader, url.QueryEscape(string(pem.EncodeToMemory(
		&pem.Block{Type: "CERTIFICATE", Bytes: accepted.InferenceNodeCertificate.Raw}))))
	metadata.Set(forwardedForHeader, "127.0.0.1")
	_ = transport.TunnelBridge{Node: node, Gateway: gateway, GatewayAddress: target.backend, Metadata: metadata}.
		Run(context.Background())
}

// Close stops accepting and cuts every connection the edge carries: the
// control-plane machine is gone.
func (e *Edge) Close() {
	e.mu.Lock()
	e.closed = true
	upstreams := e.upstreams
	e.upstreams = map[string]*grpc.ClientConn{}
	accepted := e.accepted
	e.accepted = map[*transport.AcceptedConn]struct{}{}
	e.mu.Unlock()
	_ = e.server.Close()
	for conn := range accepted {
		_ = conn.Close()
	}
	for _, connection := range upstreams {
		_ = connection.Close()
	}
}

// accept takes one node connection: the upgrade, the inner TLS, then a
// gRPC server over it that proxies every call.
func (e *Edge) accept(writer http.ResponseWriter, request *http.Request) {
	accepted, err := e.acceptor.Accept(writer, request)
	if err != nil {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		_ = accepted.Close()
		return
	}
	e.accepted[accepted] = struct{}{}
	e.mu.Unlock()
	if e.onHandshake != nil {
		state := accepted.ConnectionState()
		serverName := ""
		if request.TLS != nil {
			serverName = request.TLS.ServerName
		}
		e.onHandshake(Handshake{
			ServerName:        serverName,
			Version:           state.Version,
			CurveID:           state.CurveID,
			Connection:        accepted.Connection(),
			ClientCertificate: accepted.InferenceNodeCertificate,
		})
	}
	if accepted.Connection() == transport.ConnectionInferenceAPITunnel {
		e.bridgeTunnel(accepted)
		return
	}
	server := grpc.NewServer(
		grpc.ForceServerCodec(rawCodec{}),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			return e.proxy(accepted, stream)
		}),
	)
	go func() {
		<-accepted.Done()
		server.Stop()
	}()
	_ = server.Serve(newOneConnListener(accepted))
	e.mu.Lock()
	delete(e.accepted, accepted)
	e.mu.Unlock()
	_ = accepted.Close()
}

func (e *Edge) match(method string) (route, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	best, found, length := route{}, false, -1
	for prefix, candidate := range e.routes {
		if strings.HasPrefix(method, prefix) && len(prefix) > length {
			best, found, length = candidate, true, len(prefix)
		}
	}
	return best, found
}

func (e *Edge) upstream(backend string) (*grpc.ClientConn, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, status.Error(codes.Unavailable, "the test edge is closed")
	}
	if connection, ok := e.upstreams[backend]; ok {
		return connection, nil
	}
	connection, err := grpc.NewClient(backend, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	e.upstreams[backend] = connection
	return connection, nil
}

// noCertificateMessage refuses a call without an inference node certificate
// on a route that requires one: a node that came in on the enrollment
// connection asking for something else.
const noCertificateMessage = "This inference node presented no inference node certificate this control plane issued. " +
	"Join it again with a new join token from Servers, Add Inference Node."

// proxy passes one call, frame by frame and unparsed, to its backend.
func (e *Edge) proxy(accepted *transport.AcceptedConn, downstream grpc.ServerStream) error {
	ctx := downstream.Context()
	method, ok := grpc.MethodFromServerStream(downstream)
	if !ok {
		return status.Error(codes.Internal, "the test edge could not read the call's path")
	}
	target, ok := e.match(method)
	if !ok {
		return status.Errorf(codes.Unimplemented, "the test edge routes no backend for %s", method)
	}
	certificate := accepted.InferenceNodeCertificate
	if target.requireClientCertificate && certificate == nil {
		return status.Error(codes.Unauthenticated, noCertificateMessage)
	}
	incoming, _ := metadata.FromIncomingContext(ctx)
	outgoing := incoming.Copy()
	// Always overwritten: a value the caller sent never passes.
	outgoing.Delete(certificateHeader)
	outgoing.Delete(forwardedForHeader)
	if certificate != nil {
		outgoing.Set(certificateHeader, url.QueryEscape(string(pem.EncodeToMemory(
			&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw}))))
	}
	if caller, ok := peer.FromContext(ctx); ok && caller != nil {
		if host, _, err := net.SplitHostPort(caller.Addr.String()); err == nil {
			outgoing.Set(forwardedForHeader, host)
		}
	}
	connection, err := e.upstream(target.backend)
	if err != nil {
		return err
	}
	upstreamContext, cancel := context.WithCancel(metadata.NewOutgoingContext(ctx, outgoing))
	defer cancel()
	upstream, err := connection.NewStream(upstreamContext,
		&grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method, grpc.ForceCodec(rawCodec{}))
	if err != nil {
		return err
	}
	go func() {
		for {
			var frame []byte
			if err := downstream.RecvMsg(&frame); err != nil {
				if errors.Is(err, io.EOF) {
					_ = upstream.CloseSend()
					return
				}
				cancel()
				return
			}
			if err := upstream.SendMsg(&frame); err != nil {
				return
			}
		}
	}()
	if header, err := upstream.Header(); err == nil && len(header) > 0 {
		if err := downstream.SendHeader(header); err != nil {
			return err
		}
	}
	for {
		var frame []byte
		err := upstream.RecvMsg(&frame)
		if errors.Is(err, io.EOF) {
			downstream.SetTrailer(upstream.Trailer())
			return nil
		}
		if err != nil {
			downstream.SetTrailer(upstream.Trailer())
			return err
		}
		if err := downstream.SendMsg(&frame); err != nil {
			return err
		}
	}
}

// oneConnListener hands one established connection to a server.
type oneConnListener struct {
	conn net.Conn
	next chan net.Conn
	done chan struct{}
	once sync.Once
}

func newOneConnListener(conn net.Conn) *oneConnListener {
	listener := &oneConnListener{conn: conn, next: make(chan net.Conn, 1), done: make(chan struct{})}
	listener.next <- conn
	return listener
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.next:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

// rawCodec carries every message as the bytes on the wire: the edge never
// parses what it routes. Named "proto" so the content subtype the node sends
// is the one it answers with.
type rawCodec struct{}

func (rawCodec) Marshal(value any) ([]byte, error) {
	frame, ok := value.(*[]byte)
	if !ok {
		return nil, fmt.Errorf("the test edge carries raw frames, not %T", value)
	}
	return *frame, nil
}

func (rawCodec) Unmarshal(data []byte, value any) error {
	frame, ok := value.(*[]byte)
	if !ok {
		return fmt.Errorf("the test edge carries raw frames, not %T", value)
	}
	*frame = append([]byte(nil), data...)
	return nil
}

func (rawCodec) Name() string { return "proto" }

// errNoCertificateHeader says a call carried no certificate header: the
// edge passed no verified client certificate with it.
var errNoCertificateHeader = errors.New("the call carried no inference node certificate header")

// PresentedCertificate is the inference node certificate the edge passed
// with a call, read by a backend the way the control plane reads it;
// errNoCertificateHeader without the header.
func PresentedCertificate(ctx context.Context) (*x509.Certificate, error) {
	incoming, _ := metadata.FromIncomingContext(ctx)
	values := incoming.Get(certificateHeader)
	if len(values) == 0 || values[0] == "" {
		return nil, errNoCertificateHeader
	}
	unescaped, err := url.QueryUnescape(values[0])
	if err != nil {
		return nil, fmt.Errorf("the certificate header is not URL-escaped: %w", err)
	}
	block, _ := pem.Decode([]byte(unescaped))
	if block == nil {
		return nil, errors.New("the certificate header holds no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}
