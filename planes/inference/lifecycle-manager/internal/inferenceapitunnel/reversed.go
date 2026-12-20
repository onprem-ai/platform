// The inference API tunnel's connection with reversed HTTP/2 roles
// (contracts/inference-node-transport.md, "Inference API tunnel"): once the
// inner TLS is up, this node is the HTTP/2 server on the connection and the
// control plane's transport endpoint the client. The endpoint opens the
// control stream, which carries the tunnel's messages framed as gRPC frames
// them and is served by HandleStream as before, and one stream per request
// to a replica, which this node forwards to the replica's loopback port.

package inferenceapitunnel

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	tunnelv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// controlStream is HandleStream's stream over the control stream's bodies:
// Recv reads the endpoint's frames from the request body, Send writes this
// node's frames to the response.
type controlStream struct {
	request    *http.Request
	writer     http.ResponseWriter
	controller *http.ResponseController
	sendMu     sync.Mutex
}

func (s *controlStream) Send(message *tunnelv1.NodeTunnelMessage) error {
	encoded, err := proto.Marshal(message)
	if err != nil {
		return fmt.Errorf("could not encode an inference API tunnel message: %w", err)
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if err := transport.WriteTunnelFrame(s.writer, encoded); err != nil {
		return err
	}
	return s.controller.Flush()
}

// Recv answers the API gateway's next message. When the control stream's
// request ends, the trailers carry the gateway call's gRPC status: OK reads
// as io.EOF (the gateway closed the tunnel), anything else as that status,
// rich details included, so a refusal reaches the run loop as it did on
// the gateway's own call.
func (s *controlStream) Recv() (*tunnelv1.GatewayTunnelMessage, error) {
	frame, err := transport.ReadTunnelFrame(s.request.Body)
	if errors.Is(err, io.EOF) {
		return nil, statusOfTrailers(s.request.Trailer)
	}
	if err != nil {
		return nil, err
	}
	message := &tunnelv1.GatewayTunnelMessage{}
	if err := proto.Unmarshal(frame, message); err != nil {
		return nil, fmt.Errorf("the API gateway sent an inference API tunnel message this inference node cannot read: %w", err)
	}
	return message, nil
}

// statusOfTrailers reads a gRPC status from the control stream's trailers:
// io.EOF for OK or none.
func statusOfTrailers(trailer http.Header) error {
	code := trailer.Get(transport.TunnelStatusTrailer)
	if code == "" || code == "0" {
		return io.EOF
	}
	number, err := strconv.Atoi(code)
	if err != nil {
		return fmt.Errorf("the inference API tunnel ended with an unreadable status %q", code)
	}
	message, err := url.PathUnescape(trailer.Get(transport.TunnelMessageTrailer))
	if err != nil {
		message = trailer.Get(transport.TunnelMessageTrailer)
	}
	if details := trailer.Get(transport.TunnelStatusDetailsTrailer); details != "" {
		if encoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(details, "=")); err == nil {
			rich := &spb.Status{}
			if proto.Unmarshal(encoded, rich) == nil {
				return status.ErrorProto(rich)
			}
		}
	}
	return status.Error(codes.Code(number), message) //nolint:gosec // gRPC codes are small non-negative numbers
}

// reversedServer is the HTTP/2 server of one tunnel connection.
type reversedServer struct {
	ctx        context.Context
	client     *TunnelClient
	observe    observeReplicas
	endpoint   GatewayEndpoint
	httpClient *http.Client
	// control is the one control stream's end: what HandleStream answered.
	control     chan error
	controlOnce sync.Once
	// welcomed is closed when the API gateway's welcome completed the
	// handshake; ServeConnection's handshake deadline ends there.
	welcomed     chan struct{}
	welcomedOnce sync.Once
}

func (s *reversedServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Method == http.MethodConnect {
		s.serveByteStream(writer, request)
		return
	}
	if request.URL.Path == transport.TunnelControlPath {
		s.serveControl(writer, request)
		return
	}
	// Split the path as it was sent: a decoded "%2F" must not form a segment.
	tunnelRequest, ok := transport.TunnelRequestOfPath(request.URL.EscapedPath())
	if !ok {
		http.Error(writer, fmt.Sprintf("this inference node's inference API tunnel serves %s and %s<replica>/<container>/<port>/..., not %s",
			transport.TunnelControlPath, transport.TunnelRequestPathPrefix, request.URL.EscapedPath()), http.StatusNotFound)
		return
	}
	enginePath, err := url.PathUnescape(tunnelRequest.EnginePath)
	if err != nil {
		http.Error(writer, fmt.Sprintf("the engine path %q is not a valid escaped path: %v",
			tunnelRequest.EnginePath, err), http.StatusBadRequest)
		return
	}
	s.serveRequest(writer, request, tunnelRequest.InferenceServiceReplicaID,
		GatewayUpstream{Container: tunnelRequest.Container, Port: tunnelRequest.Port},
		enginePath, tunnelRequest.EnginePath)
}

// serveControl runs the tunnel's messages on the one control stream.
func (s *reversedServer) serveControl(writer http.ResponseWriter, request *http.Request) {
	first := false
	s.controlOnce.Do(func() { first = true })
	if !first {
		http.Error(writer, "this inference API tunnel connection already has its control stream", http.StatusConflict)
		return
	}
	writer.Header().Set("Content-Type", "application/grpc")
	writer.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(writer)
	if err := controller.Flush(); err != nil {
		s.control <- fmt.Errorf("could not answer the inference API tunnel's control stream: %w", err)
		return
	}
	// Full duplex: this node writes its hello before it has read anything.
	if err := controller.EnableFullDuplex(); err != nil {
		s.control <- fmt.Errorf("the inference API tunnel's control stream could not run both ways: %w", err)
		return
	}
	stream := &controlStream{request: request, writer: writer, controller: controller}
	// The connection's context, not the stream's: the control stream ends
	// by its trailers (the gateway's status) or a read error, both of which
	// HandleStream reports with their reason; a stream context cancelled by
	// a reset would read as this side stopping.
	s.control <- s.client.HandleStream(s.ctx, stream, s.observe, s.endpoint, func() {
		s.welcomedOnce.Do(func() { close(s.welcomed) })
	})
}

// setRequestBound applies the API gateway's bound on concurrent requests,
// stated in its welcome: 0 is no bound. A request beyond it is refused with
// a retryable reason rather than admitted.
func (c *TunnelClient) setRequestBound(limit uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requestSlots = nil
	if limit > 0 {
		c.requestSlots = make(chan struct{}, limit)
	}
}

// takeRequestSlot takes one of the bound's slots: the release, or false
// when every slot is taken (and the bound).
func (c *TunnelClient) takeRequestSlot() (func(), bool, int) {
	c.mu.Lock()
	slots := c.requestSlots
	c.mu.Unlock()
	if slots == nil {
		return func() {}, true, 0
	}
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, true, cap(slots)
	default:
		return nil, false, cap(slots)
	}
}

// serveRequest forwards one request to its replica's loopback port and
// streams the answer back. A request the replica cannot take is answered
// with the refusal code in TunnelRefusalHeader and the reason in the body.
// The stream's own context is the cancellation: the API gateway's client
// left, the endpoint reset the stream, and the engine request ends.
func (s *reversedServer) serveRequest(writer http.ResponseWriter, request *http.Request,
	replicaID string, gatewayUpstream GatewayUpstream, enginePath, escapedEnginePath string) {
	refuse := func(statusCode int, code, message string) {
		writer.Header().Set(transport.TunnelRefusalHeader, code)
		http.Error(writer, redactText(message), statusCode)
	}
	s.client.mu.Lock()
	route, routable := s.client.localRoutes[replicaID]
	s.client.mu.Unlock()
	if !routable {
		refuse(http.StatusServiceUnavailable, codeReplicaNotRoutable,
			fmt.Sprintf("Inference service replica %s is not routable on this inference node", replicaID))
		return
	}
	// Counted from here until its answer ends or fails, so a drain waits for
	// it; the withdrawal is checked after the count, so a request is either
	// counted before the drain looks or refused here, never both missed.
	requestEnded := s.client.requestStarted(replicaID)
	defer requestEnded()
	if s.client.isWithdrawn(replicaID) {
		// The replica is being removed: the API gateway was told, and this
		// request crossed that news. It never reached the engine, so the
		// API gateway may send it to another replica.
		refuse(http.StatusServiceUnavailable, codeReplicaNotRoutable,
			fmt.Sprintf("Inference service replica %s is being removed from this inference node and takes no new requests", replicaID))
		return
	}
	localURL, declared := route.HTTPUpstreams[gatewayUpstream]
	if !declared {
		code, reason := codeGatewayUpstreamUnknown, "is not a port the API gateway reaches on it"
		if route.isByteStreamUpstream(gatewayUpstream) {
			code, reason = codeGatewayUpstreamNotHTTP, "is an engine event port, which takes no HTTP requests"
		}
		refuse(http.StatusNotFound, code, fmt.Sprintf(
			"Inference service replica %s cannot take this request: %s %s; its ports for requests are %s",
			replicaID, gatewayUpstream, reason, strings.Join(route.httpUpstreamNames(), ", ")))
		return
	}
	release, admitted, bound := s.client.takeRequestSlot()
	if !admitted {
		refuse(http.StatusServiceUnavailable, codeRequestFailed, fmt.Sprintf(
			"This inference node is already serving the maximum of %d concurrent requests on the inference API tunnel; retry shortly",
			bound))
		return
	}
	// Given back once, whichever end comes first: the engine's answer read to
	// its end (before the stream ends, so a caller that read the end finds
	// the slot free), or the request failing.
	var releaseOnce sync.Once
	releaseSlot := func() { releaseOnce.Do(release) }
	defer releaseSlot()
	ctx := request.Context()
	if deadline := request.Header.Get(transport.TunnelDeadlineHeader); deadline != "" {
		at, err := time.Parse(time.RFC3339Nano, deadline)
		if err != nil {
			refuse(http.StatusBadRequest, codeRequestFailed,
				fmt.Sprintf("The request's deadline %q is not an RFC 3339 time: %v", deadline, err))
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, at)
		defer cancel()
	}
	// The scheme, host and port are the replica's own (its loopback port in this
	// node's route table); only the path and the query come from the request.
	target, err := url.Parse(localURL)
	if err != nil {
		refuse(http.StatusInternalServerError, codeRequestFailed,
			fmt.Sprintf("Inference service replica %s's local address %q is not a URL: %v", replicaID, localURL, err))
		return
	}
	target.Path = enginePath
	target.RawPath = escapedEnginePath
	target.RawQuery = request.URL.RawQuery
	body := http.MaxBytesReader(writer, request.Body, maxRequestBytes)
	//nolint:gosec // G704: the host and port are the replica's loopback port from this node's own route table, never the request's
	outbound, err := http.NewRequestWithContext(ctx, request.Method, target.String(), body)
	if err != nil {
		refuse(http.StatusBadRequest, codeRequestFailed, err.Error())
		return
	}
	for name, values := range request.Header {
		switch strings.ToLower(name) {
		case "host", "content-length", "connection", strings.ToLower(transport.TunnelDeadlineHeader):
			continue
		}
		outbound.Header[name] = values
	}
	outbound.ContentLength = request.ContentLength
	response, err := s.httpClient.Do(outbound) //nolint:gosec // G704: the target is the replica's loopback port (above)
	if err != nil {
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			refuse(http.StatusRequestEntityTooLarge, codeRequestBodyTooLarge,
				fmt.Sprintf("Request body exceeds the %d-byte inference API tunnel limit", maxRequestBytes))
		case errors.Is(ctx.Err(), context.DeadlineExceeded) && request.Context().Err() == nil:
			refuse(http.StatusGatewayTimeout, codeRequestDeadlineExceeded,
				"The request passed the deadline the API gateway set for it, so this inference node stopped the engine request")
		case request.Context().Err() != nil:
			// The API gateway's side went away; nobody reads an answer.
		case engineNeverTookTheRequest(err):
			// The engine refused or dropped the connection before it answered
			// anything: it never took the request, so the API gateway may send it
			// to another replica.
			refuse(http.StatusBadGateway, codeRequestNotDelivered, err.Error())
		default:
			refuse(http.StatusBadGateway, codeRequestFailed, err.Error())
		}
		return
	}
	defer func() { _ = response.Body.Close() }()
	for name, values := range response.Header {
		switch strings.ToLower(name) {
		case "connection", "transfer-encoding":
			continue
		}
		writer.Header()[name] = values
	}
	writer.WriteHeader(response.StatusCode)
	controller := http.NewResponseController(writer)
	// The headers go out now: an engine that answers them and then thinks
	// (a long prefill) must not leave the API gateway without its status.
	if err := controller.Flush(); err != nil {
		return
	}
	buffer := make([]byte, defaultMaxMessageBytes/2)
	for {
		read, readErr := response.Body.Read(buffer)
		if read > 0 {
			if _, err := writer.Write(buffer[:read]); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
		}
		if errors.Is(readErr, io.EOF) {
			releaseSlot()
			return
		}
		if readErr != nil {
			// The answer is under way: resetting the stream is the one way
			// to say it did not arrive whole.
			panic(http.ErrAbortHandler)
		}
	}
}

// byteStreamDialTimeout bounds the connection to a byte stream's target on
// loopback.
const byteStreamDialTimeout = 10 * time.Second

// serveByteStream opens one byte stream to the target the control plane
// named, if this node's desired state allows it, and copies bytes both ways
// until either side ends. Deny by default: a target kind this node does not
// know, or a replica port not declared for byte streams, is refused with the
// reason, and nothing else on the node is reachable.
func (s *reversedServer) serveByteStream(writer http.ResponseWriter, request *http.Request) {
	refuse := func(statusCode int, code, message string) {
		writer.Header().Set(transport.TunnelRefusalHeader, code)
		http.Error(writer, message, statusCode)
	}
	kind := transport.TargetKind(request.Header.Get(transport.TunnelTargetKindHeader))
	if kind != transport.TargetKindReplicaPort {
		refuse(http.StatusForbidden, transport.ByteStreamTargetUnknownCode, fmt.Sprintf(
			"This inference node opens byte streams to targets of kind %q only, not %q", transport.TargetKindReplicaPort, kind))
		return
	}
	replicaID := request.Header.Get(transport.TunnelTargetReplicaHeader)
	port, err := strconv.ParseUint(request.Header.Get(transport.TunnelTargetPortHeader), 10, 16)
	if err != nil {
		refuse(http.StatusBadRequest, transport.ByteStreamTargetRefusedCode, fmt.Sprintf(
			"The byte stream's port %q is not a port number", request.Header.Get(transport.TunnelTargetPortHeader)))
		return
	}
	s.client.mu.Lock()
	route, routable := s.client.localRoutes[replicaID]
	s.client.mu.Unlock()
	address, declared := route.ByteStreamPorts[uint32(port)]
	if !routable || !declared {
		refuse(http.StatusForbidden, transport.ByteStreamTargetRefusedCode, fmt.Sprintf(
			"Inference service replica %s on this inference node declares no port %d for byte streams "+
				"(a port its deploy profile marks for them, on a replica that is running)", replicaID, port))
		return
	}
	target, err := (&net.Dialer{Timeout: byteStreamDialTimeout}).DialContext(request.Context(), "tcp", address)
	if err != nil {
		refuse(http.StatusBadGateway, transport.ByteStreamTargetUnreachable, fmt.Sprintf(
			"Inference service replica %s's port %d did not accept the byte stream: %v", replicaID, port, err))
		return
	}
	defer func() { _ = target.Close() }()
	writer.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(writer)
	if err := controller.Flush(); err != nil {
		return
	}
	if err := controller.EnableFullDuplex(); err != nil {
		return
	}
	// Either side's end ends the other: the target's close ends the
	// response, the control plane's end of the request closes the target's
	// write side.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(target, request.Body)
		if closer, ok := target.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
	}()
	buffer := make([]byte, 32<<10)
	for {
		read, readErr := target.Read(buffer)
		if read > 0 {
			if _, err := writer.Write(buffer[:read]); err != nil {
				break
			}
			if err := controller.Flush(); err != nil {
				break
			}
		}
		if readErr != nil {
			break
		}
	}
	_ = target.Close()
	<-done
}

// handshakeTimeout bounds the API gateway's part of the handshake, from the
// open connection to its welcome: the control stream and the welcome. The
// connection itself is bounded by transport.HandshakeTimeout. A variable so
// this package's tests can shorten it.
var handshakeTimeout = 30 * time.Second

// handshakeTimeoutError ends a connection on which the API gateway did not
// complete the handshake in time.
type handshakeTimeoutError struct {
	endpoint string
	timeout  time.Duration
}

func (e *handshakeTimeoutError) Error() string {
	return fmt.Sprintf(
		"the API gateway at %s did not complete the inference API tunnel handshake within %s of the connection "+
			"(no control stream or no welcome), so this inference node ended the connection and connects again",
		e.endpoint, e.timeout)
}

// ServeConnection serves one inference API tunnel connection (the inner TLS
// session, or any connection a test hands it) as its HTTP/2 server until it
// ends, and answers what ended it: the control stream's end, or the
// connection's. observe answers the replicas the route sets advertise.
func (c *TunnelClient) ServeConnection(ctx context.Context, conn net.Conn, observe observeReplicas, endpoint GatewayEndpoint) error {
	server := &reversedServer{
		ctx:      ctx,
		client:   c,
		observe:  observe,
		endpoint: endpoint,
		httpClient: &http.Client{
			Transport:     c.engineTransport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		control:  make(chan error, 1),
		welcomed: make(chan struct{}),
	}
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	httpServer := &http.Server{
		Handler:           server,
		Protocols:         protocols,
		HTTP2:             transport.TunnelHTTP2Config(),
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	listener := newSingleConnListener(conn)
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(listener) }()
	var ended error
	// serverReturned records that the select already took the server's one
	// result, so the wait below does not wait for a second one that never comes.
	serverReturned := false
	// The handshake deadline: the API gateway opens the control stream and
	// welcomes this node within handshakeTimeout of the connection, or the
	// connection ends and the run loop connects again. Without it a
	// connection that is up (the transport's pings keep it alive) but never
	// gets its control stream or its welcome holds the run loop forever,
	// silently, and every model on the node answers 503 until a restart.
	handshakeDeadline := time.NewTimer(handshakeTimeout)
	defer handshakeDeadline.Stop()
	handshakeExpired := handshakeDeadline.C
	welcomed := server.welcomed
	for done := false; !done; {
		done = true
		select {
		case <-welcomed:
			welcomed, handshakeExpired = nil, nil
			handshakeDeadline.Stop()
			done = false
		case <-handshakeExpired:
			ended = &handshakeTimeoutError{endpoint: endpoint.URL, timeout: handshakeTimeout}
		case ended = <-server.control:
		case err := <-served:
			serverReturned = true
			ended = fmt.Errorf("the inference API tunnel connection ended before its control stream: %w", err)
		case <-listener.ended:
			ended = fmt.Errorf("the inference API tunnel connection ended before its control stream opened")
		case <-ctx.Done():
			ended = ctx.Err()
		}
	}
	_ = httpServer.Close()
	_ = conn.Close()
	if !serverReturned {
		<-served
	}
	return ended
}

// singleConnListener hands one connection to a server, then reports its end.
type singleConnListener struct {
	conn  net.Conn
	next  chan net.Conn
	ended chan struct{}
	once  sync.Once
}

func newSingleConnListener(conn net.Conn) *singleConnListener {
	listener := &singleConnListener{conn: conn, next: make(chan net.Conn, 1), ended: make(chan struct{})}
	listener.next <- &notifyingConn{Conn: conn, closed: listener.close}
	return listener
}

func (l *singleConnListener) close() { l.once.Do(func() { close(l.ended) }) }

func (l *singleConnListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.next:
		return conn, nil
	case <-l.ended:
		return nil, net.ErrClosed
	}
}

func (l *singleConnListener) Close() error   { l.close(); return nil }
func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

// notifyingConn tells the listener when the server closed the connection.
type notifyingConn struct {
	net.Conn
	closed func()
}

func (c *notifyingConn) Close() error {
	c.closed()
	return c.Conn.Close()
}
