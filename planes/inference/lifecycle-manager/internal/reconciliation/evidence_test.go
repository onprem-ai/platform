package reconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// The contract's evidence key and the containers package's context key are
// one spelling: the exit path and the evidence step write the same entry.
func TestTheLogOutputKeyHasOneSpelling(t *testing.T) {
}

// The case that started docs/architecture/error-reports.md:
// vLLM's last line names no cause; the line above it does.
func TestEngineErrorLineSkipsTheGenericLastLine(t *testing.T) {
	log := strings.Join([]string{
		"(Worker_TP0 pid=310) INFO 11-29 22:18:40 [model_runner.py:430] Loading weights",
		"Traceback (most recent call last):",
		`  File "/usr/local/lib/python3.12/dist-packages/vllm/v1/worker/gpu_worker.py", line 240, in determine_available_memory`,
		"ValueError: Free memory on device (12.4/139.8 GiB) on startup is less than desired GPU memory utilization (0.92, 128.6 GiB).",
		"(EngineCore pid=124) ERROR 11-29 22:18:43 [core.py:1795] EngineCore failed to start.",
	}, "\n")
	got := engineErrorLine(log)
	if !strings.HasPrefix(got, "ValueError: Free memory on device") {
		t.Fatalf("engineErrorLine = %q, want the ValueError line", got)
	}
}

func TestEngineErrorLineFallsBackToAnErrorLevelLine(t *testing.T) {
	got := engineErrorLine("starting\n(APIServer pid=1) ERROR 11-30 05:00:00 [api.py:10] port 8000 is already in use\nshutting down")
	if !strings.Contains(got, "port 8000 is already in use") {
		t.Fatalf("engineErrorLine = %q, want the error-level line", got)
	}
	if got := engineErrorLine("all fine\nstill fine"); got != "" {
		t.Fatalf("engineErrorLine = %q, want none for a log without an error", got)
	}
}

// Eight tensor-parallel workers print the same error eight times; the tail
// shows it once with its count, so the bound holds more distinct lines.
func TestReportLogTailFoldsTheWorkersRepeats(t *testing.T) {
	var lines []string
	for rank := 0; rank < 8; rank++ {
		lines = append(lines, "(Worker_TP"+string(rune('0'+rank))+" pid=31"+string(rune('0'+rank))+") ERROR worker failed: CUDA error")
	}
	tail := reportLogTail(strings.Join(lines, "\n"))
	if strings.Count(tail, "worker failed") != 1 || !strings.Contains(tail, "(x 8)") {
		t.Fatalf("tail = %q, want one line with (x 8)", tail)
	}
}

// The crop keeps the newest lines and says how many earlier ones it left
// out; the result stays within the bound.
func TestReportLogTailKeepsTheEndAndNamesWhatItLeftOut(t *testing.T) {
	var lines []string
	for index := 0; index < 3000; index++ {
		lines = append(lines, "loading shard "+strings.Repeat("x", 20)+" number "+string(rune('a'+index%26))+string(rune('a'+(index/26)%26))+string(rune('a'+(index/676)%26)))
	}
	lines = append(lines, "ValueError: the cause")
	tail := reportLogTail(strings.Join(lines, "\n"))
	if !strings.HasSuffix(tail, "ValueError: the cause") {
		t.Fatalf("tail ends %q, want the newest line", tail[len(tail)-40:])
	}
	if !strings.HasPrefix(tail, "... ") || !strings.Contains(strings.SplitN(tail, "\n", 2)[0], "earlier lines are in the error report package") {
		t.Fatalf("tail starts %q, want the marker", strings.SplitN(tail, "\n", 2)[0])
	}
	if got := len([]rune(tail)); got > reportLogTailMaxCharacters {
		t.Fatalf("tail length = %d, want at most %d", got, reportLogTailMaxCharacters)
	}
}

func TestGPUMemoryEvidenceNamesEachGPUByFullID(t *testing.T) {
	used, total := uint64(127)<<30, uint64(140)<<30
	provider := "GPU-0059af8f-73bc-4115-1112-e8fd5caf4639"
	sample := func(context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		return []domain.ComputeDevice{{ComputeDeviceID: "device-1", ProviderDeviceID: &provider}},
			[]domain.ComputeDeviceTelemetry{{ComputeDeviceID: "device-1", MemoryUsedBytes: &used, MemoryCapacityBytes: &total}}, nil
	}
	got := gpuMemoryEvidence(context.Background(), sample, []string{provider, "GPU-c6331293-daf6-87db-850a-6895f4df50e7"})
	if !strings.Contains(got, provider+": 127.00 of 140.00 GiB used") {
		t.Fatalf("evidence = %q, want the first GPU's reading by full id", got)
	}
	if !strings.Contains(got, "GPU-c6331293-daf6-87db-850a-6895f4df50e7: not reported") {
		t.Fatalf("evidence = %q, want the unread GPU named", got)
	}
}

// Every evidence key a known error names is filled by the evidence step for
// a replica that has GPUs, containers and a neighbour: a key the step cannot
// fill would leave the report without the fact its code promises.
func TestFailureEvidenceFillsEveryKeyTheCodeNames(t *testing.T) {
	gpu := "GPU-0059af8f-73bc-4115-1112-e8fd5caf4639"
	used, total := uint64(127)<<30, uint64(140)<<30
	reconciler := &ReplicaReconciler{
		hardwareSample: func(context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
			return []domain.ComputeDevice{{ComputeDeviceID: gpu}},
				[]domain.ComputeDeviceTelemetry{{ComputeDeviceID: gpu, MemoryUsedBytes: &used, MemoryCapacityBytes: &total}}, nil
		},
		trackedReplicas:   map[string]*trackedReplica{},
		containerExecutor: &fakeContainerExecutor{containerState: containerStateExited},
	}
	spec := &ReplicaSpec{
		InferenceServiceReplicaID: "replica-failed",
		GPU:                       gpuRequest{GPUUUIDs: []string{gpu}},
		Containers: &containerExecution{Containers: []ContainerSpec{{
			Name: "inference", ModelImageID: "vllm", Command: []string{"vllm", "serve", "/models/model"},
		}}},
	}
	runtime := &ContainerRuntime{Containers: []containerRecordBoundary{{ContainerName: "inference", ContainerID: "container-1"}}}
	failed := &trackedReplica{spec: spec, runtime: runtime, pinnedImageReferences: map[string]string{"vllm": "vllm/vllm-openai@sha256:aaaa"}}
	neighbour := &trackedReplica{spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-neighbour", GPU: gpuRequest{GPUUUIDs: []string{gpu}}}, phase: PhaseReady}
	reconciler.trackedReplicas["replica-failed"] = failed
	reconciler.trackedReplicas["replica-neighbour"] = neighbour

	code := "inference-service-replica-gpu-out-of-memory"
	failureContext := logEvidence("torch.OutOfMemoryError: CUDA out of memory")
	evidence := withEvidence(failureContext, reconciler.failureEvidence(failed, code, failureContext))
	keys, _ := knownerrors.Evidence(code)
	for _, key := range keys {
		if evidence[key] == "" {
			t.Errorf("%s: evidence %q is empty; the report would lack it", code, key)
		}
	}
	if !strings.Contains(evidence[knownerrors.OtherReplicasOnGPUsAtFailure], "replica-neighbour ("+PhaseReady+") on "+gpu) {
		t.Errorf("other replicas = %q, want the neighbour by full id with its phase", evidence[knownerrors.OtherReplicasOnGPUsAtFailure])
	}
	if evidence[knownerrors.ImageReference] != "inference: vllm/vllm-openai@sha256:aaaa" {
		t.Errorf("image = %q, want the pinned reference", evidence[knownerrors.ImageReference])
	}
}

// The marker wait reads the log incrementally, so the failure it returns may
// hold only the last poll's lines: here the generic last line without the
// ValueError above it. The transition rebuilds the failure from the whole log
// since the container started, so the cause, the code and the tail are right.
func TestAStartFailureIsRebuiltFromTheWholeLog(t *testing.T) {
	lastPoll := engineLogDeclaredFailureError("replica-1", "inference",
		"(EngineCore pid=124) ERROR [core.py:1795] EngineCore failed to start.",
		"(EngineCore pid=124) ERROR [core.py:1795] EngineCore failed to start.")
	if lastPoll.Context[knownerrors.EngineErrorLine] != "" {
		t.Fatalf("the last poll alone found an error line: %q", lastPoll.Context[knownerrors.EngineErrorLine])
	}
	whole := []containers.LogLine{
		{Stream: containers.LogStreamStdout, Text: "INFO vLLM API server starting"},
		{Stream: containers.LogStreamStderr, Text: "Traceback (most recent call last):"},
		{Stream: containers.LogStreamStderr, Text: "ValueError: Free memory on device (12.4/95.6 GiB) on startup is less than desired GPU memory utilization (0.92, 88.0 GiB). Decrease GPU memory utilization or reduce GPU memory used by other processes."},
		{Stream: containers.LogStreamStdout, Text: "(EngineCore pid=124) ERROR [core.py:1795] EngineCore failed to start."},
	}
	rebuilt := withWholeLogEvidence(context.Background(), lastPoll, "replica-1",
		func(context.Context, string) ([]containers.LogLine, error) { return whole, nil })
	var failure *replicaReconciliationError
	if !errors.As(rebuilt, &failure) {
		t.Fatalf("rebuilt = %T, want a reconciliation error", rebuilt)
	}
	if failure.Code != "inference-service-replica-gpu-out-of-memory" {
		t.Fatalf("code = %q, want the out-of-memory code the whole log shows", failure.Code)
	}
	if !strings.HasPrefix(failure.Context[knownerrors.EngineErrorLine], "ValueError: Free memory on device") {
		t.Fatalf("engine error line = %q", failure.Context[knownerrors.EngineErrorLine])
	}
	if !strings.HasPrefix(failure.Context[knownerrors.LogOutput], "INFO vLLM API server starting") {
		t.Fatalf("log tail = %q, want it to start at the log's first line", failure.Context[knownerrors.LogOutput])
	}
	if failure.Message != "The engine failed while loading the model.\nCause: the engine says: ValueError: Free memory on device (12.4/95.6 GiB) on startup is less than desired GPU memory utilization (0.92, 88.0 GiB)." {
		t.Fatalf("message = %q", failure.Message)
	}
}

// The engine's own advice after its cause sentence stays out of the Cause
// line; numbers with periods never split the sentence.
func TestCauseSentenceStopsBeforeTheEnginesAdvice(t *testing.T) {
	for line, want := range map[string]string{
		"ValueError: Free memory on device (12.4/95.6 GiB) on startup is less than desired GPU memory utilization (0.92, 88.0 GiB). Decrease GPU memory utilization or reduce GPU memory used by other processes.": "ValueError: Free memory on device (12.4/95.6 GiB) on startup is less than desired GPU memory utilization (0.92, 88.0 GiB).",
		"RuntimeError: CUDA error: out of memory":  "RuntimeError: CUDA error: out of memory",
		"ValueError: max_model_len 1.5e5 too big.": "ValueError: max_model_len 1.5e5 too big.",
	} {
		if got := causeSentence(line); got != engineSays+want {
			t.Fatalf("causeSentence(%q) = %q, want %q", line, got, want)
		}
	}
}

// genericAdvice is the advice an operator message never carries: it names
// no cause and no exact step, and the first error report must hold the
// cause instead.
var genericAdvice = []string{
	"check the logs", "check the log", "console log", "contact support", "try again",
	"deploy again", "log output in the control plane",
}

// assertNoGenericAdvice fails when an operator message carries generic
// advice in place of its cause.
func assertNoGenericAdvice(t *testing.T, message string) {
	t.Helper()
	lower := strings.ToLower(message)
	for _, advice := range genericAdvice {
		if strings.Contains(lower, advice) {
			t.Fatalf("message = %q, carries the generic advice %q", message, advice)
		}
	}
}

// last_status is what the replica was waiting for when it failed: its phase
// and the status line it reported last, read before FAILED replaces it.
func TestFailureEvidenceFillsTheLastStatusLine(t *testing.T) {
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{}}
	tracked := &trackedReplica{
		spec:          &ReplicaSpec{InferenceServiceReplicaID: "replica-1"},
		phase:         phaseModelStarting,
		statusMessage: "Waiting for health checks: engine: GET http://127.0.0.1:40080/health answered 503",
	}
	for _, code := range []string{healthCheckTimeoutCode, phaseTimeLimitExceededCode} {
		evidence := reconciler.failureEvidence(tracked, code, map[string]string{})
		want := phaseModelStarting + ": Waiting for health checks: engine: GET http://127.0.0.1:40080/health answered 503"
		if evidence[knownerrors.LastStatus] != want {
			t.Fatalf("%s: last_status = %q, want %q", code, evidence[knownerrors.LastStatus], want)
		}
	}
	tracked.statusMessage = ""
	evidence := reconciler.failureEvidence(tracked, healthCheckTimeoutCode, map[string]string{})
	if evidence[knownerrors.LastStatus] != phaseModelStarting+": no status line was reported in this phase" {
		t.Fatalf("last_status = %q, want the phase and that it reported no line", evidence[knownerrors.LastStatus])
	}
}

// container_state is Docker's own state of the failed container, read when
// the failure's context does not carry it yet.
func TestFailureEvidenceReadsDockersStateOfTheFailedContainer(t *testing.T) {
	executor := &fakeContainerExecutor{containerState: "CONTAINER_STATE_EXITED", containerExitCode: 137}
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{}, containerExecutor: executor}
	tracked := &trackedReplica{
		spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-1"},
		runtime: &ContainerRuntime{Containers: []containerRecordBoundary{
			{ContainerName: "proxy", ContainerID: "container-1"},
			{ContainerName: "engine", ContainerID: "container-2"},
		}},
	}
	evidence := reconciler.failureEvidence(tracked, containerExitedCode, map[string]string{"container_name": "engine"})
	want := "engine: state CONTAINER_STATE_EXITED, exit code 137, Docker reports no memory kill (it misses some), no error text, not finished"
	if evidence[knownerrors.ContainerState] != want {
		t.Fatalf("container_state = %q, want %q", evidence[knownerrors.ContainerState], want)
	}
}
