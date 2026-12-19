package inferenceapitunnel

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"google.golang.org/protobuf/proto"

	tunnelv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// engineThatNeverReads holds every request without reading its body, until
// the test ends: the engines under heavy load, whose request bodies wait
// unread on the tunnel connection.
type engineThatNeverReads struct {
	release chan struct{}
	once    sync.Once
	entered chan struct{}
}

func (e *engineThatNeverReads) RoundTrip(request *http.Request) (*http.Response, error) {
	e.entered <- struct{}{}
	select {
	case <-e.release:
	case <-request.Context().Done():
	}
	return nil, errors.New("the test ended")
}

func (e *engineThatNeverReads) stop() { e.once.Do(func() { close(e.release) }) }

// Heavy streaming load through the API gateway (issue 95, the first trigger):
// many request bodies the engines have not read yet wait on the one tunnel
// connection. The API gateway's heartbeats on the control stream must still
// reach the node, so the node never ends the tunnel as silent. With HTTP/2's
// default windows (1 MiB for the node's whole connection) the bodies took the
// connection's window, the control stream's frames waited behind them, and
// the node dropped the tunnel after three missed heartbeats.
func TestTheControlStreamKeepsFlowingWhileRequestBodiesWaitUnread(t *testing.T) {
	const (
		requests  = 64
		bodyBytes = 256 * 1024 // 16 MiB unread in all
		interval  = 100 * time.Millisecond
	)
	previousInterval := heartbeatInterval
	heartbeatInterval = interval
	t.Cleanup(func() { heartbeatInterval = previousInterval })

	engine := &engineThatNeverReads{release: make(chan struct{}), entered: make(chan struct{}, requests)}
	t.Cleanup(engine.stop)
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	client.engineTransport = engine
	routeTo(client, "replica-1", "http://engine.invalid")
	controlPlaneSide, served := serveOverPipe(t, client)
	tunnel := transport.NewTunnelTransport(controlPlaneSide)
	t.Cleanup(tunnel.CloseIdleConnections)
	toNode, fromNode := openControlStreamOn(t, tunnel)
	readNodeMessage(t, fromNode) // the hello

	sendGateway := func(message *tunnelv1.GatewayTunnelMessage) error {
		encoded, err := proto.Marshal(message)
		if err != nil {
			return err
		}
		return transport.WriteTunnelFrame(toNode, encoded)
	}
	if err := sendGateway(&tunnelv1.GatewayTunnelMessage{Payload: &tunnelv1.GatewayTunnelMessage_Welcome{
		Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-1"},
	}}); err != nil {
		t.Fatal(err)
	}

	// The API gateway's heartbeats, every interval from the welcome on, as
	// its session sends them.
	stopHeartbeats := make(chan struct{})
	heartbeatsStopped := make(chan struct{})
	go func() {
		defer close(heartbeatsStopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for sequence := uint64(1); ; sequence++ {
			select {
			case <-stopHeartbeats:
				return
			case <-ticker.C:
				if err := sendGateway(&tunnelv1.GatewayTunnelMessage{Payload: &tunnelv1.GatewayTunnelMessage_Heartbeat{
					Heartbeat: &tunnelv1.TunnelHeartbeat{Sequence: sequence},
				}}); err != nil {
					return
				}
			}
		}
	}()
	t.Cleanup(func() {
		close(stopHeartbeats)
		<-heartbeatsStopped
	})

	// The load: every request's body waits unread at the node. A request
	// answered before the test ends is a failure of the load itself, and
	// its answer is the reason.
	answeredEarly := make(chan string, requests)
	for range requests {
		go func() {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				"http://inference-node"+transport.TunnelRequestPath("replica-1", DirectProcessContainer, testEnginePort,
					"/v1/chat/completions"), bytes.NewReader(make([]byte, bodyBytes)))
			if err != nil {
				answeredEarly <- err.Error()
				return
			}
			answered, err := tunnel.RoundTrip(request)
			if err != nil {
				answeredEarly <- err.Error()
				return
			}
			detail, _ := io.ReadAll(answered.Body)
			_ = answered.Body.Close()
			answeredEarly <- fmt.Sprintf("HTTP %d %s: %s", answered.StatusCode,
				answered.Header.Get(transport.TunnelRefusalHeader), detail)
		}()
	}
	loadBound := time.After(30 * time.Second)
	for entered := 0; entered < requests; {
		select {
		case <-engine.entered:
			entered++
		case answer := <-answeredEarly:
			t.Fatalf("a request of the load was answered before it reached the engine (%d reached it): %s",
				entered, answer)
		case <-loadBound:
			t.Fatalf("only %d of %d requests reached the engine within 30 s", entered, requests)
		}
	}

	// The node's own heartbeats are the clock: ten of its intervals, more than
	// three times the silence after which it ends the tunnel.
	for heartbeats := 0; heartbeats < 10; {
		if readNodeMessage(t, fromNode).GetHeartbeat() != nil {
			heartbeats++
		}
	}
	select {
	case err := <-served:
		t.Fatalf("the node ended the tunnel while request bodies waited unread: %v", err)
	default:
	}
}
