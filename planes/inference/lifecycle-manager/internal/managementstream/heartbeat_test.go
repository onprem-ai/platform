package managementstream

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// failureRecorder keeps the detail of every failed connection the client
// feeds the rings.
type failureRecorder struct {
	mu       sync.Mutex
	failures []string
	messages []string
}

func (r *failureRecorder) RecordConnection(event, _, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if event == connectionEventFailed {
		r.failures = append(r.failures, detail)
	}
}

func (r *failureRecorder) RecordMessage(direction, messageType string, _ int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, direction+" "+messageType)
}

func (r *failureRecorder) snapshot() (failures, messages []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.failures...), append([]string(nil), r.messages...)
}

// shortenHeartbeats runs the test with a short heartbeat interval on both
// sides; the cadence itself is pinned in virtual time by package heartbeat.
func shortenHeartbeats(t *testing.T, interval time.Duration) {
	t.Helper()
	previous := heartbeatInterval
	heartbeatInterval = interval
	t.Cleanup(func() { heartbeatInterval = previous })
}

// TestTheManagementStreamSendsHeartbeatsAndEndsWhenTheControlPlaneFallsSilent:
// the node sends its heartbeat on the established stream, counting from 1,
// ignores the control plane's heartbeats in its dispatch, and once the
// control plane sends nothing for three intervals ends the stream with a
// reason naming the control plane's address.
func TestTheManagementStreamSendsHeartbeatsAndEndsWhenTheControlPlaneFallsSilent(t *testing.T) {
	const interval = 100 * time.Millisecond
	shortenHeartbeats(t, interval)
	fake := startFake(t)
	fake.SetHeartbeatInterval(interval)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	recorder := &failureRecorder{}
	client, _, _ := startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetConnectionRecorder(recorder)
	})

	testwait.Eventually(t, func() bool { return len(fake.ReceivedHeartbeats()) >= 3 },
		"the node to send three heartbeats")
	if beats := fake.ReceivedHeartbeats(); beats[0] != 1 || beats[1] != 2 || beats[2] != 3 {
		t.Fatalf("heartbeat sequences = %v, want 1, 2, 3", beats)
	}
	testwait.Eventually(t, func() bool {
		_, messages := recorder.snapshot()
		return slices.Contains(messages, "received management_stream_heartbeat")
	}, "the node to receive the control plane's heartbeat")
	if status := client.Status(); status.ReceivedOtherMessages != 0 {
		t.Fatalf("the control plane's heartbeats were dispatched as other messages: %d", status.ReceivedOtherMessages)
	}

	fake.StopAnswering()
	testwait.Eventually(t, func() bool {
		failures, _ := recorder.snapshot()
		return len(failures) > 0
	}, "the node to end the stream to the silent control plane")
	failures, _ := recorder.snapshot()
	for _, want := range []string{"the control plane at " + fake.Address() + " stopped answering for", "3 missed heartbeats"} {
		if !strings.Contains(failures[0], want) {
			t.Fatalf("the failure reads %q, want it to contain %q", failures[0], want)
		}
	}
}

// TestAHeartbeatConfirmsAnEventSentOnAConnectionThatStaysUp: an event the
// node sends after the handshake is marked delivered when the control
// plane's heartbeat says it holds it, on the same connection. Before the
// heartbeat carried the control plane's cursors, such an event stayed
// undelivered on the node's books until the next handshake, and on a
// connection that stayed up its age set off the undelivered-events alerts.
func TestAHeartbeatConfirmsAnEventSentOnAConnectionThatStaysUp(t *testing.T) {
	const interval = 100 * time.Millisecond
	shortenHeartbeats(t, interval)
	fake := startFake(t)
	fake.SetHeartbeatInterval(interval)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))
	ctx := context.Background()

	testwait.Eventually(t, func() bool { return len(fake.ReceivedHeartbeats()) >= 1 },
		"the stream to be established")
	event := &platformv1.NodeEvent{
		EventId:    "event-after-the-handshake",
		OccurredAt: timestamppb.Now(),
		Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{InferenceServiceReplicaEvent: &platformv1.InferenceServiceReplicaEvent{
			EventId:                   "event-after-the-handshake",
			InferenceServiceReplicaId: "replica-1",
			Kind:                      "phase-changed",
		}},
	}
	sequence, err := client.outbox.Append(ctx, event, nodeevents.PayloadKindReplicaEvent, time.Now().UTC())
	if err != nil {
		t.Fatalf("Append() error = %v, want nil", err)
	}
	testwait.Eventually(t, func() bool { return len(fake.ReceivedReplicaEvents()) == 1 },
		"the control plane to receive the event")

	// The control plane has it; the node has only sent it. Heartbeats that
	// state no cursor leave it waiting.
	heartbeats := len(fake.ReceivedHeartbeats())
	testwait.Eventually(t, func() bool { return len(fake.ReceivedHeartbeats()) >= heartbeats+3 },
		"three more heartbeat intervals to pass")
	if waiting, err := store.CountUnacknowledgedNodeEvents(ctx); err != nil || waiting != 1 {
		t.Fatalf("before the control plane's word: unacknowledged = %d (error %v), want the sent event still waiting", waiting, err)
	}

	fake.SetHeartbeatEventSequences(fakecontrolplane.EventSequences{ReplicaEvents: uint64(sequence)}) //nolint:gosec // a sequence the outbox assigned is positive
	testwait.Eventually(t, func() bool {
		waiting, err := store.CountUnacknowledgedNodeEvents(ctx)
		return err == nil && waiting == 0
	}, "the heartbeat's cursor to mark the event as delivered")
	if connections := fake.ConnectionCount(); connections != 1 {
		t.Fatalf("the node connected %d times, want the one connection that stayed up: the event must be "+
			"confirmed without a new handshake", connections)
	}
}
