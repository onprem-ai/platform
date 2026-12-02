// Package fakegateway is a fake API gateway for tests and local
// development: it speaks the real gRPC inference API tunnel contract, so
// the lifecycle manager's tunnel client can be exercised over its actual
// transport — the welcome handshake, the route-set acknowledgement, request
// forwarding, and the heartbeat the API gateway sends on every tunnel. It
// serves either TLS itself (a test dialling it directly) or plain HTTP/2
// behind the test edge proxy (internal/testedge), as the API gateway sits
// behind the control plane's edge. It is test infrastructure, never a
// deployment mode.
package fakegateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"google.golang.org/grpc"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/heartbeat"
)

type configuration struct {
	// acknowledgeRouteSets answers every route set with a result carrying
	// acknowledgementPhase per route; the real gateway acks an accepted
	// route ROUTABLE.
	acknowledgeRouteSets bool
	acknowledgementPhase platformv1.InferenceGatewayRoutePhase
	// closeAfterWelcome ends the stream right after the welcome, so the
	// node's run loop sees a broken connection and reconnects.
	closeAfterWelcome bool
	// refusal, when set, refuses every stream with it after reading the
	// hello, the way the API gateway refuses a tunnel it does not accept.
	refusal error
	// holdSessionsFrom, when above zero, holds every session from that one
	// on (1-based) before its welcome until the stream ends: the node's
	// reconnect waits there, so the status its previous connection's end
	// left stays observable instead of flipping to CONNECTING at once.
	holdSessionsFrom int
	// apiGatewayControlPlaneNodeID, when set, is the machine the welcome
	// names, the way an API gateway that knows its machine identifies itself.
	apiGatewayControlPlaneNodeID string
}

// Option configures one scripted behavior of the fake.
type Option func(*configuration)

// WithRouteAcknowledgement answers every route set with the given phase per
// route. Without it the fake still records route sets but never acks, so
// the node's routes stay REGISTERING.
func WithRouteAcknowledgement(phase platformv1.InferenceGatewayRoutePhase) Option {
	return func(c *configuration) {
		c.acknowledgeRouteSets = true
		c.acknowledgementPhase = phase
	}
}

// WithCloseAfterWelcome sends the welcome and then closes the stream.
func WithCloseAfterWelcome() Option {
	return func(c *configuration) { c.closeAfterWelcome = true }
}

// WithSessionsHeldFrom holds every session from the given one on (1-based)
// before its welcome, until the node ends the stream: a test reads what the
// end of the earlier sessions left behind while the reconnect waits.
func WithSessionsHeldFrom(session int) Option {
	return func(c *configuration) { c.holdSessionsFrom = session }
}

// WithRefusal refuses every stream with this gRPC status error once the
// hello arrives: the API gateway's refusal of a tunnel it does not accept.
// The test builds the status (nodeidentity.RefusalStatus for a refusal with
// its reason, status.Error for one without).
func WithRefusal(refusal error) Option {
	return func(c *configuration) { c.refusal = refusal }
}

// WithAPIGatewayMachine names the control-plane machine the fake API
// gateway runs on in every welcome.
func WithAPIGatewayMachine(controlPlaneNodeID string) Option {
	return func(c *configuration) { c.apiGatewayControlPlaneNodeID = controlPlaneNodeID }
}

// Server is one running fake API gateway.
type Server struct {
	listener net.Listener
	grpc     *grpc.Server
	service  *service
	// edge is the machine's inference port, when the fake serves the
	// transport itself; hub reaches the node's requests through it.
	edge    *http.Server
	hub     *transport.TunnelHub
	mu      sync.Mutex
	bridges []*transport.AcceptedConn
}

type service struct {
	platformv1.UnimplementedInferenceTunnelServiceServer

	mu            sync.Mutex
	configuration configuration
	hellos        []*platformv1.TunnelHello
	routeSets     []*platformv1.InferenceGatewayRouteSet
	sessions      []string
	streamsOpened int
	// sendMu serializes every send on a stream: the receive loop, the
	// heartbeat, and SendRequest all write to it.
	sendMu sync.Mutex
}

// send writes one message on the stream, serialized with every other send.
func (s *service) send(stream platformv1.InferenceTunnelService_ConnectInferenceServer, message *platformv1.GatewayTunnelMessage) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return stream.Send(message)
}

// sendHeartbeats sends the API gateway's TunnelHeartbeat every interval
// until the stream ends.
func (s *service) sendHeartbeats(ctx context.Context, stream platformv1.InferenceTunnelService_ConnectInferenceServer) {
	ticker := time.NewTicker(heartbeat.Interval)
	defer ticker.Stop()
	var sequence uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		sequence++
		if err := s.send(stream, &platformv1.GatewayTunnelMessage{
			Payload: &platformv1.GatewayTunnelMessage_Heartbeat{Heartbeat: &platformv1.TunnelHeartbeat{Sequence: sequence}},
		}); err != nil {
			return
		}
	}
}

// Machine is the control-plane machine's inference port the fake serves the
// transport on.
type Machine struct {
	// Certificate is the edge proxy's certificate (the outer TLS), naming
	// the address the node dials.
	Certificate tls.Certificate
	// EndpointCertificate is the transport endpoint's certificate (the inner
	// TLS), from the control plane's root.
	EndpointCertificate tls.Certificate
	// ClientRoots verify the node's certificate inside.
	ClientRoots *x509.CertPool
	// OnHandshake, when set, receives every inner TLS session the node
	// opened, from the endpoint's side.
	OnHandshake func(tls.ConnectionState)
}

// Start starts the fake on the given network and address (a unix socket
// path or a tcp address; "127.0.0.1:0" picks a free port). With a machine
// it serves the inference node transport the way a control-plane machine's
// inference port does (contracts/inference-node-transport.md): the outer
// TLS, the WebSocket at the tunnel's path, the inner TLS with the node's
// certificate, and the tunnel's gRPC service over it. Nil serves plain
// HTTP/2, for a fake behind the test edge (internal/testedge), which plays
// the machine itself.
func Start(network, address string, machine *Machine, options ...Option) (*Server, error) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), network, address)
	if err != nil {
		return nil, fmt.Errorf("could not listen for the fake API gateway: %w", err)
	}
	configured := configuration{}
	for _, option := range options {
		option(&configured)
	}
	fake := &Server{
		listener: listener,
		grpc:     grpc.NewServer(),
		service:  &service{configuration: configured},
	}
	platformv1.RegisterInferenceTunnelServiceServer(fake.grpc, fake.service)
	if machine == nil {
		go func() { _ = fake.grpc.Serve(listener) }()
		return fake, nil
	}
	// The gateway's own gRPC service, plain HTTP/2 on loopback, behind the
	// machine's transport endpoint as the API gateway sits behind it.
	inner, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("could not listen for the fake API gateway's service: %w", err)
	}
	go func() { _ = fake.grpc.Serve(inner) }()
	fake.hub = transport.NewTunnelHub()
	endpointCertificate := machine.EndpointCertificate
	acceptor := &transport.Acceptor{Identity: machineIdentity{certificate: &endpointCertificate, roots: machine.ClientRoots}}
	fake.edge = &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{machine.Certificate},
			NextProtos: []string{"http/1.1"},
		},
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			accepted, err := acceptor.Accept(writer, request)
			if err != nil {
				return
			}
			defer func() { _ = accepted.Close() }()
			if machine.OnHandshake != nil {
				machine.OnHandshake(accepted.ConnectionState())
			}
			if accepted.Connection() != transport.ConnectionInferenceAPITunnel {
				return
			}
			fake.bridge(accepted, inner.Addr().String())
		}),
	}
	go func() { _ = fake.edge.ServeTLS(listener, "", "") }()
	return fake, nil
}

// bridge serves one tunnel connection the way the transport endpoint does.
func (s *Server) bridge(accepted *transport.AcceptedConn, gatewayAddress string) {
	node := transport.NewTunnelTransport(accepted)
	defer node.CloseIdleConnections()
	withdraw := s.hub.Register(accepted.InferenceNodeID, node)
	defer withdraw()
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	gateway := &http.Transport{Protocols: protocols}
	defer gateway.CloseIdleConnections()
	s.mu.Lock()
	s.bridges = append(s.bridges, accepted)
	s.mu.Unlock()
	_ = transport.TunnelBridge{Node: node, Gateway: gateway, GatewayAddress: gatewayAddress}.Run(context.Background())
}

type machineIdentity struct {
	certificate *tls.Certificate
	roots       *x509.CertPool
}

func (m machineIdentity) Certificate() (*tls.Certificate, error) { return m.certificate, nil }
func (m machineIdentity) InferenceNodeRoots() *x509.CertPool     { return m.roots }

// Target is the gRPC dial target for this fake ("unix:"+path or the resolved
// tcp address).
func (s *Server) Target() string {
	if s.listener.Addr().Network() == "unix" {
		return "unix:" + s.listener.Addr().String()
	}
	return s.listener.Addr().String()
}

// Stop stops the fake; the node's active connection breaks.
func (s *Server) Stop() {
	if s.edge != nil {
		_ = s.edge.Close()
		s.mu.Lock()
		for _, accepted := range s.bridges {
			_ = accepted.Close()
		}
		s.mu.Unlock()
	}
	s.grpc.Stop()
}

// Hellos are the hellos the node sent, in order — one per connection.
func (s *Server) Hellos() []*platformv1.TunnelHello {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]*platformv1.TunnelHello(nil), s.service.hellos...)
}

// RouteSets are the route-set advertisements the node sent, in order.
func (s *Server) RouteSets() []*platformv1.InferenceGatewayRouteSet {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]*platformv1.InferenceGatewayRouteSet(nil), s.service.routeSets...)
}

// SessionIDs are the session ids the fake handed out, one per accepted
// connection — the count is how often the node (re)connected.
func (s *Server) SessionIDs() []string {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]string(nil), s.service.sessions...)
}

// StreamsOpened counts every stream the node opened, including ones that
// never reached the welcome.
func (s *Server) StreamsOpened() int {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return s.service.streamsOpened
}

// Response is one request's answer as the API gateway receives it.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	// Refusal is the node's refusal code (transport.TunnelRefusalHeader),
	// empty for an answer from the engine.
	Refusal string
}

// SendRequest sends one HTTP request to one container port of a replica over the node's tunnel,
// the way the API gateway sends a client request through the machine's
// transport endpoint, and answers the response read to its end. A zero
// deadline sends none.
func (s *Server) SendRequest(ctx context.Context, inferenceNodeID, replicaID, container string, port uint32, method, path string,
	body []byte, deadline time.Time,
) (*Response, error) {
	if s.hub == nil {
		return nil, fmt.Errorf("the fake API gateway serves no transport endpoint to send requests through")
	}
	request, err := http.NewRequestWithContext(ctx, method,
		"http://transport-endpoint"+transport.TunnelRequestPath(replicaID, container, port, path), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(transport.TunnelNodeHeader, inferenceNodeID)
	if !deadline.IsZero() {
		request.Header.Set(transport.TunnelDeadlineHeader, deadline.UTC().Format(time.RFC3339Nano))
	}
	recorder := httptest.NewRecorder()
	s.hub.ServeHTTP(recorder, request)
	return &Response{
		StatusCode: recorder.Code,
		Header:     recorder.Header(),
		Body:       recorder.Body.Bytes(),
		Refusal:    recorder.Header().Get(transport.TunnelRefusalHeader),
	}, nil
}

// ConnectInference serves one tunnel stream: the welcome first, then the
// route-set acknowledgements and the node's responses.
func (s *service) ConnectInference(stream platformv1.InferenceTunnelService_ConnectInferenceServer) error {
	s.mu.Lock()
	s.streamsOpened++
	s.mu.Unlock()

	hello, err := stream.Recv()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.hellos = append(s.hellos, hello.GetHello())
	sessionNumber := len(s.sessions) + 1
	sessionID := fmt.Sprintf("fake-session-%d", sessionNumber)
	s.sessions = append(s.sessions, sessionID)
	configuration := s.configuration
	s.mu.Unlock()
	if configuration.refusal != nil {
		return configuration.refusal
	}
	if configuration.holdSessionsFrom > 0 && sessionNumber >= configuration.holdSessionsFrom {
		// Held before the welcome until the node gives up on the stream.
		<-stream.Context().Done()
		return stream.Context().Err()
	}

	if err := s.send(stream, &platformv1.GatewayTunnelMessage{
		Payload: &platformv1.GatewayTunnelMessage_Welcome{
			Welcome: &platformv1.TunnelWelcome{
				InferenceGatewaySessionId:    sessionID,
				ApiGatewayControlPlaneNodeId: configuration.apiGatewayControlPlaneNodeID,
			},
		},
	}); err != nil {
		return err
	}
	if configuration.closeAfterWelcome {
		// The gateway ends the tunnel right after the welcome.
		return nil
	}
	// The API gateway's heartbeat on every tunnel, so the node's liveness
	// check sees a live peer however quiet the test is.
	heartbeatContext, stopHeartbeats := context.WithCancel(stream.Context())
	defer stopHeartbeats()
	go s.sendHeartbeats(heartbeatContext, stream)

	for {
		message, err := stream.Recv()
		if err != nil {
			return err // the node ended the stream
		}
		switch payload := message.GetPayload().(type) {
		case *platformv1.NodeTunnelMessage_Heartbeat:
			// The node's liveness signal: nothing to answer.
		case *platformv1.NodeTunnelMessage_RouteSet:
			s.mu.Lock()
			s.routeSets = append(s.routeSets, payload.RouteSet)
			s.mu.Unlock()
			if !configuration.acknowledgeRouteSets {
				continue
			}
			result := &platformv1.InferenceGatewayRouteSetResult{
				RouteSetRevision: payload.RouteSet.GetRouteSetRevision(),
			}
			for _, route := range payload.RouteSet.GetRoutes() {
				result.Routes = append(result.Routes, &platformv1.InferenceGatewayRouteResult{
					InferenceServiceId:        route.GetInferenceServiceId(),
					InferenceServiceReplicaId: route.GetInferenceServiceReplicaId(),
					Phase:                     configuration.acknowledgementPhase,
				})
			}
			if err := s.send(stream, &platformv1.GatewayTunnelMessage{
				Payload: &platformv1.GatewayTunnelMessage_RouteSetResult{RouteSetResult: result},
			}); err != nil {
				return err
			}
		}
	}
}
