// Package outboundproxy is the forward proxy every outbound connection of the
// inference node goes through when its configuration names one: HTTPS_PROXY
// (or https_proxy) and NO_PROXY (or no_proxy) from the node's configuration
// file (docs/architecture/network-requirements.md, R4).
//
// One Proxy serves every connection kind: the gRPC connections to the
// control plane (joining, the management stream, file transfers, leaving,
// the inference API tunnel) dial through DialContext, an HTTP CONNECT tunnel
// to the control plane's address; the HTTP downloads (software updates,
// model weights through signed URLs, the license server's address check)
// configure their transports with ConfigureTransport; and vmagent, a
// separate program, receives the same two settings in its environment.
//
// The proxy only ever carries an encrypted tunnel: the inference node
// transport's inner TLS, with the node's certificate and the control plane's
// own roots, runs end to end inside it. A proxy that decrypts and inspects TLS
// carries it when this machine trusts the proxy's certificate authority (the
// outer TLS then verifies); one this machine does not trust, or one that
// answers inside the inner TLS, cannot, and ExplainServerCertificateRefusal
// says so with the next step.
//
// Which addresses go through the proxy is decided by Go's own rules
// (golang.org/x/net/http/httpproxy, the package net/http's
// ProxyFromEnvironment uses), so the node, its HTTP downloads and vmagent
// read NO_PROXY the same way: a host name, a domain suffix (".example.com"),
// an IP address or a CIDR range, each optionally with a port, and loopback
// addresses and localhost never through the proxy.
package outboundproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// connectResponseDetailLimit bounds how much of a refusing proxy's answer
// body an error carries: enough for a proxy's one-line reason, never a page.
const connectResponseDetailLimit = 512

// dialTimeout bounds one connection to the proxy itself; the connection
// attempt it belongs to keeps its own bound.
const dialTimeout = 30 * time.Second

// Proxy is the node's forward proxy configuration. The zero value and a nil
// *Proxy both mean "no proxy": every connection goes direct.
//
// A Proxy also carries the roots every HTTP transport it configures trusts
// (TrustingRoots): this machine's system roots plus its trusted certificate
// authorities folder, the roots a proxy that inspects TLS is trusted with.
// Without them, a transport trusts the system roots alone.
type Proxy struct {
	httpsProxy *url.URL
	noProxy    string
	proxyFor   func(*url.URL) (*url.URL, error)
	roots      *x509.CertPool
}

// New validates the two settings. An empty httpsProxy is no proxy, whatever
// noProxy says. A proxy address without a scheme is read as http://, the way
// curl and Go read it; any scheme but http is refused, because the node
// speaks to its proxy in plain HTTP CONNECT and the tunnel inside is already
// encrypted end to end. The refusal never repeats the credentials.
func New(httpsProxy, noProxy string) (*Proxy, error) {
	return NewNamed("HTTPS_PROXY", httpsProxy, noProxy)
}

// NewNamed is New for an address that came from the setting called name
// (HTTPS_PROXY, or ALL_PROXY when that is the one the file sets), so a
// refusal names the setting the operator wrote.
func NewNamed(name, httpsProxy, noProxy string) (*Proxy, error) {
	httpsProxy = strings.TrimSpace(httpsProxy)
	noProxy = strings.TrimSpace(noProxy)
	if httpsProxy == "" {
		return &Proxy{noProxy: noProxy}, nil
	}
	parsed, err := ParseSetting(name, httpsProxy)
	if err != nil {
		return nil, err
	}
	configuration := httpproxy.Config{HTTPSProxy: parsed.String(), NoProxy: noProxy}
	return &Proxy{httpsProxy: parsed, noProxy: noProxy, proxyFor: configuration.ProxyFunc()}, nil
}

// ParseSetting validates one proxy setting (HTTPS_PROXY, HTTP_PROXY or
// ALL_PROXY, in either case) and answers its address as an http:// URL. A
// value without a scheme is read as http://, the way curl and Go read it. A
// SOCKS address is refused with its reason, because nothing in the node
// speaks SOCKS; any other scheme but http is refused too, because the node
// speaks to its proxy in plain HTTP CONNECT and the tunnel inside is already
// encrypted end to end. The refusal never repeats the credentials.
func ParseSetting(name, value string) (*url.URL, error) {
	value = strings.TrimSpace(value)
	candidate := value
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf(
			"%s in this inference node's configuration file is not a proxy address (%s); write it as "+
				"http://<host>:<port> (with user:password@ before the host when the proxy requires sign-in), "+
				"then restart the inference node", name, RedactSetting(value))
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch {
	case strings.HasPrefix(scheme, "socks"):
		return nil, fmt.Errorf(
			"%s in this inference node's configuration file names a SOCKS proxy (%s).\n"+
				"Cause: nothing in the inference node speaks SOCKS; it reaches a proxy with plain HTTP CONNECT only.\n"+
				"Fix:\n"+
				"  1. Write %s as http://<host>:<port> of an HTTP proxy, or remove it from the file.\n"+
				"  2. Restart the inference node: sudo systemctl restart onprem-ai-inference-node",
			name, Redacted(parsed), name)
	case scheme != "http":
		return nil, fmt.Errorf(
			"%s in this inference node's configuration file names a %s:// proxy (%s); the inference node "+
				"reaches its proxy with plain HTTP CONNECT, so write it as http://<host>:<port>, then restart the "+
				"inference node", name, parsed.Scheme, Redacted(parsed))
	}
	parsed.Scheme = "http"
	return parsed, nil
}

// TrustingRoots answers a copy of the proxy whose configured transports
// trust roots instead of the system roots alone (nil keeps the system
// roots). A nil proxy answers a proxy of no proxy that trusts roots.
func (p *Proxy) TrustingRoots(roots *x509.CertPool) *Proxy {
	trusting := Proxy{}
	if p != nil {
		trusting = *p
	}
	trusting.roots = roots
	return &trusting
}

// InUse says whether a proxy is configured at all.
func (p *Proxy) InUse() bool { return p != nil && p.httpsProxy != nil }

// Address is the proxy's address with any credentials removed, for every
// log line, report and message; empty when no proxy is configured.
func (p *Proxy) Address() string {
	if !p.InUse() {
		return ""
	}
	return Redacted(p.httpsProxy)
}

// HTTPSProxySetting is the HTTPS_PROXY setting as validated, credentials
// included: only for handing the setting to a process of this node's own
// (a step run as the service account reads it from its standard input),
// never for a log line or a message, which take Address.
func (p *Proxy) HTTPSProxySetting() string {
	if !p.InUse() {
		return ""
	}
	return p.httpsProxy.String()
}

// NoProxy is the NO_PROXY setting as configured.
func (p *Proxy) NoProxy() string {
	if p == nil {
		return ""
	}
	return p.noProxy
}

// For answers the proxy a connection to address (host:port) goes through, or
// nil when it goes direct.
func (p *Proxy) For(address string) *url.URL {
	if !p.InUse() {
		return nil
	}
	proxyURL, err := p.proxyFor(&url.URL{Scheme: "https", Host: address})
	if err != nil {
		// httpproxy answers an error only for an http:// request in a CGI
		// environment; every request here is https.
		return nil
	}
	return proxyURL
}

// HTTPProxy is the http.Transport.Proxy function: the proxy for an https
// request, nil for a request that goes direct (and for every plain http
// request, which HTTPS_PROXY does not cover).
func (p *Proxy) HTTPProxy(request *http.Request) (*url.URL, error) {
	if request.URL.Scheme != "https" {
		return nil, nil
	}
	return p.For(canonicalAddress(request.URL)), nil
}

// Environment is what a program the node starts (vmagent) receives so it
// takes the same route: both settings, in both spellings Go and curl read,
// or nothing when no proxy is configured.
func (p *Proxy) Environment() map[string]string {
	if !p.InUse() {
		return nil
	}
	environment := map[string]string{
		"HTTPS_PROXY": p.httpsProxy.String(),
		"https_proxy": p.httpsProxy.String(),
	}
	if p.noProxy != "" {
		environment["NO_PROXY"] = p.noProxy
		environment["no_proxy"] = p.noProxy
	}
	return environment
}

// Redacted is a proxy address without its credentials, through the node's
// one redaction: a user name and a password are replaced by one marker, so
// a reader sees that the proxy signs in without seeing how.
func Redacted(proxyURL *url.URL) string {
	if proxyURL == nil {
		return ""
	}
	return RedactSetting(proxyURL.String())
}

// RedactSetting is a proxy setting as written (with or without a scheme)
// without its credentials, for a setting that may not parse: the node's
// redaction removes the user information of a URL, and a setting written
// without a scheme ("user:password@host:3128") has everything before its
// last @ replaced.
func RedactSetting(value string) string {
	if !strings.Contains(value, "://") {
		if at := strings.LastIndex(value, "@"); at >= 0 {
			return redaction.Redacted + "@" + value[at+1:]
		}
	}
	return redaction.RedactSensitiveText(value, redaction.DefaultTextLimit)
}

// canonicalAddress is a URL's host:port, the port the scheme's default when
// the URL names none.
func canonicalAddress(target *url.URL) string {
	port := target.Port()
	if port == "" {
		port = "443"
		if target.Scheme == "http" {
			port = "80"
		}
	}
	return net.JoinHostPort(target.Hostname(), port)
}

// DialContext opens a TCP connection to address (host:port): directly, or
// through an HTTP CONNECT tunnel when the proxy applies to it. The tunnel's
// host name is the one the node was given, so the proxy resolves it and the
// node needs no DNS answer for it. Every failure says what the operator
// does next (UnreachableError, RefusedError).
func (p *Proxy) DialContext(ctx context.Context, address string) (net.Conn, error) {
	if path, isSocket := unixSocketPath(address); isSocket {
		// A unix socket on this machine (a development setup) never takes a
		// proxy.
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", path)
	}
	proxyURL := p.For(address)
	if proxyURL == nil {
		// The direct dial keeps TCP keepalive at Go's defaults, as grpc-go's
		// own dialer does.
		var dialer net.Dialer
		return dialer.DialContext(ctx, "tcp", address)
	}
	proxyAddress := canonicalAddress(proxyURL)
	dialer := net.Dialer{Timeout: dialTimeout}
	connection, err := dialer.DialContext(ctx, "tcp", proxyAddress)
	if err != nil {
		return nil, &UnreachableError{Proxy: Redacted(proxyURL), Target: address, Err: err}
	}
	tunnel, err := connectThrough(ctx, connection, proxyURL, address)
	if err != nil {
		_ = connection.Close()
		return nil, err
	}
	return tunnel, nil
}

// unixSocketPath is the path of a unix socket address as gRPC hands it to
// its dialer ("unix:<path>" or "unix://<absolute path>").
func unixSocketPath(address string) (string, bool) {
	if path, found := strings.CutPrefix(address, "unix://"); found {
		return path, true
	}
	return strings.CutPrefix(address, "unix:")
}

// connectThrough asks the proxy on connection for a tunnel to address and
// answers the connection the tunnel runs on. The context's end interrupts a
// proxy that never answers.
func connectThrough(ctx context.Context, connection net.Conn, proxyURL *url.URL, address string) (net.Conn, error) {
	stop := context.AfterFunc(ctx, func() { _ = connection.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	request := "CONNECT " + address + " HTTP/1.1\r\nHost: " + address + "\r\n"
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + password))
		request += "Proxy-Authorization: Basic " + credentials + "\r\n"
	}
	request += "\r\n"
	if _, err := io.WriteString(connection, request); err != nil {
		return nil, &UnreachableError{Proxy: Redacted(proxyURL), Target: address, Err: contextError(ctx, err)}
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, &UnreachableError{Proxy: Redacted(proxyURL), Target: address, Err: fmt.Errorf(
			"the proxy did not answer the request for a tunnel: %w", contextError(ctx, err))}
	}
	if response.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, connectResponseDetailLimit))
		_ = response.Body.Close()
		return nil, &RefusedError{
			Proxy: Redacted(proxyURL), Target: address, Status: response.Status,
			StatusCode: response.StatusCode, Detail: strings.TrimSpace(string(detail)),
			CredentialsSent: proxyURL.User != nil,
		}
	}
	if reader.Buffered() > 0 {
		// Bytes the proxy sent after its answer belong to the tunnel.
		return &bufferedConnection{Conn: connection, reader: reader}, nil
	}
	return connection, nil
}

func contextError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w (%w)", ctx.Err(), err)
	}
	return err
}

// bufferedConnection reads what the proxy's answer left in the buffer first.
type bufferedConnection struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConnection) Read(buffer []byte) (int, error) { return c.reader.Read(buffer) }

// ConfigureTransport makes an HTTP transport take the proxy for the
// requests it applies to, with the same operator messages as the gRPC
// connections: a proxy that cannot be reached and a proxy that refuses the
// tunnel each say what to do next. The transport's own dialer is kept for
// the direct connections and for the connection to the proxy. Its TLS
// trusts the proxy's roots (TrustingRoots), whether or not a proxy is in
// use.
func (p *Proxy) ConfigureTransport(transport *http.Transport) {
	transport.Proxy = p.HTTPProxy
	if p != nil && p.roots != nil {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}
		transport.TLSClientConfig.RootCAs = p.roots
	}
	if !p.InUse() {
		return
	}
	proxyAddress := canonicalAddress(p.httpsProxy)
	dial := transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: dialTimeout}).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		connection, err := dial(ctx, network, address)
		if err != nil && address == proxyAddress {
			return nil, &UnreachableError{Proxy: p.Address(), Err: err}
		}
		return connection, err
	}
	transport.OnProxyConnectResponse = func(
		_ context.Context, proxyURL *url.URL, request *http.Request, response *http.Response,
	) error {
		if response.StatusCode == http.StatusOK {
			return nil
		}
		detail, _ := io.ReadAll(io.LimitReader(response.Body, connectResponseDetailLimit))
		return &RefusedError{
			Proxy: Redacted(proxyURL), Target: request.URL.Host, Status: response.Status,
			StatusCode: response.StatusCode, Detail: strings.TrimSpace(string(detail)),
			CredentialsSent: proxyURL.User != nil,
		}
	}
}

// HTTPClient is an HTTP client over a fresh copy of Go's default transport
// configured for the proxy, with the given overall timeout (0 for none).
func (p *Proxy) HTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // net/http's DefaultTransport is an *http.Transport by its documented definition
	p.ConfigureTransport(transport)
	return &http.Client{Transport: transport, Timeout: timeout}
}

// UnreachableError is a proxy the node could not connect to, or that ended
// the connection before it answered.
type UnreachableError struct {
	Proxy  string
	Target string
	Err    error
}

func (e *UnreachableError) Error() string {
	target := ""
	if e.Target != "" {
		target = " on the way to " + e.Target
	}
	return fmt.Sprintf(
		"This inference node could not reach its proxy server at %s%s (%v). Check that HTTPS_PROXY in the "+
			"inference node's configuration file names the proxy this network uses and that the proxy is running; "+
			"the node tries again on its own. If this network needs no proxy, remove HTTPS_PROXY and restart the "+
			"inference node.", e.Proxy, target, e.Err)
}

func (e *UnreachableError) Unwrap() error { return e.Err }

// RefusedError is a proxy that answered the request for a tunnel with
// anything but success: its status, its reason, and the next step.
type RefusedError struct {
	Proxy           string
	Target          string
	Status          string
	StatusCode      int
	Detail          string
	CredentialsSent bool
}

func (e *RefusedError) Error() string {
	detail := ""
	if e.Detail != "" {
		detail = fmt.Sprintf(" It answered: %q.", e.Detail)
	}
	next := fmt.Sprintf("Allow connections to %s through the proxy, or, if this node can reach that address "+
		"directly, add it to NO_PROXY in the inference node's configuration file and restart the inference node.",
		e.Target)
	if e.StatusCode == http.StatusProxyAuthRequired {
		next = "The proxy requires sign-in: write its user name and password into HTTPS_PROXY in the inference " +
			"node's configuration file (http://user:password@<host>:<port>), then restart the inference node."
		if e.CredentialsSent {
			next = "The proxy did not accept the user name and password in HTTPS_PROXY in the inference node's " +
				"configuration file: correct them, then restart the inference node."
		}
	}
	return fmt.Sprintf("The proxy server at %s refused to open a connection to %s (%s).%s %s",
		e.Proxy, e.Target, e.Status, detail, next)
}

// InspectedError is a control-plane certificate this node refused on a
// connection that went through the proxy: the proxy decrypts TLS with a
// certificate authority this machine does not trust, or answers inside the
// inference node's own encrypted connection.
type InspectedError struct {
	Proxy   string
	Target  string
	Refusal error
}

func (e *InspectedError) Error() string {
	host := e.Target
	if split, _, err := net.SplitHostPort(e.Target); err == nil {
		host = split
	}
	return fmt.Sprintf(
		"The control plane's certificate did not arrive intact through the proxy server at %s: the proxy "+
			"decrypts and inspects TLS connections with a certificate this machine does not trust. Copy the "+
			"proxy's certificate authority into "+trustedauthorities.LinuxDirectory+"/ on this machine and restart "+
			"the inference node (sudo systemctl restart onprem-ai-inference-node), or exempt the control "+
			"plane's address %s from TLS inspection on the proxy (or, if this node can reach it directly, add it to "+
			"NO_PROXY in the inference node's configuration file and restart the inference node). The node tries "+
			"again on its own. What the node saw: %v",
		e.Proxy, host, e.Refusal)
}

func (e *InspectedError) Unwrap() error { return e.Refusal }

// ExplainServerCertificateRefusal turns a refused control-plane certificate
// into the decrypting-proxy message when the connection to address went
// through the proxy; any other error, and a direct connection, pass through
// unchanged.
func (p *Proxy) ExplainServerCertificateRefusal(address string, refusal error) error {
	if refusal == nil || p.For(address) == nil {
		return refusal
	}
	var inspected *InspectedError
	if errors.As(refusal, &inspected) {
		return refusal
	}
	return &InspectedError{Proxy: p.Address(), Target: address, Refusal: refusal}
}
