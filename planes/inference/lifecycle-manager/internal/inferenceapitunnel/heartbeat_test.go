// The inference API tunnel's heartbeat: the node's TunnelHeartbeat every
// interval once the welcome arrived, and the end of the stream when the API
// gateway sent nothing for three intervals. Virtual time (testing/synctest)
// makes both exact and instant.

package inferenceapitunnel

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tunnelv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/heartbeat"
)

// silentGatewayStream is an API gateway that sends the welcome and then
// nothing at all, its stream left open: a path that died silently. It
// never answers a heartbeat, and its Recv ends only when the test closes it.
type silentGatewayStream struct {
	welcome chan *tunnelv1.GatewayTunnelMessage
	closed  chan struct{}
	sent    chan *tunnelv1.NodeTunnelMessage
}

func newSilentGatewayStream() *silentGatewayStream {
	stream := &silentGatewayStream{
		welcome: make(chan *tunnelv1.GatewayTunnelMessage, 1),
		closed:  make(chan struct{}),
		sent:    make(chan *tunnelv1.NodeTunnelMessage, 64),
	}
	stream.welcome <- &tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_Welcome{
			Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-silent"},
		},
	}
	return stream
}

func (s *silentGatewayStream) Send(message *tunnelv1.NodeTunnelMessage) error {
	s.sent <- message
	return nil
}

func (s *silentGatewayStream) Recv() (*tunnelv1.GatewayTunnelMessage, error) {
	select {
	case message := <-s.welcome:
		return message, nil
	case <-s.closed:
		return nil, errors.New("stream closed")
	}
}

func TestTheTunnelSendsAHeartbeatEveryIntervalAndEndsWhenTheGatewayFallsSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewTunnelClient("node-1", "v1.0", nil, nil, nil)
		stream := newSilentGatewayStream()
		defer close(stream.closed)
		started := time.Now()
		err := client.HandleStream(t.Context(), stream, func() []ReplicaForRoutes { return nil },
			GatewayEndpoint{URL: "grpcs://control-plane.___probe___.example:443"}, nil)
		elapsed := time.Since(started)

		// Silent since the welcome at 0 s: dead at 9 s, after the node's
		// own heartbeats at 3, 6 and 9 s -- or two of them, when the
		// verdict at 9 s wins the tie with the third.
		if elapsed != 3*heartbeat.Interval {
			t.Fatalf("the silent API gateway was given up after %s, want three intervals, %s", elapsed, 3*heartbeat.Interval)
		}
		close(stream.sent)
		var sequences []uint64
		for message := range stream.sent {
			if beat := message.GetHeartbeat(); beat != nil {
				sequences = append(sequences, beat.GetSequence())
			}
		}
		if len(sequences) < 2 || sequences[0] != 1 || sequences[1] != 2 {
			t.Fatalf("heartbeat sequences = %v, want 1, 2 (and 3) every interval", sequences)
		}
		var served *servedConnectionError
		if !errors.As(err, &served) {
			t.Fatalf("HandleStream() = %v, want a served connection's end", err)
		}
		var silent *heartbeat.PeerSilentError
		if !errors.As(err, &silent) {
			t.Fatalf("HandleStream() = %v, want the silent-peer verdict", err)
		}
		for _, want := range []string{"control-plane.___probe___.example", "stopped answering", "9 seconds"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the end reads %q, want it to contain %q", err.Error(), want)
			}
		}
		if errors.Is(err, context.Canceled) {
			t.Fatal("the dead-peer end must not read as a cancellation, which the run loop takes for a stop")
		}
	})
}

func TestAGatewayHeartbeatKeepsTheTunnelUpAndIsNotDispatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewTunnelClient("node-1", "v1.0", nil, nil, nil)
		stream := newFakeGatewayStream() // answers every node heartbeat
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- client.HandleStream(ctx, stream, func() []ReplicaForRoutes { return nil }, GatewayEndpoint{}, nil)
		}()
		stream.send(&tunnelv1.GatewayTunnelMessage{
			Payload: &tunnelv1.GatewayTunnelMessage_Welcome{
				Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-1"},
			},
		})
		// Ten silences' worth of virtual time with heartbeats answered.
		time.Sleep(30 * heartbeat.Interval)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the tunnel ended while the API gateway answered every heartbeat: %v", err)
		default:
		}
		cancel()
		stream.close()
		<-done
	})
}
