package state

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func openDurableStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}
	return store
}

func topology(revision uint64, addresses ...string) *platformv1.ControlPlaneTopology {
	endpoints := make([]*platformv1.ControlPlaneEndpoint, 0, len(addresses))
	for _, address := range addresses {
		endpoints = append(endpoints, &platformv1.ControlPlaneEndpoint{
			ControlPlaneNodeId: "11111111-1111-1111-1111-111111111111",
			Address:            address,
			ManagementPort:     8451,
			Enabled:            true,
		})
	}
	return &platformv1.ControlPlaneTopology{TopologyRevision: revision, Endpoints: endpoints}
}

func desiredState(revision uint64) *platformv1.DesiredState {
	return &platformv1.DesiredState{
		InferenceNodeId:      "00000000-0000-4000-8000-0000000000f1",
		DesiredStateRevision: revision,
	}
}

func candidateAddresses(endpoints []Endpoint) string {
	addresses := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		addresses = append(addresses, endpoint.ControlPlaneAddress)
	}
	return strings.Join(addresses, ",")
}

func connectionCandidates(t *testing.T, store *Store) ConnectionCandidates {
	t.Helper()
	candidates, err := store.ControlPlaneConnectionCandidates(context.Background())
	if err != nil {
		t.Fatalf("ControlPlaneConnectionCandidates() error = %v, want nil", err)
	}
	return candidates
}

func TestStoreControlPlaneTopologyReplacesTheAnnouncedList(t *testing.T) {
	store := openDurableStore(t)
	ctx := context.Background()
	if _, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatalf("Initialize() with bootstrap error = %v, want nil", err)
	}

	// Before any topology the bootstrap address is the announced list.
	if got := candidateAddresses(connectionCandidates(t, store).Announced); got != "127.0.0.1:8451" {
		t.Fatalf("announced before a topology = %q, want the bootstrap address", got)
	}

	updated, err := store.StoreControlPlaneTopology(ctx, topology(4, "10.0.0.5", "10.0.0.6"))
	if err != nil || !updated {
		t.Fatalf("StoreControlPlaneTopology() = %v, %v; want true, nil", updated, err)
	}
	candidates := connectionCandidates(t, store)
	if got := candidateAddresses(candidates.Announced); got != "10.0.0.5:8451,10.0.0.6:8451" {
		t.Fatalf("announced = %q, want exactly the topology's endpoints", got)
	}
	// The bootstrap address stays, but only as a recovery candidate.
	if got := candidateAddresses(candidates.Recovery); got != "127.0.0.1:8451" {
		t.Fatalf("recovery = %q, want the bootstrap address", got)
	}

	// An older or equal revision is refused and changes nothing.
	for _, older := range []uint64{3, 4} {
		updated, err := store.StoreControlPlaneTopology(ctx, topology(older, "10.0.0.9"))
		if err != nil || updated {
			t.Fatalf("StoreControlPlaneTopology(revision %d) = %v, %v; want false, nil", older, updated, err)
		}
	}
	if got := candidateAddresses(connectionCandidates(t, store).Announced); got != "10.0.0.5:8451,10.0.0.6:8451" {
		t.Fatalf("announced changed after a refused topology: %q", got)
	}

	// A newer revision replaces the announced list entirely; the previous
	// endpoints this node never connected through are forgotten.
	updated, err = store.StoreControlPlaneTopology(ctx, topology(5, "10.0.0.7"))
	if err != nil || !updated {
		t.Fatalf("StoreControlPlaneTopology(revision 5) = %v, %v; want true, nil", updated, err)
	}
	candidates = connectionCandidates(t, store)
	if got := candidateAddresses(candidates.Announced); got != "10.0.0.7:8451" {
		t.Fatalf("announced = %q, want the one new endpoint", got)
	}
	if got := candidateAddresses(candidates.Recovery); got != "127.0.0.1:8451" {
		t.Fatalf("recovery = %q, want only the bootstrap address", got)
	}
}

func TestAnAddressTheNodeConnectedThroughStaysARecoveryCandidate(t *testing.T) {
	store := openDurableStore(t)
	ctx := context.Background()
	if _, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSuccessfulConnection(ctx, "127.0.0.1:8451"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreControlPlaneTopology(ctx, topology(1, "10.0.0.5")); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSuccessfulConnection(ctx, "10.0.0.5:8451"); err != nil {
		t.Fatal(err)
	}
	// The operator changes the announced address: the old one this node
	// connected through is no longer rotated, only kept for recovery.
	if _, err := store.StoreControlPlaneTopology(ctx, topology(2, "10.0.0.6")); err != nil {
		t.Fatal(err)
	}
	candidates := connectionCandidates(t, store)
	if got := candidateAddresses(candidates.Announced); got != "10.0.0.6:8451" {
		t.Fatalf("announced = %q, want only the new announced address", got)
	}
	recovery := candidateAddresses(candidates.Recovery)
	if !strings.Contains(recovery, "10.0.0.5:8451") || !strings.Contains(recovery, "127.0.0.1:8451") {
		t.Fatalf("recovery = %q, want both addresses the node connected through", recovery)
	}
	for _, endpoint := range candidates.Recovery {
		if !endpoint.Connected {
			t.Fatalf("recovery endpoint %v was never connected through", endpoint)
		}
	}
}

func TestADisabledAnnouncedAddressIsNeverRotated(t *testing.T) {
	store := openDurableStore(t)
	ctx := context.Background()
	if _, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatal(err)
	}
	announced := topology(3, "192.168.0.245", "127.0.0.1")
	announced.Endpoints[1].Enabled = false
	if _, err := store.StoreControlPlaneTopology(ctx, announced); err != nil {
		t.Fatal(err)
	}
	if got := candidateAddresses(connectionCandidates(t, store).Announced); got != "192.168.0.245:8451" {
		t.Fatalf("announced = %q, want only the enabled announced address", got)
	}
}

func TestTheRecoveryListIsBounded(t *testing.T) {
	store := openDurableStore(t)
	ctx := context.Background()
	if _, err := store.Initialize(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	for revision := uint64(1); revision <= 8; revision++ {
		address := fmt.Sprintf("10.0.0.%d", revision)
		if _, err := store.StoreControlPlaneTopology(ctx, topology(revision, address)); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordSuccessfulConnection(ctx, address+":8451"); err != nil {
			t.Fatal(err)
		}
	}
	candidates := connectionCandidates(t, store)
	if got := candidateAddresses(candidates.Announced); got != "10.0.0.8:8451" {
		t.Fatalf("announced = %q", got)
	}
	if len(candidates.Recovery) > 5 {
		t.Fatalf("recovery = %v, want at most five addresses", candidates.Recovery)
	}
}

func TestStoreControlPlaneTopologyValidation(t *testing.T) {
	store := openDurableStore(t)
	ctx := context.Background()

	cases := map[string]*platformv1.ControlPlaneTopology{
		"no enabled endpoint": {TopologyRevision: 1, Endpoints: []*platformv1.ControlPlaneEndpoint{{
			ControlPlaneNodeId: "11111111-1111-1111-1111-111111111111",
			Address:            "10.0.0.5", ManagementPort: 8451, Enabled: false,
		}}},
		"missing node id": {TopologyRevision: 1, Endpoints: []*platformv1.ControlPlaneEndpoint{{
			Address: "10.0.0.5", ManagementPort: 8451, Enabled: true,
		}}},
		"invalid node id": {TopologyRevision: 1, Endpoints: []*platformv1.ControlPlaneEndpoint{{
			ControlPlaneNodeId: "not-a-uuid", Address: "10.0.0.5", ManagementPort: 8451, Enabled: true,
		}}},
		"missing address": {TopologyRevision: 1, Endpoints: []*platformv1.ControlPlaneEndpoint{{
			ControlPlaneNodeId: "11111111-1111-1111-1111-111111111111", ManagementPort: 8451, Enabled: true,
		}}},
		"invalid port": {TopologyRevision: 1, Endpoints: []*platformv1.ControlPlaneEndpoint{{
			ControlPlaneNodeId: "11111111-1111-1111-1111-111111111111", Address: "10.0.0.5", ManagementPort: 70000, Enabled: true,
		}}},
		"duplicate addresses": {TopologyRevision: 1, Endpoints: []*platformv1.ControlPlaneEndpoint{
			{ControlPlaneNodeId: "11111111-1111-1111-1111-111111111111", Address: "10.0.0.5", ManagementPort: 8451, Enabled: true},
			{ControlPlaneNodeId: "22222222-2222-2222-2222-222222222222", Address: "10.0.0.5", ManagementPort: 8451, Enabled: true},
		}},
	}
	for name, invalid := range cases {
		_, err := store.StoreControlPlaneTopology(ctx, invalid)
		if err == nil {
			t.Fatalf("%s: StoreControlPlaneTopology() succeeded, want a refusal", name)
		}
	}
}

func TestStoreDesiredStateRevisionRules(t *testing.T) {
	store := openDurableStore(t)
	ctx := context.Background()

	stored, err := store.StoreDesiredState(ctx, desiredState(9), false)
	if err != nil || !stored {
		t.Fatalf("first StoreDesiredState() = %v, %v; want true, nil", stored, err)
	}
	loaded, err := store.LoadDesiredState(ctx)
	if err != nil || loaded.GetDesiredStateRevision() != 9 {
		t.Fatalf("LoadDesiredState() = revision %d (err %v), want 9", loaded.GetDesiredStateRevision(), err)
	}

	// An older revision is refused.
	stored, err = store.StoreDesiredState(ctx, desiredState(8), false)
	if err != nil || stored {
		t.Fatalf("older StoreDesiredState() = %v, %v; want false, nil", stored, err)
	}

	// The same revision with the same payload is an idempotent accept.
	same, err := store.LoadDesiredState(ctx)
	if err != nil {
		t.Fatalf("LoadDesiredState() error = %v, want nil", err)
	}
	stored, err = store.StoreDesiredState(ctx, same, false)
	if err != nil || !stored {
		t.Fatalf("idempotent StoreDesiredState() = %v, %v; want true, nil", stored, err)
	}

	// The same revision with a different payload is refused by name.
	mutated := desiredState(9)
	mutated.Connections = &platformv1.ConnectionSpec{InferenceApiTunnelEnabled: true}
	_, err = store.StoreDesiredState(ctx, mutated, false)
	if err == nil || !strings.Contains(err.Error(), "differs from the already accepted payload for that revision") {
		t.Fatalf("mutated same-revision error = %v, want the fingerprint refusal", err)
	}

	// A higher revision is accepted.
	stored, err = store.StoreDesiredState(ctx, desiredState(10), false)
	if err != nil || !stored {
		t.Fatalf("newer StoreDesiredState() = %v, %v; want true, nil", stored, err)
	}

	// The first desired state of a connection is authoritative even when the
	// remembered revision is higher, so a recreated control plane is not
	// refused forever.
	stored, err = store.StoreDesiredState(ctx, desiredState(1), true)
	if err != nil || !stored {
		t.Fatalf("authoritative StoreDesiredState() = %v, %v; want true, nil", stored, err)
	}
	loaded, err = store.LoadDesiredState(ctx)
	if err != nil || loaded.GetDesiredStateRevision() != 1 {
		t.Fatalf("LoadDesiredState() = revision %d (err %v), want the authoritative 1", loaded.GetDesiredStateRevision(), err)
	}
}

func TestDesiredStateFingerprintIgnoresCreatedAt(t *testing.T) {
	first := desiredState(9)
	second := proto.Clone(desiredState(9)).(*platformv1.DesiredState)
	second.CreatedAt = timestamppb.New(time.Now())

	firstFingerprint, _, err := DesiredStateFingerprint(first)
	if err != nil {
		t.Fatalf("DesiredStateFingerprint() error = %v, want nil", err)
	}
	secondFingerprint, _, err := DesiredStateFingerprint(second)
	if err != nil {
		t.Fatalf("DesiredStateFingerprint() error = %v, want nil", err)
	}
	if firstFingerprint != secondFingerprint {
		t.Fatalf("fingerprints differ across created_at only: %q vs %q", firstFingerprint, secondFingerprint)
	}

	third := desiredState(9)
	third.Connections = &platformv1.ConnectionSpec{InferenceApiTunnelEnabled: true}
	thirdFingerprint, _, err := DesiredStateFingerprint(third)
	if err != nil {
		t.Fatalf("DesiredStateFingerprint() error = %v, want nil", err)
	}
	if thirdFingerprint == firstFingerprint {
		t.Fatal("fingerprints match across a payload change, want them to differ")
	}
}
