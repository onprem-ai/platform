package diagnostics

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

// socketName is the diagnostics socket's file name in the node's data
// directory. The data directory belongs to the service account (0750), so
// the service account and root reach the socket and no other user does,
// and no other program can take its address the way it can take a TCP port.
const socketName = "diagnostics.sock"

// SocketPath is where the inference node whose data directory is
// dataDirectory serves its health and status endpoints.
func SocketPath(dataDirectory string) string {
	return filepath.Join(dataDirectory, socketName)
}

// urlHost is the host every request to the socket names. The client dials
// the socket whatever the URL says; the host is never resolved.
const urlHost = "inference-node"

// URL is the address of one endpoint (/healthz, /readyz, /version,
// /metrics) for a client from Client.
func URL(path string) string {
	return "http://" + urlHost + path
}

// Client reaches the endpoints on the socket at socketPath; every request
// is bounded by timeout. It takes no forward proxy: the socket is on this
// machine.
func Client(socketPath string, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socketPath)
			},
		},
	}
}
