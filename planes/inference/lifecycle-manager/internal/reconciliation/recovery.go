// What a restarted lifecycle manager finds already running in the Docker
// daemon, and what it does with it. The adoption sweep runs in Initialize, before the
// first connection to the control plane: it lists the containers and
// networks carrying this inference node's ownership label and compares them
// with the inference_service_replicas table. A replica whose row is READY,
// whose containers all carry its spec fingerprint and are all running, is
// adopted and registered exactly as the diff would register one this
// process started itself, so it keeps serving without a second transition.
// Everything else carrying this node's label is an orphan — a container of
// a replica this node no longer tracks, one left by a spec that has
// changed, one whose row was already STOPPING/STOPPED when the previous
// lifecycle manager exited, and one whose row was left mid-transition
// because that transition was interrupted — and is stopped and removed
// together with its network and its row. A row with no container and no
// network left has nothing to stop and is deleted too. The next reconcile
// therefore starts from a clean daemon and a clean table and re-creates
// whatever the desired state still wants.
//

package reconciliation

import (
	"cmp"
	"context"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"slices"
	"sort"
)

// A row already on its way out when the previous lifecycle manager exited is
// re-driven, never adopted: the replica was leaving regardless of what its
// containers look like now.
var alreadyStoppingPhases = map[string]bool{
	phaseStopping: true,
	phaseStopped:  true,
}

// adoptOwnedRuntime sweeps everything this inference node owns in the Docker
// daemon: the adopted runtimes keyed by replica id, the orphans and the
// leftover rows stopped, removed, and deleted along the way. The stop grace
// period is the node's own stop timeout.
func (r *ReplicaReconciler) adoptOwnedRuntime(
	ctx context.Context,
	executor ContainerRuntimeExecutor,
	store ReplicaStateStore,
) (map[string]*ContainerRuntime, error) {
	// The Docker listings and the row listings are I/O and run outside the
	// reconciler mutex: no goroutine may hold r.mu across a blocking call.
	ownedContainers, err := executor.ListOwnedContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list the containers this inference node owns for adoption: %w", err)
	}
	ownedNetworks, err := executor.ListOwnedNetworks(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list the networks this inference node owns for adoption: %w", err)
	}
	rows, err := store.ListInferenceServiceReplicas(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list the persisted replicas for adoption: %w", err)
	}
	rowsByReplicaID := map[string]state.InferenceServiceReplicaRow{}
	for _, row := range rows {
		rowsByReplicaID[row.InferenceServiceReplicaID] = row
	}
	// An unlabeled entry is bucketed under the empty replica id.
	containersByReplicaID := map[string][]containers.OwnedContainer{}
	for _, entry := range ownedContainers {
		replicaID := entry.InferenceServiceReplicaID
		containersByReplicaID[replicaID] = append(containersByReplicaID[replicaID], entry)
	}
	networksByReplicaID := map[string][]containers.OwnedNetwork{}
	for _, entry := range ownedNetworks {
		replicaID := entry.InferenceServiceReplicaID
		networksByReplicaID[replicaID] = append(networksByReplicaID[replicaID], entry)
	}

	runtimes := map[string]*ContainerRuntime{}
	materialized := map[string]bool{}
	for replicaID := range containersByReplicaID {
		materialized[replicaID] = true
	}
	for replicaID := range networksByReplicaID {
		materialized[replicaID] = true
	}
	sortedMaterialized := make([]string, 0, len(materialized))
	for replicaID := range materialized {
		sortedMaterialized = append(sortedMaterialized, replicaID)
	}
	sort.Strings(sortedMaterialized)
	for _, replicaID := range sortedMaterialized {
		entries := containersByReplicaID[replicaID]
		networks := networksByReplicaID[replicaID]
		row, hasRow := rowsByReplicaID[replicaID]
		// The persisted container rows of a tracked replica: the start order
		// the containers are stopped in.
		var persisted []state.InferenceServiceReplicaContainerRow
		if hasRow {
			persisted, err = store.ListInferenceServiceReplicaContainers(ctx, replicaID)
			if err != nil {
				return nil, fmt.Errorf("could not list the persisted containers of inference service replica %q for adoption: %w", replicaID, err)
			}
		}
		startOrderByName := map[string]int{}
		for _, containerRow := range persisted {
			startOrderByName[containerRow.ContainerName] = containerRow.StartOrder
		}
		alreadyStopping := hasRow && alreadyStoppingPhases[row.Phase]
		// The only phase a replica may be adopted in is READY: every phase
		// between PENDING and READY is persisted before a wait that only the
		// transition task can end, so a row left in one of them describes a
		// transition the previous lifecycle manager was interrupted in, and
		// adopting it would register a replica with no transition, no phase
		// timer, and no probe.
		transitionInterrupted := hasRow && !alreadyStopping && row.Phase != PhaseReady
		fingerprintsMatch := !alreadyStopping && !transitionInterrupted && hasRow && allEntriesCarryFingerprint(entries, row.SpecFingerprint)
		allRunning := len(entries) > 0 && allEntriesRunning(entries)
		networkID := ""
		if len(networks) == 1 {
			networkID = networks[0].NetworkID
		}
		if !alreadyStopping && !transitionInterrupted && hasRow && fingerprintsMatch && allRunning && networkID != "" {
			runtimes[replicaID] = &ContainerRuntime{
				NetworkID:  networkID,
				Containers: containerRecordsOf(entries, startOrderByName),
				// The row's port allocations are the runtime's: the published
				// loopback ports the observation and the tunnel route read.
				PortAllocations: boundaryPortAllocationsOf(row.PortAllocations),
			}
			// The adoption decision is recorded in the audit ledger as it is
			// made, carrying the container reality: how many containers were
			// adopted and the phase the replica was adopted in.
			if auditErr := r.recordContainerAdoption(ctx, row, len(entries)); auditErr != nil {
				return nil, auditErr
			}
			r.logInfo("adopted a replica's surviving containers after the restart",
				"replica_id", replicaID, "container_count", len(entries))
			continue
		}
		// The orphan: stopped (best-effort — the removal below is forced, so
		// a container that refused to stop is still removed, and the reason
		// is logged in full rather than discarded), removed together with
		// every network it owns, and its row deleted, which takes the
		// persisted container rows with it.
		orphan := &ContainerRuntime{
			NetworkID:  networkID,
			Containers: containerRecordsOf(entries, startOrderByName),
		}
		reason := orphanRemovalReason(alreadyStopping, hasRow, transitionInterrupted, row, fingerprintsMatch, allRunning)
		if len(orphan.Containers) > 0 {
			if err := executor.Stop(ctx, orphan, r.stopTimeoutSecondsValue()); err != nil {
				r.logError("stopping the orphaned containers of an inference service replica failed",
					"replica_id", replicaID, "error", err.Error())
			}
		}
		for _, network := range networks {
			r.removeOrphanMaterialization(ctx, executor, replicaID, orphan, network.NetworkID)
		}
		if len(networks) == 0 && len(orphan.Containers) > 0 {
			r.removeOrphanMaterialization(ctx, executor, replicaID, orphan, "")
		}
		if hasRow {
			if err := store.DeleteInferenceServiceReplica(ctx, replicaID); err != nil {
				return nil, fmt.Errorf("could not delete the orphaned row of inference service replica %q: %w", replicaID, err)
			}
		}
		r.logWarn("removed the materialization of an inference service replica; the next desired state starts it again if it is still wanted",
			"replica_id", replicaID, "reason", reason)
	}
	for _, row := range rows {
		if materialized[row.InferenceServiceReplicaID] {
			continue
		}
		if row.EnginePID != 0 {
			// A direct-process replica's row carries its engine process id:
			// the engine-process adoption sweep owns it, and a row whose
			// process is dead is retried by the next revision, not deleted
			// here.
			continue
		}
		// Neither a container nor a network of this replica is left in the
		// daemon, so the loop above never saw it: there is nothing to stop
		// and nothing to adopt. Its row has to go here or it survives for
		// ever — the diff only removes replicas it tracks, and nothing tracks
		// a row adoption never handed back.
		if err := store.DeleteInferenceServiceReplica(ctx, row.InferenceServiceReplicaID); err != nil {
			return nil, fmt.Errorf("could not delete the row of inference service replica %q whose containers and network are gone: %w", row.InferenceServiceReplicaID, err)
		}
		r.logWarn("removed the row of an inference service replica: its containers and its network are gone from the Docker daemon; the next desired state starts it again if it is still wanted",
			"replica_id", row.InferenceServiceReplicaID, "phase", row.Phase)
	}
	return runtimes, nil
}

// recordContainerAdoption records one container restart adoption in the
// audit ledger — the node's own decision, attributed to the adoption code,
// carrying the container reality the decision was made on: how many
// containers were adopted and the phase the replica was adopted in (the
// only adoptable phase is READY, the sweep's own gate). A record that
// cannot be written fails the adoption sweep loudly: the same database the
// rows were listed from is the one the ledger writes to, and a failure
// either way is a failure an operator must see.
func (r *ReplicaReconciler) recordContainerAdoption(ctx context.Context, row state.InferenceServiceReplicaRow, containerCount int) error {
	r.mu.Lock()
	recorder := r.auditRecorder
	r.mu.Unlock()
	if recorder == nil {
		return nil
	}
	// A container adoption re-attached containers, not an engine process:
	// no engine process id rides the record (RecordNodeAdopted drops the
	// parameter for a zero pid), and the workload survived by definition.
	return recorder.RecordNodeAdopted(ctx, row.InferenceServiceReplicaID, containerCount, row.Phase, 0, true, "")
}

// removeOrphanMaterialization force-removes one orphan's containers and one
// network, logging the complete reason on a refusal and carrying on: the
// next reconciliation sweep or a future restart retries the removal, and one
// refused container must not keep the rest of the sweep from running.
func (r *ReplicaReconciler) removeOrphanMaterialization(
	ctx context.Context,
	executor ContainerRuntimeExecutor,
	replicaID string,
	orphan *ContainerRuntime,
	networkID string,
) {
	withNetwork := *orphan
	withNetwork.NetworkID = networkID
	if err := executor.Remove(ctx, &withNetwork); err != nil {
		r.logError("removing the orphaned materialization of an inference service replica failed",
			"replica_id", replicaID, "network_id", networkID, "error", err.Error())
	}
}

// registerAdoptedReplicas registers every adopted runtime in the one tracked
// map: a stand-in spec from the row —
// the real ids, the fingerprint, and the GPU UUIDs, empty everything else —
// the runtime rebuilt from the persisted rows, and the row's phase, READY.
// No transition is started against a container that is already serving: the
// first reconcile treats the replica through the ordinary diff, so an
// unchanged fingerprint keeps it READY without a restart, a changed one
// takes the normal predecessor path, and a dropped one the normal removal.
func (r *ReplicaReconciler) registerAdoptedReplicas(
	ctx context.Context,
	store ReplicaStateStore,
	runtimes map[string]*ContainerRuntime,
) error {
	if len(runtimes) == 0 {
		return nil
	}
	rows, err := store.ListInferenceServiceReplicas(ctx)
	if err != nil {
		return fmt.Errorf("could not list the persisted replicas for adoption: %w", err)
	}
	rowsByReplicaID := map[string]state.InferenceServiceReplicaRow{}
	for _, row := range rows {
		rowsByReplicaID[row.InferenceServiceReplicaID] = row
	}
	sortedIDs := make([]string, 0, len(runtimes))
	for replicaID := range runtimes {
		sortedIDs = append(sortedIDs, replicaID)
	}
	sort.Strings(sortedIDs)
	for _, replicaID := range sortedIDs {
		row, hasRow := rowsByReplicaID[replicaID]
		if !hasRow {
			// The sweep read this row moments ago and nothing else runs
			// before the first connection; defensive only.
			continue
		}
		tracked := newTrackedReplica(adoptedReplicaSpec(row), uint64(row.DesiredStateRevision), nil) //nolint:gosec // a non-negative monotonic revision from the SQLite row
		tracked.runtime = runtimes[replicaID]
		tracked.phase = row.Phase
		r.mu.Lock()
		r.trackedReplicas[replicaID] = tracked
		r.mu.Unlock()
	}
	return nil
}

// adoptedReplicaSpec is the stand-in spec for a replica recovered from its
// persisted row alone: local state persists a replica's
// identity, its GPU UUIDs, and its fingerprint, but not its full spec — not
// the container set and its engine, the drain policy, or the model weight
// directories. It exists only so the ordinary diff can compare
// spec fingerprints and treat the adopted replica exactly like one this
// process started: unchanged, the diff replaces this stand-in with the real
// spec before anything depends on the fields adoption cannot supply;
// changed or no longer desired, only the fingerprint and the identity are
// ever consulted before the successor or the removal takes over.
func adoptedReplicaSpec(row state.InferenceServiceReplicaRow) *ReplicaSpec {
	return &ReplicaSpec{
		InferenceServiceReplicaID: row.InferenceServiceReplicaID,
		InferenceServiceID:        row.InferenceServiceID,
		SpecFingerprint:           row.SpecFingerprint,
		GPU:                       gpuRequest{GPUUUIDs: row.GPUUUIDs},
	}
}

// containerRecordsOf turns the owned containers into the runtime's
// container records, in start order: an orphan being stopped and removed needs the
// same container identities as one being kept.
func containerRecordsOf(entries []containers.OwnedContainer, startOrderByName map[string]int) []containerRecordBoundary {
	records := make([]containerRecordBoundary, 0, len(entries))
	for _, entry := range entries {
		name := entry.ContainerName
		records = append(records, containerRecordBoundary{
			ContainerName: name,
			ContainerID:   entry.ContainerID,
			StartOrder:    startOrderByName[name],
		})
	}
	slices.SortFunc(records, func(left, right containerRecordBoundary) int {
		if order := cmp.Compare(left.StartOrder, right.StartOrder); order != 0 {
			return order
		}
		return cmp.Compare(left.ContainerName, right.ContainerName)
	})
	return records
}

// boundaryPortAllocationsOf copies the row's persisted port allocations to
// the runtime's boundary shape.
func boundaryPortAllocationsOf(allocations []state.PortAllocation) []PortAllocationBoundary {
	result := make([]PortAllocationBoundary, 0, len(allocations))
	for _, allocation := range allocations {
		result = append(result, PortAllocationBoundary{
			ContainerPort: allocation.ContainerPort,
			HostPort:      allocation.HostPort,
			HostAddress:   allocation.HostAddress,
			Protocol:      allocation.Protocol,
			Exposure:      allocation.Exposure,
		})
	}
	return result
}

// orphanRemovalReason spells out why a materialized replica was not adopted,
// naming the first adoption gate it failed.
func orphanRemovalReason(alreadyStopping, hasRow, transitionInterrupted bool, row state.InferenceServiceReplicaRow, fingerprintsMatch, allRunning bool) string {
	switch {
	case alreadyStopping:
		return "its row was already stopping when this inference node last exited"
	case !hasRow:
		return "no replica row"
	case transitionInterrupted:
		return fmt.Sprintf("its transition was interrupted in %s when this inference node last exited", row.Phase)
	case !fingerprintsMatch:
		return "its spec fingerprint changed"
	case !allRunning:
		return "not every container is running"
	default:
		return "its private network is missing or duplicated"
	}
}

// allEntriesCarryFingerprint reports whether every container entry carries
// the row's spec fingerprint.
func allEntriesCarryFingerprint(entries []containers.OwnedContainer, fingerprint string) bool {
	for _, entry := range entries {
		if entry.SpecFingerprint != fingerprint {
			return false
		}
	}
	return true
}

// allEntriesRunning reports whether every container entry is running, by the
// runtime's own word for it.
func allEntriesRunning(entries []containers.OwnedContainer) bool {
	for _, entry := range entries {
		if !entry.Running {
			return false
		}
	}
	return true
}
