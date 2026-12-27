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
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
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
	source     Source
	variables  map[string]string
}

// Source is where the proxy variables were read from. A message that asks an
// operator to correct one names that place: a first install reads the shell,
// when no configuration file exists yet, and everything else reads the file.
type Source int

const (
	// ConfigurationFile is the inference node's configuration file.
	ConfigurationFile Source = iota
	// Shell is the environment of the command the operator typed.
	Shell
)

// where completes "HTTPS_PROXY in ...".
func (s Source) where() string {
	if s == Shell {
		return "your shell"
	}
	return "the inference node's configuration file"
}

// again is the step after a value was corrected there.
func (s Source) again() string {
	if s == Shell {
		return "run the command again"
	}
	return "run " + operatormessage.ConfigApplyCommand
}

// New validates the two settings source holds. An empty
// httpsProxy is no proxy, whatever noProxy says. A proxy address without a
// scheme is read as http://, the way curl and Go read it; any scheme but http
// is refused, because the node speaks to its proxy in plain HTTP CONNECT and
// the tunnel inside is already encrypted end to end. The refusal never repeats
// the credentials.
func New(source Source, httpsProxy, noProxy string) (*Proxy, error) {
	return NewNamed(source, "HTTPS_PROXY", httpsProxy, noProxy)
}

// NewNamed is New for an address that came from the setting called name
// (HTTPS_PROXY, or ALL_PROXY when that is the one that is set), so a refusal
// names what the operator wrote.
func NewNamed(source Source, name, httpsProxy, noProxy string) (*Proxy, error) {
	httpsProxy = strings.TrimSpace(httpsProxy)
	noProxy = strings.TrimSpace(noProxy)
	if httpsProxy == "" {
		return &Proxy{noProxy: noProxy, source: source}, nil
	}
	parsed, err := ParseSetting(source, name, httpsProxy)
	if err != nil {
		return nil, err
	}
	configuration := httpproxy.Config{HTTPSProxy: parsed.String(), NoProxy: noProxy}
	return &Proxy{httpsProxy: parsed, noProxy: noProxy, proxyFor: configuration.ProxyFunc(), source: source}, nil
}

// ParseSetting validates one proxy setting (HTTPS_PROXY, HTTP_PROXY or
// ALL_PROXY, in either case) and answers its address as an http:// URL. A
// value without a scheme is read as http://, the way curl and Go read it. A
// SOCKS address is refused with its reason, because nothing in the node
// speaks SOCKS; any other scheme but http is refused too, because the node
// speaks to its proxy in plain HTTP CONNECT and the tunnel inside is already
// encrypted end to end. The refusal never repeats the credentials.
func ParseSetting(source Source, name, value string) (*url.URL, error) {
	value = strings.TrimSpace(value)
	parsed, err := parseAddress(value)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf(
			"%s in %s is not a proxy address (%s); write it as "+
				"http://<host>:<port> (with user:password@ before the host when the proxy requires sign-in), "+
				"then %s", name, source.where(), RedactSetting(value), source.again())
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch {
	case strings.HasPrefix(scheme, "socks"):
		return nil, fmt.Errorf(
			"%s in %s names a SOCKS proxy (%s).\n"+
				"Cause: nothing in the inference node speaks SOCKS; it reaches a proxy with plain HTTP CONNECT only.\n"+
				"Fix:\n"+
				"  1. Write %s as http://<host>:<port> of an HTTP proxy, or remove it from %s.\n"+
				"  2. %s",
			name, source.where(), Redacted(parsed), name, source.where(), source.lastStep())
	case scheme != "http":
		return nil, fmt.Errorf(
			"%s in %s names a %s:// proxy (%s); the inference node "+
				"reaches its proxy with plain HTTP CONNECT, so write it as http://<host>:<port>, then %s",
			name, source.where(), parsed.Scheme, Redacted(parsed), source.again())
	}
	parsed.Scheme = "http"
	return parsed, nil
}

// lastStep is the last Fix step of a refusal laid out in lines.
func (s Source) lastStep() string {
	if s == Shell {
		return "Run the command again."
	}
	return "Apply it: " + operatormessage.ConfigApplyCommand
}

// parseAddress reads a proxy address, one without a scheme as http://.
func parseAddress(value string) (*url.URL, error) {
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	return url.Parse(value)
}

// SameAddress says whether two values of a proxy variable name one proxy:
// proxy:3128, http://proxy:3128 and http://PROXY:3128/ do. A value that is no
// address equals only itself.
func SameAddress(first, second string) bool {
	first, second = strings.TrimSpace(first), strings.TrimSpace(second)
	if first == second {
		return true
	}
	one, oneErr := parseAddress(first)
	other, otherErr := parseAddress(second)
	if oneErr != nil || otherErr != nil || one.Host == "" || other.Host == "" {
		return false
	}
	return strings.EqualFold(one.Scheme, other.Scheme) &&
		strings.EqualFold(canonicalAddress(one), canonicalAddress(other)) &&
		one.User.String() == other.User.String() &&
		strings.TrimRight(one.Path, "/") == strings.TrimRight(other.Path, "/")
}

// SameExceptions says whether two values of NO_PROXY name the same
// destinations, whatever their order, spaces and case.
func SameExceptions(first, second string) bool {
	return maps.Equal(exceptions(first), exceptions(second))
}

func exceptions(value string) map[string]bool {
	named := map[string]bool{}
	for destination := range strings.SplitSeq(value, ",") {
		if destination = strings.ToLower(strings.TrimSpace(destination)); destination != "" {
			named[destination] = true
		}
	}
	return named
}

// Same says whether two proxies route every connection alike.
func (p *Proxy) Same(other *Proxy) bool {
	if !p.InUse() || !other.InUse() {
		return p.InUse() == other.InUse()
	}
	return SameAddress(p.httpsProxy.String(), other.httpsProxy.String()) && SameExceptions(p.noProxy, other.noProxy)
}

// WithVariables answers a copy of the proxy that holds the variables it was
// resolved from, by their upper-case names.
func (p *Proxy) WithVariables(variables map[string]string) *Proxy {
	resolved := *p
	resolved.variables = variables
	return &resolved
}

// Variables are the proxy variables as they were set, sign-in included: only
// for writing them into the configuration file.
func (p *Proxy) Variables() map[string]string {
	if p == nil {
		return nil
	}
	return p.variables
}

// OnlyHTTPProxySet says whether HTTP_PROXY is set and no proxy for HTTPS is.
func (p *Proxy) OnlyHTTPProxySet() bool {
	return !p.InUse() && p.Variables()["HTTP_PROXY"] != ""
}

// Source is where the proxy's variables were read from.
func (p *Proxy) Source() Source {
	if p == nil {
		return ConfigurationFile
	}
	return p.source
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

// proxyScheme is a URL's scheme (RFC 3986): a user name in front of a password that
// begins with :// is none.
var proxyScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// RedactSetting is a proxy setting as written, with or without a scheme, without
// its credentials: everything between the scheme and the last @ is replaced. The
// setting may not parse, and a password that nobody encoded can hold a slash, a
// space or an @, so no rule about what a password looks like is used.
func RedactSetting(value string) string {
	if at := strings.LastIndex(value, "@"); at >= 0 {
		return proxyScheme.FindString(value[:at]) + redaction.Redacted + "@" + redaction.RedactSensitiveText(value[at+1:], redaction.DefaultTextLimit)
	}
	return redaction.RedactSensitiveText(value, redaction.DefaultTextLimit)
}

// WithoutSignIn is a proxy setting as written without its credentials, and whether
// it had any. It takes the same part out as RedactSetting.
func WithoutSignIn(value string) (string, bool) {
	at := strings.LastIndex(value, "@")
	if at < 0 {
		return value, false
	}
	return proxyScheme.FindString(value[:at]) + value[at+1:], true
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
		return nil, &UnreachableError{Proxy: Redacted(proxyURL), Target: address, Err: err, Source: p.source}
	}
	tunnel, err := connectThrough(ctx, connection, proxyURL, address, p.source)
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
func connectThrough(ctx context.Context, connection net.Conn, proxyURL *url.URL, address string, source Source) (net.Conn, error) {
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
		return nil, &UnreachableError{Proxy: Redacted(proxyURL), Target: address, Err: contextError(ctx, err), Source: source}
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, &UnreachableError{Proxy: Redacted(proxyURL), Target: address, Source: source, Err: fmt.Errorf(
			"the proxy did not answer the request for a tunnel: %w", contextError(ctx, err))}
	}
	if response.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, connectResponseDetailLimit))
		_ = response.Body.Close()
		return nil, &RefusedError{
			Proxy: Redacted(proxyURL), Target: address, Status: response.Status,
			StatusCode: response.StatusCode, Detail: strings.TrimSpace(string(detail)),
			CredentialsSent: proxyURL.User != nil, Source: source,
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
			return nil, &UnreachableError{Proxy: p.Address(), Err: err, Source: p.source}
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
			CredentialsSent: proxyURL.User != nil, Source: p.source,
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
	Source Source
}

func (e *UnreachableError) Error() string {
	target := ""
	if e.Target != "" {
		target = " on the way to " + e.Target
	}
	next := fmt.Sprintf("Check that HTTPS_PROXY in %s names the proxy this network uses and that the proxy is running, then %s. "+
		"If this network needs no proxy, remove HTTPS_PROXY.", e.Source.where(), e.Source.again())
	if e.Source == ConfigurationFile {
		next = "Check that HTTPS_PROXY in the " +
			"inference node's configuration file names the proxy this network uses and that the proxy is running; " +
			"the node tries again on its own. If this network needs no proxy, remove HTTPS_PROXY and restart the " +
			"inference node."
	}
	return fmt.Sprintf("This inference node could not reach its proxy server at %s%s (%v). %s", e.Proxy, target, e.Err, next)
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
	Source          Source
}

func (e *RefusedError) Error() string {
	detail := ""
	if e.Detail != "" {
		detail = fmt.Sprintf(" It answered: %q.", e.Detail)
	}
	where, again := e.Source.where(), e.Source.again()
	next := fmt.Sprintf("Allow connections to %s through the proxy, or, if this node can reach that address "+
		"directly, add it to NO_PROXY in %s and %s.", e.Target, where, again)
	if e.StatusCode == http.StatusProxyAuthRequired {
		next = fmt.Sprintf("The proxy requires sign-in: write its user name and password into HTTPS_PROXY in %s "+
			"(http://user:password@<host>:<port>), then %s.", where, again)
		if e.CredentialsSent {
			next = fmt.Sprintf("The proxy did not accept the user name and password in HTTPS_PROXY in %s: "+
				"correct them, then %s.", where, again)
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
	Source  Source
}

func (e *InspectedError) Error() string {
	host := e.Target
	if split, _, err := net.SplitHostPort(e.Target); err == nil {
		host = split
	}
	again, onItsOwn := "run the command again", ""
	if e.Source == ConfigurationFile {
		again = "restart the inference node (sudo systemctl restart onprem-ai-inference-node)"
		onItsOwn = " The node tries again on its own."
	}
	return fmt.Sprintf(
		"The control plane's certificate did not arrive intact through the proxy server at %s: the proxy "+
			"decrypts and inspects TLS connections with a certificate this machine does not trust. Copy the "+
			"proxy's certificate authority into "+trustedauthorities.LinuxDirectory+"/ on this machine and %s, "+
			"or exempt the control "+
			"plane's address %s from TLS inspection on the proxy (or, if this node can reach it directly, add it to "+
			"NO_PROXY in %s and %s).%s What the node saw: %v",
		e.Proxy, again, host, e.Source.where(), e.Source.again(), onItsOwn, e.Refusal)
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
	return &InspectedError{Proxy: p.Address(), Target: address, Refusal: refusal, Source: p.source}
}
