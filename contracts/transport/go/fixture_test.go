package transport

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// authority is a certificate authority for tests: the control plane's own
// root, or an inspection proxy's.
type authority struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
}

var serialCounter sync.Mutex
var nextSerial int64 = 1

func serial() *big.Int {
	serialCounter.Lock()
	defer serialCounter.Unlock()
	nextSerial++
	return big.NewInt(nextSerial)
}

func newAuthority(t *testing.T, name string) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &authority{certificate: certificate, key: key}
}

func (a *authority) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(a.certificate)
	return pool
}

type leafOptions struct {
	uris     []string
	ips      []net.IP
	dnsNames []string
	usage    x509.ExtKeyUsage
	expired  bool
}

func (a *authority) issue(t *testing.T, options leafOptions) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	notBefore, notAfter := time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)
	if options.expired {
		notBefore, notAfter = time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)
	}
	template := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: "leaf"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{options.usage},
		IPAddresses:  options.ips,
		DNSNames:     options.dnsNames,
	}
	for _, text := range options.uris {
		parsed, err := url.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		template.URIs = append(template.URIs, parsed)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.certificate, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

const testNodeID = "6f1f2a2e-4c4e-4b8e-9d55-0c0d2c1f9a11"

// staticIdentity is a ServerIdentity over fixed material.
type staticIdentity struct {
	certificate *tls.Certificate
	roots       *x509.CertPool
}

func (s staticIdentity) Certificate() (*tls.Certificate, error) { return s.certificate, nil }
func (s staticIdentity) InferenceNodeRoots() *x509.CertPool     { return s.roots }

// world is one control plane (its own root, the edge's public certificate,
// the transport endpoint) and one inference node's credentials.
type world struct {
	controlPlane *authority
	public       *authority
	edgeCert     *tls.Certificate
	endpointCert *tls.Certificate
	nodeCert     *tls.Certificate

	acceptor *Acceptor
	accepted chan *AcceptedConn
	refused  chan error
	edge     *testEdge
}

func newWorld(t *testing.T) *world {
	t.Helper()
	controlPlane := newAuthority(t, "control plane root")
	public := newAuthority(t, "public certificate authority")
	w := &world{
		controlPlane: controlPlane,
		public:       public,
		edgeCert:     public.issue(t, leafOptions{ips: []net.IP{net.IPv4(127, 0, 0, 1)}, usage: x509.ExtKeyUsageServerAuth}),
		endpointCert: controlPlane.issue(t, leafOptions{uris: []string{TransportEndpointURI}, usage: x509.ExtKeyUsageServerAuth}),
		nodeCert: controlPlane.issue(t, leafOptions{uris: []string{InferenceNodeURIPrefix + testNodeID},
			usage: x509.ExtKeyUsageClientAuth}),
		accepted: make(chan *AcceptedConn, 16),
		refused:  make(chan error, 16),
	}
	w.acceptor = &Acceptor{Identity: staticIdentity{certificate: w.endpointCert, roots: controlPlane.pool()}}
	return w
}

// handler is the transport endpoint's HTTP handler: every accepted
// connection is handed to the test, every refusal recorded.
func (w *world) handler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		accepted, err := w.acceptor.Accept(writer, request)
		if err != nil {
			w.refused <- err
			return
		}
		w.accepted <- accepted
	})
}

// startEdge serves the endpoint behind TLS with the edge's public
// certificate, HTTP/1.1 only, as the edge proxy passes upgrades on.
func (w *world) startEdge(t *testing.T) string {
	t.Helper()
	w.edge = startTestEdge(t, w.edgeCert, w.handler())
	return w.edge.address
}

// dialer is the inference node's dialer to address, with dial as the TCP
// dialer (direct or through a test proxy).
func (w *world) dialer(address string, dial func(context.Context, string) (net.Conn, error), roots *x509.CertPool) *Dialer {
	if dial == nil {
		dial = func(ctx context.Context, target string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", target)
		}
	}
	return &Dialer{
		Address:     address,
		DialContext: dial,
		OuterTLS:    &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "127.0.0.1"},
		Credentials: func() (Credentials, error) {
			return Credentials{Certificate: w.nodeCert, ControlPlaneRoots: w.controlPlane.pool()}, nil
		},
	}
}

// testEdge is an HTTPS server that speaks HTTP/1.1 only and hands upgrades
// to its handler, like the edge proxy in front of the transport endpoint.
type testEdge struct {
	address string
	server  *http.Server
}

func startTestEdge(t *testing.T, certificate *tls.Certificate, handler http.Handler) *testEdge {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{*certificate},
			NextProtos:   []string{"http/1.1"},
		},
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	return &testEdge{address: listener.Addr().String(), server: server}
}

// forwardProxy is an HTTP CONNECT proxy for tests. Its behavior decides what
// the tunnel does: pass bytes on, or decrypt and inspect.
type forwardProxy struct {
	address  string
	listener net.Listener
	// serve handles one accepted CONNECT tunnel: client is the connection
	// from the node after the 200 answer, target the address it asked for.
	serve func(client net.Conn, target string)
	// refuse, when set, answers the CONNECT with this status instead.
	refuse string
}

func startForwardProxy(t *testing.T, serve func(client net.Conn, target string)) *forwardProxy {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &forwardProxy{address: listener.Addr().String(), listener: listener, serve: serve}
	go proxy.run()
	t.Cleanup(func() { _ = listener.Close() })
	return proxy
}

func (p *forwardProxy) run() {
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		go func() {
			reader := bufio.NewReader(client)
			request, err := http.ReadRequest(reader)
			if err != nil || request.Method != http.MethodConnect {
				_ = client.Close()
				return
			}
			if p.refuse != "" {
				_, _ = io.WriteString(client, "HTTP/1.1 "+p.refuse+"\r\nContent-Length: 0\r\n\r\n")
				_ = client.Close()
				return
			}
			_, _ = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
			p.serve(&bufferedConn{Conn: client, reader: reader}, request.Host)
		}()
	}
}

// dial opens a tunnel through the proxy, the way the node's outboundproxy
// does: CONNECT, then the connection carries the tunnel.
func (p *forwardProxy) dial(ctx context.Context, target string) (net.Conn, error) {
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "tcp", p.address)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(connection, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
		_ = connection.Close()
		return nil, err
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = connection.Close()
		return nil, err
	}
	// A CONNECT answer has no body; the tunnel follows it.
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_ = connection.Close()
		return nil, &proxyRefusedError{status: response.Status}
	}
	return &bufferedConn{Conn: connection, reader: reader}, nil
}

type proxyRefusedError struct{ status string }

func (e *proxyRefusedError) Error() string { return "the proxy refused the tunnel: " + e.status }

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// passThrough copies bytes both ways: a plain forwarding proxy.
func passThrough(client net.Conn, target string) {
	var dialer net.Dialer
	upstream, err := dialer.Dial("tcp", target)
	if err != nil {
		_ = client.Close()
		return
	}
	pipe(client, upstream)
}

func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	<-done
	_ = a.Close()
	_ = b.Close()
}

// inspectingProxy decrypts the tunnel with its own certificate authority (a
// TLS inspection proxy), speaks HTTP/1.1 to both sides, and passes the
// upgrade on. inspect sees every byte after the upgrade from the node and
// may refuse to forward it.
type inspectingProxy struct {
	authority *authority
	// stripUpgrade removes the Upgrade header, as Squid does by default.
	stripUpgrade bool
	// maxMessage closes the tunnel when the node sends a WebSocket message
	// whose payload is larger (a size-limiting inspection policy); 0 is no
	// limit.
	maxMessage int
	// seenPlaintext collects what the proxy could read after the upgrade.
	mu            sync.Mutex
	seenPlaintext []byte
	edgeRoots     *x509.CertPool
}

func (p *inspectingProxy) serve(t *testing.T) func(client net.Conn, target string) {
	certificate := p.authority.issue(t, leafOptions{ips: []net.IP{net.IPv4(127, 0, 0, 1)}, usage: x509.ExtKeyUsageServerAuth})
	return func(client net.Conn, target string) {
		clientSide := tls.Server(client, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{*certificate},
			NextProtos:   []string{"http/1.1"},
		})
		if err := clientSide.HandshakeContext(context.Background()); err != nil {
			_ = client.Close()
			return
		}
		var dialer net.Dialer
		raw, err := dialer.Dial("tcp", target)
		if err != nil {
			_ = clientSide.Close()
			return
		}
		upstream := tls.Client(raw, &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    p.edgeRoots,
			ServerName: "127.0.0.1",
			NextProtos: []string{"http/1.1"},
		})
		if err := upstream.HandshakeContext(context.Background()); err != nil {
			_ = clientSide.Close()
			_ = raw.Close()
			return
		}
		reader := bufio.NewReader(clientSide)
		request, err := http.ReadRequest(reader)
		if err != nil {
			_ = clientSide.Close()
			_ = upstream.Close()
			return
		}
		if p.stripUpgrade {
			request.Header.Del("Upgrade")
			request.Header.Set("Connection", "close")
		}
		request.Header.Set("Via", "1.1 inspecting-proxy")
		if err := request.Write(upstream); err != nil {
			_ = clientSide.Close()
			_ = upstream.Close()
			return
		}
		upstreamReader := bufio.NewReader(upstream)
		response, err := http.ReadResponse(upstreamReader, request) //nolint:bodyclose // the body is written on to the node by response.Write, or is the upgraded stream relayed below
		if err != nil {
			_ = clientSide.Close()
			_ = upstream.Close()
			return
		}
		response.Header.Set("Via", "1.1 inspecting-proxy")
		if response.StatusCode != http.StatusSwitchingProtocols {
			_ = response.Write(clientSide)
			_ = clientSide.Close()
			_ = upstream.Close()
			return
		}
		if err := response.Write(clientSide); err != nil {
			_ = clientSide.Close()
			_ = upstream.Close()
			return
		}
		go func() {
			_, _ = io.Copy(clientSide, upstreamReader)
			_ = clientSide.Close()
		}()
		p.relayFrames(reader, upstream)
		_ = clientSide.Close()
		_ = upstream.Close()
	}
}

// relayFrames reads WebSocket frames from the node, records their unmasked
// payloads (what an inspecting proxy reads), enforces the size limit, and
// forwards the frames unchanged.
func (p *inspectingProxy) relayFrames(from *bufio.Reader, to net.Conn) {
	for {
		header := make([]byte, 2)
		if _, err := io.ReadFull(from, header); err != nil {
			return
		}
		length := int(header[1] & 0x7f)
		extended := []byte{}
		switch length {
		case 126:
			extended = make([]byte, 2)
		case 127:
			extended = make([]byte, 8)
		}
		if _, err := io.ReadFull(from, extended); err != nil {
			return
		}
		switch length {
		case 126:
			length = int(extended[0])<<8 | int(extended[1])
		case 127:
			length = 0
			for _, b := range extended {
				length = length<<8 | int(b)
			}
		}
		mask := make([]byte, 0, 4)
		if header[1]&0x80 != 0 {
			mask = make([]byte, 4)
			if _, err := io.ReadFull(from, mask); err != nil {
				return
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(from, payload); err != nil {
			return
		}
		opcode := header[0] & 0x0f
		if p.maxMessage > 0 && opcode == 0x2 && length > p.maxMessage {
			return
		}
		plain := make([]byte, length)
		for index := range payload {
			plain[index] = payload[index]
			if len(mask) == 4 {
				plain[index] ^= mask[index%4]
			}
		}
		if opcode == 0x2 {
			p.mu.Lock()
			p.seenPlaintext = append(p.seenPlaintext, plain...)
			p.mu.Unlock()
		}
		frame := append(append(append(append([]byte{}, header...), extended...), mask...), payload...)
		if _, err := to.Write(frame); err != nil {
			return
		}
	}
}

func (p *inspectingProxy) saw(text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Contains(string(p.seenPlaintext), text)
}
