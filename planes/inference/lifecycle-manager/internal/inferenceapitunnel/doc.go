// Package inferenceapitunnel is the outbound inference API tunnel: one
// reconnecting gRPC stream to the API gateway that advertises locally ready
// replicas and forwards multiplexed HTTP requests to their loopback ports —
// the run loop with its connection phases (run.go), the endpoint parsing,
// route building, and reconciliation wake (tunnel.go), the stream's
// handshake, advertisement, and forwarding (stream.go), and the
// route-status shape the node reports (route_status.go).
package inferenceapitunnel
