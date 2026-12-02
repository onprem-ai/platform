package managementstream

// The startup replay's failure reporting. The replay itself runs in the
// composition root, over
// reconcilers this client never imports; what lives here is the reporting
// for its four report sites: each reconciler that fails
// while restoring the persisted revision is logged in full — redacted,
// with its own wording — and recorded as one unexpected-exception error
// report naming the revision it was replaying, so an operator can hand the
// package to the developers and the control plane's error-report list
// names the revision that would not come back.
//
// One report per failure: the replay runs once per process start, and a
// repeat inside the writer's coalescing window is counted onto the report
// it coalesces with — the writer's one-report-per-streak rule.

import (
	"context"
	"fmt"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// replayReconciler names one reconciler whose state the startup replay of
// the persisted desired state restores, and with it the domain its failures
// are reported under — the per-reconciler domains.
type replayReconciler string

const (
	// ReplayMetricsForwarding is the vmagent reconciler that forwards this
	// node's metrics to VictoriaMetrics (domain inference-nodes).
	ReplayMetricsForwarding replayReconciler = "metrics forwarding"
	// ReplayModelWeights is the model-weight reconciler whose downloads
	// resume (domain model-weights).
	ReplayModelWeights replayReconciler = "model weight downloads"
	// ReplayModelImages is the model-image reconciler whose pulls resume
	// (domain model-images).
	ReplayModelImages replayReconciler = "model image pulls"
	// ReplayInferenceServiceReplicas is the replica reconciler that
	// restores this node's serving replicas (domain inference-services).
	ReplayInferenceServiceReplicas replayReconciler = "inference service replicas"
)

// replayFailureLogMessage is what one replay failure is logged with, the
// per-reconciler wording: what was being restored and the
// reconciler that could not restore it.
func replayFailureLogMessage(reconciler replayReconciler) string {
	switch reconciler {
	case ReplayMetricsForwarding:
		return "could not restore metrics forwarding from the persisted desired state"
	case ReplayModelWeights:
		return "could not resume model weight downloads from the persisted desired state"
	case ReplayModelImages:
		return "could not resume model image pulls from the persisted desired state"
	case ReplayInferenceServiceReplicas:
		return "could not restore inference service replicas from the persisted desired state"
	default:
		return "could not restore the persisted desired state"
	}
}

// replayFailureSite is the site one replay failure is reported with:
// the four reconcilers share the
// "replay persisted desired state revision N" operation with the revision
// involved.
func replayFailureSite(reconciler replayReconciler, desiredStateRevision uint64) Site {
	domain := domainInferenceNodes
	switch reconciler {
	case ReplayModelWeights:
		domain = domainModelWeights
	case ReplayModelImages:
		domain = domainModelImages
	case ReplayInferenceServiceReplicas:
		domain = domainInferenceServices
	}
	return Site{
		Domain:    domain,
		Operation: fmt.Sprintf("replay persisted desired state revision %d", desiredStateRevision),
		InvolvedObjectIDs: map[string]string{
			"desired_state_revision": fmt.Sprintf("%d", desiredStateRevision),
		},
	}
}

// ReportReplayFailure reports one failure of the startup replay of the
// persisted desired state, at its four replay sites: the failure is logged
// in full — redacted, because its detail can echo credentials from a
// configured endpoint — with the per-reconciler wording, and recorded as
// one unexpected-exception error report whose site names the domain, the
// replay operation, and the revision it was replaying.
//
// A nil failure is a reconciler that restored its state; nothing is logged
// or reported. Without a site recorder attached — a client built without
// the error-report machinery — the failure is still logged in full and the
// startup continues, exactly as before.
func (c *Client) ReportReplayFailure(
	ctx context.Context, reconciler replayReconciler, desiredStateRevision uint64, failure error,
) {
	if failure == nil {
		return
	}
	redactedDetail := redaction.RedactSensitiveText(failure.Error(), redaction.DefaultTextLimit)
	c.log.ErrorContext(ctx, replayFailureLogMessage(reconciler),
		"desired_state_revision", desiredStateRevision, "error", redactedDetail)
	c.mu.Lock()
	recorder := c.unexpectedExceptionSiteRecorder
	c.mu.Unlock()
	if recorder == nil {
		return
	}
	recorder(ctx, failure, replayFailureSite(reconciler, desiredStateRevision))
}
