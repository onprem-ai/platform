package managementstream

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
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
