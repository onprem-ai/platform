package reconciliation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// incidentEngineLog is the end of a vLLM engine's log from a real failure:
// two replicas loaded at once on a machine with 61.6 GiB RAM, and earlyoom
// killed one replica's engine core with SIGKILL. The engine core printed a
// harmless transformers [ERROR] line long before and kept loading; the API
// server then reported that the engine core was gone, without an error of
// the engine core's own.
const incidentEngineLog = "(EngineCore pid=352) [transformers] Unrecognized keys in `rope_parameters` for 'rope_type'='default': {'mrope_section', 'mrope_interleaved'}\n" +
	"(EngineCore pid=352) [ERROR] `min_frames` is part of Qwen3VLVideoProcessorInitKwargs, but not documented. Make sure to add it to the docstring of the function in /opt/venv/lib/python3.12/site-packages/transformers/models/qwen3_vl/video_processing_qwen3_vl.py.\n" +
	"(EngineCore pid=352) [ERROR] `max_frames` is part of Qwen3VLVideoProcessorInitKwargs, but not documented. Make sure to add it to the docstring of the function in /opt/venv/lib/python3.12/site-packages/transformers/models/qwen3_vl/video_processing_qwen3_vl.py.\n" +
	"(EngineCore pid=352) [fastokens] patch_transformers: successfully patched transformers v5.15.0\n" +
	"(EngineCore pid=352) INFO 12-01 07:51:09 [model_runner.py:424] Loading model from scratch...\n" +
	"(EngineCore pid=352) INFO 12-01 07:51:17 [mamba_utils.py:38] VLLM_SSM_CONV_STATE_LAYOUT env detected. Setting SSM conv state layout to DS.\n" +
	"(APIServer pid=1) INFO 12-01 07:52:38 [utils.py:632] [shutdown] Process manager: send sigterm to process EngineCore\n" +
	"(APIServer pid=1) Traceback (most recent call last):\n" +
	"(APIServer pid=1)   File \"/opt/venv/lib/python3.12/site-packages/vllm/v1/engine/utils.py\", line 1333, in wait_for_engine_startup\n" +
	"(APIServer pid=1)     raise RuntimeError(\n" +
	"(APIServer pid=1) RuntimeError: Engine core initialization failed. See root cause above. Failed core proc(s): {}\n"

// The [ERROR] line a process logged past is not the cause: the engine core
// went on loading after it. With no other line naming a cause, the log shows
// an engine process that ended without an error of its own.
func TestAnErrorLineTheProcessLoggedPastIsNotTheCause(t *testing.T) {
	if line := engineErrorLine(incidentEngineLog); line != "" {
		t.Fatalf("engine error line = %q, want none: the engine core logged on after its [ERROR] lines", line)
	}
	if !engineDiedWithoutOwnError(incidentEngineLog) {
		t.Fatal("the log of an engine core killed from outside does not read as ended without an error of its own")
	}
	// An ERROR line its process did not log past still names the cause.
	ended := "(EngineCore pid=7) INFO loading\n(EngineCore pid=7) ERROR 12-01 [core.py:1] cannot allocate the KV cache\n" +
		"(APIServer pid=1) RuntimeError: Engine core initialization failed. See root cause above. Failed core proc(s): {}\n"
	if line := engineErrorLine(ended); !strings.Contains(line, "cannot allocate the KV cache") {
		t.Fatalf("engine error line = %q, want the engine core's last ERROR line", line)
	}
	if engineDiedWithoutOwnError(ended) {
		t.Fatal("an engine core that logged its own error reads as ended without one")
	}
	// A log without process tags keeps the last error-level line, as before.
	if line := engineErrorLine("INFO start\nERROR the port is in use\nINFO retrying\n"); line != "ERROR the port is in use" {
		t.Fatalf("engine error line = %q", line)
	}
}

// The machine's memory counts as exhausted below a tenth of its RAM
// available, or with tasks waiting for memory a tenth of the last minute; a
// read that failed decides nothing.
func TestMachineMemoryExhausted(t *testing.T) {
	cases := []struct {
		name    string
		machine machineMemoryReading
		want    bool
	}{
		{"little RAM left", machineMemoryReading{memory: hardware.MachineMemory{AvailableBytes: 1 * gibByte, TotalBytes: 616 * gibByte / 10}}, true},
		{"plenty of RAM", machineMemoryReading{memory: hardware.MachineMemory{AvailableBytes: 40 * gibByte, TotalBytes: 616 * gibByte / 10}}, false},
		{"RAM freed after the kill, pressure still high", machineMemoryReading{
			memory: hardware.MachineMemory{AvailableBytes: 30 * gibByte, TotalBytes: 616 * gibByte / 10}, pressure: 37}, true},
		{"unreadable", machineMemoryReading{err: errors.New("no meminfo"), pressureErr: errors.New("no PSI")}, false},
	}
	for _, tc := range cases {
		if _, got := machineMemoryExhausted(tc.machine); got != tc.want {
			t.Fatalf("%s: exhausted = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// The memory pressure is the "some avg60" figure of the kernel's PSI file;
// a file without it is an error, never zero.
func TestReadMemoryPressure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory")
	if err := os.WriteFile(path, []byte("some avg10=52.10 avg60=37.45 avg300=9.80 total=93061234\nfull avg10=40.00 avg60=30.00 avg300=7.00 total=70000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pressure, err := readMemoryPressure(path)
	if err != nil || pressure != 37.45 {
		t.Fatalf("pressure = %v, err = %v, want 37.45", pressure, err)
	}
	if err := os.WriteFile(path, []byte("full avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMemoryPressure(path); err == nil {
		t.Fatal("a file without a some line read as a pressure")
	}
}

// recordedReport is the error report a test's reconciler wrote.
type recordedReport struct {
	code, message string
	context       map[string]string
}

func reconcilerRecording(tracked *trackedReplica, report *recordedReport) *ReplicaReconciler {
	return &ReplicaReconciler{
		trackedReplicas: map[string]*trackedReplica{tracked.spec.InferenceServiceReplicaID: tracked},
		recordErrorReport: func(code string, message string, _ bool, errorContext map[string]string) string {
			report.code, report.message, report.context = code, message, errorContext
			return "___probe___error-report"
		},
		recordEventSink: discardReplicaEvent,
	}
}

// The incident end to end: the engine's log declared the failure, the engine
// core had ended without an error of its own, and the machine's memory was
// exhausted. The report is "Not enough RAM" with the out-of-memory killer as
// the Cause and the machine's figures, not the harmless [ERROR] line, and it
// carries host_memory_at_failure.
func TestAnEngineKilledByAnOutOfMemoryDaemonIsReportedAsNotEnoughRAM(t *testing.T) {
	(&fakeKernel{machine: hardware.MachineMemory{
		AvailableBytes: 9 * gibByte / 10, TotalBytes: 616 * gibByte / 10, SwapFreeBytes: gibByte / 4, SwapTotalBytes: 10 * gibByte,
	}, pressure: 63}).install(t)
	var report recordedReport
	tracked := &trackedReplica{
		spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-1", Containers: &containerExecution{Containers: []ContainerSpec{
			{Name: "inference", Resources: &containerResources{MemoryLimitBytes: 40 * gibByte}},
		}}},
		phase: phaseModelLoading,
	}
	reconciler := reconcilerRecording(tracked, &report)
	failure := engineLogDeclaredFailureError("replica-1", "inference", "(APIServer pid=1) Traceback (most recent call last):", incidentEngineLog)
	if !strings.Contains(failure.Message, "\nCause: "+engineEndedWithoutOwnErrorCause) {
		t.Fatalf("failure message = %q, want the engine ended without an error of its own", failure.Message)
	}
	reconciler.failReplica(tracked, failure.Code, failure.Message, failure.Context)

	if report.code != hostOutOfMemoryCode {
		t.Fatalf("report code = %q, want %q", report.code, hostOutOfMemoryCode)
	}
	wantCause := "\nCause: " + killedWhileMemoryExhaustedCause +
		"; the container's memory limit is 40.00 GiB" +
		"; after the kill the machine had 0.90 of 61.60 GiB RAM available and 0.25 of 10.00 GiB swap free" +
		"; tasks waited for memory 63% of the last minute"
	if !strings.Contains(report.message, wantCause) {
		t.Fatalf("report message = %q, want the Cause %q", report.message, wantCause)
	}
	if strings.Contains(report.message, "max_frames") {
		t.Fatalf("report message = %q quotes the harmless [ERROR] line", report.message)
	}
	if !strings.HasPrefix(report.context[knownerrors.HostMemoryAtFailure], "machine: 0.90 of 61.60 GiB available") {
		t.Fatalf("host_memory_at_failure = %q", report.context[knownerrors.HostMemoryAtFailure])
	}
}

// The same log with plenty of memory is no out-of-memory kill: nothing is
// guessed from the log alone. The report keeps the engine's own code and
// says the process was stopped from outside.
func TestAnEngineEndedFromOutsideWithMemoryToSpareKeepsItsCode(t *testing.T) {
	(&fakeKernel{machine: hardware.MachineMemory{AvailableBytes: 40 * gibByte, TotalBytes: 616 * gibByte / 10}}).install(t)
	var report recordedReport
	tracked := &trackedReplica{spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-1"}, phase: phaseModelLoading}
	reconciler := reconcilerRecording(tracked, &report)
	failure := engineLogDeclaredFailureError("replica-1", "inference", "(APIServer pid=1) Traceback (most recent call last):", incidentEngineLog)
	reconciler.failReplica(tracked, failure.Code, failure.Message, failure.Context)
	if report.code != engineLogDeclaredFailureCode {
		t.Fatalf("report code = %q, want %q", report.code, engineLogDeclaredFailureCode)
	}
	if !strings.Contains(report.message, "\nCause: "+engineEndedWithoutOwnErrorCause) {
		t.Fatalf("report message = %q", report.message)
	}
}

// A running replica whose worker the kernel killed for lack of memory stops
// answering its health check while its container keeps running, so Docker's
// OOMKilled stays false. The container's control group counted the kill:
// the report is "Not enough RAM" with that Cause, and carries the machine's
// memory.
func TestAHealthCheckTimeoutAfterAKernelOutOfMemoryKillIsNotEnoughRAM(t *testing.T) {
	(&fakeKernel{
		machine:         hardware.MachineMemory{AvailableBytes: 2 * gibByte, TotalBytes: 616 * gibByte / 10},
		containerMemory: map[int]uint64{100: 12 * gibByte},
		oomKills:        map[int]uint64{100: 1},
		processes:       map[int]processResidentMemory{100: {residentBytes: 12 * gibByte, anonymousBytes: 12 * gibByte}},
	}).install(t)
	var report recordedReport
	tracked := &trackedReplica{
		spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-1", Containers: &containerExecution{Containers: []ContainerSpec{
			{Name: "inference", Resources: &containerResources{MemoryLimitBytes: 48 * gibByte}},
		}}},
		phase:               PhaseReady,
		containerProcessIDs: map[string]int{"inference": 100},
	}
	reconciler := reconcilerRecording(tracked, &report)
	reconciler.failReplica(tracked, observationHealthCheckTimeoutCode,
		"Inference service replica \"replica-1\" container \"inference\" was running and has now failed 3 checks in a row.",
		map[string]string{"container_name": "inference"})
	if report.code != hostOutOfMemoryCode {
		t.Fatalf("report code = %q, want %q", report.code, hostOutOfMemoryCode)
	}
	if !strings.Contains(report.message, "\nCause: "+cgroupOOMKillCause+"; the container's memory limit is 48.00 GiB") {
		t.Fatalf("report message = %q", report.message)
	}
	if _, present := report.context[knownerrors.HostMemoryAtFailure]; !present {
		t.Fatalf("report context = %v, lacks host_memory_at_failure", report.context)
	}
}

// A health check that timed out without an out-of-memory kill keeps its own
// code: an exhausted machine alone is no cause.
func TestAHealthCheckTimeoutWithoutAKillKeepsItsCode(t *testing.T) {
	(&fakeKernel{
		machine:         hardware.MachineMemory{AvailableBytes: 1 * gibByte, TotalBytes: 616 * gibByte / 10},
		containerMemory: map[int]uint64{100: 12 * gibByte},
		oomKills:        map[int]uint64{100: 0},
	}).install(t)
	var report recordedReport
	tracked := &trackedReplica{
		spec:                &ReplicaSpec{InferenceServiceReplicaID: "replica-1"},
		phase:               PhaseReady,
		containerProcessIDs: map[string]int{"inference": 100},
	}
	reconciler := reconcilerRecording(tracked, &report)
	reconciler.failReplica(tracked, observationHealthCheckTimeoutCode,
		"Inference service replica \"replica-1\" container \"inference\" was running and has now failed 3 checks in a row.",
		map[string]string{"container_name": "inference"})
	if report.code != observationHealthCheckTimeoutCode {
		t.Fatalf("report code = %q, want %q", report.code, observationHealthCheckTimeoutCode)
	}
}
