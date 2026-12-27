// The forward proxy the control plane's machine reaches the internet
// through (issue #348): the two settings HTTPS_PROXY and NO_PROXY of the
// config file, which onprem-ai-ctl install writes into the generated file.
// This program's own downloads (the release
// manifest, the compose file, the program) take it explicitly, through the
// HTTP transport ConfigureTransport wires, never by accident of the shell's
// HTTPS_PROXY: the saved setting in .env is the one this program uses.
//
// The inference node keeps the same two settings in its own configuration
// file, with the same rules (its internal/outboundproxy package). The two
// programs are separate Go modules and no shared module exists between
// them, so the rules are restated here, read from the node's, not imported.
package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

// proveProxyAgainStep is the Fix step that makes the install prove a
// corrected proxy: the control plane's settings have one way in at a new
// install (a variable before sh) and one afterwards (the config file).
const proveProxyAgainStep = "Run the install again: at a new install the one-line installer with the corrected variable before sh; " +
	"on an installed machine sudo onprem-ai-ctl install, after you corrected /etc/onprem-ai/control-plane/config.env"

// savedOutboundProxyFixSteps are the Fix steps of the refusal of a saved
// proxy address that is not valid: the config file is where it is set
// again or removed.
func savedOutboundProxyFixSteps() []string {
	return []string{
		"Write HTTPS_PROXY=http://<host>:<port> in /etc/onprem-ai/control-plane/config.env, or remove the line to go without a proxy",
		NewConfigFileHoldsEverySetting,
		"Run sudo onprem-ai-ctl config apply",
	}
}

// NewConfigFileHoldsEverySetting is the step every message gives that sends
// a person to the config file: a machine installed before the file existed
// has none, and from the moment the file exists it is the only source of the
// settings, so a setting it does not name gets its default.
const NewConfigFileHoldsEverySetting = "If that file does not exist yet, write into it every setting in effect that you want to keep: " +
	"sudo onprem-ai-ctl doctor names the files that hold them"

// proxyAddressShape is the Cause line that says how a proxy address is
// written, in every refusal of a value that is not one.
const proxyAddressShape = "A proxy address is written as http://<host>:<port>, " +
	"with user:password@ before the host when the proxy requires sign-in."

// nothingWasChanged is the Cause line that says a refused run stopped before
// it changed anything.
const nothingWasChanged = "Nothing was changed."

// nothingWasChangedOrSaved is the Cause line that says a refused proxy check
// stopped the run before anything was changed or saved.
const nothingWasChangedOrSaved = "Nothing was changed and nothing was saved."

// proxySettingRedactionLimit bounds the redacted setting a refusal shows: a
// proxy address is one line, and a refusal stays within the operator
// message's 1000 characters.
const proxySettingRedactionLimit = 256

// OutboundProxy is the forward proxy this machine's control plane reaches
// the internet through: the HTTPS_PROXY and NO_PROXY settings of .env. The
// zero value and a nil *OutboundProxy both mean no proxy: every connection
// goes direct. NewOutboundProxy is the only constructor, so an
// *OutboundProxy holds a valid address or none.
type OutboundProxy struct {
	httpsProxy *url.URL
	noProxy    string
}

// NewOutboundProxy validates the two settings and answers the proxy, with
// the inference node's rules. An empty httpsProxy is no proxy, whatever
// noProxy says. A proxy address without a scheme is read as http://, the
// way curl and Go read it; any scheme but http is refused, because the
// control plane speaks to its proxy in plain HTTP CONNECT and the tunnel
// inside is already encrypted end to end. settingSource names, in the
// operator's words, where the httpsProxy value came from (the flag of the
// run that was given it, or the file that holds the saved value); fix holds
// the Fix steps of the refusal, the install command that sets or removes
// the value. The value is shown with its credentials removed, never as
// written. The refusal is laid out in the project's message layout.
func NewOutboundProxy(httpsProxy, noProxy, settingSource string, fix []string) (*OutboundProxy, error) {
	httpsProxy = strings.TrimSpace(httpsProxy)
	noProxy = strings.TrimSpace(noProxy)
	if httpsProxy == "" {
		return &OutboundProxy{noProxy: noProxy}, nil
	}
	parsed, err := parseProxyAddress(httpsProxy)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, ExpectedLayout("outbound-proxy-url-invalid", OperatorMessage{
			What: settingSource + " is not a proxy address.",
			Cause: []string{
				redactProxySetting(httpsProxy),
				proxyAddressShape,
				nothingWasChanged,
			},
			Fix: fix,
		})
	}
	if !strings.EqualFold(parsed.Scheme, "http") {
		return nil, ExpectedLayout("outbound-proxy-url-invalid", OperatorMessage{
			What: fmt.Sprintf("%s names a %s:// proxy.", settingSource, parsed.Scheme),
			Cause: []string{
				redactProxySetting(httpsProxy),
				"The control plane reaches its proxy with plain HTTP CONNECT.",
				nothingWasChanged,
			},
			Fix: fix,
		})
	}
	parsed.Scheme = "http"
	return &OutboundProxy{httpsProxy: parsed, noProxy: noProxy}, nil
}

// InUse says whether a proxy is configured at all.
func (p *OutboundProxy) InUse() bool { return p != nil && p.httpsProxy != nil }

// HTTPSProxySetting is the HTTPS_PROXY setting as validated, credentials
// included: only for writing the setting into .env, never for a line a
// person reads, which shows the redacted form.
func (p *OutboundProxy) HTTPSProxySetting() string {
	if !p.InUse() {
		return ""
	}
	return p.httpsProxy.String()
}

// NoProxy is the NO_PROXY setting as configured: the destinations reached
// without the proxy, comma-separated.
func (p *OutboundProxy) NoProxy() string {
	if p == nil {
		return ""
	}
	return p.noProxy
}

// ResolveOutboundProxy answers the forward proxy one command run uses: the
// HTTPS_PROXY and NO_PROXY settings in settings, validated. settingsFile is
// the file the settings were read from, which the refusal of a value that is
// not a proxy address names.
func ResolveOutboundProxy(settings map[string]string, settingsFile string) (*OutboundProxy, error) {
	return NewOutboundProxy(settings["HTTPS_PROXY"], settings["NO_PROXY"], "HTTPS_PROXY in "+settingsFile, savedOutboundProxyFixSteps())
}

// Describe is the line an install prints about the proxy it uses. source is
// the place the settings were read from; savedIn is the config file the
// settings of the operator's shell were just written into, empty when the
// file or the machine already held them.
func (p *OutboundProxy) Describe(source, savedIn string) string {
	from := "from " + source
	if savedIn != "" {
		source, from = "your shell", "from your shell, saved in "+savedIn
	}
	switch {
	case !p.InUse():
		return fmt.Sprintf("Outbound proxy: none, every connection goes directly (HTTPS_PROXY is not set in %s)", source)
	case p.noProxy != "":
		return fmt.Sprintf("Outbound proxy: %s, not for %s (%s)", redactProxySetting(p.HTTPSProxySetting()), p.noProxy, from)
	}
	return fmt.Sprintf("Outbound proxy: %s (%s)", redactProxySetting(p.HTTPSProxySetting()), from)
}

// sameProxySetting says whether two values of the proxy variable name mean the
// same: an address compared as an address (proxy:80, http://proxy and
// http://PROXY:80/ are one), the exceptions as a set. The inference node
// compares its own the same way (internal/outboundproxy).
func sameProxySetting(name, first, second string) bool {
	if name == "NO_PROXY" {
		return maps.Equal(proxyExceptions(first), proxyExceptions(second))
	}
	first, second = strings.TrimSpace(first), strings.TrimSpace(second)
	if first == second {
		return true
	}
	one, oneErr := parseProxyAddress(first)
	other, otherErr := parseProxyAddress(second)
	if oneErr != nil || otherErr != nil || one.Host == "" || other.Host == "" {
		return false
	}
	return strings.EqualFold(one.Scheme, other.Scheme) &&
		strings.EqualFold(canonicalAddress(one), canonicalAddress(other)) &&
		one.User.String() == other.User.String() &&
		strings.TrimRight(one.Path, "/") == strings.TrimRight(other.Path, "/")
}

func parseProxyAddress(value string) (*url.URL, error) {
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	return url.Parse(value)
}

func proxyExceptions(value string) map[string]bool {
	named := map[string]bool{}
	for destination := range strings.SplitSeq(value, ",") {
		if destination = strings.ToLower(strings.TrimSpace(destination)); destination != "" {
			named[destination] = true
		}
	}
	return named
}

// RefuseTwoProxyVariables refuses a shell that sets the two spellings of one
// proxy variable to two proxies or two lists: nothing says which one is meant.
func RefuseTwoProxyVariables(lookup func(name string) (string, bool)) error {
	for _, name := range proxyNames {
		lower := strings.ToLower(name)
		upperValue, _ := lookup(name)
		lowerValue, _ := lookup(lower)
		if strings.TrimSpace(upperValue) == "" || strings.TrimSpace(lowerValue) == "" || sameProxySetting(name, upperValue, lowerValue) {
			continue
		}
		return ExpectedLayout("proxy-variables-differ", OperatorMessage{
			What: fmt.Sprintf("%s and %s are both set in your shell, with different values.", name, lower),
			Cause: []string{
				fmt.Sprintf("%s is %s and %s is %s: the install cannot tell which one you mean.",
					name, redactProxySetting(upperValue), lower, redactProxySetting(lowerValue)),
				nothingWasChanged,
			},
			Fix: []string{"Remove one of them: unset " + lower, "Run the install again"},
		})
	}
	return nil
}

// proxyScheme is a URL's scheme (RFC 3986): a user name in front of a password that
// begins with :// is none.
var proxyScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// redactProxySetting is a proxy setting as written, with or without a
// scheme, with its credentials removed: everything between the scheme and the
// last @ is replaced by [REDACTED], so a reader sees that the proxy signs in
// without seeing how. The setting may not parse, and a password that nobody
// encoded can hold a slash, a space or an @, so no rule about what a password
// looks like is used. The inference node redacts its own setting the same way.
func redactProxySetting(value string) string {
	if at := strings.LastIndex(value, "@"); at >= 0 {
		scheme := proxyScheme.FindString(value[:at])
		return scheme + errorreports.Redacted + "@" + errorreports.RedactText(value[at+1:], proxySettingRedactionLimit)
	}
	return errorreports.RedactText(value, proxySettingRedactionLimit)
}

// ConfigureTransport makes an HTTP transport take the proxy for the
// requests it applies to: the HTTPS requests to destinations the exceptions
// list does not name. The transport's Proxy function is replaced whole, so
// the shell's HTTPS_PROXY and NO_PROXY never reach these connections by
// accident: the saved setting in .env is the one this program uses.
func (p *OutboundProxy) ConfigureTransport(transport *http.Transport) {
	transport.Proxy = p.proxyFor
}

// HTTPClient is an HTTP client over a fresh copy of Go's default transport
// with the proxy applied, roots trusted (TrustPool: the machine's system roots
// plus the operator's own certificate authorities), and the given overall
// timeout (0 for none). The downloads trust what the install's proxy check
// trusted, so a proxy that inspects TLS and passed the check carries them too
// (issue #350). With no proxy configured it answers a client whose transport
// names no proxy at all, so a shell's HTTPS_PROXY cannot reach this program's
// downloads.
func (p *OutboundProxy) HTTPClient(timeout time.Duration, roots *x509.CertPool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone() // net/http's DefaultTransport is an *http.Transport by its documented definition
	p.ConfigureTransport(transport)
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport, Timeout: timeout}
}

// proxyFor is the transport's Proxy function: the proxy an HTTPS request
// goes through, nil when it goes direct. HTTPS_PROXY covers HTTPS requests,
// as it does for curl and Go's own environment proxy; the destinations the
// exceptions list names, and localhost and loopback addresses, go direct.
func (p *OutboundProxy) proxyFor(request *http.Request) (*url.URL, error) {
	if p == nil || !p.InUse() || request.URL.Scheme != "https" || p.exempt(request.URL) {
		return nil, nil
	}
	return p.httpsProxy, nil
}

// carries says whether an HTTPS request to target goes through the proxy:
// HTTPS_PROXY covers HTTPS requests, and the destinations the exceptions
// list names, and localhost and loopback addresses, go direct. A target the
// proxy does not carry cannot be checked through it, and the install's own
// request to it never takes the proxy either.
func (p *OutboundProxy) carries(target *url.URL) bool {
	return p != nil && p.InUse() && target.Scheme == "https" && !p.exempt(target)
}

// OutboundProxyCheckTimeout bounds the one request the install makes through
// a proxy it is about to save: long enough for a slow proxy, short enough
// that an operator running the install is not left waiting on one that never
// answers. The inference node bounds its own connections to its proxy the
// same way (its dialTimeout).
const OutboundProxyCheckTimeout = 30 * time.Second

// connectAnswerDetailLimit bounds how much of a refusing proxy's answer an
// operator message carries: enough for a proxy's one-line reason, never a
// page. The inference node bounds its own the same way
// (connectResponseDetailLimit).
const connectAnswerDetailLimit = 512

// Check proves the proxy before the install saves it (issue #348, decision
// E2): one HTTPS request to target, the request the install itself makes
// next (the release manifest's), through the proxy with the exceptions
// applied, and with roots trusted (TrustPool: the machine's system roots
// plus the operator's own certificate authorities, whose folder
// trustedDirectory names). It answers nil once the request was answered,
// whatever the answer's status is: the proxy carried it, which is all the
// install needs to know before it saves the proxy. A proxy that cannot be
// reached, one that refuses the connection with its status, and a
// certificate the machine does not trust each answer the expected failure
// the install stops with: the proxy named (its sign-in never shown), what it
// answered or why it could not be reached, and the next step for the case,
// in the inference node's wording for the same cases (its
// internal/outboundproxy); the failure also writes an error report, so
// support reads what the machine saw when the next step does not work. A
// failure that is none of those cases answers with its complete reason. A
// target the proxy does not carry is not checked at all (a plain HTTP
// mirror, a destination the exceptions list names): the install's own
// downloads take that path without the proxy, so there is nothing to prove.
func (p *OutboundProxy) Check(ctx context.Context, target *url.URL, roots *x509.CertPool, trustedDirectory string) error {
	if !p.carries(target) {
		return nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	client := p.checkClient(roots)
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err == nil {
		_ = response.Body.Close()
		return nil
	}
	return p.checkFailure(target, trustedDirectory, err)
}

// checkClient is the client of the one check request: the proxy and its
// exceptions applied to its transport, the given roots trusted, and every
// failure on the way marked with what the proxy did (proxyUnreachable,
// proxyRefusal), the way the inference node configures its own proxied
// downloads.
func (p *OutboundProxy) checkClient(roots *x509.CertPool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone() // net/http's DefaultTransport is an *http.Transport by its documented definition
	p.ConfigureTransport(transport)
	transport.TLSClientConfig = &tls.Config{RootCAs: roots} //nolint:gosec // the machine's system roots plus the operator's own certificate authorities, never a skipped verification
	proxyAddress := canonicalAddress(p.httpsProxy)
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		connection, err := dial(ctx, network, address)
		if err != nil && address == proxyAddress {
			return nil, &proxyUnreachable{err: err}
		}
		return connection, err
	}
	transport.OnProxyConnectResponse = func(
		_ context.Context, proxyURL *url.URL, _ *http.Request, response *http.Response,
	) error {
		if response.StatusCode == http.StatusOK {
			return nil
		}
		detail, _ := io.ReadAll(io.LimitReader(response.Body, connectAnswerDetailLimit))
		return &proxyRefusal{
			status: response.Status, statusCode: response.StatusCode, detail: strings.TrimSpace(string(detail)),
			credentialsSent: proxyURL.User != nil,
		}
	}
	return &http.Client{Transport: transport, Timeout: OutboundProxyCheckTimeout}
}

// canonicalAddress is a URL's host:port, the port the scheme's default when
// the URL names none: the address a dial to the proxy itself goes to.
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

// checkFailure classifies the one check request's failure into the failure
// the install stops with (issue #348, E2), laid out in the project's message
// layout: the proxy named (its sign-in never shown), what it answered or why
// it could not be reached as the Cause, and the next steps for the case as
// the Fix steps. The inference node answers the same cases for its own
// connections with the same wording (internal/outboundproxy). Anything but
// those cases keeps its complete reason and names the machine's connection,
// the way the install's own downloads do.
func (p *OutboundProxy) checkFailure(target *url.URL, trustedDirectory string, err error) error {
	proxy, destination := redactProxySetting(p.HTTPSProxySetting()), target.Host
	var unreachable *proxyUnreachable
	if errors.As(err, &unreachable) {
		return ExpectedAndReportedLayout("outbound-proxy-unreachable", OperatorMessage{
			What: fmt.Sprintf("The control plane could not reach its proxy server at %s on the way to %s.",
				proxy, destination),
			Cause: []string{unreachable.err.Error(), nothingWasChangedOrSaved},
			Fix: []string{
				"Check that the setting HTTPS_PROXY names the proxy this network uses and that the proxy is running",
				"If this network needs no proxy, leave HTTPS_PROXY out",
				proveProxyAgainStep,
			},
		})
	}
	var refusal *proxyRefusal
	if errors.As(err, &refusal) {
		cause := []string{refusal.status}
		if refusal.detail != "" {
			cause = append(cause, fmt.Sprintf("It answered: %q.", refusal.detail))
		}
		fix := []string{
			fmt.Sprintf("Ask the network team to allow connections to %s through the proxy", destination),
			fmt.Sprintf("If this machine reaches %s directly, name it in the setting NO_PROXY instead: NO_PROXY=%s",
				destination, target.Hostname()),
			proveProxyAgainStep,
		}
		code := "outbound-proxy-refused"
		if refusal.statusCode == http.StatusProxyAuthRequired {
			code = "outbound-proxy-authentication-required"
			if refusal.credentialsSent {
				cause = append(cause, "The proxy did not accept the user name and password in the setting HTTPS_PROXY.")
				fix = []string{
					"Correct the user name and password in the setting HTTPS_PROXY (http://user:password@<host>:<port>)",
					proveProxyAgainStep,
				}
			} else {
				cause = append(cause, "The proxy requires sign-in.")
				fix = []string{
					"Write the proxy's user name and password into the setting HTTPS_PROXY (http://user:password@<host>:<port>)",
					proveProxyAgainStep,
				}
			}
		}
		return ExpectedAndReportedLayout(code, OperatorMessage{
			What:  fmt.Sprintf("The proxy server at %s refused to open a connection to %s.", proxy, destination),
			Cause: append(cause, nothingWasChangedOrSaved),
			Fix:   fix,
		})
	}
	var verification *tls.CertificateVerificationError
	var hostname x509.HostnameError
	if errors.As(err, &verification) || errors.As(err, &hostname) {
		return ExpectedAndReportedLayout("outbound-proxy-certificate-untrusted", OperatorMessage{
			What: fmt.Sprintf("The certificate of %s did not arrive intact through the proxy server at %s.",
				destination, proxy),
			Cause: []string{
				"the proxy decrypts and inspects TLS connections with a certificate authority this machine does not trust",
				fmt.Sprintf("What this machine saw: %v", err),
				nothingWasChangedOrSaved,
			},
			Fix: []string{
				"Copy the proxy's certificate authority into " + trustedDirectory,
				"Run the install again",
			},
		})
	}
	return ExpectedAndReportedLayout("outbound-proxy-check-failed", OperatorMessage{
		What:  fmt.Sprintf("The request to %s through the proxy server at %s failed.", destination, proxy),
		Cause: []string{err.Error(), nothingWasChangedOrSaved},
		Fix: []string{
			"Check this machine's connection to the proxy",
			"Run the install again",
		},
	})
}

// proxyUnreachable is the connection to the proxy itself failing: the proxy
// cannot be reached, or it ended the connection before it answered the
// request for a tunnel. The inference node's UnreachableError is the same
// case of its own connections.
type proxyUnreachable struct {
	err error
}

func (e *proxyUnreachable) Error() string { return e.err.Error() }

func (e *proxyUnreachable) Unwrap() error { return e.err }

// proxyRefusal is the proxy's answer to the request for a connection with
// anything but success: its status, its reason, and whether the request
// carried sign-in. The inference node's RefusedError is the same case of its
// own connections.
type proxyRefusal struct {
	status          string
	statusCode      int
	detail          string
	credentialsSent bool
}

func (e *proxyRefusal) Error() string {
	return fmt.Sprintf("the proxy answered the request for a connection with %s", e.status)
}

// exempt says whether the destination is reached without the proxy: the
// exceptions list names it, or it is localhost or a loopback address, which
// never take a proxy. The four shapes the flag's help text promises are
// matched: a host name, a .domain suffix, an IP address and a CIDR range;
// "*" names every destination.
//
// The inference node decides this with golang.org/x/net/http/httpproxy, the
// package net/http's ProxyFromEnvironment uses. This module does not depend
// on x/net, and adding the dependency for one function is not worth the
// supply-chain review it would need, so the shapes are matched here.
func (p *OutboundProxy) exempt(target *url.URL) bool {
	host := target.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if address, err := netip.ParseAddr(host); err == nil && address.IsLoopback() {
		return true
	}
	for _, entry := range strings.Split(p.noProxy, ",") {
		entry = strings.TrimSpace(entry)
		switch {
		case entry == "":
		case entry == "*":
			return true
		case strings.HasPrefix(entry, "."):
			domain := strings.TrimPrefix(entry, ".")
			if strings.EqualFold(host, domain) || strings.HasSuffix(strings.ToLower(host), "."+domain) {
				return true
			}
		default:
			if prefix, err := netip.ParsePrefix(entry); err == nil {
				if address, addrErr := netip.ParseAddr(host); addrErr == nil && prefix.Contains(address) {
					return true
				}
				continue
			}
			if strings.EqualFold(host, entry) {
				return true
			}
		}
	}
	return false
}
