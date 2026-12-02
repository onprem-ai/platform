package transport

import (
	"fmt"
	"time"
)

// Connection is one logical connection between an inference node and the
// control plane. Each has its own path, and so its own WebSocket and its own
// inner TLS session: the connections stay separate (CLAUDE.md, transport
// boundaries).
type Connection string

// The logical connections, in the vocabulary of the URL path.
const (
	ConnectionEnrollment         Connection = "enrollment"
	ConnectionManagement         Connection = "management"
	ConnectionFileTransfers      Connection = "file-transfers"
	ConnectionInferenceAPITunnel Connection = "inference-api-tunnel"
	ConnectionMetrics            Connection = "metrics"
)

// Connections lists every logical connection, in a stable order.
var Connections = []Connection{
	ConnectionEnrollment,
	ConnectionManagement,
	ConnectionFileTransfers,
	ConnectionInferenceAPITunnel,
	ConnectionMetrics,
}

// PathPrefix is the URL path every connection's WebSocket upgrade starts
// with. The "v1" is the version of layers 1 and 2, raised only when they
// change.
const PathPrefix = "/inference-node/v1/connect/"

// Path is the URL path of a connection's WebSocket upgrade.
func (c Connection) Path() string { return PathPrefix + string(c) }

// Valid says whether c is one of the logical connections.
func (c Connection) Valid() bool {
	for _, known := range Connections {
		if c == known {
			return true
		}
	}
	return false
}

// ConnectionOfPath is the connection a WebSocket upgrade path names, or the
// reason it names none.
func ConnectionOfPath(path string) (Connection, error) {
	if len(path) <= len(PathPrefix) || path[:len(PathPrefix)] != PathPrefix {
		return "", fmt.Errorf("the path %q is not an inference node connection path (%s<connection>)", path, PathPrefix)
	}
	connection := Connection(path[len(PathPrefix):])
	if !connection.Valid() {
		return "", fmt.Errorf("the path %q names no inference node connection (one of %v)", path, Connections)
	}
	return connection, nil
}

// requiresClientCertificate says whether the inner TLS of a connection
// requires the inference node's certificate. Enrollment is the one
// connection a node opens before it has a certificate; its join token, inside
// the gRPC call, is the proof.
func (c Connection) requiresClientCertificate() bool { return c != ConnectionEnrollment }

// Subprotocol is the WebSocket subprotocol both sides negotiate. A server
// that answers 101 without it is not the control plane's transport endpoint
// (a misrouted upgrade), and the connection is refused.
const Subprotocol = "onprem-ai.inference-node-transport.v1"

const (
	// MaxMessageBytes bounds every WebSocket message either side sends. The
	// inner TLS writes one record per message, at most 16 KiB of plaintext
	// plus its overhead, so this bound is never reached by a correct peer.
	// Middleboxes that inspect WebSocket traffic limit message sizes, and a
	// small bound keeps the tunnel under the common ones
	// (docs/learnings/261010-websocket-tunnel-pitfalls.md, 1.1).
	MaxMessageBytes = 16*1024 + 256

	// ReadLimitBytes is the largest message a side accepts. It is above
	// MaxMessageBytes so a peer is never refused for its own bound, and
	// bounded so an unauthenticated peer (before the inner TLS) cannot make
	// a side buffer without limit (pitfalls, 3.1).
	ReadLimitBytes = 64 * 1024

	// PingInterval is how often the inference node sends a WebSocket ping.
	// Every proxy between the node and the control plane closes a
	// connection that carries nothing for its idle timeout, commonly 30 to
	// 100 seconds; a ping is data at the WebSocket layer, which every proxy
	// reading frames counts (pitfalls, 1.3). Liveness of a connection is
	// decided inside it, by the heartbeats of the management stream and
	// the inference API tunnel; the ping keeps the path open.
	PingInterval = 20 * time.Second

	// PingTimeout is how long a ping may go unanswered before the
	// connection is ended as lost.
	PingTimeout = 20 * time.Second

	// HandshakeTimeout bounds the upgrade and the inner TLS handshake
	// together.
	HandshakeTimeout = 20 * time.Second

	// MinConnectionAge and MaxConnectionAge bound how long the inference
	// node keeps one connection: it is reopened at a random age between
	// them, so every connection gets fresh keys from a new handshake. Go's
	// crypto/tls answers a peer's TLS 1.3 KeyUpdate but cannot send one
	// (pitfalls, 4.3); the random age keeps nodes that connected together
	// from renewing together.
	MinConnectionAge = 20 * time.Hour
	// MaxConnectionAge is the upper bound of that random age.
	MaxConnectionAge = 28 * time.Hour

	// MaxRetryAfter bounds how long a node follows a Retry-After answer to
	// an upgrade the transport endpoint refused for load.
	MaxRetryAfter = 60 * time.Second
)
