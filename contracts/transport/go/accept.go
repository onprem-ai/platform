package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// ServerIdentity is what the transport endpoint answers the inner TLS with
// and verifies inference nodes against. Both are asked per handshake, so a
// renewed certificate or a rotated trust bundle reaches the next connection
// without a restart.
type ServerIdentity interface {
	// Certificate is the endpoint's certificate (TransportEndpointURI,
	// server authentication, issued by the control plane's own root) and
	// its key.
	Certificate() (*tls.Certificate, error)
	// InferenceNodeRoots is the trust bundle inference node certificates
	// chain to.
	InferenceNodeRoots() *x509.CertPool
}

// Admission decides whether a new connection is let in now. Allow answers
// true to admit, or false and the wait to ask the node for.
type Admission interface {
	Allow() (bool, time.Duration)
}

// Acceptor accepts connections of the inference node transport at the
// control plane's inference node transport endpoint, behind the edge proxy.
type Acceptor struct {
	Identity  ServerIdentity
	Admission Admission
	timing    timing
}

func (a *Acceptor) timings() timing {
	if a.timing == (timing{}) {
		return defaultTiming
	}
	return a.timing
}

// AcceptedConn is a connection the endpoint accepted: the inner TLS session
// and the inference node it authenticated.
type AcceptedConn struct {
	*Conn
	// InferenceNodeCertificate is the certificate the node presented and
	// the inner TLS verified; nil for enrollment.
	InferenceNodeCertificate *x509.Certificate
	// InferenceNodeID is the node the certificate names; empty for
	// enrollment.
	InferenceNodeID string
}

// Accept answers one WebSocket upgrade request and runs the inner TLS
// handshake. On a refusal it has already answered the request (403, 404,
// 426, 503 with Retry-After) and returns why. Nothing is allocated per node
// before the inner handshake completes.
func (a *Acceptor) Accept(writer http.ResponseWriter, request *http.Request) (*AcceptedConn, error) {
	connection, err := ConnectionOfPath(request.URL.Path)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusNotFound)
		return nil, err
	}
	if request.Header.Get("Origin") != "" {
		http.Error(writer, errBrowserOrigin.Error(), http.StatusForbidden)
		return nil, errBrowserOrigin
	}
	if !offersSubprotocol(request) {
		http.Error(writer, errNoSubprotocolOffered.Error(), http.StatusBadRequest)
		return nil, errNoSubprotocolOffered
	}
	if a.Admission != nil {
		if admitted, wait := a.Admission.Allow(); !admitted {
			seconds := max(int(wait/time.Second), 1)
			writer.Header().Set("Retry-After", strconv.Itoa(seconds))
			http.Error(writer, "the control plane is accepting many inference node connections at once; retry later",
				http.StatusServiceUnavailable)
			return nil, fmt.Errorf("refused a %s connection for load, retry in %d seconds", connection, seconds)
		}
	}
	// The pings the node sends keep the connection alive; the library
	// answers them while HTTP/2 reads, and each one is noted here.
	var lastPing atomic.Int64
	lastPing.Store(time.Now().UnixNano())
	socket, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
		Subprotocols:    []string{Subprotocol},
		CompressionMode: websocket.CompressionDisabled,
		// Origin is refused above: no browser ever opens these.
		InsecureSkipVerify: true,
		OnPingReceived: func(context.Context, []byte) bool {
			lastPing.Store(time.Now().UnixNano())
			return true
		},
	})
	if err != nil {
		return nil, fmt.Errorf("the %s connection's WebSocket upgrade failed: %w", connection, err)
	}

	t := a.timings()
	connectionCtx, cancelConnection := context.WithCancel(context.Background())
	stream := newMessageConn(connectionCtx, socket)
	session := tls.Server(stream, serverInnerTLSConfig(a.Identity, connection))
	// The request is hijacked: its context no longer tracks the
	// connection, so the handshake carries its own bound.
	handshakeCtx, cancelHandshake := context.WithTimeout(context.Background(), HandshakeTimeout)
	defer cancelHandshake()
	if err := session.HandshakeContext(handshakeCtx); err != nil {
		cancelConnection()
		refuse(socket)
		return nil, fmt.Errorf("the inner TLS handshake of a %s connection from %s failed: %w",
			connection, request.RemoteAddr, err)
	}
	state := session.ConnectionState()
	if state.NegotiatedProtocol != "h2" {
		cancelConnection()
		refuse(socket)
		return nil, fmt.Errorf("a %s connection from %s did not agree to HTTP/2 inside the connection",
			connection, request.RemoteAddr)
	}
	accepted := &AcceptedConn{Conn: newConn(session, socket, cancelConnection, request.RemoteAddr, connection)}
	if connection.requiresClientCertificate() {
		if len(state.PeerCertificates) == 0 {
			accepted.end(errors.New("no inference node certificate"))
			return nil, fmt.Errorf("a %s connection from %s presented no inference node certificate",
				connection, request.RemoteAddr)
		}
		accepted.InferenceNodeCertificate = state.PeerCertificates[0]
		accepted.InferenceNodeID, _ = InferenceNodeIDOf(state.PeerCertificates[0])
	}
	accepted.goTied(func() { accepted.silenceLoop(t.silenceLimit, &lastPing) })
	return accepted, nil
}

// offersSubprotocol says whether the upgrade request offers the transport's
// subprotocol.
func offersSubprotocol(request *http.Request) bool {
	for _, value := range request.Header.Values("Sec-WebSocket-Protocol") {
		for offered := range strings.SplitSeq(value, ",") {
			if strings.TrimSpace(offered) == Subprotocol {
				return true
			}
		}
	}
	return false
}
