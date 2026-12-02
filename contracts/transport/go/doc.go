// Package transport is the inference node transport: how every connection
// between an inference node and the control plane is carried, layers 1 and 2
// of docs/architecture/inference-node-transport.md.
//
//	layer 2  inner TLS 1.3, mutual: the inference node's certificate and the
//	         control plane's own roots, end to end
//	layer 1  a WebSocket (RFC 6455) over the outer TLS to the edge proxy, on
//	         the inference port, one path per logical connection
//
// HTTP/2 framing (layer 3) and gRPC run on the net.Conn this package answers;
// nothing above it knows a WebSocket carries it. The same package is used on
// both sides of the wire: Dial by the inference node, Accept by the control
// plane's inference node transport endpoint. The wire protocol is written
// down in contracts/inference-node-transport.md.
//
// The values here are code, not configuration: a default that changes with
// a library upgrade would change the connection's behavior with it.
package transport
