// Stopping a process that holds a GPU, and saying precisely what happened.
//
// Vendor-independent by construction: once a provider has named a pid, the
// stop is an ordinary signal, and a vendor-specific terminator would be a
// second place to get the safety rules wrong.
//
// Three rules hold this together. Only a process a device actually reported
// may be stopped (the service enforces that before calling here; an
// arbitrary pid is not GPU cleanup, it is kill(1) with extra steps). Force
// overrides policy, never arithmetic: a tracked replica is a policy call the
// operator is entitled to overrule, while a kernel thread, this service's
// own process, and a pid /proc cannot see are not policy — the last one may
// already belong to an unrelated process, and the number gives no warning.
// And a signal is not a death: every result says which signals were actually
// delivered and what was found afterwards, because the operator's question
// is "is my GPU free now", not "did the tool run".

package computedeviceprocesses

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
)

// The grace and polling defaults.
const (
	defaultTermGraceSeconds = 10.0
	defaultKillGraceSeconds = 10.0
	defaultPollIntervalSecs = 0.2
)

// containerStopClient is the part of the container runtime this module
// needs: stop one container. It is typed against the Go Docker client's own
// method so the real client satisfies it directly, and a test can
// substitute a fake to prove which mechanism was chosen without
// a daemon.
type containerStopClient interface {
	StopContainer(ctx context.Context, containerID string, timeoutSeconds float64) error
}

// terminationOptions is one stop attempt's parameters; zero values mean
// the defaults above.
type terminationOptions struct {
	Force            bool
	TermGraceSeconds float64
	KillGraceSeconds float64
	PollIntervalSecs float64
	ProcRoot         string
	ContainerClient  containerStopClient
}

// terminateComputeProcess stops the process by whichever mechanism can
// actually reach it. A
// process this node cannot signal is not necessarily unstoppable: an engine
// inside a container runs as root whatever the node's service account is,
// and the container runtime will stop it over the socket this node already
// uses to run containers — no new privilege, and no privileged helper that
// does not exist yet. So the container is tried first when there is one, and
// the signal is the fallback rather than the alternative.
//
// The returned error is only context cancellation; every failure to stop is
// part of the result, because the operator's question is what happened, not
// merely whether the call returned.
func terminateComputeProcess(
	ctx context.Context,
	process computeDeviceProcess,
	options terminationOptions,
) (computeDeviceProcessTerminationResult, error) {
	termGrace := options.TermGraceSeconds
	if termGrace <= 0 {
		termGrace = defaultTermGraceSeconds
	}
	killGrace := options.KillGraceSeconds
	if killGrace <= 0 {
		killGrace = defaultKillGraceSeconds
	}
	pollInterval := options.PollIntervalSecs
	if pollInterval <= 0 {
		pollInterval = defaultPollIntervalSecs
	}
	procRoot := options.ProcRoot
	if procRoot == "" {
		procRoot = defaultProcRoot
	}

	if refusal := terminationRefusal(process, options.Force); refusal != nil {
		return computeDeviceProcessTerminationResult{
			ProcessID: process.ProcessID,
			Outcome:   outcomeRefused,
			// A refusal never delivered anything, so the mechanism
			// is none.
			Mechanism: mechanismNone,
			Message:   *refusal,
		}, nil
	}

	if process.ContainerID != nil && options.ContainerClient != nil {
		return stopThroughContainer(ctx, process, options.ContainerClient, procRoot, termGrace, killGrace, pollInterval)
	}

	return stopBySignal(ctx, process, procRoot, termGrace, killGrace, pollInterval)
}

// stopThroughContainer stops the container that holds this process.
// Docker's own stop is
// SIGTERM followed by SIGKILL after the timeout, so the grace period the
// operator asked for is passed through rather than reimplemented — two kill
// timers on one container produce a race about which one won.
func stopThroughContainer(
	ctx context.Context,
	process computeDeviceProcess,
	client containerStopClient,
	procRoot string,
	termGrace, killGrace, pollInterval float64,
) (computeDeviceProcessTerminationResult, error) {
	containerID := ""
	if process.ContainerID != nil {
		containerID = *process.ContainerID
	}
	// Docker's own stop takes whole seconds, and a zero timeout is an
	// immediate kill: the grace is rounded up to at least one second.
	timeoutSeconds := math.Max(1, math.Round(termGrace))
	if err := client.StopContainer(ctx, containerID, timeoutSeconds); err != nil {
		containerFailure := fmt.Sprintf("stopping container %s failed: %v. ", shortContainerID(containerID), err)
		if process.EffectiveUID != nil && *process.EffectiveUID == os.Geteuid() {
			// The signal is attempted next rather than skipped: a daemon that
			// said no and a kernel that might not are two facts the operator
			// needs in order to decide what to do.
			signalResult, signalErr := terminateComputeProcess(ctx, process, terminationOptions{
				Force:            true,
				TermGraceSeconds: termGrace,
				KillGraceSeconds: killGrace,
				PollIntervalSecs: pollInterval,
				ProcRoot:         procRoot,
			})
			if signalErr != nil {
				return computeDeviceProcessTerminationResult{}, signalErr
			}
			signalResult.Message = containerFailure + signalResult.Message
			signalResult.Mechanism = mechanismSignal
			return signalResult, nil
		}
		return computeDeviceProcessTerminationResult{
			ProcessID: process.ProcessID,
			Outcome:   outcomeFailed,
			Mechanism: mechanismContainer,
			Message: fmt.Sprintf(
				"%spid %d runs as uid %s and this service account is uid %d, so no signal can be sent from here either. Nothing was stopped",
				containerFailure, process.ProcessID, uidText(process.EffectiveUID), os.Geteuid()),
		}, nil
	}

	gone, waited, err := waitForExit(ctx, process.ProcessID, killGrace, pollInterval, procRoot)
	if err != nil {
		return computeDeviceProcessTerminationResult{}, err
	}
	signals := []string{"container stop (SIGTERM, then SIGKILL by the runtime)"}
	if gone {
		return computeDeviceProcessTerminationResult{
			ProcessID:     process.ProcessID,
			Outcome:       outcomeTerminated,
			Mechanism:     mechanismContainer,
			SignalsSent:   signals,
			WaitedSeconds: &waited,
			Message: fmt.Sprintf(
				"container %s was stopped and pid %d exited %.1fs later",
				shortContainerID(containerID), process.ProcessID, waited),
		}, nil
	}
	return computeDeviceProcessTerminationResult{
		ProcessID:     process.ProcessID,
		Outcome:       outcomeFailed,
		Mechanism:     mechanismContainer,
		SignalsSent:   signals,
		WaitedSeconds: &waited,
		Message: fmt.Sprintf(
			"container %s was told to stop and pid %d is still running %.1fs later. Either the container restarted itself (check its restart policy) or the process is wedged in the kernel; see /proc/%d/stack",
			shortContainerID(containerID), process.ProcessID, waited, process.ProcessID),
	}, nil
}

// stopBySignal delivers SIGTERM then SIGKILL, weighing what happened after
// each.
func stopBySignal(
	ctx context.Context,
	process computeDeviceProcess,
	procRoot string,
	termGrace, killGrace, pollInterval float64,
) (computeDeviceProcessTerminationResult, error) {
	// The identity gate before SIGTERM: the process evidence carries the
	// start identity the device sample read, and a pid that no longer
	// carries it names a different process now — signalling it would stop
	// an unrelated process, the exact hazard this tool's own not-visible
	// refusal names. An unreadable current identity with a live pid (the
	// sample was stale) is a reuse until proven otherwise.
	if refusal := signalIdentityRefusal(process, procRoot, "signalled"); refusal != nil {
		return *refusal, nil
	}
	if err := signalProcess(process.ProcessID, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return computeDeviceProcessTerminationResult{
				ProcessID: process.ProcessID,
				Mechanism: mechanismSignal,
				Outcome:   outcomeAlreadyGone,
				Message: fmt.Sprintf(
					"pid %d was gone before the signal was sent; nothing was stopped. The device may still show its memory until the driver context is released",
					process.ProcessID),
			}, nil
		}
		if errors.Is(err, syscall.EPERM) {
			return computeDeviceProcessTerminationResult{
				ProcessID: process.ProcessID,
				Mechanism: mechanismSignal,
				Outcome:   outcomeFailed,
				Message: fmt.Sprintf(
					"SIGTERM to pid %d failed: %v. This node's service account is uid %d and the target reported uid %s; the kernel refuses signals across owners. Stop it as that account or install the privileged helper this node does not yet have",
					process.ProcessID, err, os.Geteuid(), uidText(process.EffectiveUID)),
			}, nil
		}
		return computeDeviceProcessTerminationResult{
			ProcessID: process.ProcessID,
			Mechanism: mechanismSignal,
			Outcome:   outcomeFailed,
			Message: fmt.Sprintf(
				"SIGTERM to pid %d failed%s: %v",
				process.ProcessID, errnoSuffix(err), err),
		}, nil
	}

	exited, waited, err := waitForExit(ctx, process.ProcessID, termGrace, pollInterval, procRoot)
	if err != nil {
		return computeDeviceProcessTerminationResult{}, err
	}
	if exited {
		return computeDeviceProcessTerminationResult{
			ProcessID:     process.ProcessID,
			Outcome:       outcomeTerminated,
			Mechanism:     mechanismSignal,
			SignalsSent:   []string{"SIGTERM"},
			WaitedSeconds: &waited,
			Message:       fmt.Sprintf("pid %d exited %.1fs after SIGTERM", process.ProcessID, waited),
			Note:          zombieNote(procRoot, process.ProcessID),
		}, nil
	}

	signalsSent := []string{"SIGTERM"}
	if err := signalProcess(process.ProcessID, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return computeDeviceProcessTerminationResult{
				ProcessID:     process.ProcessID,
				Mechanism:     mechanismSignal,
				Outcome:       outcomeTerminated,
				SignalsSent:   signalsSent,
				WaitedSeconds: &waited,
				Message: fmt.Sprintf(
					"pid %d exited between the SIGTERM deadline and the SIGKILL attempt",
					process.ProcessID),
			}, nil
		}
		if errors.Is(err, syscall.EPERM) {
			return computeDeviceProcessTerminationResult{
				ProcessID:     process.ProcessID,
				Mechanism:     mechanismSignal,
				Outcome:       outcomeFailed,
				SignalsSent:   signalsSent,
				WaitedSeconds: &waited,
				Message: fmt.Sprintf(
					"pid %d survived SIGTERM for %.1fs and SIGKILL then failed: %v",
					process.ProcessID, waited, err),
			}, nil
		}
		return computeDeviceProcessTerminationResult{
			ProcessID:     process.ProcessID,
			Mechanism:     mechanismSignal,
			Outcome:       outcomeFailed,
			SignalsSent:   signalsSent,
			WaitedSeconds: &waited,
			Message: fmt.Sprintf(
				"SIGKILL to pid %d failed%s: %v",
				process.ProcessID, errnoSuffix(err), err),
		}, nil
	}
	// The identity gate before SIGKILL: the term grace spanned seconds,
	// and the pid may have died and been reused within it.
	if refusal := signalIdentityRefusal(process, procRoot, "killed"); refusal != nil {
		return *refusal, nil
	}
	signalsSent = append(signalsSent, "SIGKILL")

	killed, killedWaited, err := waitForExit(ctx, process.ProcessID, killGrace, pollInterval, procRoot)
	if err != nil {
		return computeDeviceProcessTerminationResult{}, err
	}
	totalWaited := waited + killedWaited
	if killed {
		return computeDeviceProcessTerminationResult{
			ProcessID:     process.ProcessID,
			Outcome:       outcomeTerminated,
			Mechanism:     mechanismSignal,
			SignalsSent:   signalsSent,
			WaitedSeconds: &totalWaited,
			Message: fmt.Sprintf(
				"pid %d ignored SIGTERM for %.1fs and exited %.1fs after SIGKILL",
				process.ProcessID, waited, killedWaited),
			Note: zombieNote(procRoot, process.ProcessID),
		}, nil
	}

	return computeDeviceProcessTerminationResult{
		ProcessID:     process.ProcessID,
		Outcome:       outcomeFailed,
		Mechanism:     mechanismSignal,
		SignalsSent:   signalsSent,
		WaitedSeconds: &totalWaited,
		Message: fmt.Sprintf(
			"pid %d is still running %.1fs after SIGTERM and SIGKILL. A process that survives SIGKILL is stuck in the kernel, usually in uninterruptible I/O (state D) on a device or a mount that is not answering; see /proc/%d/stack, and note that it can only be cleared by whatever it is waiting on",
			process.ProcessID, totalWaited, process.ProcessID),
	}, nil
}

// terminationRefusal decides whether the stop is refused before any signal
// is considered. Ordering matters: the
// refusal and the signal never disagree, because nothing is sent to a pid
// this module has decided it must not touch.
func terminationRefusal(process computeDeviceProcess, force bool) *string {
	if process.TerminationBlocker == nil {
		return nil
	}
	if force && process.ForceOverridable {
		return nil
	}
	blocker := *process.TerminationBlocker
	if !force {
		if process.ForceOverridable {
			return stringPointer(fmt.Sprintf("nothing was signalled. %s Pass --force to stop it anyway.", blocker))
		}
		return stringPointer(fmt.Sprintf("nothing was signalled, and no flag changes this: %s", blocker))
	}
	return stringPointer(fmt.Sprintf("nothing was signalled, and --force does not apply here. %s", blocker))
}

// waitForExit polls until the process has actually finished. Two states
// count as finished: the pid gone
// (ESRCH from the signal-0 probe), and a state of Z, meaning it exited and
// is waiting to be reaped — which is the normal end for a process this node
// started directly, since nothing adopts and waits on a grandchild. Counting
// a zombie as alive would report a successfully stopped engine as
// unkillable, and the device memory it holds is already released by then.
func waitForExit(ctx context.Context, processID int, deadlineSeconds, pollIntervalSeconds float64, procRoot string) (bool, float64, error) {
	startedAt := time.Now()
	for {
		if !processPresent(procRoot, processID) {
			return true, elapsedSeconds(startedAt), nil
		}
		if elapsedSeconds(startedAt) >= deadlineSeconds {
			return false, elapsedSeconds(startedAt), nil
		}
		select {
		case <-ctx.Done():
			return false, elapsedSeconds(startedAt), ctx.Err()
		case <-time.After(time.Duration(pollIntervalSeconds * float64(time.Second))):
		}
	}
}

func elapsedSeconds(startedAt time.Time) float64 {
	return time.Since(startedAt).Seconds()
}

// processPresent probes one pid. A permission error means the pid exists and
// belongs to someone else: that is alive, not unknown.
func processPresent(procRoot string, processID int) bool {
	err := signalProcess(processID, 0)
	if err == nil {
		if procRoot == defaultProcRoot && runtime.GOOS == "darwin" {
			return processgroup.Alive(processID)
		}
		return processState(procRoot, processID) != "Z"
	}
	if errors.Is(err, syscall.ESRCH) {
		return false
	}
	return true
}

func processState(procRoot string, processID int) string {
	statText, ok := readProcFile(procRoot, processID, "stat")
	if !ok {
		return ""
	}
	closing := strings.LastIndex(statText, ")")
	if closing == -1 {
		return ""
	}
	fields := strings.Fields(statText[closing+1:])
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// zombieNote explains a stopped process the kernel has not finished with.
// The device memory is free the moment the process exits, so a zombie is not
// a failed cleanup — but the entry is still there, and an operator who
// re-runs the inspection and still sees the pid needs to be told which of
// the two they are looking at.
func zombieNote(procRoot string, processID int) *string {
	if processState(procRoot, processID) != "Z" {
		return nil
	}
	return stringPointer(fmt.Sprintf(
		"pid %d has exited but remains a zombie until its parent reaps it. Its device memory is already released; the entry is not a second process",
		processID))
}

// errnoSuffix names the errno when the error carries one, appended to the
// generic OS-error messages; the error's
// own text already says what the errno means.
func errnoSuffix(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Sprintf(" (errno %d)", errno)
	}
	return ""
}

// signalIdentityRefusal is the signal path's identity gate: nil means
// proceed, and a non-nil result is the refusal the operator reads. A
// process whose start identity is unknown (the evidence read none) keeps
// the existence-based behavior; a process that is gone is not a refusal
// (the signal's own ESRCH branch answers); a pid that exists but carries
// a different identity is a reused pid, and nothing is signalled.
func signalIdentityRefusal(process computeDeviceProcess, procRoot, action string) *computeDeviceProcessTerminationResult {
	if process.StartTicks == nil {
		return nil
	}
	current, ok := readStartTicks(procRoot, process.ProcessID)
	if ok && current != nil && *current == *process.StartTicks {
		return nil
	}
	if !ok || current == nil {
		// Gone (or unreadable) with no fresh identity: let the signal
		// path's ESRCH branch decide — a live pid whose stat vanished
		// between the two reads is a race the signal itself resolves.
		return nil
	}
	// The pid exists and names a different process now.
	return &computeDeviceProcessTerminationResult{
		ProcessID: process.ProcessID,
		Mechanism: mechanismSignal,
		Outcome:   outcomeFailed,
		Message: fmt.Sprintf(
			"pid %d is not the process the device reported: its pid was reused by a different process between the sample and this stop, so nothing was %s. `node hardware processes` lists what this command will accept now",
			process.ProcessID, action),
	}
}

// readStartTicks reads one pid's raw start identity under the proc root.
func readStartTicks(procRoot string, processID int) (*int64, bool) {
	statText, ok := readProcFile(procRoot, processID, "stat")
	if !ok {
		return nil, false
	}
	_, _, startTicks := parseStat(statText)
	if startTicks == nil {
		return nil, true
	}
	converted := int64(*startTicks) //nolint:gosec // /proc start ticks are non-negative
	return &converted, true
}

func stringPointer(value string) *string { return &value }

func int64Pointer(value *int) *int64 {
	if value == nil {
		return nil
	}
	converted := int64(*value) //nolint:gosec // /proc start ticks are non-negative
	return &converted
}
