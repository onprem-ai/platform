// Package grpctransport is the one transport policy every gRPC client on the
// inference node dials with: the management stream, the file transfers, and
// the inference API tunnel.
//
// Every value is written down on purpose, including the ones that match a
// grpc-go default today. A default that changes with a library upgrade
// changes the connection's behavior with it; a value written here only
// changes when someone edits this file. These are code, not configuration:
// nobody tunes them per deployment.
//
// The policy sends no gRPC keepalive (HTTP/2 PING frames). Every connection
// ends at the control plane's edge proxy, which terminates TLS and HTTP/2, so
// a PING proves only that the edge is reachable. The liveness of the two
// long-lived streams is a heartbeat message inside each stream (package
// heartbeat), which crosses the edge like every other message; a connection
// without a stream needs no liveness of its own, because the next call finds
// out.
package grpctransport

import (
	"strings"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
)

const (
	// connectTimeout bounds one connection attempt's handshake. grpc-go's
	// own default is 20 seconds; written here so it stays that.
	connectTimeout = 20 * time.Second

	// The reconnect backoff the channel applies between its own attempts
	// to re-establish the transport. Each caller's run loop owns the
	// outer, operator-visible reconnect (transport.Backoff); this only
	// bounds how fast the channel retries underneath it: grpc-go's
	// published base, factor and jitter, capped at the run loops' own
	// ceiling so nothing underneath waits longer than they do.
	reconnectBaseDelay  = 1 * time.Second
	reconnectMultiplier = 1.6
	reconnectJitter     = 0.2
	reconnectMaxDelay   = transport.MaxRetryCeiling

	// initialWindowBytes and initialConnectionWindowBytes are the HTTP/2
	// flow-control windows. Setting them turns grpc-go's bandwidth-delay
	// probing off, so a response stream's throughput does not depend on
	// what the probe guessed; 4 MiB per stream and 16 MiB per connection
	// carry a streamed completion at full speed over a LAN or a WAN.
	initialWindowBytes           = 4 * 1024 * 1024
	initialConnectionWindowBytes = 16 * 1024 * 1024
)

// Target is the dial target for a control-plane address (host:port): the
// address as written, passed to the dialer unresolved, so the dialer (and a
// forward proxy behind it) resolves the host name, and NO_PROXY can match
// it by name. A target that already names its scheme (a unix socket a
// development setup dials) passes through as it is.
func Target(address string) string {
	if strings.HasPrefix(address, "unix:") || strings.Contains(address, ":///") {
		return address
	}
	return "passthrough:///" + address
}

// policyOptions is gRPC's own policy on every connection, whatever dials it.
func policyOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  reconnectBaseDelay,
				Multiplier: reconnectMultiplier,
				Jitter:     reconnectJitter,
				MaxDelay:   reconnectMaxDelay,
			},
			MinConnectTimeout: connectTimeout,
		}),
		grpc.WithInitialWindowSize(initialWindowBytes),
		grpc.WithInitialConnWindowSize(initialConnectionWindowBytes),
		// Retries are the run loops' business: a transparently retried RPC
		// would hide a failure the loop must see and report.
		grpc.WithDisableRetry(),
	}
}
