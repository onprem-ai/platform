package transport

import (
	"context"
	"io"
	"net/http"
	"testing"
)

// A node may send nothing on its tunnel for minutes; the control plane must
// still reach it. A transport that pools its one connection drops it once
// idle (Go's default is 90 seconds), and a tunnel connection cannot be
// dialled again.
func TestAQuietTunnelStaysReachable(t *testing.T) {
	tunnel := echoNode(t)
	send := func() {
		t.Helper()
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://inference-node/x", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := tunnel.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	send()
	// The pool's own idle sweep: what 90 quiet seconds do to a pooled
	// connection, without waiting them out.
	tunnel.transport.CloseIdleConnections()
	send()
}
