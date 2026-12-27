package state

import (
	"context"
	"database/sql"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func openTemporaryStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestInitializeCreatesIdentityAndSchema(t *testing.T) {
	store := openTemporaryStore(t)
	ctx := context.Background()

	nodeID, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451"})
	if err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}
	if nodeID == "" || len(nodeID) != 36 || !strings.Contains(nodeID, "-") {
		t.Fatalf("Initialize() = %q, want a generated UUID", nodeID)
	}

	for _, table := range []string{
		"inference_node_identity", "control_plane_endpoints",
		"accepted_control_plane_topology", "accepted_desired_state",
		"hardware_inventory", "compute_device_identities",
		"model_weight_directories", "model_images",
		"inference_service_replicas", "inference_service_replica_containers",
		"node_event_streams", "node_events", "error_reports",
	} {
		var name string
		err := store.db.QueryRowContext(
			ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name=?", table,
		).Scan(&name)
		if err != nil {
			t.Fatalf("table %s missing after Initialize(): %v", table, err)
		}
	}
	for _, index := range []string{
		"node_events_delivery_idx", "error_reports_coalescing_key_idx",
	} {
		var name string
		err := store.db.QueryRowContext(
			ctx, "SELECT name FROM sqlite_master WHERE type='index' AND name=?", index,
		).Scan(&name)
		if err != nil {
			t.Fatalf("index %s missing after Initialize(): %v", index, err)
		}
	}
}

func TestInitializePreservesIdentityAcrossRestarts(t *testing.T) {
	store := openTemporaryStore(t)
	ctx := context.Background()

	first, err := store.Initialize(ctx, "", nil)
	if err != nil {
		t.Fatalf("first Initialize() error = %v, want nil", err)
	}
	second, err := store.Initialize(ctx, "", nil)
	if err != nil {
		t.Fatalf("second Initialize() error = %v, want nil", err)
	}
	if first != second {
		t.Fatalf("identity changed across restarts: %q then %q", first, second)
	}
}

func TestInitializeUsesConfiguredIdentityAndRefusesAMismatch(t *testing.T) {
	store := openTemporaryStore(t)
	ctx := context.Background()
	const configured = "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"

	created, err := store.Initialize(ctx, configured, nil)
	if err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}
	if created != configured {
		t.Fatalf("Initialize() = %q, want the configured id %q", created, configured)
	}
	again, err := store.Initialize(ctx, configured, nil)
	if err != nil {
		t.Fatalf("Initialize() with the same configured id error = %v, want nil", err)
	}
	if again != configured {
		t.Fatalf("Initialize() = %q, want %q", again, configured)
	}

	_, err = store.Initialize(ctx, "00000000-0000-4000-8000-0000000000f1", nil)
	if err == nil || !strings.Contains(err.Error(), "Configured INFERENCE_NODE_ID does not match the identity persisted in") {
		t.Fatalf("mismatch error = %v, want the configured-identity refusal naming the database", err)
	}
	if err == nil || !strings.Contains(err.Error(), store.InferenceNodeDatabasePath()) {
		t.Fatalf("mismatch error = %v, want it to name the database path", err)
	}
}

func TestInitializeUpsertsBootstrapEndpoints(t *testing.T) {
	store := openTemporaryStore(t)
	ctx := context.Background()

	if _, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatalf("first Initialize() error = %v, want nil", err)
	}
	if _, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451", "10.0.0.5:8451"}); err != nil {
		t.Fatalf("second Initialize() error = %v, want nil", err)
	}

	candidates, err := store.ControlPlaneConnectionCandidates(ctx)
	if err != nil {
		t.Fatalf("ControlPlaneConnectionCandidates() error = %v, want nil", err)
	}
	endpoints := candidates.Announced
	if len(endpoints) != 2 {
		t.Fatalf("usable endpoints = %v, want both bootstrap addresses", endpoints)
	}
	for _, endpoint := range endpoints {
		if endpoint.Source != "bootstrap" {
			t.Fatalf("endpoint %v has source %q, want bootstrap", endpoint, endpoint.Source)
		}
		if endpoint.ControlPlaneNodeID != "" {
			t.Fatalf("bootstrap endpoint %v carries a node id, want none", endpoint)
		}
	}
	if endpoints[0].ControlPlaneAddress != "10.0.0.5:8451" || endpoints[1].ControlPlaneAddress != "127.0.0.1:8451" {
		t.Fatalf("usable endpoints are not address-ordered: %v", endpoints)
	}
}

func TestConnectionRecords(t *testing.T) {
	store := openTemporaryStore(t)
	ctx := context.Background()
	const address = "127.0.0.1:8451"

	if _, err := store.Initialize(ctx, "", []string{address}); err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}

	if err := store.RecordConnectionError(ctx, address, "dial tcp: connection refused"); err != nil {
		t.Fatalf("RecordConnectionError() error = %v, want nil", err)
	}
	var lastError string
	if err := store.db.QueryRowContext(
		ctx,
		"SELECT last_connection_error FROM control_plane_endpoints WHERE control_plane_address = ?",
		address,
	).Scan(&lastError); err != nil {
		t.Fatalf("reading the recorded error: %v", err)
	}
	if lastError != "dial tcp: connection refused" {
		t.Fatalf("last_connection_error = %q, want the recorded detail", lastError)
	}

	if err := store.RecordSuccessfulConnection(ctx, address); err != nil {
		t.Fatalf("RecordSuccessfulConnection() error = %v, want nil", err)
	}
	var lastSuccess, clearedError sql.NullString
	if err := store.db.QueryRowContext(
		ctx,
		"SELECT last_successful_connection_at, last_connection_error FROM control_plane_endpoints WHERE control_plane_address = ?",
		address,
	).Scan(&lastSuccess, &clearedError); err != nil {
		t.Fatalf("reading the success record: %v", err)
	}
	if !lastSuccess.Valid || lastSuccess.String == "" {
		t.Fatalf("last_successful_connection_at = %v, want a timestamp", lastSuccess)
	}
	if clearedError.Valid {
		t.Fatalf("last_connection_error = %q after success, want it cleared", clearedError.String)
	}
}

func TestInitializeIsANoOpOnAnInitializedSchema(t *testing.T) {
	// The fixture tests in this package cover a real release 4.4.0
	// database; this test covers the cheaper property that a second
	// Initialize on an already-initialized database changes nothing.
	store := openTemporaryStore(t)
	ctx := context.Background()
	first, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451"})
	if err != nil {
		t.Fatalf("first Initialize() error = %v, want nil", err)
	}
	second, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451"})
	if err != nil {
		t.Fatalf("second Initialize() error = %v, want nil", err)
	}
	if first != second {
		t.Fatalf("identity drifted on re-initialize: %q then %q", first, second)
	}
}

func TestInferenceServiceReplicaPersistence(t *testing.T) {
	store := openTemporaryStore(t)
	ctx := context.Background()
	if _, err := store.Initialize(ctx, "", nil); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	// Upsert one replica.
	now := time.Now().UTC()
	row := InferenceServiceReplicaRow{
		InferenceServiceReplicaID: "replica-1",
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "abc123",
		DesiredStateRevision:      5,
		GPUUUIDs:                  []string{"GPU-abc"},
		Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING",
		CreatedAt:                 now,
		UpdatedAt:                 now,
	}
	ports := []PortAllocation{{ContainerPort: 8080, HostPort: 19317, HostAddress: "127.0.0.1", Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_GATEWAY"}}
	if err := store.UpsertInferenceServiceReplica(ctx, row, ports); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v", err)
	}

	// Read it back.
	fetched, err := store.GetInferenceServiceReplica(ctx, "replica-1")
	if err != nil || fetched == nil {
		t.Fatalf("GetInferenceServiceReplica() = %v, %v", fetched, err)
	}
	if fetched.SpecFingerprint != "abc123" || fetched.Phase != "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING" {
		t.Fatalf("fetched = %+v", fetched)
	}
	if len(fetched.GPUUUIDs) != 1 || fetched.GPUUUIDs[0] != "GPU-abc" {
		t.Fatalf("gpus = %v", fetched.GPUUUIDs)
	}

	// List.
	rows, err := store.ListInferenceServiceReplicas(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListInferenceServiceReplicas() = %d rows, %v", len(rows), err)
	}

	// Update the phase.
	if err := store.UpdateInferenceServiceReplicaPhase(ctx, "replica-1", "INFERENCE_SERVICE_REPLICA_PHASE_READY"); err != nil {
		t.Fatalf("UpdateInferenceServiceReplicaPhase() error = %v", err)
	}
	fetched, _ = store.GetInferenceServiceReplica(ctx, "replica-1")
	if fetched.Phase != "INFERENCE_SERVICE_REPLICA_PHASE_READY" {
		t.Fatalf("phase = %q", fetched.Phase)
	}

	// Upsert again (the update path).
	row.Phase = "INFERENCE_SERVICE_REPLICA_PHASE_FAILED"
	row.DesiredStateRevision = 6
	if err := store.UpsertInferenceServiceReplica(ctx, row, ports); err != nil {
		t.Fatalf("second UpsertInferenceServiceReplica() error = %v", err)
	}
	fetched, _ = store.GetInferenceServiceReplica(ctx, "replica-1")
	if fetched.Phase != "INFERENCE_SERVICE_REPLICA_PHASE_FAILED" || fetched.DesiredStateRevision != 6 {
		t.Fatalf("fetched after upsert = %+v", fetched)
	}

	// Delete.
	if err := store.DeleteInferenceServiceReplica(ctx, "replica-1"); err != nil {
		t.Fatalf("DeleteInferenceServiceReplica() error = %v", err)
	}
	fetched, _ = store.GetInferenceServiceReplica(ctx, "replica-1")
	if fetched != nil {
		t.Fatal("the replica was not deleted")
	}
}

// TestEveryReplicaAndModelImageAccessSerializesThroughTheStoresMutex pins
// the defect this change fixes: the replicas and model-images methods once
// bypassed the store's documented single-writer mutex, so one of their
// writes could execute inside another writer's open transaction (identity
// resolution's BEGIN IMMEDIATE leaves the one pooled connection with a
// transaction open between its statements) and be rolled back after its
// caller had already seen success. Every one of them now blocks while the
// mutex is held and completes once it is released.
func TestEveryReplicaAndModelImageAccessSerializesThroughTheStoresMutex(t *testing.T) {
	store := openTemporaryStore(t)
	ctx := context.Background()
	calls := map[string]func() error{
		"UpsertInferenceServiceReplica": func() error {
			return store.UpsertInferenceServiceReplica(ctx, InferenceServiceReplicaRow{}, nil)
		},
		"SetInferenceServiceReplicaRuntime": func() error {
			return store.SetInferenceServiceReplicaRuntime(ctx, "replica-1", nil, nil)
		},
		"UpdateInferenceServiceReplicaPhase": func() error {
			return store.UpdateInferenceServiceReplicaPhase(ctx, "replica-1", "READY")
		},
		"ListInferenceServiceReplicas": func() error {
			_, err := store.ListInferenceServiceReplicas(ctx)
			return err
		},
		"GetInferenceServiceReplica": func() error {
			_, err := store.GetInferenceServiceReplica(ctx, "replica-1")
			return err
		},
		"DeleteInferenceServiceReplica": func() error {
			return store.DeleteInferenceServiceReplica(ctx, "replica-1")
		},
		"UpsertInferenceServiceReplicaContainer": func() error {
			return store.UpsertInferenceServiceReplicaContainer(ctx, "replica-1", "engine", "abc", 0)
		},
		"DeleteInferenceServiceReplicaContainer": func() error {
			return store.DeleteInferenceServiceReplicaContainer(ctx, "replica-1", "engine")
		},
		"ListTrackedInferenceServiceContainerIDs": func() error {
			_, err := store.ListTrackedInferenceServiceContainerIDs(ctx)
			return err
		},
		"ListInferenceServiceReplicaContainers": func() error {
			_, err := store.ListInferenceServiceReplicaContainers(ctx, "replica-1")
			return err
		},
		"UpsertModelImage": func() error {
			return store.UpsertModelImage(ctx, ModelImageRow{})
		},
		"ListModelImages": func() error {
			_, err := store.ListModelImages(ctx)
			return err
		},
		"DeleteModelImage": func() error {
			return store.DeleteModelImage(ctx, "image-1")
		},
	}
	names := make([]string, 0, len(calls))
	for name := range calls {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		store.mu.Lock()
		done := make(chan error, 1)
		go func() {
			// The call's own error is irrelevant here: the assertion is
			// about when it runs, never whether the zero-argument probe
			// succeeds.
			done <- func() (err error) {
				defer func() { _ = recover() }()
				return calls[name]()
			}()
		}()
		select {
		case <-done:
			store.mu.Unlock()
			t.Fatalf("%s returned while the store's mutex was held; it bypasses the single-writer lock", name)
		case <-time.After(100 * time.Millisecond):
			// Still blocked: it serializes through the mutex.
		}
		store.mu.Unlock()
		select {
		case <-done:
			// Completed once the lock was released.
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not complete after the mutex was released", name)
		}
	}
}

// TestReplaceControlPlaneAddressesForgetsThePreviousControlPlane: after a
// join to another control plane, the old announced endpoints and their
// topology are gone, and only the new address is dialled.
func TestReplaceControlPlaneAddressesForgetsThePreviousControlPlane(t *testing.T) {
	store := openTemporaryStore(t)
	ctx := context.Background()
	if _, err := store.Initialize(ctx, "", []string{"old.example.com:8451"}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSuccessfulConnection(ctx, "old.example.com:8451"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceControlPlaneAddresses(ctx, []string{"new.example.com:8451"}, false); err != nil {
		t.Fatal(err)
	}
	candidates, err := store.ControlPlaneConnectionCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates.Announced) != 1 || candidates.Announced[0].ControlPlaneAddress != "new.example.com:8451" || len(candidates.Recovery) != 0 {
		t.Fatalf("candidates = %+v, want only the new address", candidates)
	}
}
