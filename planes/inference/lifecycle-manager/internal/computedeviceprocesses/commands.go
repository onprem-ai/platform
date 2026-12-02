// The management-stream half of compute-device process observation and
// control. Translates contract messages to the
// service and back; nothing here decides anything about GPUs: one
// implementation, two callers, per the operator-surface rule that a CLI and
// a control plane may not grow separate answers.
//
// A stop runs as its own goroutine rather than inside the receive loop.
// SIGTERM followed by a grace period can take as long as the operator asked
// for, and the management stream carries desired state and replica results
// for every other replica on this node. A command that blocks the loop makes
// the whole node look unresponsive while one GPU is being negotiated with,
// which is precisely when an operator is watching for signs of life. A
// command's work therefore also runs outside the management stream's own
// unexpected-exception capture: the capture seam below is the command
// handler's own, wired in the composition root, so a defect inside a
// command goroutine is an error report like any other unexpected failure.

package computedeviceprocesses

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// CommandDrainTimeout is how long an in-flight stop may finish while
// the management stream closes.
const CommandDrainTimeout = 10 * time.Second

// observationFailedCode is the node's answer code when it could not observe
// at all: the code is stable so a control plane can distinguish "no
// occupant" from "the observation failed", and the message keeps whatever
// the provider actually said.
const observationFailedCode = "compute-device-process-observation-failed"

// terminationUnavailableCode is the node's answer code when it could not
// attempt the stop at all (no provider, or the stop path itself failed
// before anything was signalled).
const terminationUnavailableCode = "compute-device-process-termination-unavailable"

// Deliver puts one result message on the management stream the command was
// answered on; the management client provides it. The context is the command's own; a deliverer that must stop when
// the connection ends closes over the connection's context instead.
type Deliver func(ctx context.Context, message *platformv1.InferenceNodeMessage) error

// unexpectedExceptionCapture wraps one command's work: it runs the work,
// records one "unexpected-exception" error report when the work ends with
// anything but a cancellation, and returns the work's error unchanged —
// the command still ends and its failure is still logged in full; only a
// report is added. The same shape as the management client's own capture
// seam (internal/managementstream): a command
// runs on its own goroutine outside the management stream's receive loop,
// so the stream's wrapper around message handling never sees what the
// command's own work raised. Satisfied structurally by a closure over
// errorreports.CaptureUnexpectedException with the domain inference-nodes.
type unexpectedExceptionCapture func(
	ctx context.Context, operation string, work func(ctx context.Context) error,
) error

// SetUnexpectedExceptionCapture attaches the wrapper around every command's
// work; without it the work runs bare — a handler built without the
// error-report machinery behaves as before, never broken.
func (h *CommandHandler) SetUnexpectedExceptionCapture(capture unexpectedExceptionCapture) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unexpectedExceptionCapture = capture
}

// captureCommand runs one command's work under the unexpected-exception
// capture when it is attached; the work's error is returned unchanged
// either way, so the caller's own failure handling is unaffected.
func (h *CommandHandler) captureCommand(
	ctx context.Context, operation string, work func(ctx context.Context) error,
) error {
	h.mu.Lock()
	capture := h.unexpectedExceptionCapture
	h.mu.Unlock()
	if capture == nil {
		return work(ctx)
	}
	return capture(ctx, operation, work)
}

// commandOperation names one command for the unexpected-exception capture,
// in the operator's words: the operation is what the control plane's
// error-report list shows, so it says GPU — the operator's word — where
// this package's own name says compute device (the debug guides' wording
// mapping is authoritative for operator-facing text).
func commandOperation(what string) string {
	switch what {
	case "inspect":
		return "inspect this inference node's GPU processes"
	case "terminate":
		return "stop a GPU process on this inference node"
	default:
		return what
	}
}

// CommandHandler answers the control plane's process commands over the
// management stream. The management client attaches it per connection and
// dispatches ComputeDeviceProcessRequest and
// TerminateComputeDeviceProcessRequest to it; each command runs on its own
// goroutine so the receive loop is never held for a grace period.
type CommandHandler struct {
	deps ServiceDependencies
	// openService opens one service per command; tests
	// replace it with a fake so no test can touch a GPU or a container.
	openService func() (service, error)
	log         *slog.Logger

	mu      sync.Mutex
	deliver Deliver
	// connectionToken identifies the stream connection the handler is
	// attached to: a Deliver is a func and cannot be compared for
	// identity, so each Attach mints a new token and a command carries
	// the one it arrived under — its result answers on that connection
	// or not at all, never on a later one.
	connectionToken            uint64
	unexpectedExceptionCapture unexpectedExceptionCapture
	running                    map[*runningCommand]bool
	// connectionAcceptance is the per-connection context Attach mints
	// and Drain cancels — acceptance IS this context, never a hand-rolled
	// flag beside it. (A cleared-nowhere draining flag is this handler's
	// founding case of the quick-fix audit, issue #78: set at connection
	// end, never re-opened at the next attach, it refused every
	// GPU-process command after one reconnect while snapshots kept
	// flowing.) The gate context is deliberately NOT the commands'
	// execution context: in-flight commands must COMPLETE during the
	// drain window — the drain runs while the connection is still up, so
	// a result that finishes still has a queue to answer on — and only
	// overstayers past the timeout are cancelled, individually, as
	// before. The WaitGroup misuse the gate exists to prevent is the
	// documented one — Add concurrent with an in-flight Wait panics the
	// process — and reading the context under the same mutex as the Add
	// keeps that guarantee: a start that has not yet Added cannot slip
	// past a Drain that already cancelled, because both hold this mutex.
	connectionAcceptance       context.Context
	connectionAcceptanceCancel context.CancelFunc
	// commands is the CURRENT connection generation's join, minted
	// beside the liveness context in Attach: one generation's in-flight
	// commands wait on their own WaitGroup, and a later generation Adds
	// to its own — the reuse-proof spelling, so no start can ever race a
	// still-waiting Wait from an older connection.
	commands *sync.WaitGroup
}

// runningCommand is one in-flight command goroutine, how to cancel it,
// and the stream connection it arrived on: a command's result belongs to
// the connection that asked for it, never to whichever connection happens
// to be attached when the answer is ready.
type runningCommand struct {
	cancel          context.CancelFunc
	connectionToken uint64
}

// NewCommandHandler creates the handler the management client dispatches to.
// A nil logger discards log output.
func NewCommandHandler(deps ServiceDependencies, logger *slog.Logger) *CommandHandler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	deps.Log = logger
	handler := &CommandHandler{
		deps:    deps,
		log:     logger,
		running: map[*runningCommand]bool{},
	}
	handler.openService = func() (service, error) {
		service := newComputeDeviceProcessService(deps)
		if err := service.Open(); err != nil {
			return nil, err
		}
		return service, nil
	}
	return handler
}

// Attach binds this handler to the management stream results travel back
// on, minting the connection's token and its liveness context: every
// command started under this attachment answers on it, a later
// attachment's commands answer on theirs, and the fresh context is what
// re-opens command acceptance after a reconnect — a context minted per
// attachment cannot stay stuck the way a flag cleared nowhere can.
func (h *CommandHandler) Attach(deliver Deliver) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.deliver = deliver
	h.connectionToken++
	if h.connectionAcceptanceCancel != nil {
		// Defensive only: the real lifecycle drains before the next
		// attach. Cancelling a superseded context leaks nothing.
		h.connectionAcceptanceCancel()
	}
	h.connectionAcceptance, h.connectionAcceptanceCancel = context.WithCancel(context.Background())
	h.commands = &sync.WaitGroup{}
}

// Detach unbinds at stream end. A command arriving after this cannot be
// answered, so it is logged; the control plane's own deadline says so to the
// operator.
func (h *CommandHandler) Detach() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.deliver = nil
}

// Drain lets an in-flight stop finish, then cancels what did not. A stop
// that is cancelled mid-grace has already sent SIGTERM, so ending the
// connection does not undo it and the operator is told what was attempted
// rather than left with a UI spinner that simply disappears.
func (h *CommandHandler) Drain(timeout time.Duration) {
	// The gate goes up under the same mutex start reads, BEFORE any wait:
	// a start that has not yet Added cannot slip past a Wait that is
	// about to run, and a start that already Added is what the wait is
	// for. The Add itself moved under the mutex for the same reason. The
	// gate is the acceptance context's cancellation: every later start is
	// refused, in-flight commands are untouched (they complete and answer
	// while the connection is still up), and the next Attach mints a
	// fresh context, which is the gate re-opening.
	h.mu.Lock()
	if h.connectionAcceptanceCancel != nil {
		h.connectionAcceptanceCancel()
	}
	commands := h.commands
	running := len(h.running)
	h.mu.Unlock()
	if running == 0 {
		return
	}
	done := make(chan struct{})
	go func() {
		if commands != nil {
			commands.Wait()
		}
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(timeout):
	}
	h.mu.Lock()
	stillRunning := make([]*runningCommand, 0, len(h.running))
	for command := range h.running {
		stillRunning = append(stillRunning, command)
	}
	h.mu.Unlock()
	for _, command := range stillRunning {
		command.cancel()
	}
	if len(stillRunning) > 0 {
		h.log.Warn(fmt.Sprintf(
			"%d compute-device process command(s) were still running when the management stream ended; they were cancelled and the control plane reports the command as timed out",
			len(stillRunning)))
	}
	// The cancelled commands are waited for, bounded by the same timeout
	// again: a command past its context checks can otherwise carry its
	// stale answer onto the NEXT connection, and Drain returning with
	// goroutines still in flight is exactly the state the gate exists to
	// make safe. A command that ignores cancellation entirely keeps this
	// wait bounded — it is named in the log above, and no later start can
	// race this still-waiting WaitGroup because a later generation Adds
	// to its own, minted fresh at its Attach.
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// HandleInspection answers a process observation without blocking the
// receive loop. A command arriving with no stream attached is dropped with a
// warning rather than answered into the void: the node must not act on a
// request nobody can be told about.
func (h *CommandHandler) HandleInspection(request *platformv1.ComputeDeviceProcessRequest) {
	if !h.hasDeliver() {
		h.log.Warn("Ignoring compute-device process inspection: this inference node has no open management stream to answer on",
			"request_id", request.GetRequestId())
		return
	}
	device := request.GetComputeDeviceId()
	shownDevice := device
	if shownDevice == "" {
		shownDevice = "all"
	}
	h.log.Info("Control-plane process inspection requested",
		"request_id", request.GetRequestId(), "device", shownDevice)
	requestID := request.GetRequestId()
	h.start("inspect", func(ctx context.Context, connectionToken uint64) error {
		return h.answerInspection(ctx, requestID, device, connectionToken)
	})
}

// HandleTermination answers a stop request without holding the loop for the
// grace period.
func (h *CommandHandler) HandleTermination(request *platformv1.TerminateComputeDeviceProcessRequest) {
	if !h.hasDeliver() {
		h.log.Warn("Ignoring the request to stop compute-device process: this inference node has no open management stream to answer on",
			"pid", request.GetProcessId(), "request_id", request.GetRequestId())
		return
	}
	reason := redaction.RedactSensitiveText(request.GetReason(), redaction.DefaultTextLimit)
	if reason == "" {
		reason = "none given"
	}
	h.log.Info("Control-plane request to stop compute-device process",
		"pid", request.GetProcessId(), "request_id", request.GetRequestId(),
		"force", request.GetForce(), "reason", reason)
	requestID := request.GetRequestId()
	processID := int(request.GetProcessId())
	force := request.GetForce()
	rawReason := request.GetReason()
	termGrace := defaultTermGraceSeconds
	if request.GetTermGrace() != nil {
		termGrace = durationSeconds(request.GetTermGrace())
	}
	killGrace := defaultKillGraceSeconds
	if request.GetKillGrace() != nil {
		killGrace = durationSeconds(request.GetKillGrace())
	}
	h.start("terminate", func(ctx context.Context, connectionToken uint64) error {
		return h.answerTermination(ctx, requestID, processID, force, rawReason, termGrace, killGrace, connectionToken)
	})
}

func (h *CommandHandler) hasDeliver() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deliver != nil
}

// start runs one command on its own goroutine: the goroutine is tracked so
// Drain can wait for it, the
// work runs under the unexpected-exception capture when one is attached,
// and an error other than cancellation is logged in full — a command that
// vanished silently is the failure this repository forbids.
func (h *CommandHandler) start(what string, work func(ctx context.Context, connectionToken uint64) error) {
	h.mu.Lock()
	// The acceptance gate: a command whose connection is no longer
	// accepting work — cancelled or absent — is refused, never started;
	// the control plane's own deadline reports the timeout, and this side
	// never races the drain's WaitGroup.
	if h.connectionAcceptance == nil || h.connectionAcceptance.Err() != nil {
		h.mu.Unlock()
		h.log.Warn(fmt.Sprintf(
			"Ignoring compute-device process command %q: this inference node's management stream is ending, so the command would start against a connection that cannot be answered", what))
		return
	}
	// The command's own lifecycle, deliberately not a child of the
	// acceptance context: the gate refuses starts, it never cancels work
	// in flight — those complete through the drain window, and only
	// overstayers past the timeout are cancelled, here.
	ctx, cancel := context.WithCancel(context.Background())
	command := &runningCommand{cancel: cancel, connectionToken: h.connectionToken}
	h.running[command] = true
	// The Add sits under the mutex with the gate: Drain's wait goroutine
	// is spawned after Drain's unlock, so every Add it can observe has
	// happened before it, and none can arrive after it.
	h.commands.Add(1)
	h.mu.Unlock()
	go func() {
		defer h.commands.Done()
		defer func() {
			h.mu.Lock()
			delete(h.running, command)
			h.mu.Unlock()
		}()
		if err := h.captureCommand(ctx, commandOperation(what), func(ctx context.Context) error {
			return work(ctx, command.connectionToken)
		}); err != nil {
			if errors.Is(err, context.Canceled) {
				// Drain cancelled this command and already said so; the
				// control plane reports it as timed out.
				return
			}
			h.log.Error("Compute-device process command failed outside the request path",
				"command", what, "error", err.Error())
		}
	}()
}

// answerInspection opens one service, inspects, and answers: the
// observation's failure IS the answer —
// a stable code plus the complete reason, so an operator told
// "observation-failed" has something to act on.
func (h *CommandHandler) answerInspection(ctx context.Context, requestID, computeDeviceID string, connectionToken uint64) error {
	service, err := h.openService()
	if err != nil {
		h.log.Error("Compute-device process inspection failed", "error", err.Error())
		return h.deliverInspectionError(ctx, requestID, err, connectionToken)
	}
	defer h.closeService(service)
	inspection, err := service.Inspect(ctx, computeDeviceID)
	if err != nil {
		h.log.Error("Compute-device process inspection failed", "error", err.Error())
		return h.deliverInspectionError(ctx, requestID, err, connectionToken)
	}
	message, err := inspectionMessage(requestID, inspection, nil, nil)
	if err != nil {
		return err
	}
	return h.deliverResult(ctx, message, connectionToken)
}

// answerTermination opens one service, stops, and answers.
func (h *CommandHandler) answerTermination(
	ctx context.Context,
	requestID string,
	processID int,
	force bool,
	reason string,
	termGrace, killGrace float64,
	connectionToken uint64,
) error {
	service, err := h.openService()
	if err != nil {
		h.log.Error("Stopping compute-device process failed outside the result path",
			"pid", processID, "error", err.Error())
		return h.deliverTerminationError(ctx, requestID, processID, err, connectionToken)
	}
	defer h.closeService(service)
	report, err := service.Terminate(ctx, terminationRequest{
		ProcessID:        processID,
		Force:            force,
		Reason:           reason,
		TermGraceSeconds: termGrace,
		KillGraceSeconds: killGrace,
	})
	if err != nil {
		h.log.Error("Stopping compute-device process failed outside the result path",
			"pid", processID, "error", err.Error())
		return h.deliverTerminationError(ctx, requestID, processID, err, connectionToken)
	}
	message, err := terminationResultMessage(requestID, processID, report, nil)
	if err != nil {
		return err
	}
	return h.deliverResult(ctx, message, connectionToken)
}

func (h *CommandHandler) closeService(service service) {
	if err := service.Close(); err != nil {
		h.log.Warn("could not close the compute-device process service", "error", err.Error())
	}
}

func (h *CommandHandler) deliverInspectionError(ctx context.Context, requestID string, err error, connectionToken uint64) error {
	observedAt := time.Now().UTC()
	message, messageErr := inspectionMessage(requestID, nil, &observedAt, errorDetail(observationFailedCode, err, true))
	if messageErr != nil {
		return messageErr
	}
	return h.deliverResult(ctx, message, connectionToken)
}

func (h *CommandHandler) deliverTerminationError(ctx context.Context, requestID string, processID int, err error, connectionToken uint64) error {
	message, messageErr := terminationResultMessage(requestID, processID, nil, errorDetail(terminationUnavailableCode, err, false))
	if messageErr != nil {
		return messageErr
	}
	return h.deliverResult(ctx, message, connectionToken)
}

// deliverResult puts one result on the stream, or says loudly that it could
// not: the management stream can end while a command is running, and a
// result dropped quietly is a result the control plane waits out.
func (h *CommandHandler) deliverResult(ctx context.Context, message *platformv1.InferenceNodeMessage, connectionToken uint64) error {
	h.mu.Lock()
	currentDeliver := h.deliver
	currentToken := h.connectionToken
	h.mu.Unlock()
	// The command's result belongs to the connection that asked for it.
	// The stream ended, or ended and was replaced by a reconnect: either
	// way this result has no listener on the connection it was asked
	// through, and delivering it onto whichever connection is attached
	// now would answer a request the new connection never made.
	if currentDeliver == nil || currentToken != connectionToken {
		h.log.Warn("A compute-device process result could not be delivered: the management stream ended (or was replaced) while the command was running",
			"payload", resultPayloadName(message))
		return nil
	}
	return currentDeliver(ctx, message)
}

func resultPayloadName(message *platformv1.InferenceNodeMessage) string {
	switch message.GetPayload().(type) {
	case *platformv1.InferenceNodeMessage_ComputeDeviceProcessResult:
		return "compute_device_process_result"
	case *platformv1.InferenceNodeMessage_TerminateComputeDeviceProcessResult:
		return "terminate_compute_device_process_result"
	default:
		return "unknown"
	}
}

// inspectionMessage builds the InferenceNodeMessage carrying one inspection
// (or its failure). Exactly
// one of inspection / observedAt / errorDetail is set on each path.
func inspectionMessage(
	requestID string,
	inspection *computeDeviceProcessInspection,
	observedAt *time.Time,
	errorDetail *platformv1.ErrorDetail,
) (*platformv1.InferenceNodeMessage, error) {
	result, err := encodeInspection(requestID, inspection, observedAt, errorDetail)
	if err != nil {
		return nil, err
	}
	return &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		Payload:   &platformv1.InferenceNodeMessage_ComputeDeviceProcessResult{ComputeDeviceProcessResult: result},
	}, nil
}

// encodeInspection maps one inspection to the contract message.
func encodeInspection(
	requestID string,
	inspection *computeDeviceProcessInspection,
	observedAt *time.Time,
	errorDetail *platformv1.ErrorDetail,
) (*platformv1.ComputeDeviceProcessResult, error) {
	result := &platformv1.ComputeDeviceProcessResult{RequestId: requestID}
	observed := observedAt
	if inspection != nil {
		observed = &inspection.ObservedAt
	}
	if observed != nil {
		result.ObservedAt = timestamppb.New(observed.UTC())
	}
	if inspection != nil {
		for _, process := range inspection.Processes {
			encoded, err := encodeProcess(process)
			if err != nil {
				return nil, err
			}
			result.Processes = append(result.Processes, encoded)
		}
		result.SourceNotes = append(result.SourceNotes, inspection.SourceNotes...)
		result.EvidenceSources = append(result.EvidenceSources, inspection.EvidenceSources...)
	}
	if errorDetail != nil {
		result.Error = errorDetail
	}
	return result, nil
}

// encodeProcess maps one attributed occupant to the contract message.
// Absent and zero are different
// facts here: a driver that would not say, and a process legitimately
// holding no measured device memory.
func encodeProcess(process computeDeviceProcess) (*platformv1.ComputeDeviceProcess, error) {
	attribution, err := attributionProto(process.Attribution)
	if err != nil {
		return nil, err
	}
	ownership, err := ownershipProto(process.Ownership)
	if err != nil {
		return nil, err
	}
	encoded := &platformv1.ComputeDeviceProcess{
		ComputeDeviceId: process.ComputeDeviceID,
		Attribution:     attribution,
		//nolint:gosec // Linux pids are bounded by pid_max (at most 4194304), far below uint32, so the conversion cannot overflow.
		ProcessId:                 uint32(process.ProcessID),
		ReportedProcessName:       stringOrEmpty(process.ReportedProcessName),
		EffectiveUserName:         stringOrEmpty(process.EffectiveUserName),
		CommandLine:               stringOrEmpty(process.CommandLine),
		ContainerId:               stringOrEmpty(process.ContainerID),
		ContainerName:             stringOrEmpty(process.ContainerName),
		ContainerState:            stringOrEmpty(process.ContainerState),
		InferenceServiceReplicaId: stringOrEmpty(process.InferenceServiceReplicaID),
		Ownership:                 ownership,
		OwnershipEvidence:         process.OwnershipEvidence,
		TerminationBlocker:        stringOrEmpty(process.TerminationBlocker),
		ForceOverridable:          process.ForceOverridable,
	}
	if process.UsedDeviceMemoryBytes != nil {
		encoded.UsedDeviceMemoryBytes = process.UsedDeviceMemoryBytes
	}
	if process.EffectiveUID != nil {
		//nolint:gosec // kernel UIDs are uint32 values by definition, so a UID parsed from /proc always fits.
		value := uint32(*process.EffectiveUID)
		encoded.EffectiveUid = &value
	}
	if process.ParentProcessID != nil {
		//nolint:gosec // Linux pids are bounded by pid_max (at most 4194304), far below uint32, so the conversion cannot overflow.
		value := uint32(*process.ParentProcessID)
		encoded.ParentProcessId = &value
	}
	if process.StartedAt != nil {
		encoded.StartedAt = timestamppb.New(process.StartedAt.UTC())
	}
	return encoded, nil
}

// terminationResultMessage builds the InferenceNodeMessage carrying one stop
// result (or its failure).
func terminationResultMessage(
	requestID string,
	processID int,
	report *computeDeviceProcessTerminationReport,
	errorDetail *platformv1.ErrorDetail,
) (*platformv1.InferenceNodeMessage, error) {
	encoded := &platformv1.TerminateComputeDeviceProcessResult{
		RequestId: requestID,
		//nolint:gosec // the pid arrived as a uint32 in the contract message and was only widened to int, so narrowing back is lossless.
		ProcessId: uint32(processID),
	}
	if report != nil {
		outcome, err := outcomeProto(report.Result.Outcome)
		if err != nil {
			return nil, err
		}
		mechanism, err := mechanismProto(report.Result.Mechanism)
		if err != nil {
			return nil, err
		}
		encoded.Outcome = outcome
		encoded.Mechanism = mechanism
		encoded.SignalsSent = append(encoded.SignalsSent, report.Result.SignalsSent...)
		encoded.Message = report.Result.Message
		encoded.Note = stringOrEmpty(report.Result.Note)
		if report.Result.WaitedSeconds != nil {
			encoded.WaitedSeconds = report.Result.WaitedSeconds
		}
		if report.DeviceAfter != nil {
			deviceAfter, err := encodeInspection(requestID, report.DeviceAfter, nil, nil)
			if err != nil {
				return nil, err
			}
			encoded.DeviceAfter = deviceAfter
		}
	}
	if errorDetail != nil {
		encoded.Error = errorDetail
	}
	return &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		Payload:   &platformv1.InferenceNodeMessage_TerminateComputeDeviceProcessResult{TerminateComputeDeviceProcessResult: encoded},
	}, nil
}

// errorDetail carries a stable code plus the complete reason, with secrets
// removed. The whole error text
// survives redaction because an operator reading "the NVML binding failed"
// cannot act on it, while "NVML init failed: /dev/nvidiactl not found" tells
// them the driver is not loaded; Go errors carry their context in the text
// itself, so nothing is prefixed.
func errorDetail(code string, err error, retryable bool) *platformv1.ErrorDetail {
	return &platformv1.ErrorDetail{
		Code:      code,
		Message:   redaction.RedactSensitiveText(err.Error(), redaction.DefaultTextLimit),
		Retryable: retryable,
	}
}

// The domain-to-contract enum maps. Each maps by name and refuses an
// unknown name loudly, so a wrong vocabulary fails here instead of silently
// mapping to the contract's zero value.

func attributionProto(attribution DeviceProcessAttribution) (platformv1.DeviceProcessAttribution, error) {
	switch attribution {
	case AttributionCompute:
		return platformv1.DeviceProcessAttribution_DEVICE_PROCESS_ATTRIBUTION_COMPUTE, nil
	case AttributionMPSCompute:
		return platformv1.DeviceProcessAttribution_DEVICE_PROCESS_ATTRIBUTION_MPS_COMPUTE, nil
	case AttributionGraphics:
		return platformv1.DeviceProcessAttribution_DEVICE_PROCESS_ATTRIBUTION_GRAPHICS, nil
	default:
		return 0, fmt.Errorf("the compute-device process carries the unknown attribution %q", attribution)
	}
}

func ownershipProto(ownership computeDeviceProcessOwnership) (platformv1.ComputeDeviceProcessOwnership, error) {
	switch ownership {
	case ownershipManagedByThisNode:
		return platformv1.ComputeDeviceProcessOwnership_COMPUTE_DEVICE_PROCESS_OWNERSHIP_MANAGED_BY_THIS_NODE, nil
	case ownershipUntrackedByThisNode:
		return platformv1.ComputeDeviceProcessOwnership_COMPUTE_DEVICE_PROCESS_OWNERSHIP_UNTRACKED_BY_THIS_NODE, nil
	case ownershipOtherNode:
		return platformv1.ComputeDeviceProcessOwnership_COMPUTE_DEVICE_PROCESS_OWNERSHIP_OTHER_NODE, nil
	case ownershipOtherUser:
		return platformv1.ComputeDeviceProcessOwnership_COMPUTE_DEVICE_PROCESS_OWNERSHIP_OTHER_USER, nil
	case ownershipNotVisible:
		return platformv1.ComputeDeviceProcessOwnership_COMPUTE_DEVICE_PROCESS_OWNERSHIP_NOT_VISIBLE, nil
	default:
		return 0, fmt.Errorf("the compute-device process carries the unknown ownership %q", ownership)
	}
}

func outcomeProto(outcome terminationOutcome) (platformv1.TerminationOutcome, error) {
	switch outcome {
	case outcomeTerminated:
		return platformv1.TerminationOutcome_TERMINATION_OUTCOME_TERMINATED, nil
	case outcomeAlreadyGone:
		return platformv1.TerminationOutcome_TERMINATION_OUTCOME_ALREADY_GONE, nil
	case outcomeRefused:
		return platformv1.TerminationOutcome_TERMINATION_OUTCOME_REFUSED, nil
	case outcomeFailed:
		return platformv1.TerminationOutcome_TERMINATION_OUTCOME_FAILED, nil
	default:
		return 0, fmt.Errorf("the compute-device process termination carries the unknown outcome %q", outcome)
	}
}

func mechanismProto(mechanism terminationMechanism) (platformv1.TerminationMechanism, error) {
	switch mechanism {
	case mechanismNone:
		return platformv1.TerminationMechanism_TERMINATION_MECHANISM_NONE, nil
	case mechanismSignal:
		return platformv1.TerminationMechanism_TERMINATION_MECHANISM_SIGNAL, nil
	case mechanismContainer:
		return platformv1.TerminationMechanism_TERMINATION_MECHANISM_CONTAINER, nil
	default:
		return 0, fmt.Errorf("the compute-device process termination carries the unknown mechanism %q", mechanism)
	}
}

func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func durationSeconds(duration *durationpb.Duration) float64 {
	return duration.AsDuration().Seconds()
}
