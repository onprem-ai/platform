// The replicas the inference node no longer starts after repeated machine
// restarts. The start that found the third machine restart in a row with the
// same replica in the same phase of its start decided it
// (errorreports/machine_restart_streak.go) before the first desired state is
// applied, so the replay of the persisted desired state, and every revision
// after it, find the replica stopped: it is tracked FAILED with the code
// inference-service-replica-stopped-after-machine-restarts and the streak's
// error report, and nothing starts it.
//
// The stop holds for the spec it was decided for. A spec with another
// fingerprint is the operator's restart or a new deploy of the replica (a
// restart request stamps restarted_at, which is part of the fingerprint),
// and ends it: the replica starts again. A desired state that sends the
// same replica again with the same spec, including a newer revision, keeps
// it stopped: a newer revision is no request to try this replica again
// (#374). A replica id the desired state no longer names leaves the node as
// any other.

package reconciliation

import (
	"context"
	"strconv"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
)

// stoppedAfterMachineRestartsCode is the failure of a replica the inference
// node no longer starts after repeated machine restarts.
const stoppedAfterMachineRestartsCode = "inference-service-replica-stopped-after-machine-restarts"

// machineRestartStopsByReplicaID keys the start's stops by replica id.
func machineRestartStopsByReplicaID(stops []errorreports.MachineRestartStop) map[string]errorreports.MachineRestartStop {
	byReplicaID := make(map[string]errorreports.MachineRestartStop, len(stops))
	for _, stop := range stops {
		byReplicaID[stop.InferenceServiceReplicaID] = stop
	}
	return byReplicaID
}

// machineRestartStopLocked returns the stop that keeps this spec from
// starting. A stop decided for another spec fingerprint is ended here: the
// operator restarted the replica or deployed it again. The caller holds mu.
func (r *ReplicaReconciler) machineRestartStopLocked(spec *ReplicaSpec) (errorreports.MachineRestartStop, bool) {
	stop, stopped := r.machineRestartStops[spec.InferenceServiceReplicaID]
	if !stopped {
		return errorreports.MachineRestartStop{}, false
	}
	if stop.SpecFingerprint != spec.SpecFingerprint {
		delete(r.machineRestartStops, spec.InferenceServiceReplicaID)
		r.logInfo("a replica stopped after repeated machine restarts starts again with a new spec",
			"replica_id", spec.InferenceServiceReplicaID, "error_report_id", stop.ErrorReportID)
		return errorreports.MachineRestartStop{}, false
	}
	return stop, true
}

// failStoppedAfterMachineRestarts records a replica the inference node does
// not start: FAILED with the stop's message, naming the streak's error
// report, which already holds the evidence. No new report is written and no
// occurrence is counted: the restarts were counted when they happened.
func (r *ReplicaReconciler) failStoppedAfterMachineRestarts(
	ctx context.Context, tracked *trackedReplica, stop errorreports.MachineRestartStop,
) {
	message := stop.StoppedReplicaMessage()
	errorContext := map[string]string{
		"inference_service_replica_id": stop.InferenceServiceReplicaID,
		"machine_restarts":             strconv.Itoa(stop.MachineRestarts),
		"phase_at_machine_restarts":    stop.Phase,
	}
	if stop.InferenceServiceID != "" {
		errorContext["inference_service_id"] = stop.InferenceServiceID
	}
	if stop.ErrorReportID != "" {
		errorContext[errorReportIDContextKey] = stop.ErrorReportID
	}
	r.mu.Lock()
	tracked.err = &replicaError{
		Code:      stoppedAfterMachineRestartsCode,
		Message:   message,
		Retryable: false,
		Context:   errorContext,
	}
	r.mu.Unlock()
	if err := r.setPhase(ctx, tracked, phaseFailed, "Failed: "+message, stop.ErrorReportID); err != nil {
		r.logError("could not mark the replica stopped after repeated machine restarts failed",
			"replica_id", stop.InferenceServiceReplicaID, "error", err.Error())
	}
	r.logError("the replica is not started again after repeated machine restarts",
		"replica_id", stop.InferenceServiceReplicaID, "machine_restarts", stop.MachineRestarts,
		"phase", stop.Phase, "error_report_id", stop.ErrorReportID)
}
