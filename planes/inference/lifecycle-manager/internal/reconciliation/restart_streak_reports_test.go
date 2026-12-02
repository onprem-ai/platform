package reconciliation

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// gpuStreakTestReconciler is streakTestReconciler with the replica on one
// GPU, a second replica sharing it, and a hardware reading that counts its
// reads: the GPU memory evidence is read once per report written.
func gpuStreakTestReconciler(t *testing.T) (*ReplicaReconciler, *trackedReplica, *fakeErrorReportRecorder, *atomic.Int32) {
	t.Helper()
	recorder := &fakeErrorReportRecorder{}
	reads := &atomic.Int32{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		ModelWeightsRoot:              func() string { return "/mw" },
		ErrorReportRecorder:           recorder.record,
		ErrorReportOccurrenceRecorder: recorder.recordOccurrence,
		HardwareSample: func(context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
			reads.Add(1)
			return nil, nil, nil
		},
	})
	spec := &ReplicaSpec{InferenceServiceReplicaID: "r1", InferenceServiceID: "svc"}
	spec.GPU.GPUUUIDs = []string{"GPU-___probe___"}
	tracked := newTrackedReplica(spec, 1, nil)
	neighbourSpec := &ReplicaSpec{InferenceServiceReplicaID: "r2", InferenceServiceID: "svc"}
	neighbourSpec.GPU.GPUUUIDs = []string{"GPU-___probe___"}
	reconciler.mu.Lock()
	reconciler.trackedReplicas["r1"] = tracked
	reconciler.trackedReplicas["r2"] = newTrackedReplica(neighbourSpec, 1, nil)
	reconciler.restartStreaks["r1"] = &restartStreak{}
	reconciler.mu.Unlock()
	return reconciler, tracked, recorder, reads
}

// oomKilledStreakKernel is the machine after the kernel killed an engine:
// 0.40 of 61.60 GiB available and 10 GiB swap all used. It returns the Cause
// line the failure's report must carry.
func oomKilledStreakKernel(t *testing.T) string {
	t.Helper()
	kernel := &fakeKernel{
		machine: hardware.MachineMemory{AvailableBytes: 4 * gibByte / 10, TotalBytes: 616 * gibByte / 10, SwapTotalBytes: 10 * gibByte},
	}
	kernel.install(t)
	return "\nCause: " + containers.OOMKilledCause +
		"; after the kill the machine had 0.40 of 61.60 GiB RAM available and 0.00 of 10.00 GiB swap free"
}

// An OOMKilled exit of a READY replica fails it through its restart streak:
// the report's Cause line names the machine's RAM and swap, and the code is
// the host's out of memory, exactly as a failure outside a streak.
func TestAnOOMKilledExitAfterReadyInAStreakNamesTheMachinesMemory(t *testing.T) {
	wantCause := oomKilledStreakKernel(t)
	reconciler, tracked, recorder := streakTestReconciler(t)
	reconciler.mu.Lock()
	tracked.phase = PhaseReady
	reconciler.mu.Unlock()
	demotion := reconciler.failWhenNoLongerServing(tracked, []ContainerStatusObservation{{
		Name: "engine", State: containerStateExited, ExitCode: 137, OOMKilled: true,
	}})
	reconciler.failAfterReady(demotion)

	reports := recorder.recorded()
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one", reports)
	}
	if !strings.Contains(reports[0].message, wantCause) {
		t.Fatalf("report message = %q, want the Cause %q", reports[0].message, wantCause)
	}
	if reports[0].code != hostOutOfMemoryCode {
		t.Fatalf("report code = %q, want %q", reports[0].code, hostOutOfMemoryCode)
	}
}

// An automatic start whose container the kernel killed while it started
// carries the same facts.
func TestAnOOMKilledAutomaticStartNamesTheMachinesMemory(t *testing.T) {
	wantCause := oomKilledStreakKernel(t)
	reconciler, tracked, recorder := streakTestReconciler(t)
	reconciler.mu.Lock()
	tracked.automaticRestart = &automaticRestartStart{}
	reconciler.mu.Unlock()
	reconciler.failTransitionReplica(tracked, containers.ContainerStartFailedCode,
		"The engine's container \"engine\" exited with code 137 while starting.\nCause: "+containers.OOMKilledCause,
		map[string]string{"container_name": "engine"})

	reports := recorder.recorded()
	if len(reports) != 1 || !strings.Contains(reports[0].message, wantCause) || reports[0].code != hostOutOfMemoryCode {
		t.Fatalf("reports = %+v, want one %s report with the Cause %q", reports, hostOutOfMemoryCode, wantCause)
	}
}

// A start failure the kernel's kill turns into the host's out of memory
// carries the evidence the FINAL code names: the other replicas on its GPUs
// are host-out-of-memory evidence, not start-failed evidence.
func TestAStartFailureReclassifiedAsHostOutOfMemoryCarriesItsEvidence(t *testing.T) {
	oomKilledStreakKernel(t)
	reconciler, tracked, recorder, _ := gpuStreakTestReconciler(t)
	reconciler.failReplica(tracked, containers.ContainerStartFailedCode,
		"The engine's container \"engine\" exited with code 137 while starting.\nCause: "+containers.OOMKilledCause,
		map[string]string{"container_name": "engine"})

	reports := recorder.recorded()
	if len(reports) != 1 || reports[0].code != hostOutOfMemoryCode {
		t.Fatalf("reports = %+v, want one %s report", reports, hostOutOfMemoryCode)
	}
	wantKeys, _ := knownerrors.Evidence(hostOutOfMemoryCode)
	for _, key := range wantKeys {
		if key == knownerrors.LatestCause || key == knownerrors.ContainerState ||
			key == knownerrors.EngineErrorLine || key == knownerrors.LogOutput ||
			key == knownerrors.EngineCommand || key == knownerrors.ImageReference {
			// No runtime, no containers in the spec, no streak: nothing to read.
			continue
		}
		if _, present := reports[0].context[key]; !present {
			t.Errorf("the report lacks %s, which %s names: %+v", key, hostOutOfMemoryCode, reports[0].context)
		}
	}
	if got := reports[0].context[knownerrors.OtherReplicasOnGPUsAtFailure]; !strings.HasPrefix(got, "r2 (") {
		t.Fatalf("other_replicas_on_gpus_at_failure = %q, want the neighbour r2", got)
	}
}

// An engine log that declares the failure and shows the GPU ran out of memory
// is the GPU's out of memory, and carries host_memory_at_failure, which that
// code names.
func TestAnEngineLogDeclaredGPUOutOfMemoryCarriesTheHostMemory(t *testing.T) {
	oomKilledStreakKernel(t)
	reconciler, tracked, recorder, _ := gpuStreakTestReconciler(t)
	failure := engineLogDeclaredFailureError("r1", "engine", "EngineCore failed to start.",
		"INFO loading\ntorch.OutOfMemoryError: CUDA out of memory. Tried to allocate 2.00 GiB\nEngineCore failed to start.")
	reconciler.failTransitionError(tracked, failure)

	reports := recorder.recorded()
	if len(reports) != 1 || reports[0].code != gpuOutOfMemoryCode {
		t.Fatalf("reports = %+v, want one %s report", reports, gpuOutOfMemoryCode)
	}
	if _, present := reports[0].context[knownerrors.HostMemoryAtFailure]; !present {
		t.Fatalf("the report lacks host_memory_at_failure: %+v", reports[0].context)
	}
}

// A repeat of a cause in a restart streak names the cause's report and reads
// no evidence again: only a report that is written needs it.
func TestARepeatInARestartStreakReadsNoEvidence(t *testing.T) {
	reconciler, tracked, recorder, reads := gpuStreakTestReconciler(t)
	exited := "The engine's container \"engine\" exited with exit code 1 after it was running."

	reconciler.failInStreak(tracked, containerExitedCode, exited, nil)
	firstID := failureReportID(t, reconciler, tracked)
	if got := reads.Load(); got != 1 {
		t.Fatalf("the first failure read the GPUs %d times, want once", got)
	}
	reconciler.failInStreak(tracked, containerExitedCode, exited, nil)
	if got := failureReportID(t, reconciler, tracked); got != firstID {
		t.Fatalf("the repeat names report %q, want %q", got, firstID)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("the repeat read the GPUs again (%d reads in all), want no evidence read for a report not written", got)
	}
	if reports := recorder.recorded(); len(reports) != 1 {
		t.Fatalf("reports = %+v, want one", reports)
	}
}

// A repeat of a cause in a restart streak counts on the cause's report: its
// occurrence count and last occurrence move, so support sees the crash loop.
func TestARepeatInARestartStreakCountsOnItsReport(t *testing.T) {
	reconciler, tracked, recorder, _ := gpuStreakTestReconciler(t)
	exited := "The engine's container \"engine\" exited with exit code 1 after it was running."

	reconciler.failInStreak(tracked, containerExitedCode, exited, nil)
	firstID := failureReportID(t, reconciler, tracked)
	reconciler.failInStreak(tracked, containerExitedCode, exited, nil)
	reconciler.failInStreak(tracked, containerExitedCode, exited, nil)

	if got := recorder.recordedOccurrences(); len(got) != 2 || got[0] != firstID || got[1] != firstID {
		t.Fatalf("occurrences = %v, want the two repeats counted on %q", got, firstID)
	}
}

// The cause of a streak is its code and its message with the changing
// figures left out: two exits that differ only in their numbers (free
// memory, a process id, a time, a container id) are one cause with one
// report; another cause writes its own.
func TestAStreakCauseIgnoresTheFiguresThatChangeOnEveryFailure(t *testing.T) {
	reconciler, tracked, recorder, _ := gpuStreakTestReconciler(t)
	first := "The engine's container \"engine\" exited after it was running.\n" +
		"Cause: ValueError: Free memory on device (12.31/79.25 GiB) is less than desired at 2026-11-30T10:00:01Z " +
		"(pid 4242, container 3f2a9c1e5b7d, request 0c8e1f7a-1b2c-4d5e-8f90-123456789abc)"
	second := "The engine's container \"engine\" exited after it was running.\n" +
		"Cause: ValueError: Free memory on device (9.87/79.25 GiB) is less than desired at 2026-11-30T11:17:45Z " +
		"(pid 51515, container 9c0d1e2f3a4b, request 7d6c5b4a-9e8f-4a1b-8c2d-fedcba987654)"
	other := "The engine's container \"engine\" exited after it was running.\nCause: KeyError: 'rope_scaling'"

	reconciler.failInStreak(tracked, containerExitedCode, first, nil)
	firstID := failureReportID(t, reconciler, tracked)
	reconciler.failInStreak(tracked, containerExitedCode, second, nil)
	if got := failureReportID(t, reconciler, tracked); got != firstID {
		t.Fatalf("a failure differing only in its figures names report %q, want %q", got, firstID)
	}
	reconciler.failInStreak(tracked, containerExitedCode, other, nil)
	if got := failureReportID(t, reconciler, tracked); got == firstID || got == "" {
		t.Fatalf("another cause names report %q, want one of its own", got)
	}
	if reports := recorder.recorded(); len(reports) != 2 {
		t.Fatalf("reports = %d, want one per cause", len(reports))
	}
}
