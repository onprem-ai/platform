// The removal drain: a replica leaves the API gateway's routes, and the
// requests it is answering finish, before its workload is stopped. The
// reconciler owns the order; the inference API tunnel owns the routes and
// the request count (inferenceapitunnel.DrainReplica).

package reconciliation

import (
	"context"
	"fmt"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// DefaultReplicaRemovalRequestGrace is how long a removed replica's running
// requests may take to finish when the desired state names no grace.
const DefaultReplicaRemovalRequestGrace = 30 * time.Second

// MaximumReplicaRemovalRequestGrace bounds the grace a desired state may
// name: a removal is never held up longer than this, whatever was set.
const MaximumReplicaRemovalRequestGrace = 600 * time.Second

// ReplicaDrainOutcome is what one drain waited for.
type ReplicaDrainOutcome struct {
	// Summary is the outcome in one sentence, for the replica's status and
	// the log line.
	Summary string
	// RequestsLeft is how many requests were still running when the grace
	// ran out; 0 when every one finished.
	RequestsLeft int
}

// ReplicaRequestDrain takes the replica out of the API gateway's routes,
// waits for the API gateway to confirm it, then waits at most grace for the
// requests the replica is answering; progress is told how many are still
// running each time the count changes. Forget ends the withdrawal once the
// replica is gone.
type ReplicaRequestDrain interface {
	Drain(ctx context.Context, replicaID string, grace time.Duration, progress func(requestsLeft int)) (ReplicaDrainOutcome, error)
	Forget(replicaID string)
}

// removalRequestGraceFrom is the grace a desired state names, bounded; the
// default when it names none.
func removalRequestGraceFrom(desiredState *platformv1.DesiredState) time.Duration {
	named := desiredState.GetReplicaRemovalRequestGrace()
	if named == nil {
		return DefaultReplicaRemovalRequestGrace
	}
	grace := named.AsDuration()
	if grace < 0 {
		return 0
	}
	if grace > MaximumReplicaRemovalRequestGrace {
		return MaximumReplicaRemovalRequestGrace
	}
	return grace
}

// drainBeforeRelease runs the drain for a replica that is STOPPING, with
// the status message saying what the stop waits for. A drain that fails
// (only a cancelled context can) is logged and the stop goes ahead: the
// removal is never held up by the drain itself.
func (r *ReplicaReconciler) drainBeforeRelease(ctx context.Context, tracked *trackedReplica, reason string) {
	r.mu.Lock()
	drain := r.drainRequests
	grace := r.removalRequestGrace
	replicaID := tracked.spec.InferenceServiceReplicaID
	r.mu.Unlock()
	if drain == nil {
		return
	}
	setMessage := func(message string) {
		r.mu.Lock()
		tracked.statusMessage = message
		r.mu.Unlock()
	}
	setMessage(fmt.Sprintf("Stopping: %s. Taking it out of the API gateway's routes first", reason))
	started := time.Now()
	outcome, err := drain.Drain(ctx, replicaID, grace, func(requestsLeft int) {
		if requestsLeft == 0 {
			return
		}
		setMessage(fmt.Sprintf(
			"Stopping: %s. Waiting for %d running request(s) to finish, at most %.0f seconds",
			reason, requestsLeft, grace.Seconds()))
	})
	if err != nil {
		r.logWarn("the drain of a removed replica ended early; the replica is stopped now",
			"replica_id", replicaID, "error", err.Error())
		return
	}
	keys := []any{
		"replica_id", replicaID,
		"outcome", outcome.Summary,
		"drained_in_seconds", fmt.Sprintf("%.1f", time.Since(started).Seconds()),
	}
	if outcome.RequestsLeft > 0 {
		r.logWarn("a removed replica still had running requests when its grace ran out; they are stopped with it", keys...)
	} else {
		r.logInfo("a removed replica left the API gateway's routes and its requests finished before the stop", keys...)
	}
	setMessage(fmt.Sprintf("Stopping: %s. Before the stop, %s", reason, outcome.Summary))
}

// forgetDrain ends the replica's withdrawal once it is gone.
func (r *ReplicaReconciler) forgetDrain(replicaID string) {
	r.mu.Lock()
	drain := r.drainRequests
	r.mu.Unlock()
	if drain != nil {
		drain.Forget(replicaID)
	}
}
