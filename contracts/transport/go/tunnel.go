package transport

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The inference API tunnel inside its connection
// (contracts/inference-node-transport.md, "Inference API tunnel"). On this one
// connection the roles are reversed after the inner TLS handshake: the
// inference node is the HTTP/2 server and the control plane's transport
// endpoint the HTTP/2 client, because it is the control plane that opens
// every request. The tunnel's own messages (hello, welcome, route sets,
// heartbeats) travel on one control stream; each request to a replica is its
// own stream.

const (
	// TunnelControlPath is the control stream: a POST whose request and
	// response bodies carry the tunnel's messages framed exactly as gRPC
	// frames them (a 5-byte prefix, then the protobuf message), the
	// endpoint's GatewayTunnelMessage frames one way and the node's
	// NodeTunnelMessage frames the other.
	TunnelControlPath = "/inference-node/v1/tunnel/control"

	// TunnelRequestPathPrefix starts the path of a request to a replica:
	// the replica's id, then the engine path the request is for. The node
	// forwards it to the replica's loopback port with the engine path.
	TunnelRequestPathPrefix = "/inference-node/v1/tunnel/replicas/"

	// TunnelDeadlineHeader carries a request's deadline as an RFC 3339
	// timestamp; the node abandons the engine request at the same moment.
	TunnelDeadlineHeader = "X-Onprem-Ai-Request-Deadline"

	// TunnelRefusalHeader names why the node refused a request (a replica
	// that is not routable on it, an engine that could not be reached):
	// one of the tunnel's error codes, the reason in the body.
	TunnelRefusalHeader = "X-Onprem-Ai-Tunnel-Refusal"

	// TunnelEndpointMetadata is the gRPC metadata key on the tunnel's
	// control call to the API gateway naming where the gateway reaches
	// this node's requests: the transport endpoint's request listener on
	// the compose network (host:port).
	TunnelEndpointMetadata = "x-inference-node-transport-endpoint"

	// TunnelNodeHeader names, on a request the API gateway sends to the
	// transport endpoint, the inference node whose tunnel carries it.
	TunnelNodeHeader = "X-Onprem-Ai-Inference-Node-Id"

	// TunnelFactsPath is the transport endpoint's read of its inference API
	// tunnel connections (TunnelHub.ServeFacts), for the control plane's
	// check beside its health path: what an error report about failed
	// tunnel requests carries. The edge proxy passes nothing but
	// /inference-node/v1/connect/ to the endpoint, so it is internal.
	TunnelFactsPath = "/inference-node/v1/tunnel/connections"
)

// TunnelRequestPath is the path of a request to one port of one container of
// a replica, for an engine path (which starts with "/"):
// <TunnelRequestPathPrefix><replica id>/<container>/<port><engine path>.
func TunnelRequestPath(inferenceServiceReplicaID, container string, port uint32, enginePath string) string {
	return TunnelRequestPathPrefix + inferenceServiceReplicaID + "/" + container + "/" +
		strconv.FormatUint(uint64(port), 10) + enginePath
}

// TunnelRequest is a replica request path split into its parts.
type TunnelRequest struct {
	InferenceServiceReplicaID string
	// Container is the container's name exactly as the path carries it; the
	// receiver checks it against the replica's gateway upstreams.
	Container string
	Port      uint32
	// EnginePath starts with "/"; "/" when the path ends after the port.
	EnginePath string
}

// TunnelRequestOfPath splits a request path into the replica's id, the
// container, the port and the engine path: the first three are one path
// segment each, the rest is the engine path. Pass the path as it was sent
// (url.URL.EscapedPath), never a decoded one: the split is on literal "/", so
// an encoded "%2F" stays inside its segment. ok is false for a path that is
// not a replica request, misses a segment, or has a port segment that is not
// a port number.
func TunnelRequestOfPath(escapedPath string) (request TunnelRequest, ok bool) {
	if !strings.HasPrefix(escapedPath, TunnelRequestPathPrefix) {
		return TunnelRequest{}, false
	}
	segments := strings.SplitN(escapedPath[len(TunnelRequestPathPrefix):], "/", 4)
	if len(segments) < 3 || segments[0] == "" || segments[1] == "" {
		return TunnelRequest{}, false
	}
	port, err := strconv.ParseUint(segments[2], 10, 16)
	if err != nil || port == 0 || segments[2][0] == '0' {
		return TunnelRequest{}, false
	}
	enginePath := "/"
	if len(segments) == 4 {
		enginePath = "/" + segments[3]
	}
	return TunnelRequest{
		InferenceServiceReplicaID: segments[0],
		Container:                 segments[1],
		Port:                      uint32(port),
		EnginePath:                enginePath,
	}, true
}

// maxTunnelFrameBytes bounds one control-stream frame: the tunnel's
// messages are route sets and heartbeats, far below it.
const maxTunnelFrameBytes = 16 << 20

// ReadTunnelFrame reads one control-stream frame: the 5-byte gRPC prefix
// (a compression flag, which must be 0, and the big-endian length), then the
// message. It answers io.EOF at a clean end between frames.
func ReadTunnelFrame(reader io.Reader) ([]byte, error) {
	var prefix [5]byte
	if _, err := io.ReadFull(reader, prefix[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("the inference API tunnel's control stream ended inside a frame prefix: %w", err)
		}
		return nil, err
	}
	if prefix[0] != 0 {
		return nil, fmt.Errorf("the inference API tunnel's control stream carried a compressed frame (flag %d), which it never sends", prefix[0])
	}
	length := binary.BigEndian.Uint32(prefix[1:])
	if length > maxTunnelFrameBytes {
		return nil, fmt.Errorf("the inference API tunnel's control stream carried a %d-byte frame, above its %d-byte limit",
			length, maxTunnelFrameBytes)
	}
	message := make([]byte, length)
	if _, err := io.ReadFull(reader, message); err != nil {
		return nil, fmt.Errorf("the inference API tunnel's control stream ended inside a %d-byte frame: %w", length, err)
	}
	return message, nil
}

// WriteTunnelFrame writes one control-stream frame.
func WriteTunnelFrame(writer io.Writer, message []byte) error {
	if len(message) > maxTunnelFrameBytes {
		return fmt.Errorf("a %d-byte inference API tunnel message is above the control stream's %d-byte limit",
			len(message), maxTunnelFrameBytes)
	}
	frame := make([]byte, 5+len(message))
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(message))) //nolint:gosec // bounded by maxTunnelFrameBytes above
	copy(frame[5:], message)
	_, err := writer.Write(frame)
	return err
}

// The gRPC status of the API gateway's tunnel call, which the transport
// endpoint passes to the inference node as trailers of the control stream's
// request when the call ends: the code, its message and the rich status
// (google.rpc.Status, base64), the same keys gRPC itself uses.
const (
	TunnelStatusTrailer        = "Grpc-Status"
	TunnelMessageTrailer       = "Grpc-Message"
	TunnelStatusDetailsTrailer = "Grpc-Status-Details-Bin"
)

// TunnelStatusTrailers are the trailers a control stream's request declares.
func TunnelStatusTrailers() http.Header {
	return http.Header{TunnelStatusTrailer: nil, TunnelMessageTrailer: nil, TunnelStatusDetailsTrailer: nil}
}

// The inference API tunnel's flow control. Every stream of a tunnel
// connection (the control stream, each request, each byte stream) shares one
// HTTP/2 connection, and so one connection-level flow-control window per
// direction. With the HTTP/2 defaults (a 1 MiB connection window on the
// node's server) a few dozen request bodies the engines had not read yet
// used the whole window, and the API gateway's heartbeats on the control
// stream waited behind them until the node ended the tunnel as silent (issue
// 95). So both sides hold one invariant: the windows of all streams together
// never reach the connection's window, and the rest is headroom no request
// can take. A stream waits on its own window; the control stream never waits
// on anyone else's.
//
// The windows are flow-control credit, not memory set aside: a side buffers
// only what its peer actually sent and was not read yet, at most
// TunnelMaxReceiveBufferPerStream per stream.
const (
	// TunnelMaxConcurrentStreams is how many streams the node's server takes
	// at once on one tunnel connection. The API gateway admits fewer
	// requests per node than this (its welcome's max_concurrent_requests),
	// so the control stream and byte streams always find room, and a
	// request beyond the bound is refused with a retry hint instead of
	// waiting unseen for a stream.
	TunnelMaxConcurrentStreams = 2048
	// TunnelMaxReceiveBufferPerStream is each stream's window: a prompt of
	// tens of thousands of tokens fits in one.
	TunnelMaxReceiveBufferPerStream = 512 * 1024
	// tunnelControlHeadroom is the part of the connection window no request
	// can take.
	tunnelControlHeadroom = 8 * 1024 * 1024
	// TunnelMaxReceiveBufferPerConnection is the connection's window: every
	// stream's window, and the headroom.
	TunnelMaxReceiveBufferPerConnection = TunnelMaxConcurrentStreams*TunnelMaxReceiveBufferPerStream +
		tunnelControlHeadroom
)

// TunnelHTTP2Config is the HTTP/2 configuration of both ends of a tunnel
// connection: the node's server and the transport endpoint's client.
func TunnelHTTP2Config() *http.HTTP2Config {
	return &http.HTTP2Config{
		MaxConcurrentStreams:          TunnelMaxConcurrentStreams,
		MaxReceiveBufferPerStream:     TunnelMaxReceiveBufferPerStream,
		MaxReceiveBufferPerConnection: TunnelMaxReceiveBufferPerConnection,
	}
}

// NewTunnelTransport is the HTTP/2 client of one inference API tunnel
// connection, for the control plane's side: every request it sends opens one
// stream on conn (the node is the HTTP/2 server). It owns conn for the
// connection's whole life as one net/http ClientConn, made at the first
// request: a connection pool would drop a quiet node's connection as idle,
// and conn cannot be dialled again. Once conn ends, every request fails; the
// next connection of the node gets a new transport. CloseIdleConnections
// ends it.
//
// A connection that can no longer take a request while it is still up (the
// node's server said it is going away, or the HTTP/2 connection broke under
// a transport that did not) is closed at once: the node then reconnects
// within seconds, instead of keeping a tunnel that is up and cannot be used.
func NewTunnelTransport(conn net.Conn) *TunnelTransport {
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	var once sync.Once
	return &TunnelTransport{
		conn:     conn,
		openedAt: time.Now(),
		transport: &http.Transport{
			Protocols: protocols,
			HTTP2:     TunnelHTTP2Config(),
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				var handed net.Conn
				once.Do(func() { handed = conn })
				if handed == nil {
					return nil, errTunnelConnectionEnded
				}
				return handed, nil
			},
		},
	}
}

// TunnelTransport sends requests on one inference API tunnel connection, and
// keeps the facts of it that a failure needs (Facts).
type TunnelTransport struct {
	conn      net.Conn
	openedAt  time.Time
	transport *http.Transport

	mu     sync.Mutex
	client *http.ClientConn
	err    error
	facts  tunnelCounters
	closed sync.Once
}

// tunnelCounters are a connection's request history, guarded by mu.
type tunnelCounters struct {
	sent, failed, failedInARow uint64
	lastSucceededAt            time.Time
	failingSince               time.Time
	lastFailure                string
	unusableAt                 time.Time
	unusable                   string
}

// TunnelConnectionFacts is what the control plane knows about one inference
// API tunnel connection at a moment: when it opened, the requests it carried,
// the streak of failures it is in, and whether it can still take a request.
// It travels as JSON on the transport endpoint's internal read of its
// connections, and every failed request's error carries its summary.
type TunnelConnectionFacts struct {
	InferenceNodeID string    `json:"inference_node_id"`
	OpenedAt        time.Time `json:"opened_at"`
	// RequestsSent and RequestsFailed count the requests sent on the
	// connection and those that got no answer from the node (a client that
	// left is not a failure).
	RequestsSent   uint64 `json:"requests_sent"`
	RequestsFailed uint64 `json:"requests_failed"`
	// RequestsInFlight are the requests open on the connection now.
	RequestsInFlight int `json:"requests_in_flight"`
	// FailedInARow is the current streak of failed requests, FailingSince
	// its first; both zero after a request that succeeded.
	FailedInARow    uint64     `json:"failed_in_a_row"`
	FailingSince    *time.Time `json:"failing_since,omitempty"`
	LastSucceededAt *time.Time `json:"last_succeeded_at,omitempty"`
	LastFailure     string     `json:"last_failure,omitempty"`
	// TakesRequests is whether the connection can take a new request; when
	// it could not while it was still up, UnusableAt and Unusable say when
	// and why, and the connection was closed for the node to reconnect.
	TakesRequests bool       `json:"takes_requests"`
	UnusableAt    *time.Time `json:"unusable_at,omitempty"`
	Unusable      string     `json:"unusable,omitempty"`
	// EndedAt and Ended are when the connection ended and why (the
	// transport's reason, or that it was closed); empty while it is open.
	EndedAt *time.Time `json:"ended_at,omitempty"`
	Ended   string     `json:"ended,omitempty"`
}

// RoundTrip sends one request as one stream on the connection. A failure
// carries the connection's facts, so the reason a request did not arrive is
// never only that it did not.
func (t *TunnelTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.facts.sent++
	t.mu.Unlock()
	client, err := t.connection(request.Context())
	if err == nil {
		var response *http.Response
		response, err = client.RoundTrip(request)
		if err == nil {
			t.mu.Lock()
			t.facts.failedInARow = 0
			t.facts.failingSince = time.Time{}
			t.facts.lastSucceededAt = time.Now()
			t.mu.Unlock()
			return response, nil
		}
		if ended := client.Err(); ended != nil && !errors.Is(err, ended) {
			err = fmt.Errorf("%w (the connection ended: %w)", err, ended)
		}
	}
	if request.Context().Err() != nil {
		// The caller left: not the connection's failure.
		return nil, err
	}
	now := time.Now()
	t.mu.Lock()
	t.facts.failed++
	t.facts.failedInARow++
	if t.facts.failingSince.IsZero() {
		t.facts.failingSince = now
	}
	t.facts.lastFailure = err.Error()
	t.mu.Unlock()
	if client != nil && client.InFlight() == 0 && client.Available() == 0 {
		t.closeUnusable(now, err)
	}
	return nil, fmt.Errorf("%w (%s)", err, t.Facts().Summary())
}

// closeUnusable closes a connection that cannot take a request while
// nothing runs on it: the node reconnects, and the facts keep why.
func (t *TunnelTransport) closeUnusable(at time.Time, reason error) {
	t.closed.Do(func() {
		t.mu.Lock()
		t.facts.unusableAt = at
		t.facts.unusable = reason.Error()
		t.mu.Unlock()
		go func() { _ = t.conn.Close() }()
	})
}

func (t *TunnelTransport) connection(ctx context.Context) (*http.ClientConn, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client == nil && t.err == nil {
		t.client, t.err = t.transport.NewClientConn(ctx, "http", "inference-node:80")
	}
	return t.client, t.err
}

// Facts are the connection's facts now; InferenceNodeID, EndedAt and Ended
// are the hub's to fill.
func (t *TunnelTransport) Facts() TunnelConnectionFacts {
	t.mu.Lock()
	client, counters := t.client, t.facts
	t.mu.Unlock()
	facts := TunnelConnectionFacts{
		OpenedAt:       t.openedAt,
		RequestsSent:   counters.sent,
		RequestsFailed: counters.failed,
		FailedInARow:   counters.failedInARow,
		LastFailure:    counters.lastFailure,
		Unusable:       counters.unusable,
		TakesRequests:  counters.unusableAt.IsZero(),
	}
	if client != nil {
		facts.RequestsInFlight = client.InFlight()
		facts.TakesRequests = facts.TakesRequests && (client.Available() > 0 || facts.RequestsInFlight > 0)
	}
	facts.FailingSince = timeOrNil(counters.failingSince)
	facts.LastSucceededAt = timeOrNil(counters.lastSucceededAt)
	facts.UnusableAt = timeOrNil(counters.unusableAt)
	return facts
}

func timeOrNil(moment time.Time) *time.Time {
	if moment.IsZero() {
		return nil
	}
	return &moment
}

// Summary is the facts in one line, for an error.
func (f TunnelConnectionFacts) Summary() string {
	summary := fmt.Sprintf("this connection: open since %s (%s), %d requests sent, %d failed, %d in a row",
		f.OpenedAt.UTC().Format(time.RFC3339), time.Since(f.OpenedAt).Round(time.Second), f.RequestsSent,
		f.RequestsFailed, f.FailedInARow)
	if f.LastSucceededAt != nil {
		summary += fmt.Sprintf(", last answered %s ago", time.Since(*f.LastSucceededAt).Round(time.Second))
	} else {
		summary += ", none answered yet"
	}
	switch {
	case f.UnusableAt != nil:
		summary += ", took no new requests, closed for the node to reconnect"
	case f.TakesRequests:
		summary += ", takes new requests"
	default:
		summary += ", takes no new requests"
	}
	return summary
}

// CloseIdleConnections ends the connection.
func (t *TunnelTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client != nil {
		_ = t.client.Close()
	}
	if t.err == nil {
		t.err = errTunnelConnectionEnded
	}
}

var errTunnelConnectionEnded = errors.New("the inference node's inference API tunnel connection has ended")

// TunnelGatewayMethod is the API gateway's tunnel call, InferenceTunnelService.ConnectInference.
const TunnelGatewayMethod = "/onprem_ai.platform.v1.InferenceTunnelService/ConnectInference"

// TunnelBridge passes one inference API tunnel's control stream between the
// inference node and the API gateway, unparsed: the node's frames are the
// gateway call's request body, the gateway's frames the control stream's
// request body, and the gateway call's gRPC status reaches the node as the
// control stream's trailers.
type TunnelBridge struct {
	// Node sends on the inference node's tunnel connection
	// (NewTunnelTransport).
	Node http.RoundTripper
	// Gateway sends to the API gateway's tunnel service (plaintext HTTP/2
	// on the compose network).
	Gateway http.RoundTripper
	// GatewayAddress is the gateway's tunnel service, host:port.
	GatewayAddress string
	// Metadata is added to the gateway call: the node's certificate, its
	// address and where the gateway reaches this node's requests. Values
	// the node could have set never reach the gateway: the node sends no
	// headers on this call, the endpoint opens it.
	Metadata http.Header
}

// Run opens the control stream and the gateway call and passes frames until
// either side ends. It answers why the tunnel ended: nil when the gateway's
// call ended with OK and the node closed, the failure otherwise.
func (b TunnelBridge) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	toNode, toNodeWriter := io.Pipe()
	controlRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://inference-node"+TunnelControlPath, toNode)
	if err != nil {
		return err
	}
	controlRequest.ContentLength = -1
	controlRequest.Trailer = TunnelStatusTrailers()
	controlResponse, err := b.Node.RoundTrip(controlRequest)
	if err != nil {
		_ = toNodeWriter.CloseWithError(err)
		return fmt.Errorf("the inference node did not open its inference API tunnel's control stream: %w", err)
	}
	defer func() { _ = controlResponse.Body.Close() }()
	if controlResponse.StatusCode != http.StatusOK {
		_ = toNodeWriter.Close()
		detail, _ := io.ReadAll(io.LimitReader(controlResponse.Body, 4096))
		return fmt.Errorf("the inference node refused its inference API tunnel's control stream (HTTP %d: %s)",
			controlResponse.StatusCode, detail)
	}

	// The node's frames pass through a pipe rather than straight from the
	// control stream's response: the gateway's transport closes its request
	// body when the call ends, and the bridge must still see the node finish
	// (below) before it lets go of the connection.
	fromNode, fromNodeWriter := io.Pipe()
	nodeFinished := make(chan struct{})
	go func() {
		defer close(nodeFinished)
		_, err := io.Copy(fromNodeWriter, controlResponse.Body)
		_ = fromNodeWriter.CloseWithError(err)
	}()
	defer func() {
		// The node ends its side once it read the status: wait for that,
		// so the status is never cut off by this side resetting the stream.
		select {
		case <-nodeFinished:
		case <-time.After(tunnelFinishWait):
		}
	}()
	gatewayRequest, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+b.GatewayAddress+TunnelGatewayMethod, fromNode)
	if err != nil {
		_ = toNodeWriter.CloseWithError(err)
		return err
	}
	gatewayRequest.ContentLength = -1
	for name, values := range b.Metadata {
		gatewayRequest.Header[name] = values
	}
	gatewayRequest.Header.Set("Content-Type", "application/grpc")
	gatewayRequest.Header.Set("Te", "trailers")
	gatewayResponse, err := b.Gateway.RoundTrip(gatewayRequest)
	if err != nil {
		err = fmt.Errorf("the API gateway's inference API tunnel service could not be reached at %s: %w", b.GatewayAddress, err)
		endWithStatus(controlRequest, toNodeWriter, unavailableStatus(err))
		return err
	}
	defer func() { _ = gatewayResponse.Body.Close() }()
	if gatewayResponse.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(gatewayResponse.Body, 4096))
		err := fmt.Errorf("the API gateway's inference API tunnel service answered HTTP %d (%s)",
			gatewayResponse.StatusCode, detail)
		endWithStatus(controlRequest, toNodeWriter, unavailableStatus(err))
		return err
	}
	_, copyErr := io.Copy(toNodeWriter, gatewayResponse.Body)
	if copyErr != nil {
		copyErr = fmt.Errorf("the inference API tunnel ended while passing the API gateway's messages to the inference node: %w", copyErr)
		endWithStatus(controlRequest, toNodeWriter, unavailableStatus(copyErr))
		return copyErr
	}
	// A gRPC status: in the trailers, or in the headers of a call the
	// gateway refused before any message (trailers-only).
	statusHeader := gatewayResponse.Trailer
	if statusHeader.Get(TunnelStatusTrailer) == "" {
		statusHeader = gatewayResponse.Header
	}
	endWithStatus(controlRequest, toNodeWriter, statusHeader)
	if code := statusHeader.Get(TunnelStatusTrailer); code != "" && code != "0" {
		return fmt.Errorf("the API gateway ended the inference API tunnel with gRPC status %s: %s",
			code, statusHeader.Get(TunnelMessageTrailer))
	}
	return nil
}

// tunnelFinishWait bounds how long the bridge waits for the node to end its
// side of a control stream whose gateway call ended.
const tunnelFinishWait = 5 * time.Second

// endWithStatus ends the control stream's request with the gateway's status
// as its trailers.
func endWithStatus(controlRequest *http.Request, toNode *io.PipeWriter, statusHeader http.Header) {
	for _, name := range []string{TunnelStatusTrailer, TunnelMessageTrailer, TunnelStatusDetailsTrailer} {
		if value := statusHeader.Get(name); value != "" {
			controlRequest.Trailer.Set(name, value)
		}
	}
	_ = toNode.Close()
}

// unavailableStatus is gRPC UNAVAILABLE (14) with the reason, as the node
// reads a tunnel the gateway could not take.
func unavailableStatus(err error) http.Header {
	return http.Header{TunnelStatusTrailer: {"14"}, TunnelMessageTrailer: {url.PathEscape(err.Error())}}
}

// TunnelHub is the transport endpoint's request listener for the API
// gateway: a request names its inference node (TunnelNodeHeader) and the
// replica and engine path (TunnelRequestPath), and the hub sends it as one
// stream on that node's current inference API tunnel connection, passing
// the response through as it arrives. Cancelling the request (the gateway's
// client went away) resets the stream, which cancels the engine request on
// the node.
type TunnelHub struct {
	mu    sync.Mutex
	nodes map[string]*hubEntry
	// ended keeps each node's last endedTunnelsKept connections that ended,
	// newest last, with their facts at the end: what a failure report needs
	// after the connection is gone.
	ended map[string][]TunnelConnectionFacts
	// registered wakes whoever waits for a node to connect (Connected).
	registered chan struct{}
}

// endedTunnelsKept is how many ended connections the hub remembers per node.
const endedTunnelsKept = 5

type hubEntry struct {
	transport *TunnelTransport
}

// NewTunnelHub is a hub with no node connected.
func NewTunnelHub() *TunnelHub {
	return &TunnelHub{
		nodes: map[string]*hubEntry{}, ended: map[string][]TunnelConnectionFacts{},
		registered: make(chan struct{}),
	}
}

// TunnelNodeFacts are one inference node's tunnel connections as this hub
// knows them: the current one, if any, and the last ones that ended.
type TunnelNodeFacts struct {
	InferenceNodeID string                  `json:"inference_node_id"`
	Current         *TunnelConnectionFacts  `json:"current,omitempty"`
	Ended           []TunnelConnectionFacts `json:"ended"`
}

// ServeFacts answers Facts as JSON.
func (h *TunnelHub) ServeFacts(writer http.ResponseWriter, _ *http.Request) {
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(h.Facts())
}

// Facts are every node's tunnel connections now, in node id order.
func (h *TunnelHub) Facts() []TunnelNodeFacts {
	h.mu.Lock()
	ids := make([]string, 0, len(h.nodes)+len(h.ended))
	current := map[string]*TunnelTransport{}
	for id, entry := range h.nodes {
		ids = append(ids, id)
		current[id] = entry.transport
	}
	ended := map[string][]TunnelConnectionFacts{}
	for id, list := range h.ended {
		if _, seen := current[id]; !seen {
			ids = append(ids, id)
		}
		ended[id] = append([]TunnelConnectionFacts(nil), list...)
	}
	h.mu.Unlock()
	sort.Strings(ids)
	all := make([]TunnelNodeFacts, 0, len(ids))
	for _, id := range ids {
		node := TunnelNodeFacts{InferenceNodeID: id, Ended: ended[id]}
		if node.Ended == nil {
			node.Ended = []TunnelConnectionFacts{}
		}
		if transport := current[id]; transport != nil {
			facts := transport.Facts()
			facts.InferenceNodeID = id
			node.Current = &facts
		}
		all = append(all, node)
	}
	return all
}

// Connected answers once inferenceNodeID has a tunnel connection here, or
// when ctx ends.
func (h *TunnelHub) Connected(ctx context.Context, inferenceNodeID string) error {
	for {
		h.mu.Lock()
		_, connected := h.nodes[inferenceNodeID]
		wake := h.registered
		h.mu.Unlock()
		if connected {
			return nil
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Register makes transport the way to inferenceNodeID's tunnel, replacing
// an older connection of the same node; the returned function withdraws it
// (and only it: a newer connection that replaced it stays).
func (h *TunnelHub) Register(inferenceNodeID string, transport *TunnelTransport) func() {
	entry := &hubEntry{transport: transport}
	h.mu.Lock()
	h.nodes[inferenceNodeID] = entry
	close(h.registered)
	h.registered = make(chan struct{})
	h.mu.Unlock()
	return func() {
		facts := transport.Facts()
		facts.InferenceNodeID = inferenceNodeID
		now := time.Now()
		facts.EndedAt = &now
		facts.Ended = "closed"
		if ending, ok := transport.conn.(interface{ Ended() error }); ok && ending.Ended() != nil {
			facts.Ended = ending.Ended().Error()
		}
		facts.RequestsInFlight = 0
		facts.TakesRequests = false
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.nodes[inferenceNodeID] == entry {
			delete(h.nodes, inferenceNodeID)
		}
		h.ended[inferenceNodeID] = append(h.ended[inferenceNodeID], facts)
		if list := h.ended[inferenceNodeID]; len(list) > endedTunnelsKept {
			h.ended[inferenceNodeID] = list[len(list)-endedTunnelsKept:]
		}
	}
}

// TunnelNotConnectedCode is the refusal of a request for a node with no
// tunnel connection at this endpoint (it disconnected, or connected through
// another control-plane machine since).
const TunnelNotConnectedCode = "inference-gateway-connection-lost"

func (h *TunnelHub) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	inferenceNodeID := request.Header.Get(TunnelNodeHeader)
	if request.Method == http.MethodConnect {
		h.serveByteStream(writer, request, inferenceNodeID)
		return
	}
	if _, ok := TunnelRequestOfPath(request.URL.EscapedPath()); !ok || inferenceNodeID == "" {
		http.Error(writer, "a request through the inference API tunnel names its inference node in "+
			TunnelNodeHeader+" and its replica, container and port in the path "+
			TunnelRequestPathPrefix+"<replica>/<container>/<port><engine path>",
			http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	entry := h.nodes[inferenceNodeID]
	h.mu.Unlock()
	if entry == nil {
		writer.Header().Set(TunnelRefusalHeader, TunnelNotConnectedCode)
		http.Error(writer, fmt.Sprintf("Inference node %s is not connected to this control-plane machine's "+
			"inference API tunnel", inferenceNodeID), http.StatusServiceUnavailable)
		return
	}
	outbound := request.Clone(request.Context())
	// The path is relayed byte for byte (RawPath with Path), so the node splits
	// the same escaped path the API gateway sent.
	outbound.URL = &url.URL{Scheme: "http", Host: "inference-node", Path: request.URL.Path,
		RawPath: request.URL.RawPath, RawQuery: request.URL.RawQuery}
	outbound.Host = "inference-node"
	outbound.RequestURI = ""
	outbound.Header.Del(TunnelNodeHeader)
	for _, name := range hopHeaders {
		outbound.Header.Del(name)
	}
	response, err := entry.transport.RoundTrip(outbound)
	if err != nil {
		if request.Context().Err() != nil {
			return
		}
		writer.Header().Set(TunnelRefusalHeader, TunnelNotConnectedCode)
		http.Error(writer, fmt.Sprintf("The request could not be sent over inference node %s's inference API tunnel: %v",
			inferenceNodeID, err), http.StatusBadGateway)
		return
	}
	defer func() { _ = response.Body.Close() }()
	for name, values := range response.Header {
		writer.Header()[name] = values
	}
	for _, name := range hopHeaders {
		writer.Header().Del(name)
	}
	writer.WriteHeader(response.StatusCode)
	// The status goes out before the first byte of the body: an engine that
	// answers its headers and then thinks (a long prefill) must not leave
	// the API gateway waiting for them.
	if err := http.NewResponseController(writer).Flush(); err != nil {
		return
	}
	if err := copyFlushing(writer, response.Body); err != nil {
		// The response is already under way: resetting the stream is the
		// one way to tell the gateway it did not arrive whole.
		panic(http.ErrAbortHandler)
	}
}

// serveByteStream relays one byte stream a control-plane component opened
// (an HTTP/2 CONNECT naming the node and the target) to the node's tunnel,
// where the node decides whether the target may be reached.
func (h *TunnelHub) serveByteStream(writer http.ResponseWriter, request *http.Request, inferenceNodeID string) {
	h.mu.Lock()
	entry := h.nodes[inferenceNodeID]
	h.mu.Unlock()
	if entry == nil {
		writer.Header().Set(TunnelRefusalHeader, TunnelNotConnectedCode)
		http.Error(writer, fmt.Sprintf("Inference node %s is not connected to this control-plane machine's "+
			"inference API tunnel", inferenceNodeID), http.StatusServiceUnavailable)
		return
	}
	port, err := strconv.ParseUint(request.Header.Get(TunnelTargetPortHeader), 10, 16)
	if err != nil || request.Header.Get(TunnelTargetKindHeader) != string(TargetKindReplicaPort) {
		writer.Header().Set(TunnelRefusalHeader, ByteStreamTargetUnknownCode)
		http.Error(writer, "a byte stream names the target kind "+string(TargetKindReplicaPort)+
			", a replica and a port", http.StatusBadRequest)
		return
	}
	stream, err := OpenByteStream(request.Context(), entry.transport, request.Header.Get(TunnelTargetReplicaHeader), uint32(port))
	if err != nil {
		var refused *ByteStreamRefusedError
		if errors.As(err, &refused) {
			writer.Header().Set(TunnelRefusalHeader, refused.Code)
			http.Error(writer, refused.Reason, http.StatusForbidden)
			return
		}
		writer.Header().Set(TunnelRefusalHeader, TunnelNotConnectedCode)
		http.Error(writer, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = stream.Close() }()
	writer.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(writer)
	if err := controller.Flush(); err != nil {
		return
	}
	if err := controller.EnableFullDuplex(); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(stream, request.Body)
		_ = stream.Close()
	}()
	_ = copyFlushing(writer, stream)
	_ = stream.Close()
	<-done
}

// hopHeaders are the HTTP/1 connection headers no hop passes on.
var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Connection", "Transfer-Encoding", "Upgrade", "Te"}

// copyFlushing copies a response body, flushing every read so a streamed
// response (tokens) reaches the client as it is produced.
func copyFlushing(writer http.ResponseWriter, body io.Reader) error {
	controller := http.NewResponseController(writer)
	buffer := make([]byte, 32<<10)
	for {
		read, err := body.Read(buffer)
		if read > 0 {
			if _, writeErr := writer.Write(buffer[:read]); writeErr != nil {
				return writeErr
			}
			if flushErr := controller.Flush(); flushErr != nil {
				return flushErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// Byte streams (contracts/inference-node-transport.md, "Byte streams"): one
// HTTP/2 CONNECT stream (RFC 9113, 8.5) from the control plane to one target
// on the inference node, the target named in headers; the node decides
// whether the target may be reached, and copies bytes both ways.
const (
	// TunnelTargetKindHeader names the kind of target. A kind the node does
	// not know is refused.
	TunnelTargetKindHeader = "X-Onprem-Ai-Byte-Stream-Target-Kind"
	// TunnelTargetReplicaHeader names the replica of a replica-port target.
	TunnelTargetReplicaHeader = "X-Onprem-Ai-Byte-Stream-Replica-Id"
	// TunnelTargetPortHeader names the port of a replica-port target, as the
	// replica's desired state declares it (its container port).
	TunnelTargetPortHeader = "X-Onprem-Ai-Byte-Stream-Port"
)

// TargetKind is a kind of byte stream target: the target vocabulary. Adding
// one adds a value here and its authorization rule on the node.
type TargetKind string

// TargetKindReplicaPort is a port of an inference service replica that its
// desired state declares with the exposure INGRESS_EXPOSURE_BYTE_STREAM.
const TargetKindReplicaPort TargetKind = "replica-port"

// The node's refusals of a byte stream, in TunnelRefusalHeader.
const (
	ByteStreamTargetUnknownCode = "byte-stream-target-unknown"
	ByteStreamTargetRefusedCode = "byte-stream-target-refused"
	ByteStreamTargetUnreachable = "byte-stream-target-unreachable"
)

// OpenByteStream opens one byte stream on a node's tunnel connection to a
// replica's port: the connection to it, as the node accepted it, or the
// node's refusal with its reason.
func OpenByteStream(ctx context.Context, tunnel http.RoundTripper, inferenceServiceReplicaID string, port uint32) (io.ReadWriteCloser, error) {
	toNode, toNodeWriter := io.Pipe()
	request, err := http.NewRequestWithContext(ctx, http.MethodConnect, "", toNode)
	if err != nil {
		return nil, err
	}
	request.URL = &url.URL{Scheme: "http", Host: "inference-node"}
	request.Host = "inference-node"
	request.Header.Set(TunnelTargetKindHeader, string(TargetKindReplicaPort))
	request.Header.Set(TunnelTargetReplicaHeader, inferenceServiceReplicaID)
	request.Header.Set(TunnelTargetPortHeader, fmt.Sprintf("%d", port))
	response, err := tunnel.RoundTrip(request)
	if err != nil {
		_ = toNodeWriter.Close()
		return nil, fmt.Errorf("the byte stream to replica %s port %d could not be opened: %w", inferenceServiceReplicaID, port, err)
	}
	if response.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		_ = response.Body.Close()
		_ = toNodeWriter.Close()
		return nil, &ByteStreamRefusedError{
			Code:   response.Header.Get(TunnelRefusalHeader),
			Reason: strings.TrimSpace(string(detail)),
		}
	}
	return &byteStream{Reader: response.Body, toNode: toNodeWriter, fromNode: response.Body}, nil
}

// ByteStreamRefusedError is the node's refusal of a byte stream.
type ByteStreamRefusedError struct {
	Code   string
	Reason string
}

func (e *ByteStreamRefusedError) Error() string {
	return fmt.Sprintf("the inference node refused the byte stream (%s): %s", e.Code, e.Reason)
}

type byteStream struct {
	io.Reader
	toNode   *io.PipeWriter
	fromNode io.Closer
}

func (s *byteStream) Write(p []byte) (int, error) { return s.toNode.Write(p) }

func (s *byteStream) Close() error {
	_ = s.toNode.Close()
	return s.fromNode.Close()
}
