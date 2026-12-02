package state

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

func openIdentityStore(t *testing.T) *Store {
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

func observationWithProviderID(provider, deviceID string) domain.ComputeDeviceObservation {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	id := deviceID
	return domain.ComputeDeviceObservation{
		ComputeDeviceID:  &id,
		Kind:             &kind,
		Vendor:           &vendor,
		Provider:         provider,
		ProviderDeviceID: &id,
	}
}

func observationWithPCI(provider, address string) domain.ComputeDeviceObservation {
	kind := domain.ComputeDeviceKindGPU
	vendor := "other-vendor"
	pciAddress := address
	return domain.ComputeDeviceObservation{
		Kind:     &kind,
		Vendor:   &vendor,
		Provider: provider,
		Pci:      &domain.PciIdentity{Address: &pciAddress},
	}
}

func TestResolveUsesTheProvidersOwnIdentityWithoutTouchingTheDatabase(t *testing.T) {
	store := openIdentityStore(t)
	ctx := context.Background()

	devices, err := store.ResolveComputeDeviceIdentities(ctx, []domain.ComputeDeviceObservation{
		observationWithProviderID("nvidia", "GPU-abc"),
	})
	if err != nil {
		t.Fatalf("ResolveComputeDeviceIdentities() error = %v, want nil", err)
	}
	if devices[0].ComputeDeviceID != "GPU-abc" {
		t.Fatalf("identity = %q, want the provider's own", devices[0].ComputeDeviceID)
	}
	// The no-write fast path: no evidence rows at all.
	var count int
	if err := store.db.QueryRowContext(
		ctx, "SELECT COUNT(*) FROM compute_device_identities",
	).Scan(&count); err != nil || count != 0 {
		t.Fatalf("evidence rows = %d (err %v), want none on the fast path", count, err)
	}
}

func TestResolveAssignsStableIdentitiesByPCIAddress(t *testing.T) {
	store := openIdentityStore(t)
	ctx := context.Background()

	first, err := store.ResolveComputeDeviceIdentities(ctx, []domain.ComputeDeviceObservation{
		observationWithPCI("some-provider", "3b:00.0"),
	})
	if err != nil {
		t.Fatalf("first ResolveComputeDeviceIdentities() error = %v, want nil", err)
	}
	// The same device reported with the domain spelled differently resolves to
	// the same identity: the normalization folds them together.
	second, err := store.ResolveComputeDeviceIdentities(ctx, []domain.ComputeDeviceObservation{
		observationWithPCI("some-provider", "0000:3B:00.0"),
	})
	if err != nil {
		t.Fatalf("second ResolveComputeDeviceIdentities() error = %v, want nil", err)
	}
	if first[0].ComputeDeviceID != second[0].ComputeDeviceID {
		t.Fatalf("identities drifted across spellings: %q then %q", first[0].ComputeDeviceID, second[0].ComputeDeviceID)
	}
	var count int
	if err := store.db.QueryRowContext(
		ctx, "SELECT COUNT(*) FROM compute_device_identities",
	).Scan(&count); err != nil || count != 1 {
		t.Fatalf("evidence rows = %d (err %v), want one for one device", count, err)
	}
}

func TestResolveRefusesIndistinguishableDevices(t *testing.T) {
	store := openIdentityStore(t)
	_, err := store.ResolveComputeDeviceIdentities(context.Background(), []domain.ComputeDeviceObservation{
		observationWithPCI("some-provider", "01:00.0"),
		observationWithPCI("some-provider", "01:00.0"),
	})
	if err == nil || !strings.Contains(err.Error(), "indistinguishable compute devices") {
		t.Fatalf("error = %v, want the indistinguishable-devices refusal", err)
	}
}

func TestResolveRefusesObservationsWithNoStableEvidence(t *testing.T) {
	store := openIdentityStore(t)
	_, err := store.ResolveComputeDeviceIdentities(context.Background(), []domain.ComputeDeviceObservation{
		{Provider: "some-provider"},
	})
	if err == nil || !strings.Contains(err.Error(), "supplied no stable identity evidence") {
		t.Fatalf("error = %v, want the no-evidence refusal naming the provider", err)
	}
}

func TestResolveFallsBackToFingerprintEvidence(t *testing.T) {
	store := openIdentityStore(t)
	ctx := context.Background()
	kind := domain.ComputeDeviceKindOther
	vendor := "a-vendor"
	model := "a-model"
	observation := domain.ComputeDeviceObservation{Kind: &kind, Vendor: &vendor, Model: &model, Provider: "some-provider"}

	first, err := store.ResolveComputeDeviceIdentities(ctx, []domain.ComputeDeviceObservation{observation})
	if err != nil {
		t.Fatalf("first ResolveComputeDeviceIdentities() error = %v, want nil", err)
	}
	second, err := store.ResolveComputeDeviceIdentities(ctx, []domain.ComputeDeviceObservation{observation})
	if err != nil {
		t.Fatalf("second ResolveComputeDeviceIdentities() error = %v, want nil", err)
	}
	if first[0].ComputeDeviceID != second[0].ComputeDeviceID {
		t.Fatalf("fingerprint identity drifted: %q then %q", first[0].ComputeDeviceID, second[0].ComputeDeviceID)
	}
}

func TestNormalizePCIAddress(t *testing.T) {
	cases := map[string]string{
		"0000:3b:00.0":         "00000000:3b:00.0",
		"3b:00.0":              "00000000:3b:00.0",
		"00000001:3B:00.0":     "00000001:3b:00.0",
		"000000000041:3b:00.0": "000000000041:3b:00.0", // malformed: kept as-is
	}
	for input, want := range cases {
		if got := normalizePCIAddress(input); got != want {
			t.Fatalf("normalizePCIAddress(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestFingerprintJSONUsesTheCanonicalSpelling(t *testing.T) {
	// The fingerprint's serialization is the canonical JSON spelling:
	// sorted keys, compact separators, nulls for missing values — the
	// spelling stored fingerprint values carry, so newly computed
	// fingerprints keep matching them.
	blob, err := marshalFingerprint(map[string]any{
		"kind":                     nil,
		"vendor":                   nil,
		"model":                    "a-model",
		"display_name":             nil,
		"parent_compute_device_id": nil,
		"partition_profile":        nil,
	})
	if err != nil {
		t.Fatalf("marshalFingerprint() error = %v, want nil", err)
	}
	want := `{"display_name":null,"kind":null,"model":"a-model","parent_compute_device_id":null,"partition_profile":null,"vendor":null}`
	if string(blob) != want {
		t.Fatalf("fingerprint = %s, want %s", blob, want)
	}
}

func TestHardwareInventoryRoundTrip(t *testing.T) {
	store := openIdentityStore(t)
	ctx := context.Background()

	blob := []byte(`{"schema_version":2,"observed_at":"2026-09-09T12:00:00Z"}`)
	if err := store.StoreHardwareInventory(ctx, 2, blob, time.Now().UTC()); err != nil {
		t.Fatalf("StoreHardwareInventory() error = %v, want nil", err)
	}
	loaded, err := store.LoadHardwareInventory(ctx)
	if err != nil {
		t.Fatalf("LoadHardwareInventory() error = %v, want nil", err)
	}
	if string(loaded) != string(blob) {
		t.Fatalf("loaded = %s, want %s", loaded, blob)
	}
	// The singleton upsert replaces rather than appends.
	if err := store.StoreHardwareInventory(ctx, 3, []byte(`{"schema_version":3}`), time.Now().UTC()); err != nil {
		t.Fatalf("second StoreHardwareInventory() error = %v, want nil", err)
	}
	loaded, err = store.LoadHardwareInventory(ctx)
	if err != nil || string(loaded) != `{"schema_version":3}` {
		t.Fatalf("loaded = %s (err %v), want the replaced blob", loaded, err)
	}
}

func TestAppendNodeEventAndQueries(t *testing.T) {
	store := openIdentityStore(t)
	ctx := context.Background()

	// Three replica events and two error reports: each stream numbers its
	// own events from 1, so one stream never shares a counter with another.
	for i, id := range []string{"e1", "e2", "e3"} {
		seq, err := store.AppendNodeEvent(ctx, id, "inference-service-replica-event",
			[]byte(`{"event_id":"`+id+`"}`), time.Now().UTC())
		if err != nil {
			t.Fatalf("AppendNodeEvent(%s) error = %v", id, err)
		}
		if seq != int64(i+1) {
			t.Fatalf("replica event sequence = %d, want %d", seq, i+1)
		}
	}
	for i, id := range []string{"r1", "r2"} {
		seq, err := store.AppendNodeEvent(ctx, id, "error-report", []byte(id), time.Now().UTC())
		if err != nil {
			t.Fatalf("AppendNodeEvent(%s) error = %v", id, err)
		}
		if seq != int64(i+1) {
			t.Fatalf("error report sequence = %d, want %d: the streams number independently", seq, i+1)
		}
	}

	count, err := store.CountUnacknowledgedNodeEvents(ctx)
	if err != nil || count != 5 {
		t.Fatalf("count = %d (err %v), want 5", count, err)
	}

	// Acknowledging one stream never touches another.
	if err := store.AcknowledgeNodeEventsUpTo(ctx, "inference-service-replica-event", 2, 10000); err != nil {
		t.Fatalf("AcknowledgeNodeEventsUpTo() error = %v", err)
	}
	count, _ = store.CountUnacknowledgedNodeEvents(ctx)
	if count != 3 {
		t.Fatalf("count after acknowledging two replica events = %d, want 3", count)
	}
	reports, err := store.ListNodeEventsAbove(ctx, "error-report", 0)
	if err != nil || len(reports) != 2 {
		t.Fatalf("the error report stream = %v (err %v), want both reports", reports, err)
	}

	// A set-aside event is neither listed nor counted, and cannot be set
	// aside twice.
	if err := store.SetAsideNodeEvent(ctx, "error-report", 1, "a ___probe___ reason"); err != nil {
		t.Fatalf("SetAsideNodeEvent() error = %v", err)
	}
	if err := store.SetAsideNodeEvent(ctx, "error-report", 1, "again"); err == nil {
		t.Fatal("setting the same event aside twice succeeded, want the refusal")
	}
	reports, _ = store.ListNodeEventsAbove(ctx, "error-report", 0)
	if len(reports) != 1 || reports[0].EventSequence != 2 {
		t.Fatalf("the error report stream after the set-aside = %v, want only report 2", reports)
	}
	statistics, err := store.NodeEventStreamStatistics(ctx)
	if err != nil {
		t.Fatalf("NodeEventStreamStatistics() error = %v", err)
	}
	byKind := map[string]NodeEventStreamStatistics{}
	for _, entry := range statistics {
		byKind[entry.PayloadKind] = entry
	}
	if len(byKind) != 3 || byKind["error-report"].SetAside != 1 || byKind["error-report"].Undelivered != 1 ||
		byKind["inference-service-replica-event"].Undelivered != 1 || byKind["software-update"].Undelivered != 0 {
		t.Fatalf("the stream statistics = %+v, want every stream with its own counts", statistics)
	}
	if byKind["error-report"].OldestUndeliveredAppendedAt.IsZero() ||
		!byKind["software-update"].OldestUndeliveredAppendedAt.IsZero() {
		t.Fatalf("the oldest undelivered moments = %+v, want one only where an event waits", statistics)
	}

	// List between a window.
	windowStart := time.Now().UTC().Add(-time.Hour)
	windowEnd := time.Now().UTC().Add(time.Hour)
	blobs, err := store.ListNodeEventsBetween(ctx, "inference-service-replica-event", windowStart, windowEnd)
	if err != nil {
		t.Fatalf("ListNodeEventsBetween() error = %v", err)
	}
	if len(blobs) != 3 {
		t.Fatalf("blobs = %d, want 3 in the window", len(blobs))
	}
}

// TestRetentionRecordsTheHighestDiscardedSequencePerStream: a trim deletes
// only acknowledged events of the stream it acknowledges, and the stream
// remembers the highest sequence it deleted -- the evidence a resume below
// it is told about -- while its high-water mark never lowers.
func TestRetentionRecordsTheHighestDiscardedSequencePerStream(t *testing.T) {
	store := openIdentityStore(t)
	ctx := context.Background()
	for _, id := range []string{"e1", "e2", "e3"} {
		if _, err := store.AppendNodeEvent(ctx, id, "inference-service-replica-event", []byte(id), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.AppendNodeEvent(ctx, "r1", "error-report", []byte("r1"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := store.AcknowledgeNodeEventsUpTo(ctx, "inference-service-replica-event", 3, 1); err != nil {
		t.Fatalf("AcknowledgeNodeEventsUpTo() error = %v", err)
	}
	discarded, err := store.HighestDiscardedNodeEventSequence(ctx, "inference-service-replica-event")
	if err != nil || discarded != 2 {
		t.Fatalf("highest discarded = %d (err %v), want 2", discarded, err)
	}
	highest, err := store.HighestAppendedNodeEventSequence(ctx, "inference-service-replica-event")
	if err != nil || highest != 3 {
		t.Fatalf("highest appended = %d (err %v), want 3 whatever retention deleted", highest, err)
	}
	if other, err := store.HighestDiscardedNodeEventSequence(ctx, "error-report"); err != nil || other != 0 {
		t.Fatalf("the error report stream's highest discarded = %d (err %v), want 0: untouched", other, err)
	}
	if _, err := store.HighestAppendedNodeEventSequence(ctx, "telemetry"); err == nil ||
		!strings.Contains(err.Error(), `no event stream for payload kind "telemetry"`) {
		t.Fatalf("an unknown stream = %v, want the refusal naming it", err)
	}
}

func TestAppendNodeEventRefusesNaiveTimestamp(t *testing.T) {
	store := openIdentityStore(t)
	// The zero time is refused (naive/missing timezone).
	_, err := store.AppendNodeEvent(context.Background(), "e", "error-report",
		[]byte("{}"), time.Time{})
	if err == nil {
		t.Fatal("a zero time was accepted, want the timezone-aware refusal")
	}
}

// TestInitializeRefusesAMalformedConfiguredIDBeforePersistingIt pins the
// defect this change fixes: a malformed configured INFERENCE_NODE_ID was
// persisted first and refused after, so the broken value sat durably in
// the identity row and every later boot failed the same parse — even with
// the setting fixed — until the database file was deleted by hand. The
// refusal now runs before the INSERT: nothing is persisted, and a retry
// with a valid id succeeds on the same database.
func TestInitializeRefusesAMalformedConfiguredIDBeforePersistingIt(t *testing.T) {
	// A store with no identity yet (openIdentityStore's helper already
	// initializes one; this test needs the first-start path).
	store := openTemporaryStore(t)
	ctx := context.Background()

	_, err := store.Initialize(ctx, "not-a-uuid", nil)
	if err == nil {
		t.Fatal("Initialize() with a malformed configured id = nil error, want the refusal naming the value")
	}
	if !strings.Contains(err.Error(), "not-a-uuid") {
		t.Fatalf("the refusal = %v, want it to name the configured value", err)
	}

	// Nothing was persisted: the identity row is absent, so the store's
	// next start with a valid id succeeds on the same database.
	var persisted string
	err = store.db.QueryRowContext(ctx,
		"SELECT inference_node_id FROM inference_node_identity WHERE singleton_key = 1").Scan(&persisted)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the identity row after the refusal = %q (err %v), want nothing persisted", persisted, err)
	}
	nodeID, err := store.Initialize(ctx, "6f9619ff-8bae-4f61-8f0d-4d69a2f4b1c2", []string{"127.0.0.1:8451"})
	if err != nil {
		t.Fatalf("Initialize() after fixing the setting = %v, want nil: the refusal must not brick the database", err)
	}
	if nodeID != "6f9619ff-8bae-4f61-8f0d-4d69a2f4b1c2" {
		t.Fatalf("the node id = %q, want the configured one", nodeID)
	}
}
