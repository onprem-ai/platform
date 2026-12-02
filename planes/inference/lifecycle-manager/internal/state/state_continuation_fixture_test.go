package state_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// continuationDeliverAboveCursor runs one delivery connection over the outbox and
// returns the events it sent above the cursor once the expected count has
// arrived; the connection is then cancelled (DeliverEvents is the
// production delivery surface; it never ends on its own).
func continuationDeliverAboveCursor(t *testing.T, outbox *nodeevents.Outbox, cursor uint64, expected int) []*platformv1.NodeEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	sent := make([]*platformv1.NodeEvent, 0, expected)
	done := make(chan struct{})
	delivered := make(chan struct{})
	go func() {
		defer close(done)
		outbox.DeliverEvents(ctx, nodeevents.Cursors{ReplicaEvents: cursor}, func(_ context.Context, event *platformv1.NodeEvent) error {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, event)
			if len(sent) == expected {
				close(delivered)
			}
			return nil
		}, nodeevents.DeliveryHooks{RetryDelay: 10 * time.Millisecond})
	}()
	select {
	case <-delivered:
	case <-time.After(30 * time.Second):
		cancel()
		<-done
		t.Fatalf("the delivery connection sent %d events, want %d", len(sent), expected)
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	return sent
}

// ContinuationFixtureInferenceNodeID is the identity release 4.4.0 of the
// lifecycle manager created in
// tests/fixtures/state-continuation-fixture.sql — the field-upgrade
// guarantee the fixture pins. Keep this constant in sync with the
// fixture's identity row.
const ContinuationFixtureInferenceNodeID = "00000000-0000-4000-8000-0000000000f2"

const (
	continuationFixtureTopologyRevision     = 4
	continuationFixtureDesiredRevision      = 9
	continuationFixtureModelWeightsCacheKey = "onprem-ai--fixture--variant"
	continuationFixtureDiscoveredAddress    = "10.0.0.5:8451"
)

func continuationFixtureDump(t *testing.T) string {
	t.Helper()
	return fixtureDumpAtPath(t, "state-continuation-fixture.sql")
}

func TestContinuesReleaseBaselineWrittenState(t *testing.T) {
	dump := continuationFixtureDump(t)
	if !strings.Contains(dump, ContinuationFixtureInferenceNodeID) {
		t.Fatalf("the fixture no longer contains the fixture identity; restore the committed fixture from git history")
	}
	databasePath := materializeDump(t, dump)

	store, err := state.Open(databasePath)
	if err != nil {
		t.Fatalf("Open() on the release 4.4.0 database: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	identity, err := store.Initialize(ctx, ContinuationFixtureInferenceNodeID, nil)
	if err != nil || identity != ContinuationFixtureInferenceNodeID {
		t.Fatalf("Initialize() = %q, %v; want the release 4.4.0 identity preserved", identity, err)
	}

	// The release 4.4.0 topology is usable, and the revision rules hold.
	candidates, err := store.ControlPlaneConnectionCandidates(ctx)
	if err != nil {
		t.Fatalf("ControlPlaneConnectionCandidates(): %v", err)
	}
	// The accepted topology's endpoint is announced; the bootstrap address
	// the node never connected through is a recovery candidate only.
	if len(candidates.Announced) != 1 || candidates.Announced[0].ControlPlaneAddress != continuationFixtureDiscoveredAddress {
		t.Fatalf("announced = %v, want the release 4.4.0 discovered endpoint", candidates.Announced)
	}
	if len(candidates.Recovery) != 1 || candidates.Recovery[0].ControlPlaneAddress != "127.0.0.1:8451" {
		t.Fatalf("recovery = %v, want the bootstrap address", candidates.Recovery)
	}
	older, err := store.StoreControlPlaneTopology(ctx, &platformv1.ControlPlaneTopology{
		TopologyRevision: continuationFixtureTopologyRevision - 1,
		Endpoints:        []*platformv1.ControlPlaneEndpoint{validEndpoint("10.0.0.99")},
	})
	if err != nil || older {
		t.Fatalf("older topology = %v, %v; want refused", older, err)
	}

	// The release 4.4.0 desired state loads, keeps its payload, and its
	// fingerprint agrees with the one this node computes for the same message.
	desiredState, err := store.LoadDesiredState(ctx)
	if err != nil {
		t.Fatalf("LoadDesiredState(): %v", err)
	}
	if desiredState.GetDesiredStateRevision() != continuationFixtureDesiredRevision {
		t.Fatalf("desired state revision = %d, want %d", desiredState.GetDesiredStateRevision(), continuationFixtureDesiredRevision)
	}
	if len(desiredState.GetModelWeights()) != 1 ||
		desiredState.GetModelWeights()[0].GetModelWeightsCacheKey() != continuationFixtureModelWeightsCacheKey {
		t.Fatalf("model weights = %v, want the fixture's %s", desiredState.GetModelWeights(), continuationFixtureModelWeightsCacheKey)
	}
	nodeFingerprint, _, err := state.DesiredStateFingerprint(desiredState)
	if err != nil {
		t.Fatalf("DesiredStateFingerprint(): %v", err)
	}
	if !strings.Contains(dump, nodeFingerprint) {
		t.Fatalf(
			"the fingerprint %s computed for the loaded desired state does not appear in the fixture; "+
				"the fingerprint recorded in the fixture and the computed one disagree",
			nodeFingerprint,
		)
	}
	stored, err := store.StoreDesiredState(ctx, desiredState, false)
	if err != nil || !stored {
		t.Fatalf("idempotent StoreDesiredState() = %v, %v; want true, nil (fingerprints agree)", stored, err)
	}

	// The release 4.4.0 outbox events deliver above a cursor, with
	// sequences stamped, without losing or duplicating any.
	outbox := nodeevents.New(store, ContinuationFixtureInferenceNodeID, nil)
	replay := continuationDeliverAboveCursor(t, outbox, 0, 3)
	if len(replay) != 3 {
		t.Fatalf("replay = %d events, want the three the fixture appended", len(replay))
	}
	for index, event := range replay {
		replicaEvent := event.GetInferenceServiceReplicaEvent()
		if replicaEvent == nil {
			t.Fatalf("replay event %d is not a replica event", index)
		}
		if replicaEvent.GetEventSequence() != uint64(index+1) {
			t.Fatalf("replay event %d has sequence %d, want %d", index, replicaEvent.GetEventSequence(), index+1)
		}
		if replicaEvent.GetEventId() != "phase2-fixture-event-1" && replicaEvent.GetDesiredStateRevision() != continuationFixtureDesiredRevision {
			t.Fatalf("replay event %d lost its payload: %+v", index, replicaEvent)
		}
	}
	resumed := continuationDeliverAboveCursor(t, outbox, 2, 1)
	if len(resumed) != 1 || resumed[0].GetInferenceServiceReplicaEvent().GetEventId() != "phase2-fixture-event-3" {
		t.Fatalf("replay above cursor 2 = %v, want only the third event", resumed)
	}
	highest, err := store.HighestAppendedNodeEventSequence(ctx, nodeevents.PayloadKindReplicaEvent)
	if err != nil || highest != 3 {
		t.Fatalf("highest appended = %d (err %v), want 3", highest, err)
	}
}

func validEndpoint(address string) *platformv1.ControlPlaneEndpoint {
	return &platformv1.ControlPlaneEndpoint{
		ControlPlaneNodeId: "11111111-1111-1111-1111-111111111111",
		Address:            address,
		ManagementPort:     8451,
		Enabled:            true,
	}
}
