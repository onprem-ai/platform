// Package connectproxy is an in-process HTTP CONNECT forward proxy for the
// tests of every connection the control plane's machine opens through a
// proxy: it tunnels, refuses with a scripted status, demands sign-in, or
// decrypts (terminates TLS with a certificate of its own and opens its own
// TLS connection onward, the way a TLS-inspecting proxy does). It records
// every tunnel it opened, so a test asserts that a connection went through
// it rather than around it.
//
// It is the inference node's own test proxy restated (its
// internal/outboundproxy/connectproxy): the two programs are separate Go
// modules and no shared one exists between them, so the fixture is read from
// that one, not imported.
package connectproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
)

// Proxy is one running proxy.
type Proxy struct {
	listener net.Listener
	options  options
	mu       sync.Mutex
	tunnels  []string
	refused  []string
	auths    []string
	done     sync.WaitGroup
}

type options struct {
	refuseStatus   int
	refuseBody     string
	requireAuth    string
	inspectWithTLS *tls.Config
}

// Option scripts one behavior.
type Option func(*options)

// WithRefusal answers every CONNECT with status and body.
func WithRefusal(status int, body string) Option {
	return func(o *options) { o.refuseStatus, o.refuseBody = status, body }
}

// WithBasicAuth requires the user name and password; a CONNECT without them
// is answered 407.
func WithBasicAuth(user, password string) Option {
	return func(o *options) {
		o.requireAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
	}
}

// WithTLSInspection decrypts every tunnel: the client's TLS ends at the
// proxy, which presents serverConfig's certificate and opens its own TLS
// connection to the target, never presenting a client certificate.
func WithTLSInspection(serverConfig *tls.Config) Option {
	return func(o *options) { o.inspectWithTLS = serverConfig }
}

// Start listens on a free loopback port.
func Start(scripted ...Option) (*Proxy, error) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	proxy := &Proxy{listener: listener}
	for _, option := range scripted {
		option(&proxy.options)
	}
	proxy.done.Add(1)
	go proxy.serve()
	return proxy, nil
}

// Address is host:port.
func (p *Proxy) Address() string { return p.listener.Addr().String() }

// URL is the proxy's address as HTTPS_PROXY names it, with userinfo when
// user is not empty.
func (p *Proxy) URL(user, password string) string {
	if user == "" {
		return "http://" + p.Address()
	}
	return fmt.Sprintf("http://%s:%s@%s", user, password, p.Address())
}

// Tunnels lists the targets of every tunnel the proxy opened, in order.
func (p *Proxy) Tunnels() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.tunnels...)
}

// Refused lists the targets of every CONNECT the proxy refused, in order.
func (p *Proxy) Refused() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.refused...)
}

// Authorizations lists the Proxy-Authorization headers received, in order.
func (p *Proxy) Authorizations() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.auths...)
}

// Stop closes the listener and joins the accept loop; tunnels in flight end
// when their peers close.
func (p *Proxy) Stop() {
	_ = p.listener.Close()
	p.done.Wait()
}

func (p *Proxy) serve() {
	defer p.done.Done()
	for {
		connection, err := p.listener.Accept()
		if err != nil {
			return
		}
		go p.handle(connection)
	}
}

func (p *Proxy) handle(client net.Conn) {
	reader := bufio.NewReader(client)
	request, err := http.ReadRequest(reader)
	if err != nil {
		_ = client.Close()
		return
	}
	target := request.Host
	p.mu.Lock()
	p.auths = append(p.auths, request.Header.Get("Proxy-Authorization"))
	p.mu.Unlock()
	refuse := func(status int, body string) {
		p.mu.Lock()
		p.refused = append(p.refused, target)
		p.mu.Unlock()
		_, _ = fmt.Fprintf(client, "HTTP/1.1 %d %s\r\nContent-Length: %d\r\nContent-Type: text/plain\r\n\r\n%s",
			status, http.StatusText(status), len(body), body)
		_ = client.Close()
	}
	switch {
	case request.Method != http.MethodConnect:
		refuse(http.StatusMethodNotAllowed, "only CONNECT")
		return
	case p.options.requireAuth != "" && request.Header.Get("Proxy-Authorization") != p.options.requireAuth:
		refuse(http.StatusProxyAuthRequired, "sign in to the test proxy")
		return
	case p.options.refuseStatus != 0:
		refuse(p.options.refuseStatus, p.options.refuseBody)
		return
	}
	upstream, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", target)
	if err != nil {
		refuse(http.StatusBadGateway, err.Error())
		return
	}
	p.mu.Lock()
	p.tunnels = append(p.tunnels, target)
	p.mu.Unlock()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	var downstream net.Conn = &prefixed{Conn: client, reader: reader}
	if p.options.inspectWithTLS != nil {
		decrypted := tls.Server(downstream, p.options.inspectWithTLS)
		// An inspecting proxy answers the client's handshake with its own
		// certificate before anything else, the way a real one does. Done
		// lazily inside the copy, the onward side could fail first (the
		// server asks for a client certificate this proxy does not have) and
		// close the client's connection before the client ever saw the
		// proxy's certificate: the client then read a bare EOF instead of the
		// certificate it must refuse, and the test depended on which copy ran
		// first.
		if err := decrypted.HandshakeContext(context.Background()); err != nil {
			_ = decrypted.Close()
			_ = upstream.Close()
			return
		}
		host, _, _ := net.SplitHostPort(target)
		onward := tls.Client(upstream, &tls.Config{ServerName: host, InsecureSkipVerify: true}) //nolint:gosec // the test's inspecting proxy, which trusts whatever it reaches
		downstream, upstream = decrypted, onward
	}
	splice(downstream, upstream)
}

func splice(a, b net.Conn) {
	var wait sync.WaitGroup
	wait.Add(2)
	copyHalf := func(to, from net.Conn) {
		defer wait.Done()
		_, _ = io.Copy(to, from)
		_ = to.Close()
	}
	go copyHalf(a, b)
	go copyHalf(b, a)
	wait.Wait()
}

type prefixed struct {
	net.Conn
	reader *bufio.Reader
}

func (c *prefixed) Read(buffer []byte) (int, error) { return c.reader.Read(buffer) }
