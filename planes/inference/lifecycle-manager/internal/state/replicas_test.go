// Tests for the inference-service-replica persistence methods in replicas.go:
// the container rows, the runtime setter, and the upsert's never-clobber rule.
package state

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mustInitializeReplicaStore opens a temporary store with the schema present.
func mustInitializeReplicaStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	return store
}

// mustUpsertReplicaRow upserts one tracked replica row, the precondition for
// every container-row and runtime write.
func mustUpsertReplicaRow(t *testing.T, store *Store, replicaID, phase string, revision int64, createdAt time.Time) {
	t.Helper()
	row := InferenceServiceReplicaRow{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
		DesiredStateRevision:      revision,
		GPUUUIDs:                  []string{"GPU-abc"},
		Phase:                     phase,
		CreatedAt:                 createdAt,
		UpdatedAt:                 createdAt,
	}
	if err := store.UpsertInferenceServiceReplica(context.Background(), row, nil); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica(%q) error = %v", replicaID, err)
	}
}

// replicaColumnText reads one column of one replica row, for asserting the
// persisted text itself rather than only its decoded form.
func replicaColumnText(t *testing.T, store *Store, column, replicaID string) string {
	t.Helper()
	var text string
	err := store.db.QueryRowContext(
		context.Background(),
		"SELECT "+column+" FROM inference_service_replicas WHERE inference_service_replica_id = ?",
		replicaID,
	).Scan(&text)
	if err != nil {
		t.Fatalf("could not read %s of inference service replica %q: %v", column, replicaID, err)
	}
	return text
}

func TestInferenceServiceReplicaContainerRoundtrip(t *testing.T) {
	store := mustInitializeReplicaStore(t)
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Microsecond)
	mustUpsertReplicaRow(t, store, "replica-1", "INFERENCE_SERVICE_REPLICA_PHASE_PENDING", 5, created)

	// Upsert three containers; two share a start order so the container name
	// breaks the tie exactly as the upsert's ORDER BY does.
	upserts := []InferenceServiceReplicaContainerRow{
		{InferenceServiceReplicaID: "replica-1", ContainerName: "proxy", ContainerID: "id-proxy", StartOrder: 0},
		{InferenceServiceReplicaID: "replica-1", ContainerName: "engine", ContainerID: "id-engine", StartOrder: 1},
		{InferenceServiceReplicaID: "replica-1", ContainerName: "audit", ContainerID: "id-audit", StartOrder: 0},
	}
	for _, row := range upserts {
		if err := store.UpsertInferenceServiceReplicaContainer(
			ctx, row.InferenceServiceReplicaID, row.ContainerName, row.ContainerID, row.StartOrder,
		); err != nil {
			t.Fatalf("UpsertInferenceServiceReplicaContainer(%q) error = %v", row.ContainerName, err)
		}
	}
	listed, err := store.ListInferenceServiceReplicaContainers(ctx, "replica-1")
	if err != nil {
		t.Fatalf("ListInferenceServiceReplicaContainers() error = %v", err)
	}
	wantOrder := []struct {
		name        string
		containerID string
		startOrder  int
	}{
		{"audit", "id-audit", 0},
		{"proxy", "id-proxy", 0},
		{"engine", "id-engine", 1},
	}
	if len(listed) != len(wantOrder) {
		t.Fatalf("listed %d containers, want %d: %+v", len(listed), len(wantOrder), listed)
	}
	for index, want := range wantOrder {
		got := listed[index]
		if got.ContainerName != want.name || got.ContainerID != want.containerID || got.StartOrder != want.startOrder {
			t.Fatalf("listed[%d] = %+v, want name %q id %q order %d", index, got, want.name, want.containerID, want.startOrder)
		}
		if got.InferenceServiceReplicaID != "replica-1" {
			t.Fatalf("listed[%d].InferenceServiceReplicaID = %q, want replica-1", index, got.InferenceServiceReplicaID)
		}
	}

	// The conflict path replaces the container id and start order of one name.
	if err := store.UpsertInferenceServiceReplicaContainer(ctx, "replica-1", "engine", "id-engine-restarted", 2); err != nil {
		t.Fatalf("re-UpsertInferenceServiceReplicaContainer(engine) error = %v", err)
	}
	listed, err = store.ListInferenceServiceReplicaContainers(ctx, "replica-1")
	if err != nil {
		t.Fatalf("ListInferenceServiceReplicaContainers() after re-upsert error = %v", err)
	}
	if len(listed) != 3 || listed[2].ContainerName != "engine" ||
		listed[2].ContainerID != "id-engine-restarted" || listed[2].StartOrder != 2 {
		t.Fatalf("engine row after re-upsert = %+v, want id id-engine-restarted order 2", listed)
	}

	// Deleting one row removes exactly that container.
	if err := store.DeleteInferenceServiceReplicaContainer(ctx, "replica-1", "audit"); err != nil {
		t.Fatalf("DeleteInferenceServiceReplicaContainer(audit) error = %v", err)
	}
	listed, err = store.ListInferenceServiceReplicaContainers(ctx, "replica-1")
	if err != nil {
		t.Fatalf("ListInferenceServiceReplicaContainers() after delete error = %v", err)
	}
	if len(listed) != 2 || listed[0].ContainerName != "proxy" || listed[1].ContainerName != "engine" {
		t.Fatalf("containers after delete = %+v, want proxy then engine", listed)
	}

	// Deleting a row that is not there is a no-op success.
	if err := store.DeleteInferenceServiceReplicaContainer(ctx, "replica-1", "audit"); err != nil {
		t.Fatalf("deleting an absent container row errored: %v", err)
	}
	if err := store.DeleteInferenceServiceReplicaContainer(ctx, "replica-never-tracked", "engine"); err != nil {
		t.Fatalf("deleting a container of an absent replica errored: %v", err)
	}

	// Deleting the replica row cascades its container rows away.
	if err := store.DeleteInferenceServiceReplica(ctx, "replica-1"); err != nil {
		t.Fatalf("DeleteInferenceServiceReplica() error = %v", err)
	}
	listed, err = store.ListInferenceServiceReplicaContainers(ctx, "replica-1")
	if err != nil {
		t.Fatalf("ListInferenceServiceReplicaContainers() after cascade error = %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("containers survived the replica cascade: %+v", listed)
	}

	// Deleting a container whose replica is already gone stays a success.
	if err := store.DeleteInferenceServiceReplicaContainer(ctx, "replica-1", "engine"); err != nil {
		t.Fatalf("deleting a container row cascaded away with its replica errored: %v", err)
	}
}

func TestUpsertInferenceServiceReplicaContainerRequiresTrackedReplica(t *testing.T) {
	store := mustInitializeReplicaStore(t)
	err := store.UpsertInferenceServiceReplicaContainer(
		context.Background(), "replica-unknown", "engine", "id-engine", 0,
	)
	if err == nil {
		t.Fatal("upserting a container for an untracked replica succeeded, want the foreign-key refusal")
	}
	if !strings.Contains(err.Error(), "replica-unknown") {
		t.Fatalf("the refusal does not name the replica: %v", err)
	}
}

func TestSetInferenceServiceReplicaRuntime(t *testing.T) {
	store := mustInitializeReplicaStore(t)
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Microsecond)
	mustUpsertReplicaRow(t, store, "replica-1", "INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING", 5, created)

	// Record the runtime: one network, one published port.
	network := "net-1"
	ports := []PortAllocation{{
		ContainerPort: 8080,
		HostPort:      19317,
		HostAddress:   "127.0.0.1",
		Protocol:      "TRANSPORT_PROTOCOL_TCP",
		Exposure:      "INGRESS_EXPOSURE_GATEWAY",
	}}
	if err := store.SetInferenceServiceReplicaRuntime(ctx, "replica-1", &network, ports); err != nil {
		t.Fatalf("SetInferenceServiceReplicaRuntime() error = %v", err)
	}
	row, err := store.GetInferenceServiceReplica(ctx, "replica-1")
	if err != nil || row == nil {
		t.Fatalf("GetInferenceServiceReplica() = %v, %v", row, err)
	}
	if row.NetworkID == nil || *row.NetworkID != "net-1" {
		t.Fatalf("network id = %v, want net-1", row.NetworkID)
	}
	if len(row.PortAllocations) != 1 || row.PortAllocations[0] != ports[0] {
		t.Fatalf("port allocations = %+v, want %+v", row.PortAllocations, ports)
	}

	// The persisted port JSON carries the frozen field names, so rows
	// written by earlier releases read back whole.
	portsJSON := replicaColumnText(t, store, "port_allocations", "replica-1")
	for _, key := range []string{
		`"container_port"`, `"host_port"`, `"host_address"`, `"protocol"`, `"exposure"`,
	} {
		if !strings.Contains(portsJSON, key) {
			t.Fatalf("port_allocations %s lacks the %s field the reader expects", portsJSON, key)
		}
	}

	// Release the runtime: no network, no ports.
	if err := store.SetInferenceServiceReplicaRuntime(ctx, "replica-1", nil, nil); err != nil {
		t.Fatalf("SetInferenceServiceReplicaRuntime(release) error = %v", err)
	}
	row, err = store.GetInferenceServiceReplica(ctx, "replica-1")
	if err != nil || row == nil {
		t.Fatalf("GetInferenceServiceReplica() after release = %v, %v", row, err)
	}
	if row.NetworkID != nil {
		t.Fatalf("network id after release = %v, want nil", row.NetworkID)
	}
	if len(row.PortAllocations) != 0 {
		t.Fatalf("port allocations after release = %+v, want none", row.PortAllocations)
	}
	// A nil port slice persists as an empty JSON array, never null.
	if text := replicaColumnText(t, store, "port_allocations", "replica-1"); text != "[]" {
		t.Fatalf("port_allocations after release = %q, want []", text)
	}

	// An update naming a replica this node does not track is reported with the
	// complete reason, not silently skipped.
	err = store.SetInferenceServiceReplicaRuntime(ctx, "replica-missing", &network, ports)
	var unknown *UnknownInferenceServiceReplicaError
	if !errors.As(err, &unknown) {
		t.Fatalf("SetInferenceServiceReplicaRuntime(unknown) error = %v, want *UnknownInferenceServiceReplicaError", err)
	}
	if unknown.InferenceServiceReplicaID != "replica-missing" {
		t.Fatalf("unknown replica error names %q, want replica-missing", unknown.InferenceServiceReplicaID)
	}
	for _, want := range []string{"replica-missing", "this inference node does not track it"} {
		if !strings.Contains(unknown.Error(), want) {
			t.Fatalf("unknown replica error message %q lacks %q", unknown.Error(), want)
		}
	}
}

func TestUpsertInferenceServiceReplicaKeepsRuntimeHandles(t *testing.T) {
	store := mustInitializeReplicaStore(t)
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Microsecond)

	// Creation ignores the port argument: the row starts with empty ports and
	// no network: '[]'/NULL.
	row := InferenceServiceReplicaRow{
		InferenceServiceReplicaID: "replica-1",
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
		DesiredStateRevision:      5,
		GPUUUIDs:                  []string{"GPU-abc"},
		Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_PENDING",
		CreatedAt:                 created,
		UpdatedAt:                 created,
	}
	creationPorts := []PortAllocation{{
		ContainerPort: 8080, HostPort: 19317, HostAddress: "127.0.0.1",
		Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_GATEWAY",
	}}
	if err := store.UpsertInferenceServiceReplica(ctx, row, creationPorts); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v", err)
	}
	fetched, err := store.GetInferenceServiceReplica(ctx, "replica-1")
	if err != nil || fetched == nil {
		t.Fatalf("GetInferenceServiceReplica() = %v, %v", fetched, err)
	}
	if len(fetched.PortAllocations) != 0 || fetched.NetworkID != nil {
		t.Fatalf(
			"creation persisted a runtime handle: ports %+v network %v, want empty ports and no network",
			fetched.PortAllocations, fetched.NetworkID,
		)
	}
	if text := replicaColumnText(t, store, "port_allocations", "replica-1"); text != "[]" {
		t.Fatalf("port_allocations at creation = %q, want []", text)
	}

	// The runtime is recorded by the setter alone.
	network := "net-1"
	runtimePorts := []PortAllocation{{
		ContainerPort: 8080, HostPort: 19317, HostAddress: "127.0.0.1",
		Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_GATEWAY",
	}}
	if err := store.SetInferenceServiceReplicaRuntime(ctx, "replica-1", &network, runtimePorts); err != nil {
		t.Fatalf("SetInferenceServiceReplicaRuntime() error = %v", err)
	}

	// A re-upsert replaces the phase and revision but keeps the runtime
	// handles and created_at.
	row.Phase = "INFERENCE_SERVICE_REPLICA_PHASE_READY"
	row.DesiredStateRevision = 6
	if err := store.UpsertInferenceServiceReplica(ctx, row, nil); err != nil {
		t.Fatalf("re-UpsertInferenceServiceReplica() error = %v", err)
	}
	fetched, err = store.GetInferenceServiceReplica(ctx, "replica-1")
	if err != nil || fetched == nil {
		t.Fatalf("GetInferenceServiceReplica() after re-upsert = %v, %v", fetched, err)
	}
	if fetched.Phase != "INFERENCE_SERVICE_REPLICA_PHASE_READY" || fetched.DesiredStateRevision != 6 {
		t.Fatalf("re-upsert did not replace the phase and revision: %+v", fetched)
	}
	if fetched.NetworkID == nil || *fetched.NetworkID != "net-1" {
		t.Fatalf("re-upsert clobbered the network id: %v, want net-1", fetched.NetworkID)
	}
	if len(fetched.PortAllocations) != 1 || fetched.PortAllocations[0] != runtimePorts[0] {
		t.Fatalf("re-upsert clobbered the port allocations: %+v, want %+v", fetched.PortAllocations, runtimePorts)
	}
	if !fetched.CreatedAt.Equal(created) {
		t.Fatalf("re-upsert replaced created_at: %v, want %v", fetched.CreatedAt, created)
	}
}

// TestTheEngineStartTicksRoundTripBesideThePID: the start identity is
// written with the pid and read back by both readers.
func TestTheEngineStartTicksRoundTripBesideThePID(t *testing.T) {
	store := mustInitializeReplicaStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := store.UpsertInferenceServiceReplica(ctx, InferenceServiceReplicaRow{
		InferenceServiceReplicaID: "___probe___replica", InferenceServiceID: "service-1", SpecFingerprint: "f",
		DesiredStateRevision: 1, Phase: "running", EnginePID: 4242, EngineStartTicks: 987654, CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatal(err)
	}
	row, err := store.GetInferenceServiceReplica(ctx, "___probe___replica")
	if err != nil || row == nil || row.EnginePID != 4242 || row.EngineStartTicks != 987654 {
		t.Fatalf("GetInferenceServiceReplica = %+v (%v)", row, err)
	}
	rows, err := store.ListInferenceServiceReplicas(ctx)
	if err != nil || len(rows) != 1 || rows[0].EngineStartTicks != 987654 {
		t.Fatalf("ListInferenceServiceReplicas = %+v (%v)", rows, err)
	}
}
