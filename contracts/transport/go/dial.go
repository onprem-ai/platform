package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"

	"github.com/coder/websocket"
)

// Credentials is what an inference node proves itself with and verifies the
// control plane against inside the connection.
type Credentials struct {
	// Certificate is the inference node certificate and its key; nil only
	// for enrollment, which a node opens before it has one.
	Certificate *tls.Certificate
	// ControlPlaneRoots are the control plane's own roots: the trust
	// bundle. Never the machine's system roots.
	ControlPlaneRoots *x509.CertPool
	// PinnedRootFingerprint, while joining (before the node holds the trust
	// bundle), is the SHA-256 of the root the install command pinned
	// (--control-plane-root-certificate-sha256), lowercase hex: the endpoint presents its root after its
	// certificate, and the presented root with this fingerprint is the
	// anchor. Used only when ControlPlaneRoots is nil.
	PinnedRootFingerprint string
}

// Dialer opens connections of the inference node transport from an
// inference node.
type Dialer struct {
	// Address is the control plane's inference port, host:port, as the
	// operator wrote it.
	Address string
	// DialContext opens the TCP connection to Address: directly, or through
	// the node's forward proxy (HTTP CONNECT). The outer TLS and the
	// WebSocket run end to end inside it.
	DialContext func(ctx context.Context, address string) (net.Conn, error)
	// OuterTLS is the TLS configuration of the connection to the edge
	// proxy: the node's server rule for the control plane's public or own
	// certificate. Its NextProtos are replaced: the outer connection speaks
	// HTTP/1.1 only, because the edge cannot carry a WebSocket over HTTP/2
	// (docs/learnings/261010-websocket-tunnel-pitfalls.md, 2.4).
	OuterTLS *tls.Config
	// Credentials returns the identity for the inner TLS, asked on every
	// dial so a renewed certificate or a changed trust bundle is what the
	// next connection uses.
	Credentials func() (Credentials, error)

	timing timing
	random func() float64
}

func (d *Dialer) timings() timing {
	if d.timing == (timing{}) {
		return defaultTiming
	}
	return d.timing
}

func (d *Dialer) sample() float64 {
	if d.random != nil {
		return d.random()
	}
	return rand.Float64() //nolint:gosec // connection age jitter, never credential material
}

// Dial opens one connection: the WebSocket upgrade at the connection's path
// inside the outer TLS, then the inner TLS 1.3 handshake. The answer is
// ready for HTTP/2. Every failure says what the operator does next
// (UpgradeRefusedError, NotTransportEndpointError, InnerHandshakeError, and
// the forward proxy's own errors from DialContext).
func (d *Dialer) Dial(ctx context.Context, connection Connection) (*Conn, error) {
	if !connection.Valid() {
		return nil, fmt.Errorf("%q is not an inference node connection", connection)
	}
	credentials, err := d.Credentials()
	if err != nil {
		return nil, err
	}
	inner, err := clientInnerTLSConfig(credentials)
	if err != nil {
		return nil, err
	}
	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancelHandshake()

	socket, err := d.upgrade(handshakeCtx, connection)
	if err != nil {
		return nil, err
	}
	// The connection's own context: it outlives this call and every
	// request on the connection, and ends only with the connection.
	connectionCtx, cancelConnection := context.WithCancel(context.Background())
	stream := newMessageConn(connectionCtx, socket)
	session := tls.Client(stream, inner)
	if err := session.HandshakeContext(handshakeCtx); err != nil {
		cancelConnection()
		_ = socket.CloseNow()
		var untrusted *untrustedEndpointError
		return nil, &InnerHandshakeError{Address: d.Address, Connection: connection,
			Untrusted: errors.As(err, &untrusted), Err: err}
	}
	if session.ConnectionState().NegotiatedProtocol != "h2" {
		cancelConnection()
		_ = socket.CloseNow()
		return nil, &InnerHandshakeError{Address: d.Address, Connection: connection,
			Err: errors.New("the control plane did not agree to HTTP/2 inside the connection")}
	}

	conn := newConn(session, socket, cancelConnection, d.Address, connection)
	t := d.timings()
	conn.goTied(func() { conn.pingLoop(t) })
	age := t.connectionAge(d.sample())
	conn.goTied(func() { conn.ageLoop(age, t.drainTimeout) })
	return conn, nil
}

// upgrade performs the WebSocket handshake at the connection's path.
func (d *Dialer) upgrade(ctx context.Context, connection Connection) (*websocket.Conn, error) {
	outer := d.OuterTLS.Clone()
	outer.NextProtos = []string{"http/1.1"}
	client := &http.Client{
		Transport: &http.Transport{
			DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				raw, err := d.DialContext(ctx, d.Address)
				if err != nil {
					return nil, err
				}
				session := tls.Client(raw, outer)
				if err := session.HandshakeContext(ctx); err != nil {
					_ = raw.Close()
					return nil, fmt.Errorf("the TLS connection to the control plane at %s did not complete: %w", d.Address, err)
				}
				return session, nil
			},
			// The proxy, when there is one, is already inside DialContext.
			Proxy:             nil,
			ForceAttemptHTTP2: false,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// A redirect is an answer, never something to follow: the
			// node connects to the address it was installed with.
			return http.ErrUseLastResponse
		},
	}
	socket, response, err := websocket.Dial(ctx, "wss://"+d.Address+connection.Path(), &websocket.DialOptions{
		HTTPClient:      client,
		Subprotocols:    []string{Subprotocol},
		CompressionMode: websocket.CompressionDisabled,
	})
	if response != nil && response.Body != nil && err != nil {
		// The library keeps the first bytes of a refusing answer's body in
		// memory; reading them is how the refusal names its reason.
		defer func() { _ = response.Body.Close() }()
	}
	if err != nil {
		if response != nil && response.StatusCode != http.StatusSwitchingProtocols {
			var body []byte
			if response.Body != nil {
				body, _ = io.ReadAll(io.LimitReader(response.Body, upgradeDetailLimit+1))
			}
			return nil, upgradeRefused(d.Address, connection, response, body)
		}
		return nil, fmt.Errorf("the %s connection to the control plane at %s could not be opened: %w", connection, d.Address, err)
	}
	if socket.Subprotocol() != Subprotocol {
		_ = socket.CloseNow()
		return nil, &NotTransportEndpointError{Address: d.Address, Connection: connection, Answered: socket.Subprotocol()}
	}
	return socket, nil
}
