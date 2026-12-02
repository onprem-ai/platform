package reconciliation

import (
	"context"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// streakTestReconciler is a reconciler with an error report recorder and one
// FAILED replica in a restart streak.
func streakTestReconciler(t *testing.T) (*ReplicaReconciler, *trackedReplica, *fakeErrorReportRecorder) {
	t.Helper()
	recorder := &fakeErrorReportRecorder{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		ModelWeightsRoot:    func() string { return "/mw" },
		ErrorReportRecorder: recorder.record,
	})
	tracked := newTrackedReplica(&ReplicaSpec{
		InferenceServiceReplicaID: "r1",
		InferenceServiceID:        "svc",
	}, 1, nil)
	reconciler.mu.Lock()
	reconciler.trackedReplicas["r1"] = tracked
	reconciler.restartStreaks["r1"] = &restartStreak{}
	reconciler.mu.Unlock()
	return reconciler, tracked, recorder
}

func failureReportID(t *testing.T, reconciler *ReplicaReconciler, tracked *trackedReplica) string {
	t.Helper()
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()
	if tracked.err == nil {
		t.Fatal("the replica carries no failure")
	}
	return tracked.err.Context[errorReportIDContextKey]
}

// A later failure of a restart streak with a different cause reaches a report
// of its own, which names the streak's previous report; a repeat of a cause
// names that cause's report and writes none.
func TestADifferentCauseInARestartStreakWritesItsOwnReport(t *testing.T) {
	reconciler, tracked, recorder := streakTestReconciler(t)
	exited := "Container \"engine\" exited with exit code 1"
	outOfMemory := "___probe___ CUDA out of memory on GPU 0"

	reconciler.failInStreak(tracked, containerExitedCode, exited, nil)
	firstID := failureReportID(t, reconciler, tracked)
	reconciler.failInStreak(tracked, containerExitedCode, exited, nil)
	if got := failureReportID(t, reconciler, tracked); got != firstID {
		t.Fatalf("the repeat names report %q, want the cause's report %q", got, firstID)
	}
	reconciler.failInStreak(tracked, "inference-service-replica-start-failed", outOfMemory, nil)
	secondID := failureReportID(t, reconciler, tracked)
	if secondID == firstID || secondID == "" {
		t.Fatalf("the new cause names report %q, want a report of its own (first %q)", secondID, firstID)
	}
	reconciler.failInStreak(tracked, containerExitedCode, exited, nil)
	if got := failureReportID(t, reconciler, tracked); got != firstID {
		t.Fatalf("the first cause again names report %q, want %q", got, firstID)
	}

	reports := recorder.recorded()
	if len(reports) != 2 {
		t.Fatalf("reports = %+v, want one per cause", reports)
	}
	if reports[0].code != containerExitedCode || reports[1].code != "inference-service-replica-start-failed" {
		t.Fatalf("report codes = %q, %q", reports[0].code, reports[1].code)
	}
	if got := reports[1].context[previousErrorReportIDContextKey]; got != firstID {
		t.Fatalf("the new cause's report names previous report %q, want %q", got, firstID)
	}
	if _, named := reports[0].context[previousErrorReportIDContextKey]; named {
		t.Fatalf("the streak's first report names a previous report: %+v", reports[0].context)
	}
	if !strings.Contains(reports[1].message, outOfMemory) {
		t.Fatalf("the new cause's report message = %q, want the cause %q", reports[1].message, outOfMemory)
	}
}

// Each refusal of the desired state's apply writes a report with its full
// reason and the replica's and service's ids; the same refusal in the next
// revision names that report, and a refusal with another code writes its own.
func TestAReplicaRefusalWritesOneCoalescedReport(t *testing.T) {
	recorder := &fakeErrorReportRecorder{}
	// No container executor: this node refuses every container spec.
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:     testPlanStore,
		ModelWeightsRoot:    func() string { return "/mw" },
		ErrorReportRecorder: recorder.record,
	})
	apply := func(revision uint64, specs ...*platformv1.InferenceServiceReplicaSpec) *replicaError {
		t.Helper()
		state := containerTestDesiredState()
		state.DesiredStateRevision = revision
		state.InferenceServiceReplicas = specs
		if err := reconciler.Reconcile(context.Background(), state); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		outcomes := reconciler.lastOutcomes()
		if len(outcomes) == 0 || outcomes[0].Error == nil {
			t.Fatalf("outcomes = %+v, want a refusal", outcomes)
		}
		return outcomes[0].Error
	}

	first := apply(1, containerSpec())
	second := apply(2, containerSpec())
	reports := recorder.recorded()
	if len(reports) != 1 || reports[0].code != directProcessNotSupportedCode {
		t.Fatalf("reports = %+v, want one %s report", reports, directProcessNotSupportedCode)
	}
	if reports[0].message != directProcessNodeMessage {
		t.Fatalf("report message = %q, want the refusal's full reason", reports[0].message)
	}
	if reports[0].context["inference_service_replica_id"] != "container-replica" ||
		reports[0].context["inference_service_id"] != "svc" {
		t.Fatalf("report context = %+v, want the replica and service ids", reports[0].context)
	}
	id := first.Context[errorReportIDContextKey]
	if id == "" || second.Context[errorReportIDContextKey] != id {
		t.Fatalf("refusal report ids = %q then %q, want one id on both", id, second.Context[errorReportIDContextKey])
	}

	// The same id listed twice: another code, another report.
	duplicate := apply(3, containerSpec(), containerSpec())
	reports = recorder.recorded()
	if len(reports) != 2 || reports[1].code != specInvalidCode || !strings.Contains(reports[1].message, "appears 2 times") {
		t.Fatalf("reports = %+v, want a second report for %s", reports, specInvalidCode)
	}
	if duplicate.Context[errorReportIDContextKey] == id {
		t.Fatal("the duplicate-id refusal names the earlier refusal's report")
	}
}
