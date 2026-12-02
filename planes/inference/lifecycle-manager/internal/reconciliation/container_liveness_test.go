package reconciliation

import (
	"fmt"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

func TestExitedContainerOfPicksTheFirstExitedOrDeadContainer(t *testing.T) {
	statuses := []ContainerStatusObservation{
		{Name: "engine", State: "CONTAINER_STATE_RUNNING"},
		{Name: "router", State: "CONTAINER_STATE_RESTARTING"},
		{Name: "sidecar", State: "CONTAINER_STATE_EXITED", ExitCode: 1},
		{Name: "later", State: "CONTAINER_STATE_DEAD", ExitCode: 137},
	}
	exited := exitedContainerOf(statuses)
	if exited == nil || exited.Name != "sidecar" {
		t.Fatalf("exited = %+v, want the first exited container", exited)
	}
	// Running, restarting, and created containers are not failures: Docker's
	// own restart policy is bringing a restarting container back, and a
	// created one has not started yet.
	if exited := exitedContainerOf([]ContainerStatusObservation{
		{Name: "engine", State: "CONTAINER_STATE_RUNNING"},
		{Name: "router", State: "CONTAINER_STATE_RESTARTING"},
		{Name: "sidecar", State: "CONTAINER_STATE_CREATED"},
	}); exited != nil {
		t.Fatalf("exited = %+v, want none: no container exited", exited)
	}
}

func TestContainerExitedWhileStartingErrorCarriesTheExitCodeAndLogTail(t *testing.T) {
	err := containerExitedWhileStartingError("replica-1",
		ContainerStatusObservation{Name: "inference", State: "CONTAINER_STATE_EXITED", ExitCode: 1},
		exitedContainerLog{text: "loading weights\nTraceback (most recent call last):"})
	if err.Code != containerExitedCode {
		t.Fatalf("code = %q, want %q", err.Code, containerExitedCode)
	}
	for _, want := range []string{
		`container "inference" exited with code 1`,
	} {
		if !strings.Contains(err.Message, want) {
			t.Fatalf("message = %q, want it to carry %q", err.Message, want)
		}
	}
	// The log output rides the context, never the sentence: the sentence stays
	// a sentence on every surface, and the replica card draws the log as log.
	if strings.Contains(err.Message, "loading weights") || strings.Contains(err.Message, "Traceback") {
		t.Fatalf("message = %q, want no log output in the sentence", err.Message)
	}
	if got := err.Context[knownerrors.LogOutput]; got != "loading weights\nTraceback (most recent call last):" {
		t.Fatalf("log output = %q, want the container's last lines", got)
	}
	if err.Context["container_name"] != "inference" || err.Context["exit_code"] != "1" {
		t.Fatalf("context = %v, want the container and exit code", err.Context)
	}
}

// A log that could not be read is part of the sentence, never shown as the
// container's log output.
func TestContainerExitedWhileStartingErrorNamesAnUnreadableLogInTheSentence(t *testing.T) {
	err := containerExitedWhileStartingError("replica-1",
		ContainerStatusObservation{Name: "inference", State: "CONTAINER_STATE_EXITED", ExitCode: 1},
		exitedContainerLog{readFailed: "its log could not be read: HTTP 500"})
	if !strings.Contains(err.Message, "its log could not be read: HTTP 500") {
		t.Fatalf("message = %q, want the unreadable log named", err.Message)
	}
	if _, ok := err.Context[knownerrors.LogOutput]; ok {
		t.Fatalf("context = %v, want no log output", err.Context)
	}
}

// Without log text the reason omits the quote rather than inventing
// silence, and still carries the exit code and the next step: the shape
// when no log reader is wired at all.
func TestContainerExitedWhileStartingErrorWithoutLogTextOmitsTheQuote(t *testing.T) {
	err := containerExitedWhileStartingError("replica-1",
		ContainerStatusObservation{Name: "inference", State: "CONTAINER_STATE_DEAD", ExitCode: 137}, exitedContainerLog{})
	if strings.Contains(err.Message, "log output") {
		t.Fatalf("message = %q, want no mention of log output", err.Message)
	}
	if _, ok := err.Context[knownerrors.LogOutput]; ok {
		t.Fatalf("context = %v, want no log output", err.Context)
	}
	if !strings.Contains(err.Message, "exited with code 137") {
		t.Fatalf("message = %q, want the exit code and the next step", err.Message)
	}
}

// A credential in the quoted log never reaches the reason, and the quote
// keeps its TAIL — the engine's final lines — never its opening chatter.
func TestContainerExitedWhileStartingErrorRedactsAndTailsTheQuote(t *testing.T) {
	long := strings.Repeat("chatter line\n", 900) +
		"ValueError: Free memory on device cuda:0, hf_token=" + strings.Repeat("X", 64)
	err := containerExitedWhileStartingError("replica-1",
		ContainerStatusObservation{Name: "inference", State: "CONTAINER_STATE_EXITED", ExitCode: 1},
		exitedContainerLog{text: long})
	quote := err.Context[knownerrors.LogOutput]
	if strings.Contains(quote, "XXXX") {
		t.Fatalf("log output = %q, want the credential redacted", quote)
	}
	if !strings.Contains(quote, "hf_token=[REDACTED]") {
		t.Fatalf("log output = %q, want the redacted assignment", quote)
	}
	if !strings.Contains(quote, "ValueError: Free memory") {
		t.Fatalf("log output = %q, want the tail's final lines, not the opening chatter", quote)
	}
	if got := len([]rune(quote)); got > reportLogTailMaxCharacters {
		t.Fatalf("log output length = %d, want it within the quote bound", got)
	}
}

// TestContainerExitedWhileStartingErrorQuotesTheEnginesReasonPastAProgressBar
// is the operator's deploy whose quote was 4 kB of a loader's progress bar
// and lost SGLang's reason: a progress bar redraws one line with carriage
// returns, so the quote keeps what the terminal finally showed, the last
// lines only, and the engine's final line and the next step both survive the
// error report's message limit.
func TestContainerExitedWhileStartingErrorQuotesTheEnginesReasonPastAProgressBar(t *testing.T) {
	var progress strings.Builder
	for shard := 1; shard <= 206; shard++ {
		fmt.Fprintf(&progress, "\rMulti-thread loading shards: %3d%% Completed | %d/206 [00:20<00:36,  3.36it/s]", shard*100/206, shard)
	}
	log := "Load weight begin. avail mem=83.34 GB\n" + progress.String() + "\n" +
		strings.Repeat("Traceback line\n", 40) +
		"ValueError: Loaded weights leave no GPU memory for the KV cache under --mem-fraction-static=0.79. Raise --mem-fraction-static above 0.783\n" +
		"[2026-10-03 06:38:28] Received sigquit from a child process. It usually means the child failed.\n"
	err := containerExitedWhileStartingError("replica-1",
		ContainerStatusObservation{Name: "inference", State: "CONTAINER_STATE_EXITED", ExitCode: 0},
		exitedContainerLog{text: log})
	quote := err.Context[knownerrors.LogOutput]
	for _, want := range []string{
		"Loaded weights leave no GPU memory for the KV cache",
		"Received sigquit from a child process",
	} {
		if !strings.Contains(quote, want) {
			t.Fatalf("log output = %q, want it to carry %q", quote, want)
		}
	}
	for _, want := range []string{"exited with code"} {
		if !strings.Contains(err.Message, want) {
			t.Fatalf("message = %q, want it to carry %q", err.Message, want)
		}
	}
	if strings.Contains(quote, "\r") || strings.Count(quote, "Multi-thread loading shards") > 1 {
		t.Fatalf("log output = %q, want the progress bar reduced to the line the terminal showed", quote)
	}
	if len(err.Message) > 4096 {
		t.Fatalf("message is %d bytes, want it within the error report's 4096-byte message", len(err.Message))
	}
}

func TestContainerExitedWhileStartingErrorNamesGPUOutOfMemory(t *testing.T) {
	err := containerExitedWhileStartingError("replica-1",
		ContainerStatusObservation{Name: "inference", State: "CONTAINER_STATE_EXITED", ExitCode: 1},
		exitedContainerLog{text: "loading weights\ntorch.OutOfMemoryError: CUDA out of memory. Tried to allocate 2.00 GiB"})
	if err.Code != gpuOutOfMemoryCode {
		t.Fatalf("code = %q, want %q", err.Code, gpuOutOfMemoryCode)
	}
	if !strings.Contains(err.Message, "exited with code 1") {
		t.Fatalf("message = %q, want the exit sentence kept", err.Message)
	}
}

// A container that exited while Docker started it reports the evidence every
// other start failure carries: the code from the engine's log (here the
// out-of-memory code), the engine's error line and the log tail from its
// whole log, Docker's state, and the short Cause line.
func TestStartFailureFromExecutorIsExplainedByTheWholeLog(t *testing.T) {
	failure := &containers.ExecutorError{
		Code:    containerExitedCode,
		Message: "The engine's container \"engine\" exited with code 1 while starting.",
		Context: map[string]string{
			"container_name":           "engine",
			knownerrors.ContainerState: "state exited, exit code 1, OOMKilled false, no error text, finished at 2026-11-30T10:00:00Z",
		},
		LogText: "INFO starting\nTraceback (most recent call last):\n" +
			"ValueError: Free memory on device (12.4/95.6 GiB) on startup is less than desired GPU memory utilization (0.92, 88.0 GiB). Decrease GPU memory utilization.\n" +
			"ERROR EngineCore failed to start.",
	}
	code, message, failureContext := startFailureFromExecutor(failure, failure.Message)
	if code != gpuOutOfMemoryCode {
		t.Fatalf("code = %q, want the out-of-memory code the log shows", code)
	}
	want := "The engine's container \"engine\" exited with code 1 while starting.\n" +
		"Cause: ValueError: Free memory on device (12.4/95.6 GiB) on startup is less than desired GPU memory utilization (0.92, 88.0 GiB)."
	if message != want {
		t.Fatalf("message = %q, want %q", message, want)
	}
	assertNoGenericAdvice(t, message)
	if !strings.HasPrefix(failureContext[knownerrors.EngineErrorLine], "ValueError: Free memory on device") ||
		!strings.HasPrefix(failureContext[knownerrors.LogOutput], "INFO starting") ||
		failureContext["container_name"] != "engine" ||
		!strings.Contains(failureContext[knownerrors.ContainerState], "exit code 1") {
		t.Fatalf("context = %v, want the error line, the tail, the name and Docker's state", failureContext)
	}
	if _, kept := failure.Context[knownerrors.EngineErrorLine]; kept {
		t.Fatal("the executor's own context was changed; the failure builds a copy")
	}
}

// A cleanup failure wrapped around a start failure stays below the Cause
// line: the headline and its cause are read together.
func TestStartFailureFromExecutorPutsTheCauseUnderTheHeadline(t *testing.T) {
	failure := &containers.ExecutorError{
		Code:    containerExitedCode,
		Message: "The engine's container \"engine\" exited with code 1 while starting.\nCleanup after this failure also failed to remove: busy",
		Context: map[string]string{"container_name": "engine"},
		LogText: "OSError: [Errno 98] Address already in use: port 8000",
	}
	code, message, _ := startFailureFromExecutor(failure, failure.Message)
	if code != containerExitedCode {
		t.Fatalf("code = %q, want the exit code kept for a log no known error matches", code)
	}
	want := "The engine's container \"engine\" exited with code 1 while starting.\n" +
		"Cause: OSError: [Errno 98] Address already in use: port 8000\n" +
		"Cleanup after this failure also failed to remove: busy"
	if message != want {
		t.Fatalf("message = %q, want %q", message, want)
	}
}

// Docker's OOMKilled flag is the cause, whatever the engine printed last.
func TestContainerExitedWhileStartingErrorNamesTheKernelsOutOfMemoryKill(t *testing.T) {
	failure := containerExitedWhileStartingError("replica-1", ContainerStatusObservation{
		Name: "engine", State: containerStateExited, ExitCode: 137, OOMKilled: true,
		StatusMessage: "Container exited with exit code 137",
	}, exitedContainerLog{text: "ERROR worker died"})
	if failure.Message != "The engine's container \"engine\" exited with code 137 while starting.\nCause: "+containers.OOMKilledCause {
		t.Fatalf("message = %q, want the OOMKilled cause", failure.Message)
	}
	if !strings.Contains(failure.Context[knownerrors.ContainerState], "OOMKilled true") ||
		failure.Context[knownerrors.LogOutput] != "ERROR worker died" {
		t.Fatalf("context = %v, want Docker's state and the log", failure.Context)
	}
}

// A container that exits after READY is explained by its engine's log, read
// at the failure: the out-of-memory code when the log says so, and the Cause
// line; Docker's state rides with it.
func TestAnExitAfterReadyIsExplainedByTheEngineLog(t *testing.T) {
	executor := &fakeContainerExecutor{
		logWritesByContainerID: map[string][]fakeLogWrite{"container-1": {
			{writtenAtUnixNanoseconds: 1, stream: containers.LogStreamStderr, text: "INFO serving"},
			{writtenAtUnixNanoseconds: 2, stream: containers.LogStreamStderr, text: "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 2.00 GiB."},
		}},
	}
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{}, containerExecutor: executor}
	tracked := &trackedReplica{
		spec:    &ReplicaSpec{InferenceServiceReplicaID: "replica-1"},
		runtime: &ContainerRuntime{Containers: []containerRecordBoundary{{ContainerName: "engine", ContainerID: "container-1"}}},
	}
	demotion := reconciler.failWhenNoLongerServing(tracked, []ContainerStatusObservation{{
		Name: "engine", State: containerStateExited, ExitCode: 1, StatusMessage: "Container exited with exit code 1: ___probe___ error", StateError: "___probe___ error",
	}})
	if demotion == nil || demotion.code != containerExitedCode {
		t.Fatalf("demotion = %+v, want the container-exited failure", demotion)
	}
	if !strings.Contains(demotion.failureContext[knownerrors.ContainerState], `error "___probe___ error"`) ||
		demotion.failureContext["exit_code"] != "1" {
		t.Fatalf("context = %v, want Docker's state with its error text and the exit code", demotion.failureContext)
	}
	code, message, failureContext := reconciler.explainedByEngineLog(tracked, demotion.code, demotion.message, demotion.failureContext)
	if code != gpuOutOfMemoryCode {
		t.Fatalf("code = %q, want the out-of-memory code the log shows", code)
	}
	if message != "The engine's container \"engine\" exited with exit code 1 after it was running.\nCause: torch.OutOfMemoryError: CUDA out of memory." {
		t.Fatalf("message = %q", message)
	}
	assertNoGenericAdvice(t, message)
	if !strings.Contains(failureContext[knownerrors.LogOutput], "INFO serving") {
		t.Fatalf("log output = %q, want the container's log", failureContext[knownerrors.LogOutput])
	}
}

// An OOMKilled exit after READY names the kernel's kill as the cause.
func TestAnOOMKilledExitAfterReadyNamesTheKill(t *testing.T) {
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{}}
	tracked := &trackedReplica{spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-1"}}
	demotion := reconciler.failWhenNoLongerServing(tracked, []ContainerStatusObservation{{
		Name: "engine", State: containerStateExited, ExitCode: 137, OOMKilled: true,
	}})
	if demotion == nil || !strings.HasSuffix(demotion.message, "\nCause: "+containers.OOMKilledCause) {
		t.Fatalf("demotion = %+v, want the OOMKilled cause", demotion)
	}
	if !strings.Contains(demotion.failureContext[knownerrors.ContainerState], "OOMKilled true") {
		t.Fatalf("context = %v, want Docker's state", demotion.failureContext)
	}
}
