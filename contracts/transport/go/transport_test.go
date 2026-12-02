package transport

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// testTimeout bounds every wait on a join; a test that reaches it failed.
const testTimeout = 20 * time.Second

func dialAndAccept(t *testing.T, w *world, dialer *Dialer, connection Connection) (*Conn, *AcceptedConn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	client, err := dialer.Dial(ctx, connection)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	select {
	case server := <-w.accepted:
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		return client, server
	case err := <-w.refused:
		_ = client.Close()
		t.Fatalf("the endpoint refused: %v", err)
	case <-ctx.Done():
		_ = client.Close()
		t.Fatal("the endpoint never accepted")
	}
	return nil, nil
}

// exchange proves bytes cross both ways, in sizes above one message.
func exchange(t *testing.T, client net.Conn, server net.Conn, size int) {
	t.Helper()
	payload := []byte(strings.Repeat("prompt-secret-0123456789", size/24+1))[:size]
	errs := make(chan error, 2)
	go func() {
		_, err := client.Write(payload)
		errs <- err
	}()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(server, got); err != nil {
		t.Fatalf("server read: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatal("the server received other bytes than the client sent")
	}
	if err := <-errs; err != nil {
		t.Fatalf("client write: %v", err)
	}
	go func() {
		_, err := server.Write(payload)
		errs <- err
	}()
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatalf("client read: %v", err)
	}
	if err := <-errs; err != nil {
		t.Fatalf("server write: %v", err)
	}
}

func TestDirectConnectionCarriesBytesAndNamesTheNode(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	client, server := dialAndAccept(t, w, w.dialer(address, nil, w.public.pool()), ConnectionManagement)

	if server.InferenceNodeID != testNodeID {
		t.Fatalf("the endpoint authenticated %q, want %q", server.InferenceNodeID, testNodeID)
	}
	if server.Connection() != ConnectionManagement {
		t.Fatalf("connection %q", server.Connection())
	}
	if got := client.ConnectionState().NegotiatedProtocol; got != "h2" {
		t.Fatalf("negotiated %q inside, want h2", got)
	}
	if got := client.ConnectionState().Version; got != tls.VersionTLS13 {
		t.Fatalf("inner TLS version %x, want TLS 1.3", got)
	}
	exchange(t, client, server, 1<<20)
}

// oneConnListener hands one established connection to an http.Server, the
// way net/http serves a connection it did not accept itself.
type oneConnListener struct {
	conn net.Conn
	once chan struct{}
	done chan struct{}
}

func newOneConnListener(conn net.Conn) *oneConnListener {
	listener := &oneConnListener{conn: conn, once: make(chan struct{}, 1), done: make(chan struct{})}
	listener.once <- struct{}{}
	return listener
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case <-l.once:
		return l.conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

func TestHTTP2RunsOverTheConnection(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	client, server := dialAndAccept(t, w, w.dialer(address, nil, w.public.pool()), ConnectionManagement)

	// The inner TLS already negotiated h2, so both sides speak HTTP/2 over
	// the plaintext the TLS session delivers: unencrypted HTTP/2 to
	// net/http, which never sees the TLS.
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	httpServer := &http.Server{
		Protocols:         protocols,
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			_, _ = io.WriteString(writer, "answered "+request.Proto+" "+request.URL.Path)
		}),
	}
	go func() { _ = httpServer.Serve(newOneConnListener(server)) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	transport := &http.Transport{
		Protocols: protocols,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return client, nil
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		"http://inference-node-transport/onprem_ai.platform.v1.InferenceManagementService/Connect", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "answered HTTP/2.0 /onprem_ai.platform.v1.InferenceManagementService/Connect" {
		t.Fatalf("answer %q", body)
	}
}

func TestThroughAForwardProxy(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	proxy := startForwardProxy(t, passThrough)
	client, server := dialAndAccept(t, w, w.dialer(address, proxy.dial, w.public.pool()), ConnectionInferenceAPITunnel)
	exchange(t, client, server, 64*1024)
}

// The R2 case: a TLS inspection proxy that ends the outer TLS with its own
// certificate authority (which the machine trusts) and speaks HTTP/1.1. The
// connection works, the node is still authenticated end to end, and the
// proxy reads nothing of what the connection carries.
func TestThroughAnInspectingProxyThatReadsNothing(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	inspection := newAuthority(t, "corporate inspection root")
	inspecting := &inspectingProxy{authority: inspection, edgeRoots: w.public.pool()}
	proxy := startForwardProxy(t, inspecting.serve(t))
	// The machine trusts the inspection root for the outer TLS, as company
	// machines do.
	client, server := dialAndAccept(t, w, w.dialer(address, proxy.dial, inspection.pool()), ConnectionManagement)

	if server.InferenceNodeID != testNodeID {
		t.Fatalf("the endpoint authenticated %q through the proxy", server.InferenceNodeID)
	}
	exchange(t, client, server, 256*1024)
	if inspecting.saw("prompt-secret") {
		t.Fatal("the inspecting proxy read the connection's plaintext")
	}
}

// A proxy that limits WebSocket message sizes is never tripped: every
// message is at most MaxMessageBytes, a megabyte included.
func TestNoMessageExceedsTheBound(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	inspection := newAuthority(t, "inspection root")
	inspecting := &inspectingProxy{authority: inspection, edgeRoots: w.public.pool(), maxMessage: MaxMessageBytes}
	proxy := startForwardProxy(t, inspecting.serve(t))
	client, server := dialAndAccept(t, w, w.dialer(address, proxy.dial, inspection.pool()), ConnectionFileTransfers)
	exchange(t, client, server, 1<<20)
}

// The inner TLS trusts the control plane's own roots only. A device that
// answers inside the connection with a certificate the machine trusts (an
// inspection root installed on it) is refused, and the error says a device
// may be decrypting the connection.
func TestTheInnerTLSRefusesACertificateTheMachineTrusts(t *testing.T) {
	w := newWorld(t)
	inspection := newAuthority(t, "inspection root")
	w.acceptor.Identity = staticIdentity{
		certificate: inspection.issue(t, leafOptions{uris: []string{TransportEndpointURI}, usage: x509.ExtKeyUsageServerAuth}),
		roots:       w.controlPlane.pool(),
	}
	address := w.startEdge(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, err := w.dialer(address, nil, w.public.pool()).Dial(ctx, ConnectionManagement)
	var handshake *InnerHandshakeError
	if !errors.As(err, &handshake) || !handshake.Untrusted {
		t.Fatalf("got %v, want an untrusted inner handshake", err)
	}
	if !strings.Contains(err.Error(), "exempt the control plane's address from TLS inspection") {
		t.Fatalf("the message names no next step: %v", err)
	}
}

func TestTheInnerTLSRefusesAnEndpointCertificateWithoutItsName(t *testing.T) {
	w := newWorld(t)
	w.acceptor.Identity = staticIdentity{
		certificate: w.controlPlane.issue(t, leafOptions{dnsNames: []string{"control-plane"}, usage: x509.ExtKeyUsageServerAuth}),
		roots:       w.controlPlane.pool(),
	}
	address := w.startEdge(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, err := w.dialer(address, nil, w.public.pool()).Dial(ctx, ConnectionManagement)
	var handshake *InnerHandshakeError
	if !errors.As(err, &handshake) || !handshake.Untrusted || !strings.Contains(err.Error(), TransportEndpointURI) {
		t.Fatalf("got %v, want a refusal naming %s", err, TransportEndpointURI)
	}
}

func TestTheEndpointRefusesNodeCertificatesItDidNotIssue(t *testing.T) {
	cases := map[string]func(w *world, t *testing.T) *tls.Certificate{
		"another root": func(_ *world, t *testing.T) *tls.Certificate {
			return newAuthority(t, "forger").issue(t, leafOptions{uris: []string{InferenceNodeURIPrefix + testNodeID},
				usage: x509.ExtKeyUsageClientAuth})
		},
		"expired": func(w *world, t *testing.T) *tls.Certificate {
			return w.controlPlane.issue(t, leafOptions{uris: []string{InferenceNodeURIPrefix + testNodeID},
				usage: x509.ExtKeyUsageClientAuth, expired: true})
		},
		"no inference node name": func(w *world, t *testing.T) *tls.Certificate {
			return w.controlPlane.issue(t, leafOptions{dnsNames: []string{"node"}, usage: x509.ExtKeyUsageClientAuth})
		},
		"server usage only": func(w *world, t *testing.T) *tls.Certificate {
			return w.controlPlane.issue(t, leafOptions{uris: []string{InferenceNodeURIPrefix + testNodeID},
				usage: x509.ExtKeyUsageServerAuth})
		},
		"none": func(*world, *testing.T) *tls.Certificate { return nil },
	}
	for name, certificate := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			address := w.startEdge(t)
			presented := certificate(w, t)
			dialer := w.dialer(address, nil, w.public.pool())
			dialer.Credentials = func() (Credentials, error) {
				return Credentials{Certificate: presented, ControlPlaneRoots: w.controlPlane.pool()}, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			conn, dialErr := dialer.Dial(ctx, ConnectionManagement)
			select {
			case err := <-w.refused:
				if !strings.Contains(err.Error(), "inner TLS handshake") && !strings.Contains(err.Error(), "certificate") {
					t.Fatalf("refusal names no certificate: %v", err)
				}
			case accepted := <-w.accepted:
				_ = accepted.Close()
				t.Fatal("the endpoint accepted a certificate it did not issue")
			case <-ctx.Done():
				t.Fatal("the endpoint neither accepted nor refused")
			}
			// In TLS 1.3 the client may finish its handshake before the
			// server checks its certificate; the connection then fails on
			// first use, never carries data.
			if dialErr == nil {
				_, readErr := conn.Read(make([]byte, 1))
				if readErr == nil {
					t.Fatal("a refused connection carried data")
				}
				_ = conn.Close()
			}
		})
	}
}

// While joining, the node knows only the pinned root's fingerprint: the
// endpoint presents its root after its certificate, and that root anchors the
// chain; a pin that matches no presented root refuses it.
func TestJoiningVerifiesTheEndpointByThePinnedRoot(t *testing.T) {
	for name, wantAccepted := range map[string]bool{"matching pin": true, "other pin": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			chained := *w.endpointCert
			chained.Certificate = append(append([][]byte{}, w.endpointCert.Certificate...), w.controlPlane.certificate.Raw)
			w.acceptor.Identity = staticIdentity{certificate: &chained, roots: w.controlPlane.pool()}
			address := w.startEdge(t)
			pin := fingerprintOf(w.controlPlane.certificate)
			if !wantAccepted {
				pin = fingerprintOf(newAuthority(t, "another root").certificate)
			}
			dialer := w.dialer(address, nil, w.public.pool())
			dialer.Credentials = func() (Credentials, error) { return Credentials{PinnedRootFingerprint: pin}, nil }
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			conn, err := dialer.Dial(ctx, ConnectionEnrollment)
			if wantAccepted {
				if err != nil {
					t.Fatalf("a matching pin was refused: %v", err)
				}
				server := <-w.accepted
				done := make(chan struct{})
				go func() { _ = server.Close(); close(done) }()
				_ = conn.Close()
				<-done
				return
			}
			var handshake *InnerHandshakeError
			if !errors.As(err, &handshake) || !handshake.Untrusted {
				t.Fatalf("got %v, want the pin's refusal", err)
			}
		})
	}
}

func fingerprintOf(certificate *x509.Certificate) string {
	sum := sha256.Sum256(certificate.Raw)
	return hex.EncodeToString(sum[:])
}

func TestEnrollmentNeedsNoNodeCertificate(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	dialer := w.dialer(address, nil, w.public.pool())
	dialer.Credentials = func() (Credentials, error) {
		return Credentials{ControlPlaneRoots: w.controlPlane.pool()}, nil
	}
	client, server := dialAndAccept(t, w, dialer, ConnectionEnrollment)
	if server.InferenceNodeCertificate != nil || server.InferenceNodeID != "" {
		t.Fatal("enrollment named a node")
	}
	exchange(t, client, server, 4096)
}

// A proxy that drops the Upgrade header (Squid's default) makes the edge
// answer 426; the node's error carries the status and the proxy's Via
// header, and names what the proxy must allow.
func TestAStrippedUpgradeIsNamed(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	inspection := newAuthority(t, "inspection root")
	inspecting := &inspectingProxy{authority: inspection, edgeRoots: w.public.pool(), stripUpgrade: true}
	proxy := startForwardProxy(t, inspecting.serve(t))
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, err := w.dialer(address, proxy.dial, inspection.pool()).Dial(ctx, ConnectionManagement)
	var refused *UpgradeRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("got %v, want an UpgradeRefusedError", err)
	}
	if refused.StatusCode != http.StatusUpgradeRequired || refused.Via != "1.1 inspecting-proxy" {
		t.Fatalf("status %d via %q", refused.StatusCode, refused.Via)
	}
	if !strings.Contains(err.Error(), "must allow WebSocket connections") {
		t.Fatalf("the message names no next step: %v", err)
	}
}

func TestAnUpgradeWithoutTheSubprotocolIsNotTheEndpoint(t *testing.T) {
	w := newWorld(t)
	// A WebSocket server that is not the transport endpoint.
	edge := startTestEdge(t, w.edgeCert, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Upgrade", "websocket")
		writer.Header().Set("Connection", "Upgrade")
		writer.Header().Set("Sec-WebSocket-Accept", acceptKey(request.Header.Get("Sec-WebSocket-Key")))
		writer.WriteHeader(http.StatusSwitchingProtocols)
	}))
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, err := w.dialer(edge.address, nil, w.public.pool()).Dial(ctx, ConnectionManagement)
	var notEndpoint *NotTransportEndpointError
	if !errors.As(err, &notEndpoint) {
		t.Fatalf("got %v, want NotTransportEndpointError", err)
	}
}

func TestTheEndpointRefusesWhatIsNotANodeConnection(t *testing.T) {
	cases := map[string]struct {
		path   string
		header http.Header
		status int
	}{
		"unknown connection": {path: PathPrefix + "shell", header: upgradeHeader(Subprotocol), status: http.StatusNotFound},
		"browser origin": {path: ConnectionManagement.Path(),
			header: withHeader(upgradeHeader(Subprotocol), "Origin", "https://example.test"), status: http.StatusForbidden},
		"no subprotocol": {path: ConnectionManagement.Path(), header: upgradeHeader(""), status: http.StatusBadRequest},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			address := w.startEdge(t)
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS13, RootCAs: w.public.pool(), NextProtos: []string{"http/1.1"}}}}
			request, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
				"https://"+address+testCase.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header = testCase.header
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if response.StatusCode != testCase.status {
				t.Fatalf("status %d, want %d", response.StatusCode, testCase.status)
			}
		})
	}
}

func upgradeHeader(subprotocol string) http.Header {
	header := http.Header{}
	header.Set("Connection", "Upgrade")
	header.Set("Upgrade", "websocket")
	header.Set("Sec-WebSocket-Version", "13")
	header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	if subprotocol != "" {
		header.Set("Sec-WebSocket-Protocol", subprotocol)
	}
	return header
}

func withHeader(header http.Header, name, value string) http.Header {
	header.Set(name, value)
	return header
}

// refuseAll is an Admission that refuses every connection.
type refuseAll struct{ wait time.Duration }

func (r refuseAll) Allow() (bool, time.Duration) { return false, r.wait }

func TestAnAdmissionRefusalAsksForARetry(t *testing.T) {
	w := newWorld(t)
	w.acceptor.Admission = refuseAll{wait: 3 * time.Second}
	address := w.startEdge(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, err := w.dialer(address, nil, w.public.pool()).Dial(ctx, ConnectionManagement)
	var refused *UpgradeRefusedError
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusServiceUnavailable || refused.RetryAfter != 3*time.Second {
		t.Fatalf("got %v, want a 503 asking for 3 seconds", err)
	}
	if !strings.Contains(err.Error(), "retries on its own") {
		t.Fatalf("message %q", err)
	}
	backoff := NewBackoff()
	backoff.random = func() float64 { return 0.5 }
	if wait := backoff.Wait(err); wait != 4500*time.Millisecond {
		t.Fatalf("the backoff waits %s after a 3-second Retry-After, want 4.5s", wait)
	}
}

// blackHole is a forwarding proxy that stops forwarding when cut: the path
// is open but carries nothing, as a dropped NAT entry does.
type blackHole struct {
	cut chan struct{}
}

func (b *blackHole) serve(client net.Conn, target string) {
	var dialer net.Dialer
	upstream, err := dialer.Dial("tcp", target)
	if err != nil {
		_ = client.Close()
		return
	}
	copyUntilCut := func(to, from net.Conn) {
		buffer := make([]byte, 32*1024)
		for {
			n, err := from.Read(buffer)
			select {
			case <-b.cut:
				return
			default:
			}
			if err != nil {
				return
			}
			if _, err := to.Write(buffer[:n]); err != nil {
				return
			}
		}
	}
	go copyUntilCut(client, upstream)
	copyUntilCut(upstream, client)
}

func TestAPathThatStopsCarryingDataIsEndedAsLost(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	hole := &blackHole{cut: make(chan struct{})}
	proxy := startForwardProxy(t, hole.serve)
	dialer := w.dialer(address, proxy.dial, w.public.pool())
	dialer.timing = timing{pingInterval: 50 * time.Millisecond, pingTimeout: 100 * time.Millisecond,
		silenceLimit: time.Hour, minAge: time.Hour, maxAge: time.Hour, drainTimeout: time.Hour}
	client, server := dialAndAccept(t, w, dialer, ConnectionManagement)
	go func() { _, _ = io.Copy(io.Discard, client) }()
	// The endpoint's side of a black-holed path ends on its own silence
	// limit in production; here it is closed with the node's.
	go func() { <-client.Done(); _ = server.socket.CloseNow() }()
	close(hole.cut)

	select {
	case <-client.Done():
	case <-time.After(testTimeout):
		t.Fatal("the connection was never ended")
	}
	var lost *ConnectionLostError
	if !errors.As(client.Ended(), &lost) {
		t.Fatalf("ended with %v, want ConnectionLostError", client.Ended())
	}
	if _, err := client.Write([]byte("x")); !errors.As(err, &lost) {
		t.Fatalf("a write after the end answered %v", err)
	}
}

func TestTheEndpointEndsANodeThatStoppedPinging(t *testing.T) {
	w := newWorld(t)
	w.acceptor.timing = timing{silenceLimit: 150 * time.Millisecond}
	address := w.startEdge(t)
	dialer := w.dialer(address, nil, w.public.pool())
	dialer.timing = timing{pingInterval: time.Hour, pingTimeout: time.Hour, minAge: time.Hour, maxAge: time.Hour,
		drainTimeout: time.Hour}
	_, server := dialAndAccept(t, w, dialer, ConnectionManagement)
	go func() { _, _ = io.Copy(io.Discard, server) }()
	select {
	case <-server.Done():
	case <-time.After(testTimeout):
		t.Fatal("the endpoint never ended a silent node")
	}
	var lost *ConnectionLostError
	if !errors.As(server.Ended(), &lost) {
		t.Fatalf("ended with %v", server.Ended())
	}
}

func TestPingsKeepTheEndpointFromEndingAConnection(t *testing.T) {
	w := newWorld(t)
	w.acceptor.timing = timing{silenceLimit: 300 * time.Millisecond}
	address := w.startEdge(t)
	dialer := w.dialer(address, nil, w.public.pool())
	dialer.timing = timing{pingInterval: 30 * time.Millisecond, pingTimeout: time.Second, minAge: time.Hour,
		maxAge: time.Hour, drainTimeout: time.Hour}
	client, server := dialAndAccept(t, w, dialer, ConnectionManagement)
	go func() { _, _ = io.Copy(io.Discard, client) }()
	go func() { _, _ = io.Copy(io.Discard, server) }()
	// Several silence limits pass while pings flow; the connection stays.
	select {
	case <-server.Done():
		t.Fatalf("the endpoint ended a pinging node: %v", server.Ended())
	case <-time.After(time.Second):
	}
}

func TestAConnectionIsRenewedAtItsAge(t *testing.T) {
	w := newWorld(t)
	address := w.startEdge(t)
	dialer := w.dialer(address, nil, w.public.pool())
	dialer.timing = timing{pingInterval: time.Hour, pingTimeout: time.Hour, silenceLimit: time.Hour,
		minAge: 100 * time.Millisecond, maxAge: 100 * time.Millisecond, drainTimeout: 100 * time.Millisecond}
	client, server := dialAndAccept(t, w, dialer, ConnectionManagement)
	// Both sides read, as HTTP/2 does: the graceful close is answered.
	go func() { _, _ = io.Copy(io.Discard, client) }()
	go func() { _, _ = io.Copy(io.Discard, server) }()
	select {
	case <-client.Draining():
	case <-time.After(testTimeout):
		t.Fatal("the connection never started draining")
	}
	select {
	case <-client.Done():
	case <-time.After(testTimeout):
		t.Fatal("the connection never ended after draining")
	}
	var renewed *ConnectionRenewedError
	if !errors.As(client.Ended(), &renewed) {
		t.Fatalf("ended with %v, want ConnectionRenewedError", client.Ended())
	}
}

func TestConnectionAgeIsSpreadBetweenTheBounds(t *testing.T) {
	if got := defaultTiming.connectionAge(0); got != MinConnectionAge {
		t.Fatalf("age at 0: %s", got)
	}
	if got := defaultTiming.connectionAge(0.5); got != 24*time.Hour {
		t.Fatalf("age at 0.5: %s", got)
	}
	if got := defaultTiming.connectionAge(0.999999); got >= MaxConnectionAge || got < 27*time.Hour {
		t.Fatalf("age near 1: %s", got)
	}
}

func TestPathsAndConnections(t *testing.T) {
	for _, connection := range Connections {
		parsed, err := ConnectionOfPath(connection.Path())
		if err != nil || parsed != connection {
			t.Fatalf("%s: %v %v", connection, parsed, err)
		}
	}
	for _, path := range []string{"/", PathPrefix, PathPrefix + "shell", "/inference-node/v2/connect/management",
		"/onprem_ai.platform.v1.InferenceManagementService/Connect"} {
		if _, err := ConnectionOfPath(path); err == nil {
			t.Fatalf("%q was accepted", path)
		}
	}
}

func acceptKey(key string) string {
	return secWebSocketAcceptForTest(key)
}
