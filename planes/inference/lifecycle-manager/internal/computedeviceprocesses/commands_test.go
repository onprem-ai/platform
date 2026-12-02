// The management-stream translation: what the node sends back, and what it
// refuses to send. These tests drive
// HandleInspection / HandleTermination directly against a fake service,
// because the interesting behaviour is the mapping and the task handling,
// not the GPU. Absent optional fields are asserted explicitly: a driver that
// would not report device memory and a process legitimately holding none
// must not arrive as the same message.
package computedeviceprocesses

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

var testStartedAt = time.Date(2026, 9, 9, 4, 0, 0, 0, time.UTC)

// fakeService stands in for the real service so a test cannot touch a GPU or
// a container.
type fakeService struct {
	inspection         *computeDeviceProcessInspection
	termination        *computeDeviceProcessTerminationReport
	inspectErr         error
	terminateErr       error
	closed             bool
	inspectCalls       []string
	terminationEntered chan struct{}
	releaseTermination <-chan struct{}
}

func (s *fakeService) Inspect(_ context.Context, computeDeviceID string) (*computeDeviceProcessInspection, error) {
	s.inspectCalls = append(s.inspectCalls, computeDeviceID)
	if s.inspectErr != nil {
		return nil, s.inspectErr
	}
	return s.inspection, nil
}

func (s *fakeService) Terminate(_ context.Context, _ terminationRequest) (*computeDeviceProcessTerminationReport, error) {
	if s.terminationEntered != nil {
		close(s.terminationEntered)
		<-s.releaseTermination
	}
	if s.terminateErr != nil {
		return nil, s.terminateErr
	}
	return s.termination, nil
}

func (s *fakeService) Close() error {
	s.closed = true
	return nil
}

// otherProcess is a row the way the attribution would produce it, with the
// overrides each case needs.
func otherProcess(overrides func(*computeDeviceProcess)) *computeDeviceProcess {
	uid := 0
	userName := "root"
	commandLine := "VLLM::EngineCore"
	containerID := "600f20aee466"
	containerName := "cool_williams"
	containerState := "running"
	memory := uint64(1 << 30)
	startedAt := testStartedAt
	blocker := "the kernel refuses the signal across owners"
	base := computeDeviceProcess{
		ComputeDeviceID:       "GPU-a",
		Attribution:           AttributionCompute,
		ProcessID:             4124,
		Ownership:             ownershipOtherUser,
		OwnershipEvidence:     "uid 0 (root) differs from this service account's uid 1000",
		TerminationBlocker:    &blocker,
		ForceOverridable:      true,
		UsedDeviceMemoryBytes: &memory,
		EffectiveUID:          &uid,
		EffectiveUserName:     &userName,
		CommandLine:           &commandLine,
		ContainerID:           &containerID,
		ContainerName:         &containerName,
		ContainerState:        &containerState,
		StartedAt:             &startedAt,
	}
	if overrides != nil {
		overrides(&base)
	}
	return &base
}

func inspectionOf(processes ...*computeDeviceProcess) *computeDeviceProcessInspection {
	rows := make([]computeDeviceProcess, 0, len(processes))
	for _, process := range processes {
		rows = append(rows, *process)
	}
	return &computeDeviceProcessInspection{
		ObservedAt:      testStartedAt,
		Processes:       rows,
		SourceNotes:     []string{"nvidia-smi reports compute contexts only"},
		EvidenceSources: []string{"state database /var/lib/onprem-ai/inference-node.sqlite (0 tracked container record(s))"},
	}
}

// captureLogger records log lines so a test can assert a failure was said
// out loud rather than swallowed.
func captureLogger() (*slog.Logger, *strings.Builder) {
	builder := &strings.Builder{}
	return slog.New(slog.NewTextHandler(builder, nil)), builder
}

// handlerWith installs the fake service and a capturing deliver.
func handlerWith(t *testing.T, svc service) (*CommandHandler, *[]*platformv1.InferenceNodeMessage) {
	t.Helper()
	handler := NewCommandHandler(ServiceDependencies{}, nil)
	opened := 0
	handler.openService = func() (service, error) {
		opened++
		return svc, nil
	}
	t.Cleanup(func() {
		if opened == 0 {
			t.Errorf("the command never opened the service")
		}
	})
	sent := &[]*platformv1.InferenceNodeMessage{}
	handler.Attach(func(_ context.Context, message *platformv1.InferenceNodeMessage) error {
		*sent = append(*sent, message)
		return nil
	})
	return handler, sent
}

func TestCommandAnObservationCarriesTheEvidenceAndLeavesUnknowableFieldsUnset(t *testing.T) {
	// A driver that would not say, and a process holding zero measured
	// bytes, are different facts; flattening one into the other is how a
	// partial answer becomes a lie.
	service := &fakeService{inspection: inspectionOf(otherProcess(func(p *computeDeviceProcess) {
		p.UsedDeviceMemoryBytes = nil
		p.EffectiveUID = nil
		p.ParentProcessID = nil
		p.StartedAt = nil
	}))}
	handler, sent := handlerWith(t, service)

	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-1"})
	handler.Drain(5 * time.Second)

	if len(*sent) != 1 {
		t.Fatalf("messages sent = %d, want 1", len(*sent))
	}
	result := (*sent)[0].GetComputeDeviceProcessResult()
	if result.GetRequestId() != "req-1" {
		t.Fatalf("request id = %q, want req-1", result.GetRequestId())
	}
	if result.GetError() != nil {
		t.Fatalf("error = %v, want none", result.GetError())
	}
	if len(result.GetProcesses()) != 1 {
		t.Fatalf("processes = %d, want 1", len(result.GetProcesses()))
	}
	process := result.GetProcesses()[0]
	if process.GetProcessId() != 4124 {
		t.Fatalf("process id = %d, want 4124", process.GetProcessId())
	}
	if process.GetAttribution() != platformv1.DeviceProcessAttribution_DEVICE_PROCESS_ATTRIBUTION_COMPUTE {
		t.Fatalf("attribution = %v, want COMPUTE", process.GetAttribution())
	}
	if process.GetOwnership() != platformv1.ComputeDeviceProcessOwnership_COMPUTE_DEVICE_PROCESS_OWNERSHIP_OTHER_USER {
		t.Fatalf("ownership = %v, want OTHER_USER", process.GetOwnership())
	}
	if process.GetTerminationBlocker() != "the kernel refuses the signal across owners" {
		t.Fatalf("termination blocker = %q, want the blocker text", process.GetTerminationBlocker())
	}
	if !process.GetForceOverridable() {
		t.Fatalf("force overridable = false, want true")
	}
	if process.UsedDeviceMemoryBytes != nil {
		t.Fatalf("used device memory bytes = %v, want unset", process.UsedDeviceMemoryBytes)
	}
	if process.EffectiveUid != nil {
		t.Fatalf("effective uid = %v, want unset", process.EffectiveUid)
	}
	if process.StartedAt != nil {
		t.Fatalf("started at = %v, want unset", process.StartedAt)
	}
	if strings.Join(result.GetSourceNotes(), ";") != "nvidia-smi reports compute contexts only" {
		t.Fatalf("source notes = %v, want the smi note", result.GetSourceNotes())
	}
	if !strings.HasPrefix(result.GetEvidenceSources()[0], "state database ") {
		t.Fatalf("evidence sources = %v, want the state database first", result.GetEvidenceSources())
	}
	if !service.closed {
		t.Fatalf("the service was not closed after the command")
	}
}

func TestCommandASecondObservationAfterAStopDescribesTheDeviceItFiltered(t *testing.T) {
	// The device-after is scoped to the GPU that was acted on; sending every
	// device would make the UI's "what is left here" question ambiguous on a
	// multi-GPU node.
	waited := 1.0
	fake := &fakeService{termination: &computeDeviceProcessTerminationReport{
		Result: computeDeviceProcessTerminationResult{
			ProcessID:     4124,
			Outcome:       outcomeTerminated,
			Mechanism:     mechanismContainer,
			SignalsSent:   []string{"container stop (SIGTERM, then SIGKILL by the runtime)"},
			Message:       "container 600f20aee466 was stopped and pid 4124 exited 1.0s later",
			WaitedSeconds: &waited,
		},
		DeviceAfter: inspectionOf(otherProcess(func(p *computeDeviceProcess) {
			p.Ownership = ownershipUntrackedByThisNode
			p.TerminationBlocker = nil
		})),
	}}
	handler, sent := handlerWith(t, fake)

	handler.HandleTermination(&platformv1.TerminateComputeDeviceProcessRequest{RequestId: "req-2", ProcessId: 4124})
	handler.Drain(5 * time.Second)

	if len(*sent) != 1 {
		t.Fatalf("messages sent = %d, want 1", len(*sent))
	}
	result := (*sent)[0].GetTerminateComputeDeviceProcessResult()
	if result.GetOutcome() != platformv1.TerminationOutcome_TERMINATION_OUTCOME_TERMINATED {
		t.Fatalf("outcome = %v, want TERMINATED", result.GetOutcome())
	}
	if result.GetMechanism() != platformv1.TerminationMechanism_TERMINATION_MECHANISM_CONTAINER {
		t.Fatalf("mechanism = %v, want CONTAINER", result.GetMechanism())
	}
	if result.GetWaitedSeconds() != 1.0 {
		t.Fatalf("waited seconds = %v, want 1.0", result.GetWaitedSeconds())
	}
	if got := result.GetDeviceAfter().GetProcesses()[0].GetOwnership(); got != platformv1.ComputeDeviceProcessOwnership_COMPUTE_DEVICE_PROCESS_OWNERSHIP_UNTRACKED_BY_THIS_NODE {
		t.Fatalf("device after ownership = %v, want UNTRACKED_BY_THIS_NODE", got)
	}
}

func TestCommandAnObservationThatFailedCarriesAStableCodeAndTheRealReason(t *testing.T) {
	// The code is for the control plane to branch on; the message is for a
	// human. An operator told only "observation-failed" has nothing to act
	// on.
	service := &fakeService{inspectErr: errors.New("NVML init failed: /dev/nvidiactl: no such device")}
	handler, sent := handlerWith(t, service)

	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-3"})
	handler.Drain(5 * time.Second)

	result := (*sent)[0].GetComputeDeviceProcessResult()
	detail := result.GetError()
	if detail.GetCode() != observationFailedCode {
		t.Fatalf("error code = %q, want %q", detail.GetCode(), observationFailedCode)
	}
	if !strings.Contains(detail.GetMessage(), "/dev/nvidiactl") {
		t.Fatalf("error message %q does not carry the provider's reason", detail.GetMessage())
	}
	if !detail.GetRetryable() {
		t.Fatalf("retryable = false, want true")
	}
}

func TestCommandAStopThatTheNodeCouldNotAttemptSaysWhichHalfFailed(t *testing.T) {
	service := &fakeService{terminateErr: errors.New("no provider could be initialised")}
	handler, sent := handlerWith(t, service)

	handler.HandleTermination(&platformv1.TerminateComputeDeviceProcessRequest{RequestId: "req-4", ProcessId: 1})
	handler.Drain(5 * time.Second)

	result := (*sent)[0].GetTerminateComputeDeviceProcessResult()
	if result.GetOutcome() != platformv1.TerminationOutcome_TERMINATION_OUTCOME_UNSPECIFIED {
		t.Fatalf("outcome = %v, want UNSPECIFIED", result.GetOutcome())
	}
	if result.GetError().GetCode() != terminationUnavailableCode {
		t.Fatalf("error code = %q, want %q", result.GetError().GetCode(), terminationUnavailableCode)
	}
	if !strings.Contains(result.GetError().GetMessage(), "no provider could be initialised") {
		t.Fatalf("error message %q does not carry the reason", result.GetError().GetMessage())
	}
}

func TestCommandACommandArrivingWithoutAStreamNeverTouchesTheGPU(t *testing.T) {
	// A handler bound to nothing must not run the command anyway and drop
	// the answer: the control plane's deadline is what tells the operator,
	// and the node must not have acted on a request nobody can be told about.
	handler := NewCommandHandler(ServiceDependencies{}, nil)
	opened := 0
	handler.openService = func() (service, error) {
		opened++
		return &fakeService{}, nil
	}

	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-5"})
	handler.HandleTermination(&platformv1.TerminateComputeDeviceProcessRequest{RequestId: "req-6", ProcessId: 4124})
	handler.Drain(1 * time.Second)

	if opened != 0 {
		t.Fatalf("the handler opened %d service(s) with no stream attached, want 0", opened)
	}
}

func TestCommandAStopInFlightWhenTheStreamEndsCompletesAndSaysSo(t *testing.T) {
	// Detach must not cancel a stop that already sent a signal: the process
	// is dying whether or not anyone is still listening. With no stream left
	// to answer on the result is dropped loudly rather than quietly, and the
	// control plane's deadline is what the operator sees.
	logger, logText := captureLogger()
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	fake := &fakeService{termination: &computeDeviceProcessTerminationReport{
		Result: computeDeviceProcessTerminationResult{
			ProcessID:   4124,
			Outcome:     outcomeTerminated,
			Mechanism:   mechanismSignal,
			SignalsSent: []string{"SIGTERM"},
			Message:     "pid 4124 exited 0.1s after SIGTERM",
		},
	}}
	fake.terminationEntered = make(chan struct{})
	fake.releaseTermination = release
	handler := NewCommandHandler(ServiceDependencies{}, logger)
	handler.openService = func() (service, error) { return fake, nil }
	sent := 0
	handler.Attach(func(context.Context, *platformv1.InferenceNodeMessage) error {
		sent++
		return nil
	})

	handler.HandleTermination(&platformv1.TerminateComputeDeviceProcessRequest{RequestId: "req-7", ProcessId: 4124})
	select {
	case <-fake.terminationEntered:
	case <-time.After(30 * time.Second):
		t.Fatal("the stop never entered the service")
	}
	handler.Detach()
	unblock()
	handler.Drain(5 * time.Second)

	if sent != 0 {
		t.Fatalf("%d result(s) were delivered after detach, want 0", sent)
	}
	if !fake.closed {
		t.Fatalf("the service was not closed after the command")
	}
	if !strings.Contains(logText.String(), "management stream ended") {
		t.Fatalf("log %q does not say the result could not be delivered", logText.String())
	}
}

func TestCommandARequestForOneDeviceAsksTheServiceForOneDevice(t *testing.T) {
	service := &fakeService{inspection: inspectionOf()}
	handler, sent := handlerWith(t, service)

	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-8", ComputeDeviceId: "GPU-b"})
	handler.Drain(5 * time.Second)

	if strings.Join(service.inspectCalls, ";") != "GPU-b" {
		t.Fatalf("inspect calls = %v, want [GPU-b]", service.inspectCalls)
	}
	result := (*sent)[0].GetComputeDeviceProcessResult()
	if len(result.GetProcesses()) != 0 {
		t.Fatalf("processes = %d, want 0", len(result.GetProcesses()))
	}
}

func TestCommandACommandThatCrashesInsideItsTaskIsLoggedAndNotSwallowed(t *testing.T) {
	// The task runs outside the receive loop, so nothing would see the error
	// other than the log; a command that vanished silently is the failure
	// this repository forbids.
	logger, logText := captureLogger()
	handler := NewCommandHandler(ServiceDependencies{}, logger)
	handler.openService = func() (service, error) { return &fakeService{}, nil }
	sent := 0
	handler.Attach(func(context.Context, *platformv1.InferenceNodeMessage) error {
		sent++
		return nil
	})

	handler.start("inspect", func(context.Context, uint64) error {
		return errors.New("mapping broke")
	})
	handler.Drain(1 * time.Second)

	if !strings.Contains(logText.String(), "mapping broke") {
		t.Fatalf("log %q does not carry the command's failure", logText.String())
	}
	if sent != 0 {
		t.Fatalf("%d message(s) sent, want 0", sent)
	}
}

// recordingCapture mirrors the real capture's contract the composition
// root wires (errorreports.CaptureUnexpectedException): it runs the work,
// records the operation and the error only when the work ended with
// anything but a cancellation, and returns the work's error unchanged.
type recordingCapture struct {
	mu         sync.Mutex
	operations []string
	errors     []error
}

func (c *recordingCapture) capture(
	ctx context.Context, operation string, work func(ctx context.Context) error,
) error {
	err := work(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		c.mu.Lock()
		c.operations = append(c.operations, operation)
		c.errors = append(c.errors, err)
		c.mu.Unlock()
	}
	return err
}

func (c *recordingCapture) recorded() ([]string, []error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.operations...), append([]error(nil), c.errors...)
}

// TestCommandAFailingCommandIsCapturedAsAnUnexpectedException pins the
// capture seam: a command runs on its own goroutine outside the management
// stream's receive loop, so the stream's own wrapper never sees what the
// command's work raised — the handler's capture is what turns it into an
// error report, with the operation in the operator's words (GPU, not
// compute device), while the failure is still logged in full and the
// command's error is returned unchanged.
func TestCommandAFailingCommandIsCapturedAsAnUnexpectedException(t *testing.T) {
	cases := []struct {
		what      string
		operation string
	}{
		{"inspect", "inspect this inference node's GPU processes"},
		{"terminate", "stop a GPU process on this inference node"},
	}
	for _, testCase := range cases {
		t.Run(testCase.what, func(t *testing.T) {
			logger, logText := captureLogger()
			handler := NewCommandHandler(ServiceDependencies{}, logger)
			handler.openService = func() (service, error) { return &fakeService{}, nil }
			capture := &recordingCapture{}
			handler.SetUnexpectedExceptionCapture(capture.capture)
			handler.Attach(func(context.Context, *platformv1.InferenceNodeMessage) error { return nil })

			handler.start(testCase.what, func(context.Context, uint64) error {
				return errors.New("mapping broke")
			})
			handler.Drain(1 * time.Second)

			operations, errs := capture.recorded()
			if len(operations) != 1 {
				t.Fatalf("the capture wrapped %d command(s) %v, want exactly the one", len(operations), operations)
			}
			if operations[0] != testCase.operation {
				t.Fatalf("the capture's operation = %q, want %q", operations[0], testCase.operation)
			}
			if errs[0] == nil || errs[0].Error() != "mapping broke" {
				t.Fatalf("the captured error = %v, want the command's own unchanged", errs[0])
			}
			if !strings.Contains(logText.String(), "mapping broke") {
				t.Fatalf("log %q does not carry the command's failure; the capture adds a report, it never replaces the log", logText.String())
			}
		})
	}
}

// TestCommandACommandThatSucceedsIsNotCaptured: the capture wraps failures;
// a command that answered cleanly leaves no error report behind.
func TestCommandACommandThatSucceedsIsNotCaptured(t *testing.T) {
	handler, sent := handlerWith(t, &fakeService{inspection: inspectionOf()})
	capture := &recordingCapture{}
	handler.SetUnexpectedExceptionCapture(capture.capture)

	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-c1"})
	handler.Drain(5 * time.Second)

	if operations, _ := capture.recorded(); len(operations) != 0 {
		t.Fatalf("the capture wrapped %v, want none for a successful command", operations)
	}
	if len(*sent) != 1 {
		t.Fatalf("messages sent = %d, want the inspection's answer", len(*sent))
	}
}

// TestCommandACommandWhoseAnswerCouldNotBeDeliveredIsCaptured is the
// realistic path: the command's work ends with the delivery failure — the
// management stream can end while a command is running — and that failure
// is captured with the inspection's operation, not lost with the goroutine.
func TestCommandACommandWhoseAnswerCouldNotBeDeliveredIsCaptured(t *testing.T) {
	logger, logText := captureLogger()
	handler := NewCommandHandler(ServiceDependencies{}, logger)
	handler.openService = func() (service, error) { return &fakeService{}, nil }
	capture := &recordingCapture{}
	handler.SetUnexpectedExceptionCapture(capture.capture)
	handler.Attach(func(context.Context, *platformv1.InferenceNodeMessage) error {
		return errors.New("the node's connection ended while the answer was being sent")
	})

	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-c2"})
	handler.Drain(5 * time.Second)

	operations, errs := capture.recorded()
	if len(operations) != 1 || operations[0] != "inspect this inference node's GPU processes" {
		t.Fatalf("the capture's operations = %v, want the inspection's own", operations)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "connection ended") {
		t.Fatalf("the captured error = %v, want the delivery failure", errs)
	}
	if !strings.Contains(logText.String(), "connection ended") {
		t.Fatalf("log %q does not carry the delivery failure", logText.String())
	}
}

// gatingService is a fake whose inspection blocks until released: the
// in-flight command shape the drain tests need, deterministic through the
// channel and never a sleep.
type gatingService struct {
	fakeService
	inspectEntered chan struct{}
	release        chan struct{}
}

func (s *gatingService) Inspect(ctx context.Context, computeDeviceID string) (*computeDeviceProcessInspection, error) {
	close(s.inspectEntered)
	<-s.release
	return s.fakeService.Inspect(ctx, computeDeviceID)
}

// TestDrainGatesNewCommandsAndWaitsForTheCancelledToExit pins the defect
// this change fixes: Drain timed out and returned with its WaitGroup wait
// still in flight, and a reconnect's start then called Add against it —
// the documented WaitGroup misuse, which panics the process. The draining
// gate refuses any start after Drain began (the control plane's own
// deadline reports the timeout), the Add sits under the same mutex as the
// gate, and Drain waits for the cancelled commands to exit before it
// returns.
func TestDrainGatesNewCommandsAndWaitsForTheCancelledToExit(t *testing.T) {
	logger, logText := captureLogger()
	fake := &gatingService{
		fakeService:    fakeService{inspection: inspectionOf()},
		inspectEntered: make(chan struct{}),
		release:        make(chan struct{}),
	}
	handler := NewCommandHandler(ServiceDependencies{}, logger)
	handler.openService = func() (service, error) { return fake, nil }
	handler.Attach(func(context.Context, *platformv1.InferenceNodeMessage) error { return nil })

	// One command in flight, parked inside the service.
	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-drain"})
	select {
	case <-fake.inspectEntered:
	case <-time.After(30 * time.Second):
		t.Fatal("the inspection never entered the service")
	}

	// The drain times out with the command parked: the command is
	// cancelled and named, and the drain still WAITS for it to exit.
	drained := make(chan struct{})
	go func() {
		handler.Drain(50 * time.Millisecond)
		close(drained)
	}()
	// The command's cancellation unblocks the service: the release fires
	// because the parked select observes the context ending... or the
	// test releases it; the service's block is the command's lifetime.
	<-time.After(100 * time.Millisecond)
	close(fake.release)
	select {
	case <-drained:
	case <-time.After(30 * time.Second):
		t.Fatal("Drain did not return after the cancelled command exited; it must wait for the exit, bounded")
	}
	if !strings.Contains(logText.String(), "still running when the management stream ended") {
		t.Fatalf("log %q does not name the cancelled command", logText.String())
	}

	// The gate: a command arriving in the dying window — after Drain, before
	// the next connection attaches — is refused, never started. Under the old
	// code this Add raced the still-in-flight Wait and panicked the process;
	// now it never reaches the WaitGroup. No re-Attach happens here: the
	// deliver from the opening Attach is still bound, so only the cancelled
	// liveness can be what refuses.
	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-after-drain"})
	if !strings.Contains(logText.String(), "management stream is ending") {
		t.Fatalf("log %q does not refuse the post-drain command", logText.String())
	}
}

// TestAStaleCommandAnswersOnlyOnTheConnectionThatAsked pins the second
// half of the defect: a cancelled command that ran past its context checks
// once delivered its result onto whichever connection was attached when
// the answer was ready — after a reconnect, the NEW connection received an
// answer to a request it never made. The command's result now belongs to
// the connection that asked for it, identified by the token Attach mints.
func TestAStaleCommandAnswersOnlyOnTheConnectionThatAsked(t *testing.T) {
	logger, logText := captureLogger()
	fake := &gatingService{
		fakeService:    fakeService{inspection: inspectionOf()},
		inspectEntered: make(chan struct{}),
		release:        make(chan struct{}),
	}
	handler := NewCommandHandler(ServiceDependencies{}, logger)
	handler.openService = func() (service, error) { return fake, nil }
	firstSent := 0
	handler.Attach(func(context.Context, *platformv1.InferenceNodeMessage) error {
		firstSent++
		return nil
	})

	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-stale"})
	select {
	case <-fake.inspectEntered:
	case <-time.After(30 * time.Second):
		t.Fatal("the inspection never entered the service")
	}
	// The command belongs to this generation's join; its completion —
	// deliver decision and log line included — is joined on that
	// WaitGroup, never on a Drain of a generation it is not part of.
	firstGeneration := handler.commands
	generationDone := make(chan struct{})
	go func() {
		firstGeneration.Wait()
		close(generationDone)
	}()

	// The stream ends and reconnects while the command is parked: the
	// new connection is a different attachment with a different token.
	handler.Detach()
	secondSent := 0
	handler.Attach(func(context.Context, *platformv1.InferenceNodeMessage) error {
		secondSent++
		return nil
	})

	// The stale command finishes now: its answer must NOT land on the
	// new connection, and the refusal is named in the log. Parked past
	// any context check, it is the deliver-time token guard that must
	// refuse the stale answer.
	close(fake.release)
	select {
	case <-generationDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the stale command never finished its inspection")
	}

	if firstSent != 0 || secondSent != 0 {
		t.Fatalf("deliveries: first connection %d, second connection %d; the stale command's answer must reach neither", firstSent, secondSent)
	}
	if !strings.Contains(logText.String(), "ended (or was replaced)") {
		t.Fatalf("log %q does not name the refused stale delivery", logText.String())
	}
}

// TestAReattachedHandlerAcceptsCommandsAgain pins the reconnect shape the
// hand-rolled latch once broke (issue #78's founding case): a management
// stream drops, closeConnection drains and detaches the handler, the next
// connection attaches again — and from that moment commands must run once
// more. The live defect: the draining flag was set at connection end and
// cleared nowhere, so one reconnect refused every later GPU-process
// inspection forever ("the management stream is ending" while snapshots
// kept flowing on the new connection), and the control plane's 30-second
// deadline was the only answer the operator ever saw. Liveness is now the
// per-connection context Attach mints — it cannot stay stuck.
func TestAReattachedHandlerAcceptsCommandsAgain(t *testing.T) {
	logger, logText := captureLogger()
	fake := &fakeService{inspection: inspectionOf()}
	handler := NewCommandHandler(ServiceDependencies{}, logger)
	handler.openService = func() (service, error) { return fake, nil }

	var mu sync.Mutex
	var answered []*platformv1.InferenceNodeMessage
	deliver := func(_ context.Context, message *platformv1.InferenceNodeMessage) error {
		mu.Lock()
		defer mu.Unlock()
		answered = append(answered, message)
		return nil
	}

	// The first connection's life and end, exactly as closeConnection
	// drives it: attach, drain (the liveness context is cancelled), detach.
	handler.Attach(deliver)
	handler.Drain(1 * time.Second)
	handler.Detach()

	// The next connection attaches: a fresh liveness context, a fresh
	// generation's join, and a command must run once more.
	handler.Attach(deliver)
	handler.HandleInspection(&platformv1.ComputeDeviceProcessRequest{RequestId: "req-reconnected"})
	handler.Drain(5 * time.Second)

	if strings.Contains(logText.String(), "management stream is ending") {
		t.Fatalf("log %q refuses the reconnected command; liveness must re-open on Attach", logText.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(answered) != 1 {
		t.Fatalf("the reconnected handler answered %d message(s), want the inspection's one", len(answered))
	}
	if answered[0].GetComputeDeviceProcessResult().GetRequestId() != "req-reconnected" {
		t.Fatalf("the answer's request id = %q, want req-reconnected",
			answered[0].GetComputeDeviceProcessResult().GetRequestId())
	}
}
