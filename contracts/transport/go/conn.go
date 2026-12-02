package transport

import (
	"context"
	"crypto/tls"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// timing is every duration a connection's lifecycle runs on. The values are
// the protocol's (protocol.go); tests shorten them inside a synctest bubble.
type timing struct {
	pingInterval time.Duration
	pingTimeout  time.Duration
	// silenceLimit is how long the transport endpoint waits for any ping
	// from the inference node before it ends the connection as lost.
	silenceLimit time.Duration
	minAge       time.Duration
	maxAge       time.Duration
	// drainTimeout is how long a connection that reached its age stays
	// open for the work already on it before it is closed: above the
	// 600-second inference request timeout, so a generation in flight
	// finishes.
	drainTimeout time.Duration
}

var defaultTiming = timing{
	pingInterval: PingInterval,
	pingTimeout:  PingTimeout,
	silenceLimit: 3 * PingInterval,
	minAge:       MinConnectionAge,
	maxAge:       MaxConnectionAge,
	drainTimeout: 11 * time.Minute,
}

// Conn is one established connection of the inference node transport: the
// inner TLS session, ready for HTTP/2. It is a net.Conn; the methods below
// add what the transport knows about the connection.
//
// The connection must be read continuously (HTTP/2 always does): the
// WebSocket's pings and pongs are processed by the reader.
type Conn struct {
	*tls.Conn
	socket     *websocket.Conn
	cancel     context.CancelFunc
	address    string
	connection Connection

	ending   atomic.Pointer[error]
	draining chan struct{}
	closed   chan struct{}
	once     sync.Once
	group    sync.WaitGroup
}

func newConn(inner *tls.Conn, socket *websocket.Conn, cancel context.CancelFunc, address string, connection Connection) *Conn {
	return &Conn{
		Conn:       inner,
		socket:     socket,
		cancel:     cancel,
		address:    address,
		connection: connection,
		draining:   make(chan struct{}),
		closed:     make(chan struct{}),
	}
}

// Connection is the logical connection this is.
func (c *Conn) Connection() Connection { return c.connection }

// Draining is closed when the connection reached its age (the inference
// node's side) and should take no new work; it is closed for good a drain
// timeout later. A caller that can stop opening streams (an HTTP/2 GOAWAY)
// does so when this fires.
func (c *Conn) Draining() <-chan struct{} { return c.draining }

// Done is closed when the connection has ended, for whatever reason.
func (c *Conn) Done() <-chan struct{} { return c.closed }

// Ended is why the connection ended on its own (a lost path, its age), or
// nil while it is open or when it was closed by Close.
func (c *Conn) Ended() error {
	if ending := c.ending.Load(); ending != nil {
		return *ending
	}
	return nil
}

// Read reads from the inner TLS; once the transport ended the connection,
// the error is the reason it did.
func (c *Conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		if ending := c.Ended(); ending != nil {
			return n, ending
		}
	}
	return n, err
}

// Write writes to the inner TLS; once the transport ended the connection,
// the error is the reason it did.
func (c *Conn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		if ending := c.Ended(); ending != nil {
			return n, ending
		}
	}
	return n, err
}

// Close ends the connection at once: the socket is closed without the
// WebSocket close handshake. The layer above already ends a connection
// gracefully (HTTP/2 GOAWAY, gRPC's own stream ends) before it closes it,
// and the handshake would wait for a peer that may never answer: a path that
// stopped carrying data, or a peer whose reader is busy. The peer reads the
// closed socket as the end of the connection. Background work stops before
// Close returns.
func (c *Conn) Close() error {
	c.once.Do(func() {
		refuse(c.socket)
		c.cancel()
		close(c.closed)
	})
	c.group.Wait()
	return nil
}

// end closes the connection for a reason the transport found, which every
// later Read and Write answers with. It closes the socket at once, without
// the WebSocket close handshake: a path that stopped carrying data cannot
// complete one, and a connection that reached its age has already had its
// drain period for the work on it. The peer reads the closed socket as the
// end of the connection and reconnects.
func (c *Conn) end(reason error) {
	c.ending.CompareAndSwap(nil, &reason)
	c.once.Do(func() {
		refuse(c.socket)
		c.cancel()
		close(c.closed)
	})
}

// refuse closes a WebSocket at once, without the close handshake. The
// library's handshake waits up to five seconds for the peer's close frame,
// which a peer that is refused, or a path that stopped carrying data, never
// sends; and a CloseNow during that wait waits for it too. The peer of a
// refused handshake already has the inner TLS alert that says why.
func refuse(socket *websocket.Conn) {
	_ = socket.CloseNow()
}

// go runs work tied to the connection's life; Close waits for it.
func (c *Conn) goTied(work func()) {
	c.group.Add(1)
	go func() {
		defer c.group.Done()
		work()
	}()
}

// pingLoop is the inference node's side of liveness: a ping every interval,
// and a connection whose ping goes unanswered is ended as lost.
func (c *Conn) pingLoop(t timing) {
	ticker := time.NewTicker(t.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), t.pingTimeout)
		err := c.socket.Ping(ctx)
		cancel()
		if err == nil {
			continue
		}
		select {
		case <-c.closed:
			return
		default:
		}
		c.end(&ConnectionLostError{Address: c.address, Connection: c.connection,
			Silence: t.pingInterval + t.pingTimeout})
		return
	}
}

// ageLoop is the inference node's rekeying: at the connection's age it
// starts draining, and a drain timeout later it ends.
func (c *Conn) ageLoop(age, drain time.Duration) {
	timer := time.NewTimer(age)
	defer timer.Stop()
	select {
	case <-c.closed:
		return
	case <-timer.C:
	}
	close(c.draining)
	timer.Reset(drain)
	select {
	case <-c.closed:
		return
	case <-timer.C:
	}
	c.end(&ConnectionRenewedError{Address: c.address, Connection: c.connection, Age: age})
}

// silenceLoop is the transport endpoint's side of liveness: an inference
// node sends a ping every interval, and one silent for the limit is gone.
func (c *Conn) silenceLoop(limit time.Duration, lastPing *atomic.Int64) {
	ticker := time.NewTicker(limit / 3)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-ticker.C:
		}
		silence := time.Since(time.Unix(0, lastPing.Load()))
		if silence >= limit {
			c.end(&ConnectionLostError{Address: c.address, Connection: c.connection, Silence: silence.Truncate(time.Second)})
			return
		}
	}
}
