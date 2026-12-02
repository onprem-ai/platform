// The inference-service-replica persistence: the rows the reconciler tracks
// in the inference-node database.

package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// InferenceServiceReplicaRow is one row of inference_service_replicas.
type InferenceServiceReplicaRow struct {
	InferenceServiceReplicaID string
	InferenceServiceID        string
	SpecFingerprint           string
	DesiredStateRevision      int64
	GPUUUIDs                  []string
	// PortAllocations and NetworkID are the replica's runtime handle, written
	// by SetInferenceServiceReplicaRuntime (never by the upsert) and filled by
	// the row readers. NetworkID is nil while the runtime is released.
	PortAllocations []PortAllocation
	NetworkID       *string
	Phase           string
	// The engine process id for direct-process replicas (orphan adoption).
	EnginePID int
	// EngineStartTicks is the engine process's start identity (Linux
	// /proc/<pid>/stat starttime) read when EnginePID was recorded; 0 when
	// unknown. Written together with EnginePID.
	EngineStartTicks int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// PortAllocation is one allocated port. The JSON tags carry the persisted
// field names of the port-allocations column, frozen so a value written by
// an earlier release reads back unchanged.
type PortAllocation struct {
	ContainerPort int    `json:"container_port"`
	HostPort      int    `json:"host_port"`
	HostAddress   string `json:"host_address"`
	Protocol      string `json:"protocol"`
	Exposure      string `json:"exposure"`
}

// UnknownInferenceServiceReplicaError reports that an update named an
// inference service replica this node does not track. It is returned instead
// of a silent no-op so a reconciler defect surfaces where it happens rather
// than as a replica that never changes phase. A caller racing a concurrent
// removal tolerates it with errors.As: the teardown of a leaving replica logs
// it and carries on.
type UnknownInferenceServiceReplicaError struct {
	// InferenceServiceReplicaID is the replica the update named.
	InferenceServiceReplicaID string
	// Message is the complete operator-facing reason.
	Message string
}

// Error implements error with the complete reason.
func (e *UnknownInferenceServiceReplicaError) Error() string { return e.Message }

// UpsertInferenceServiceReplica inserts or updates one replica row: a new row
// is created with empty port allocations and no network, and a re-upsert
// replaces the spec identity, revision, GPUs, phase, and engine pid while
// keeping the runtime handles — network_id, port_allocations, and created_at
// — untouched. The runtime is written separately by
// SetInferenceServiceReplicaRuntime; the portAllocations parameter is kept so
// existing callers compile and is deliberately ignored (bound to _) — passing
// ports here never persists them.
func (s *Store) UpsertInferenceServiceReplica(ctx context.Context, row InferenceServiceReplicaRow, _ []PortAllocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	// A nil GPU list persists as an empty JSON array, never null — the
	// same never-null discipline this file's port normalization carries
	// (a nil slice once marshaled to the TEXT 'null' in a NOT NULL column).
	gpuUUIDs := row.GPUUUIDs
	if gpuUUIDs == nil {
		gpuUUIDs = []string{}
	}
	gpuJSON, err := json.Marshal(gpuUUIDs)
	if err != nil {
		return fmt.Errorf("could not marshal the GPU UUIDs: %w", err)
	}
	createdAt, err := utcISOFormat(row.CreatedAt, "created_at")
	if err != nil {
		return err
	}
	updatedAt, err := utcISOFormat(row.UpdatedAt, "updated_at")
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO inference_service_replicas (
			inference_service_replica_id, inference_service_id, spec_fingerprint,
			desired_state_revision, gpu_uuids, port_allocations, network_id,
			phase, engine_pid, engine_start_ticks, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, '[]', NULL, ?, ?, ?, ?, ?)
		ON CONFLICT(inference_service_replica_id) DO UPDATE SET
			inference_service_id = excluded.inference_service_id,
			spec_fingerprint = excluded.spec_fingerprint,
			desired_state_revision = excluded.desired_state_revision,
			gpu_uuids = excluded.gpu_uuids,
			phase = excluded.phase,
			engine_pid = excluded.engine_pid,
			engine_start_ticks = excluded.engine_start_ticks,
			updated_at = excluded.updated_at
	`, row.InferenceServiceReplicaID, row.InferenceServiceID, row.SpecFingerprint,
		row.DesiredStateRevision, string(gpuJSON),
		row.Phase, row.EnginePID, row.EngineStartTicks, createdAt, updatedAt)
	if err != nil {
		return fmt.Errorf("could not upsert the inference service replica %q: %w", row.InferenceServiceReplicaID, err)
	}
	return nil
}

// SetInferenceServiceReplicaRuntime records one replica's runtime handle: the
// Docker network id (nil once the runtime is released) and the port
// allocations, replacing whatever the row held. An update naming a replica
// this node does not track returns *UnknownInferenceServiceReplicaError
// instead of a silent no-op.
func (s *Store) SetInferenceServiceReplicaRuntime(ctx context.Context, replicaID string, networkID *string, portAllocations []PortAllocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	// A nil port slice persists as an empty JSON array, never null: the column
	// is read back as a list by both implementations.
	if portAllocations == nil {
		portAllocations = []PortAllocation{}
	}
	portsJSON, err := json.Marshal(portAllocations)
	if err != nil {
		return fmt.Errorf("could not marshal the port allocations of inference service replica %q: %w", replicaID, err)
	}
	updatedAt, err := utcISOFormat(time.Now().UTC(), "updated_at")
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE inference_service_replicas
		SET network_id = ?, port_allocations = ?, updated_at = ?
		WHERE inference_service_replica_id = ?
	`, networkID, string(portsJSON), updatedAt, replicaID)
	if err != nil {
		return fmt.Errorf("could not set the runtime of inference service replica %q: %w", replicaID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not count the runtime update of inference service replica %q: %w", replicaID, err)
	}
	if affected == 0 {
		return &UnknownInferenceServiceReplicaError{
			InferenceServiceReplicaID: replicaID,
			Message: fmt.Sprintf(
				"Cannot record the runtime of inference service replica %q: "+
					"this inference node does not track it. "+
					"Upsert the replica before recording its network and port allocations.",
				replicaID,
			),
		}
	}
	return nil
}

// UpdateInferenceServiceReplicaPhase updates one replica's phase.
func (s *Store) UpdateInferenceServiceReplicaPhase(ctx context.Context, replicaID, phase string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	updatedAt, err := utcISOFormat(time.Now().UTC(), "updated_at")
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE inference_service_replicas
		SET phase = ?, updated_at = ?
		WHERE inference_service_replica_id = ?
	`, phase, updatedAt, replicaID)
	if err != nil {
		return fmt.Errorf("could not update the replica phase: %w", err)
	}
	return nil
}

// ListInferenceServiceReplicas returns every tracked replica, including each
// row's runtime handle (network id and port allocations).
func (s *Store) ListInferenceServiceReplicas(ctx context.Context) ([]InferenceServiceReplicaRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	rows, err := s.db.QueryContext(ctx, `
		SELECT inference_service_replica_id, inference_service_id, spec_fingerprint,
		       desired_state_revision, gpu_uuids, port_allocations, network_id,
		       phase, engine_pid, engine_start_ticks, created_at, updated_at
		FROM inference_service_replicas
		ORDER BY inference_service_replica_id
	`)
	if err != nil {
		return nil, fmt.Errorf("could not list the inference service replicas: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var result []InferenceServiceReplicaRow
	for rows.Next() {
		var row InferenceServiceReplicaRow
		var gpuJSON, portsJSON string
		var networkID sql.NullString
		var createdAt, updatedAt string
		if err := rows.Scan(&row.InferenceServiceReplicaID, &row.InferenceServiceID,
			&row.SpecFingerprint, &row.DesiredStateRevision, &gpuJSON, &portsJSON,
			&networkID, &row.Phase, &row.EnginePID, &row.EngineStartTicks, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("could not scan a replica row: %w", err)
		}
		if err := decodeInferenceServiceReplicaColumns(&row, gpuJSON, portsJSON, networkID, createdAt, updatedAt); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not finish listing the inference service replicas: %w", err)
	}
	return result, nil
}

// GetInferenceServiceReplica returns one replica row, or nil when this node
// does not track the replica.
func (s *Store) GetInferenceServiceReplica(ctx context.Context, replicaID string) (*InferenceServiceReplicaRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	var row InferenceServiceReplicaRow
	var gpuJSON, portsJSON string
	var networkID sql.NullString
	var createdAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT inference_service_replica_id, inference_service_id, spec_fingerprint,
		       desired_state_revision, gpu_uuids, port_allocations, network_id,
		       phase, engine_pid, engine_start_ticks, created_at, updated_at
		FROM inference_service_replicas
		WHERE inference_service_replica_id = ?
	`, replicaID).Scan(&row.InferenceServiceReplicaID, &row.InferenceServiceID,
		&row.SpecFingerprint, &row.DesiredStateRevision, &gpuJSON, &portsJSON,
		&networkID, &row.Phase, &row.EnginePID, &row.EngineStartTicks, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not get the replica %q: %w", replicaID, err)
	}
	if err := decodeInferenceServiceReplicaColumns(&row, gpuJSON, portsJSON, networkID, createdAt, updatedAt); err != nil {
		return nil, err
	}
	return &row, nil
}

// decodeInferenceServiceReplicaColumns decodes the JSON and timestamp text
// columns the row readers share into row.
func decodeInferenceServiceReplicaColumns(row *InferenceServiceReplicaRow, gpuJSON, portsJSON string, networkID sql.NullString, createdAt, updatedAt string) error {
	if err := json.Unmarshal([]byte(gpuJSON), &row.GPUUUIDs); err != nil {
		return fmt.Errorf("could not unmarshal the GPU UUIDs of inference service replica %q: %w", row.InferenceServiceReplicaID, err)
	}
	if err := json.Unmarshal([]byte(portsJSON), &row.PortAllocations); err != nil {
		return fmt.Errorf("could not unmarshal the port allocations of inference service replica %q: %w", row.InferenceServiceReplicaID, err)
	}
	if networkID.Valid {
		network := networkID.String
		row.NetworkID = &network
	}
	var err error
	if row.CreatedAt, err = time.Parse("2006-01-02T15:04:05.999999999-07:00", createdAt); err != nil {
		return fmt.Errorf("could not parse created_at %q of inference service replica %q: %w", createdAt, row.InferenceServiceReplicaID, err)
	}
	if row.UpdatedAt, err = time.Parse("2006-01-02T15:04:05.999999999-07:00", updatedAt); err != nil {
		return fmt.Errorf("could not parse updated_at %q of inference service replica %q: %w", updatedAt, row.InferenceServiceReplicaID, err)
	}
	return nil
}

// DeleteInferenceServiceReplica removes one replica row (and its containers, via CASCADE).
func (s *Store) DeleteInferenceServiceReplica(ctx context.Context, replicaID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	_, err := s.db.ExecContext(ctx, `
		DELETE FROM inference_service_replicas
		WHERE inference_service_replica_id = ?
	`, replicaID)
	if err != nil {
		return fmt.Errorf("could not delete the replica %q: %w", replicaID, err)
	}
	return nil
}

// InferenceServiceReplicaContainerRow is one row of
// inference_service_replica_containers: a container this node started for one
// replica. StartOrder is the container's position in the depends_on
// topological order, persisted so recovery after a lifecycle-manager restart
// starts and stops the containers in the same order the first start used.
type InferenceServiceReplicaContainerRow struct {
	InferenceServiceReplicaID string
	ContainerName             string
	ContainerID               string
	StartOrder                int
}

// UpsertInferenceServiceReplicaContainer inserts or updates one container row
// of a replica this node tracks: the container id and start order are
// replaced. The runtime persistence path records every container of a
// freshly started runtime through it.
func (s *Store) UpsertInferenceServiceReplicaContainer(ctx context.Context, replicaID, containerName, containerID string, startOrder int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO inference_service_replica_containers (
			inference_service_replica_id, container_name, container_id, start_order
		) VALUES (?, ?, ?, ?)
		ON CONFLICT(inference_service_replica_id, container_name) DO UPDATE SET
			container_id = excluded.container_id,
			start_order = excluded.start_order
	`, replicaID, containerName, containerID, startOrder)
	if err != nil {
		return fmt.Errorf(
			"could not upsert the container %q of inference service replica %q: %w",
			containerName, replicaID, err,
		)
	}
	return nil
}

// DeleteInferenceServiceReplicaContainer removes one container row. Deleting a
// row that is already gone — the replica was removed and the schema's ON
// DELETE CASCADE took its container rows with it, or the row never existed —
// is a no-op success: the teardown of a leaving replica must not fail because
// a concurrent removal already deleted it.
func (s *Store) DeleteInferenceServiceReplicaContainer(ctx context.Context, replicaID, containerName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	_, err := s.db.ExecContext(ctx, `
		DELETE FROM inference_service_replica_containers
		WHERE inference_service_replica_id = ? AND container_name = ?
	`, replicaID, containerName)
	if err != nil {
		return fmt.Errorf(
			"could not delete the container %q of inference service replica %q: %w",
			containerName, replicaID, err,
		)
	}
	return nil
}

// ListTrackedInferenceServiceContainerIDs returns every container id this
// node's local state believes exists, across all replicas. Process
// attribution asks local state exactly one question — is this container ours
// — and answering it one replica at a time would read every row anyway to do
// it. Nothing else needs the whole set.
func (s *Store) ListTrackedInferenceServiceContainerIDs(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT container_id FROM inference_service_replica_containers
		WHERE container_id <> ''
	`)
	if err != nil {
		return nil, fmt.Errorf(
			"could not list the tracked inference service container ids: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var result []string
	for rows.Next() {
		var containerID string
		if err := rows.Scan(&containerID); err != nil {
			return nil, fmt.Errorf(
				"could not scan a tracked inference service container id: %w", err)
		}
		result = append(result, containerID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"could not finish listing the tracked inference service container ids: %w", err)
	}
	return result, nil
}

// ListInferenceServiceReplicaContainers returns one replica's container rows
// ordered by start order, the container name breaking ties — the order
// restart adoption restarts and stops the containers in.
func (s *Store) ListInferenceServiceReplicaContainers(ctx context.Context, replicaID string) ([]InferenceServiceReplicaContainerRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	rows, err := s.db.QueryContext(ctx, `
		SELECT inference_service_replica_id, container_name, container_id, start_order
		FROM inference_service_replica_containers
		WHERE inference_service_replica_id = ?
		ORDER BY start_order, container_name
	`, replicaID)
	if err != nil {
		return nil, fmt.Errorf(
			"could not list the containers of inference service replica %q: %w",
			replicaID, err,
		)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var result []InferenceServiceReplicaContainerRow
	for rows.Next() {
		var row InferenceServiceReplicaContainerRow
		if err := rows.Scan(&row.InferenceServiceReplicaID, &row.ContainerName,
			&row.ContainerID, &row.StartOrder); err != nil {
			return nil, fmt.Errorf(
				"could not scan a container row of inference service replica %q: %w",
				replicaID, err,
			)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"could not finish listing the containers of inference service replica %q: %w",
			replicaID, err,
		)
	}
	return result, nil
}
