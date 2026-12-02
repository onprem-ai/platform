package transport

import (
	"context"
	"net"

	"github.com/coder/websocket"
)

// messageConn turns a WebSocket into the byte stream the inner TLS runs on,
// with this transport's limits: no message is longer than MaxMessageBytes
// (a longer write is split, never fragmented within one message), and no
// message longer than ReadLimitBytes is accepted.
//
// websocket.NetConn already adapts a WebSocket to net.Conn, with two
// semantics this transport overrides: it disables the read limit, and it
// writes each Write as one message of any length.
type messageConn struct {
	net.Conn
}

func newMessageConn(ctx context.Context, socket *websocket.Conn) *messageConn {
	conn := websocket.NetConn(ctx, socket, websocket.MessageBinary)
	// NetConn sets no limit; set ours after it.
	socket.SetReadLimit(ReadLimitBytes)
	return &messageConn{Conn: conn}
}

// Write sends p as messages of at most MaxMessageBytes each. The inner TLS
// writes one record per call after its handshake, which already fits; the
// split covers the handshake flights, which crypto/tls buffers into one
// write.
func (c *messageConn) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		end := min(written+MaxMessageBytes, len(p))
		n, err := c.Conn.Write(p[written:end])
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}
