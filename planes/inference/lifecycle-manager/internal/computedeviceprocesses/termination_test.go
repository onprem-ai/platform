// Stopping a device occupant: which mechanism was used, and what was
// refused. The interesting cases
// here are the refusals: an operator who cannot stop a process needs the
// reason in the same breath as the refusal, and this node cannot signal
// every process it can see — so the container path exists, and which of the
// two ran is part of the result rather than an implementation detail.
package computedeviceprocesses

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// deviceProcess is a row as the attribution would produce it, with the
// blockers already decided.
func deviceProcess(overrides func(*computeDeviceProcess)) computeDeviceProcess {
	blocker := "the kernel refuses to signal it across owners"
	base := computeDeviceProcess{
		ComputeDeviceID:    testComputeDevice,
		Attribution:        AttributionCompute,
		ProcessID:          4124,
		Ownership:          ownershipOtherUser,
		OwnershipEvidence:  "uid 0 (root) differs from this service account's uid 1000",
		TerminationBlocker: &blocker,
		ForceOverridable:   true,
	}
	if overrides != nil {
		overrides(&base)
	}
	return base
}

// spawnIdleProcess spawns a real child of this test process: the only
// subject whose death can be verified.
func spawnIdleProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHelperSleepProcess$")
	command.Env = append(os.Environ(), "TEST_HELPER_PROCESS=1")
	if err := command.Start(); err != nil {
		t.Fatalf("could not spawn an idle process: %v", err)
	}
	return command
}

// TestHelperSleepProcess is the idle child the termination tests stop. It
// only sleeps when invoked as the helper; a normal test run skips it.
func TestHelperSleepProcess(t *testing.T) {
	if os.Getenv("TEST_HELPER_PROCESS") != "1" {
		return
	}
	time.Sleep(120 * time.Second)
}

func waitProcess(t *testing.T, command *exec.Cmd) {
	t.Helper()
	waited := make(chan error, 1)
	go func() { waited <- command.Wait() }()
	select {
	case err := <-waited:
		if err == nil {
			t.Fatalf("the idle child exited cleanly; it was meant to be stopped")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the idle child did not exit within 10s of being stopped")
	}
}

// stoppingContainerClient is the container runtime doing what a daemon does:
// stop the container, take the process.
type stoppingContainerClient struct {
	calls     []string
	processID int
	err       error
}

func (c *stoppingContainerClient) StopContainer(_ context.Context, containerID string, timeoutSeconds float64) error {
	c.calls = append(c.calls, fmt.Sprintf("%s:%.0f", containerID, timeoutSeconds))
	if c.err != nil {
		return c.err
	}
	if c.processID != 0 {
		if err := signalProcess(c.processID, syscall.SIGKILL); err != nil {
			return err
		}
	}
	return nil
}

// withFakedSignalProcess replaces the signal seam for one test and restores
// it after.
func withFakedSignalProcess(t *testing.T, fake func(processID int, signal syscall.Signal) error) {
	t.Helper()
	real := signalProcess
	signalProcess = fake
	t.Cleanup(func() { signalProcess = real })
}

func TestTerminateATrackedReplicaIsRefusedWithoutForceAndSaysWhatToDoInstead(t *testing.T) {
	// Killing a supervised replica directly leaves the control plane holding
	// a replica it believes is running, so the refusal has to name the
	// operation that does not.
	blocker := "Undeploy the inference service replica instead"
	process := deviceProcess(func(p *computeDeviceProcess) {
		p.Ownership = ownershipManagedByThisNode
		p.TerminationBlocker = &blocker
	})

	result, err := terminateComputeProcess(context.Background(), process, terminationOptions{})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeRefused {
		t.Fatalf("outcome = %q, want refused", result.Outcome)
	}
	if result.Mechanism != mechanismNone {
		t.Fatalf("mechanism = %q, want none", result.Mechanism)
	}
	if len(result.SignalsSent) != 0 {
		t.Fatalf("signals sent = %v, want none", result.SignalsSent)
	}
	if !strings.Contains(result.Message, blocker) {
		t.Fatalf("message %q does not carry the blocker", result.Message)
	}
	if !strings.Contains(result.Message, "--force") {
		t.Fatalf("message %q does not say how to override", result.Message)
	}
}

func TestTerminateForceDoesNotApplyToAPIDThatProcCannotSee(t *testing.T) {
	// --force overrides a decision the operator is entitled to make. It
	// cannot make a recycled PID belong to the GPU again, and a flag that
	// appeared to would be worse than no flag.
	blocker := "pid 4124 is not visible in /proc and the PID may have been recycled"
	process := deviceProcess(func(p *computeDeviceProcess) {
		p.Ownership = ownershipNotVisible
		p.TerminationBlocker = &blocker
		p.ForceOverridable = false
	})

	result, err := terminateComputeProcess(context.Background(), process, terminationOptions{Force: true})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeRefused {
		t.Fatalf("outcome = %q, want refused", result.Outcome)
	}
	if !strings.Contains(result.Message, "--force does not apply here") {
		t.Fatalf("message %q does not say force does not apply", result.Message)
	}
}

func TestTerminateTheContainerIsStoppedRatherThanTheProcessWhenThereIsOne(t *testing.T) {
	// A root-owned engine is untouchable by this service account and
	// completely ordinary to the container runtime, which the node already
	// talks to. Choosing the container is what makes this usable on a real
	// node instead of only in the case where the process happens to be ours.
	child := spawnIdleProcess(t)
	client := &stoppingContainerClient{processID: child.Process.Pid}
	containerID := testContainerID
	uid := 0
	process := deviceProcess(func(p *computeDeviceProcess) {
		p.ProcessID = child.Process.Pid
		p.EffectiveUID = &uid
		p.ContainerID = &containerID
		p.TerminationBlocker = nil
	})

	result, err := terminateComputeProcess(context.Background(), process, terminationOptions{
		TermGraceSeconds: 2,
		KillGraceSeconds: 5,
		ContainerClient:  client,
	})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeTerminated {
		t.Fatalf("outcome = %q, want terminated (%s)", result.Outcome, result.Message)
	}
	if result.Mechanism != mechanismContainer {
		t.Fatalf("mechanism = %q, want container", result.Mechanism)
	}
	if len(client.calls) != 1 || client.calls[0] != fmt.Sprintf("%s:2", testContainerID) {
		t.Fatalf("container stops = %v, want one stop of %s with a 2s grace", client.calls, testContainerID)
	}
	waitProcess(t, child)
}

func TestTerminateASignalFailureReportsTheErrnoAndWhoMayAct(t *testing.T) {
	// "operation not permitted" on its own is the message an operator has
	// already seen without learning anything; the uids make it actionable.
	process := deviceProcess(func(p *computeDeviceProcess) {
		p.ProcessID = 1<<22 - 1
		uid := 0
		p.EffectiveUID = &uid
	})
	withFakedSignalProcess(t, func(int, syscall.Signal) error { return syscall.EPERM })

	result, err := terminateComputeProcess(context.Background(), process, terminationOptions{
		Force:            true,
		TermGraceSeconds: 1,
	})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want failed", result.Outcome)
	}
	if result.Mechanism != mechanismSignal {
		t.Fatalf("mechanism = %q, want signal", result.Mechanism)
	}
	if !strings.Contains(result.Message, "operation not permitted") {
		t.Fatalf("message %q does not carry the errno text", result.Message)
	}
	if !strings.Contains(result.Message, "uid 0") {
		t.Fatalf("message %q does not name the target uid", result.Message)
	}
}

func TestTerminateAContainerFailureAndTheRefusedSignalAreBothReported(t *testing.T) {
	// Neither half is a detail of the other. A daemon that said no and a
	// kernel that will not allow a signal are two facts the operator needs in
	// order to decide what to do, so the second attempt is not skipped just
	// because the first one failed.
	unsignalableUID := 0
	if os.Geteuid() == 0 {
		unsignalableUID = 1000
	}
	containerID := testContainerID
	process := deviceProcess(func(p *computeDeviceProcess) {
		p.ProcessID = 999_999
		p.EffectiveUID = &unsignalableUID
		p.ContainerID = &containerID
		p.TerminationBlocker = nil
	})
	client := &stoppingContainerClient{err: fmt.Errorf("403: permission denied on /var/run/docker.sock")}

	result, err := terminateComputeProcess(context.Background(), process, terminationOptions{
		ContainerClient:  client,
		TermGraceSeconds: 1,
		KillGraceSeconds: 1,
	})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want failed", result.Outcome)
	}
	if result.Mechanism != mechanismContainer {
		t.Fatalf("mechanism = %q, want container", result.Mechanism)
	}
	if !strings.Contains(result.Message, "permission denied on /var/run/docker.sock") {
		t.Fatalf("message %q does not carry the container failure", result.Message)
	}
	if !strings.Contains(result.Message, "no signal can be sent from here") {
		t.Fatalf("message %q does not say the signal cannot be sent either", result.Message)
	}
}

func TestTerminateARealChildIsStoppedBySIGTERMAndWeighed(t *testing.T) {
	// The success path is asserted against a process that really died,
	// because a wait loop that never polls is indistinguishable from one that
	// works — until it hangs.
	child := spawnIdleProcess(t)
	uid := os.Geteuid()
	process := deviceProcess(func(p *computeDeviceProcess) {
		p.ProcessID = child.Process.Pid
		p.EffectiveUID = &uid
		p.TerminationBlocker = nil
	})

	result, err := terminateComputeProcess(context.Background(), process, terminationOptions{
		TermGraceSeconds: 10,
		PollIntervalSecs: 0.05,
	})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeTerminated {
		t.Fatalf("outcome = %q, want terminated (%s)", result.Outcome, result.Message)
	}
	if result.Mechanism != mechanismSignal {
		t.Fatalf("mechanism = %q, want signal", result.Mechanism)
	}
	if len(result.SignalsSent) != 1 || result.SignalsSent[0] != "SIGTERM" {
		t.Fatalf("signals sent = %v, want [SIGTERM]", result.SignalsSent)
	}
	if result.WaitedSeconds == nil {
		t.Fatalf("waited seconds is nil, want the weighed wait")
	}
	waitProcess(t, child)
}

// TestTerminateARecycledPIDIsRefusedNotSignalled pins the defect this
// change fixes: the signal path verified only existence, so a pid the
// kernel had handed to a different process after the device's sample was
// SIGTERM'd and SIGKILL'd as the sampled one — the exact hazard this
// tool's own not-visible refusal names. The start identity (the /proc
// token the kernel never reuses) is verified before both signals now,
// and a mismatch refuses with nothing signalled.
func TestTerminateARecycledPIDIsRefusedNotSignalled(t *testing.T) {
	// A live child, and a stranger's identity: the device sample once
	// reported a process that has since died, and the kernel has handed
	// its number to this child.
	child := spawnIdleProcess(t)
	t.Cleanup(func() { _ = child.Process.Kill() })
	childTicks, ok := readStartTicks(defaultProcRoot, child.Process.Pid)
	if !ok || childTicks == nil {
		t.Skipf("could not read the child's start identity from /proc")
	}
	// A stranger's identity by construction: the child's own ticks offset
	// far past any clock skew — the sample names a process that started
	// long before this child, and the child provably does not carry it
	// (using another real process's ticks once raced the 10ms clock tick
	// and matched by accident).
	strangerTicks := *childTicks + 1_000_000
	uid := os.Geteuid()
	process := deviceProcess(func(p *computeDeviceProcess) {
		p.ProcessID = child.Process.Pid
		p.EffectiveUID = &uid
		p.TerminationBlocker = nil
		p.StartTicks = &strangerTicks
	})

	result, err := terminateComputeProcess(context.Background(), process, terminationOptions{
		TermGraceSeconds: 10,
		PollIntervalSecs: 0.05,
	})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q (%s), want failed for the recycled-pid refusal", result.Outcome, result.Message)
	}
	if !strings.Contains(result.Message, "pid was reused by a different process") {
		t.Fatalf("message = %q, want the recycled-pid refusal", result.Message)
	}
	if len(result.SignalsSent) != 0 {
		t.Fatalf("signals sent = %v, want none: a recycled pid must not be signalled", result.SignalsSent)
	}
	// Nothing was signalled: the child still lives, and its own identity
	// still stops it.
	if err := child.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the child died from a stop that refused on identity; the gate must signal nothing: %v", err)
	}
	process.StartTicks = childTicks
	result, err = terminateComputeProcess(context.Background(), process, terminationOptions{
		TermGraceSeconds: 10,
		PollIntervalSecs: 0.05,
	})
	if err != nil {
		t.Fatalf("terminateComputeProcess with the true identity: %v", err)
	}
	if result.Outcome != outcomeTerminated {
		t.Fatalf("outcome = %q (%s), want terminated with the true identity", result.Outcome, result.Message)
	}
	waitProcess(t, child)
}

func TestTerminateAProcessThatWasAlreadyGoneIsNotReportedAsStopped(t *testing.T) {
	// "We stopped it" and "it was already gone" are different stories about
	// the node, and the second one means the operator should look for what
	// killed it.
	child := spawnIdleProcess(t)
	if err := child.Process.Kill(); err != nil {
		t.Fatalf("could not kill the idle child: %v", err)
	}
	// The kill exit is the expected one; waiting only reaps the child so the
	// pid is genuinely gone, which is what the result must report.
	_ = child.Wait()
	uid := os.Geteuid()
	process := deviceProcess(func(p *computeDeviceProcess) {
		p.ProcessID = child.Process.Pid
		p.EffectiveUID = &uid
		p.TerminationBlocker = nil
	})

	result, err := terminateComputeProcess(context.Background(), process, terminationOptions{})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeAlreadyGone {
		t.Fatalf("outcome = %q, want already_gone", result.Outcome)
	}
	if !strings.Contains(result.Message, "device may still show its memory") {
		t.Fatalf("message %q does not explain the lingering device memory", result.Message)
	}
}

func TestTerminateARefusalIsReportedBeforeAnySignalIsConsidered(t *testing.T) {
	// Ordering matters when the refusal and the signal disagree: nothing may
	// be sent to a pid this module has decided it must not touch.
	var calls []string
	withFakedSignalProcess(t, func(processID int, signal syscall.Signal) error {
		calls = append(calls, fmt.Sprintf("%d:%d", processID, signal))
		return nil
	})

	result, err := terminateComputeProcess(context.Background(), deviceProcess(nil), terminationOptions{})
	if err != nil {
		t.Fatalf("terminateComputeProcess: %v", err)
	}
	if result.Outcome != outcomeRefused {
		t.Fatalf("outcome = %q, want refused", result.Outcome)
	}
	if len(calls) != 0 {
		t.Fatalf("signal calls = %v, want none", calls)
	}
}
