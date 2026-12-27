package transport

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// upgradeDetailLimit bounds how much of a refusing answer's body an error
// carries: enough for a proxy's one-line reason, never a page.
const upgradeDetailLimit = 512

// UpgradeRefusedError is a WebSocket upgrade answered with something other
// than 101 Switching Protocols: the control plane refused it, or a device
// between the inference node and the control plane (a proxy, a firewall, a
// load balancer) answered in its place. The Server and Via headers name the
// device when it sets them, which is how an operator learns which one.
type UpgradeRefusedError struct {
	Address    string
	Connection Connection
	StatusCode int
	Status     string
	Server     string
	Via        string
	Detail     string
	// RetryAfter is the wait the answer asked for (503 with Retry-After),
	// bounded by MaxRetryAfter; zero when it asked for none.
	RetryAfter time.Duration
}

func (e *UpgradeRefusedError) answeredBy() string {
	var parts []string
	if e.Via != "" {
		parts = append(parts, "via "+e.Via)
	}
	if e.Server != "" {
		parts = append(parts, "server "+e.Server)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func (e *UpgradeRefusedError) detail() string {
	if e.Detail == "" {
		return ""
	}
	return ": " + e.Detail
}

func (e *UpgradeRefusedError) Error() string {
	if e.StatusCode == http.StatusServiceUnavailable && e.RetryAfter > 0 {
		return fmt.Sprintf("The control plane at %s is accepting many inference node connections at once and asked "+
			"this inference node to retry its %s connection in %s; it retries on its own.",
			e.Address, e.Connection, e.RetryAfter)
	}
	if e.StatusCode == http.StatusMisdirectedRequest && e.Detail != "" {
		return fmt.Sprintf("The control plane at %s takes no inference nodes on this port: %s", e.Address, e.Detail)
	}
	if e.StatusCode >= 500 {
		return fmt.Sprintf("The control plane at %s answered this inference node's %s connection with %s%s%s. "+
			"The inference node retries on its own; if this persists, check that the control plane is running.",
			e.Address, e.Connection, e.Status, e.answeredBy(), e.detail())
	}
	return fmt.Sprintf("The control plane at %s did not accept this inference node's %s connection: it answered %s%s%s. "+
		"If a proxy or firewall sits between this inference node and the control plane, it must allow WebSocket "+
		"connections to %s and must not inspect them; otherwise check that the control plane runs the same release "+
		"as this inference node.",
		e.Address, e.Connection, e.Status, e.answeredBy(), e.detail(), e.Address)
}

// PortRefusal is the refusal of a port that is not for inference nodes, read from an
// answer to a request for a connection's path; nil for every other answer.
func PortRefusal(address string, connection Connection, response *http.Response) error {
	if response.StatusCode != http.StatusMisdirectedRequest {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, upgradeDetailLimit+1))
	return upgradeRefused(address, connection, response, body)
}

// upgradeRefused builds the error from the answer to the upgrade request.
func upgradeRefused(address string, connection Connection, response *http.Response, body []byte) *UpgradeRefusedError {
	detail := strings.TrimSpace(string(body))
	if len(detail) > upgradeDetailLimit {
		detail = detail[:upgradeDetailLimit] + " (shortened)"
	}
	refusal := &UpgradeRefusedError{
		Address:    address,
		Connection: connection,
		StatusCode: response.StatusCode,
		Status:     response.Status,
		Server:     response.Header.Get("Server"),
		Via:        response.Header.Get("Via"),
		Detail:     detail,
	}
	if response.StatusCode == http.StatusServiceUnavailable {
		refusal.RetryAfter = parseRetryAfter(response.Header.Get("Retry-After"))
	}
	return refusal
}

// parseRetryAfter reads a Retry-After header in seconds, bounded by
// MaxRetryAfter; an absent or unreadable value is zero (no wait asked for).
// The HTTP-date form is not used by the transport endpoint and is read as
// none.
func parseRetryAfter(value string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || seconds <= 0 {
		return 0
	}
	wait := time.Duration(seconds) * time.Second
	return min(wait, MaxRetryAfter)
}

// NotTransportEndpointError is an upgrade some server accepted without
// speaking the inference node transport: the subprotocol is missing. The
// upgrade reached the wrong service, usually a misrouted path.
type NotTransportEndpointError struct {
	Address    string
	Connection Connection
	Answered   string
}

func (e *NotTransportEndpointError) Error() string {
	answered := "no subprotocol"
	if e.Answered != "" {
		answered = fmt.Sprintf("subprotocol %q", e.Answered)
	}
	return fmt.Sprintf("The control plane at %s accepted this inference node's %s connection with %s instead of %q: "+
		"the address does not lead to the control plane's inference node connections. Check the address the "+
		"inference node was installed with, and that any router in front of the control plane forwards %s.",
		e.Address, e.Connection, answered, Subprotocol, PathPrefix)
}

// InnerHandshakeError is the inner TLS handshake failing after the
// WebSocket upgrade succeeded.
type InnerHandshakeError struct {
	Address    string
	Connection Connection
	// Untrusted says the control plane's inner certificate did not verify
	// against the control plane's own roots: something other than the
	// control plane answered inside the connection.
	Untrusted bool
	Err       error
}

func (e *InnerHandshakeError) Error() string {
	if e.Untrusted {
		return fmt.Sprintf("The secure connection inside this inference node's %s connection was answered by "+
			"something other than the control plane at %s (%v). A device between them may be decrypting the "+
			"connection: exempt the control plane's address from TLS inspection. If no such device exists, join "+
			"the inference node again with a new join token from Servers, Add Inference Node.",
			e.Connection, e.Address, e.Err)
	}
	return fmt.Sprintf("The secure connection inside this inference node's %s connection to the control plane at %s "+
		"did not complete: %v", e.Connection, e.Address, e.Err)
}

func (e *InnerHandshakeError) Unwrap() error { return e.Err }

// ConnectionLostError ends a connection whose WebSocket ping went
// unanswered: the path to the control plane stopped carrying data.
type ConnectionLostError struct {
	Address    string
	Connection Connection
	Silence    time.Duration
}

func (e *ConnectionLostError) Error() string {
	return fmt.Sprintf("This inference node's %s connection to the control plane at %s carried no answer for %s, "+
		"so it was ended; the inference node reconnects on its own.", e.Connection, e.Address, e.Silence)
}

// ConnectionRenewedError ends a connection the inference node reopens
// because it reached its age: not a failure, the rekeying of a long-lived
// connection. A caller reconnects at once, without backoff.
type ConnectionRenewedError struct {
	Address    string
	Connection Connection
	Age        time.Duration
}

func (e *ConnectionRenewedError) Error() string {
	return fmt.Sprintf("This inference node's %s connection to the control plane at %s reached its age of %s and is "+
		"reopened with fresh keys.", e.Connection, e.Address, e.Age.Truncate(time.Minute))
}

// errNoSubprotocolOffered is the refusal of an upgrade request that does not
// offer the transport's subprotocol.
var errNoSubprotocolOffered = errors.New("the upgrade request does not offer the inference node transport subprotocol " + Subprotocol)

// errBrowserOrigin is the refusal of an upgrade request carrying an Origin
// header: a browser, which is never an inference node.
var errBrowserOrigin = errors.New("the upgrade request carries an Origin header; inference node connections never come from a browser")
