package grpctransport

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

// TestTheTransportDialsAServerThatAllowsNoPings: liveness is not the
// transport's. A server enforcing the strictest ping policy (no ping without
// an active call) accepts a connection dialled with the policy, and the
// policy carries no keepalive parameters to send pings with: the streams'
// heartbeat messages (package heartbeat) are the liveness, because the
// control plane's edge proxy ends every HTTP/2 PING frame at itself.
func TestTheTransportDialsAServerThatAllowsNoPings(t *testing.T) {
	strict := keepalive.EnforcementPolicy{MinTime: time.Hour, PermitWithoutStream: false}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.KeepaliveEnforcementPolicy(strict))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	connection, err := grpc.NewClient(listener.Addr().String(),
		append(policyOptions(), grpc.WithTransportCredentials(insecure.NewCredentials()))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	connection.Connect()
	ready, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for state := connection.GetState(); state != connectivity.Ready; state = connection.GetState() {
		if !connection.WaitForStateChange(ready, state) {
			t.Fatalf("the connection never became ready: %s", state)
		}
	}
}
