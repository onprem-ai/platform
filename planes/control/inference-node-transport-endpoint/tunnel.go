package main

import (
	"context"
	"encoding/pem"
	"log/slog"
	"net"
	"net/http"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// The inference API tunnel (contracts/inference-node-transport.md, "Inference
// API tunnel"): on this connection the inference node is the HTTP/2 server.
// The endpoint opens the control stream and passes it, unparsed, to the API
// gateway's tunnel service, adding the node's certificate, its address and
// where the gateway reaches this node's requests; the gateway sends each
// request to that address (the request listener, TunnelHub), and the
// endpoint opens one stream on the node's connection per request.

// tunnelBridge serves one accepted inference API tunnel connection until it
// ends.
type tunnelBridge struct {
	accepted        *transport.AcceptedConn
	hub             *transport.TunnelHub
	gatewayAddress  string
	requestListener string
	forwardedFor    string
	logger          *slog.Logger
}

func (b *tunnelBridge) serve() {
	node := transport.NewTunnelTransport(b.accepted)
	defer node.CloseIdleConnections()
	withdraw := b.hub.Register(b.accepted.InferenceNodeID, node)
	defer withdraw()
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	gateway := &http.Transport{
		Protocols: protocols,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{Timeout: upstreamDialTimeout}).DialContext(ctx, network, address)
		},
	}
	defer gateway.CloseIdleConnections()
	metadata := http.Header{}
	metadata.Set(certificateHeader, escapeCertificate(pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: b.accepted.InferenceNodeCertificate.Raw,
	})))
	if b.forwardedFor != "" {
		metadata.Set(forwardedForHeader, b.forwardedFor)
	}
	metadata.Set(transport.TunnelEndpointMetadata, b.requestListener)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-b.accepted.Done()
		cancel()
	}()
	err := transport.TunnelBridge{
		Node: node, Gateway: gateway, GatewayAddress: b.gatewayAddress, Metadata: metadata,
	}.Run(ctx)
	if err != nil {
		b.logger.Warn("an inference node's inference API tunnel ended", "inference_node_id", b.accepted.InferenceNodeID,
			"address", b.forwardedFor, "error", err.Error())
	}
	_ = b.accepted.Close()
}

// requestListenerServer serves the API gateway's requests to inference nodes.
func requestListenerServer(address string, hub *transport.TunnelHub, logger *slog.Logger) *http.Server {
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	protocols.SetHTTP1(true)
	return &http.Server{
		Addr:              address,
		Handler:           hub,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}
