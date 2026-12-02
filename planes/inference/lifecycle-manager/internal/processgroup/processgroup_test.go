package processgroup

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestAttrSetsProcessGroup(t *testing.T) {
	attr := Attr()
	if attr == nil {
		t.Fatal("Attr() = nil, want a SysProcAttr with Setpgid")
	}
	if !attr.Setpgid {
		t.Fatal("Attr().Setpgid = false, want true (the child gets its own group)")
	}
}

// groupChild is a shell started in its own process group. reaped closes
// once Wait has returned, with its result in waitError; every join below is
// on that channel, and the only real-time bound is the failure watchdog.
type groupChild struct {
	cmd       *exec.Cmd
	reaped    chan struct{}
	waitError error
}

// startGroupChild runs the script after a readiness handshake: Start returns
// before the shell has parsed a single word, so a signal sent then reaches
// a shell whose trap is not yet installed. The script's own "ready" line,
// printed once its setup is done, is what the test waits for.
func startGroupChild(t *testing.T, script string) *groupChild {
	t.Helper()
	child := &groupChild{
		cmd:    exec.CommandContext(t.Context(), "sh", "-c", script+"; echo ready; "+holdScript),
		reaped: make(chan struct{}),
	}
	child.cmd.SysProcAttr = Attr()
	stdout, err := child.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.cmd.Start(); err != nil {
		t.Fatalf("could not start the child: %v", err)
	}
	go func() {
		child.waitError = child.cmd.Wait()
		close(child.reaped)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-child.cmd.Process.Pid, syscall.SIGKILL)
		<-child.reaped
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("the child's readiness line = %q (%v), want ready", line, err)
	}
	return child
}

// holdScript keeps the shell alive until it is signalled. The foreground
// sleep is in the same group, so a group signal reaches both.
const holdScript = "while :; do sleep 1; done"

func (c *groupChild) pid() int { return c.cmd.Process.Pid }

func (c *groupChild) awaitExit(t *testing.T) error {
	t.Helper()
	select {
	case <-c.reaped:
		return c.waitError
	case <-time.After(30 * time.Second):
		t.Fatal("the child never exited")
		return nil
	}
}

func exitSignal(t *testing.T, waitError error) syscall.Signal {
	t.Helper()
	var exitError *exec.ExitError
	if !errors.As(waitError, &exitError) {
		t.Fatalf("wait error = %v, want an exit status carrying the signal", waitError)
	}
	status, ok := exitError.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		t.Fatalf("exit status = %v, want a signal-terminated child", exitError)
	}
	return status.Signal()
}

func TestTerminateStopsAProcessGroupWithSIGTERM(t *testing.T) {
	child := startGroupChild(t, ":")
	identity, ok := Identity(child.pid())
	if !ok {
		t.Fatalf("Identity(%d) unreadable for a live child", child.pid())
	}
	if err := Terminate(context.Background(), child.pid(), identity, 30*time.Second, func() bool { return !Alive(child.pid()) }, nil); err != nil {
		t.Fatalf("Terminate() error = %v", err)
	}
	// The child is reaped and the signal that ended it was the first one
	// sent: TERM, not the KILL escalation.
	if signal := exitSignal(t, child.awaitExit(t)); signal != syscall.SIGTERM {
		t.Fatalf("the child died of %v, want SIGTERM", signal)
	}
	if Alive(child.pid()) {
		t.Fatalf("Alive(%d) = true after the child was reaped", child.pid())
	}
}

func TestTerminateEscalatesToSIGKILLWhenTheChildIgnoresSIGTERM(t *testing.T) {
	// A child that traps TERM stays alive past the timeout; the escalation
	// must kill it, and the exit status names KILL, proving the TERM was
	// sent, ignored, and not sufficient.
	child := startGroupChild(t, "trap '' TERM")
	identity, ok := Identity(child.pid())
	if !ok {
		t.Fatalf("Identity(%d) unreadable for a live child", child.pid())
	}
	// The timeout is the escalation policy's own input, made short so the
	// test reaches the SIGKILL branch; its length changes when, not whether.
	if err := Terminate(context.Background(), child.pid(), identity, 200*time.Millisecond, func() bool { return !Alive(child.pid()) }, nil); err != nil {
		t.Fatalf("Terminate() error = %v", err)
	}
	if signal := exitSignal(t, child.awaitExit(t)); signal != syscall.SIGKILL {
		t.Fatalf("the child died of %v, want the SIGKILL escalation", signal)
	}
}

func TestTerminateReturnsWithoutWaitingForADeadPID(t *testing.T) {
	// A PID no process can hold: ESRCH on the first signal returns at once,
	// so the exit poll is never consulted, whatever the timeout says. A
	// reaped child's PID is not safe here: the kernel may hand it to a new
	// process before the call, and the test then waits the whole timeout.
	consulted := false
	err := Terminate(context.Background(), unallocatablePID, 1, time.Hour, func() bool { consulted = true; return false }, nil)
	if err != nil {
		t.Fatalf("Terminate(dead pid) error = %v, want nil (ESRCH is not an error)", err)
	}
	if consulted {
		t.Fatal("the exit poll was consulted for a process that ESRCH already declared gone")
	}
}

// unallocatablePID is above every supported kernel's pid_max (Linux caps at
// 2^22, macOS at 99998), so no process can ever hold it.
const unallocatablePID = 1 << 30

// TestTerminateRefusesARecycledPID pins the defect this change fixes: a
// pid alone names whichever process the kernel most recently handed that
// number, and Terminate once signalled whatever held it — a reused pid
// after an engine died mid-restart meant SIGTERM and SIGKILL to an
// unrelated process group. The identity gate refuses both signals when
// the pid no longer carries the expected start ticks.
func TestTerminateRefusesARecycledPID(t *testing.T) {
	child := startGroupChild(t, ":")
	identity, ok := Identity(child.pid())
	if !ok {
		t.Fatalf("Identity(%d) unreadable for a live child", child.pid())
	}
	// A stranger's identity: the ticks of a different process (here, this
	// test's own pid's ticks — any other process's token is a stranger's).
	strangerIdentity, ok := Identity(os.Getpid())
	if !ok {
		t.Fatalf("Identity(self) unreadable: %v", errSelfIdentity)
	}
	err := Terminate(context.Background(), child.pid(), strangerIdentity, 30*time.Second, func() bool { return false }, nil)
	if err == nil || !strings.Contains(err.Error(), "pid was reused") {
		t.Fatalf("Terminate() with a stranger's identity = %v, want the recycled-pid refusal", err)
	}
	// Nothing was signalled: the child still lives, and its own identity
	// still stops it.
	if !Alive(child.pid()) {
		t.Fatal("the child died from a Terminate that refused on identity; the gate must signal nothing")
	}
	if err := Terminate(context.Background(), child.pid(), identity, 30*time.Second, func() bool { return !Alive(child.pid()) }, nil); err != nil {
		t.Fatalf("Terminate() with the true identity = %v, want nil", err)
	}
}

// TestAliveIdentifiedEndsWhenThePIDNamesSomeoneElse pins the watcher's
// half of the same defect: an adopted engine's watcher polled plain
// Alive, so after the engine died and the kernel reused its pid, the
// watcher kept the stranger reported alive as this engine. The
// identified poll ends instead.
func TestAliveIdentifiedEndsWhenThePIDNamesSomeoneElse(t *testing.T) {
	child := startGroupChild(t, ":")
	identity, ok := Identity(child.pid())
	if !ok {
		t.Fatalf("Identity(%d) unreadable for a live child", child.pid())
	}
	if !AliveIdentified(child.pid(), identity) {
		t.Fatal("AliveIdentified(live pid, its identity) = false, want true")
	}
	// A stranger's identity: the pid names a different process now.
	strangerIdentity, ok := Identity(os.Getpid())
	if !ok {
		t.Fatalf("Identity(self) unreadable: %v", errSelfIdentity)
	}
	if AliveIdentified(child.pid(), strangerIdentity) {
		t.Fatal("AliveIdentified(live pid, a stranger's identity) = true, want false: the pid names someone else")
	}
	// Unknown identity (zero) is plain Alive's answer.
	if !AliveIdentified(child.pid(), 0) {
		t.Fatal("AliveIdentified(live pid, unknown identity) = false, want Alive's answer")
	}
}

// errSelfIdentity explains the impossible unreadable-self case in the two
// identity tests above.
var errSelfIdentity = errors.New("the test process's own /proc entry could not be read")

// reapedPID starts and reaps a child so the returned PID is certainly dead
// and not merely unlikely to exist.
func reapedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "true")
	cmd.SysProcAttr = Attr()
	if err := cmd.Run(); err != nil {
		t.Fatalf("could not run the short-lived child: %v", err)
	}
	return cmd.Process.Pid
}

func TestAliveReportsARealProcess(t *testing.T) {
	child := startGroupChild(t, ":")
	if !Alive(child.pid()) {
		t.Fatal("Alive(running pid) = false, want true")
	}
	if err := syscall.Kill(-child.pid(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if signal := exitSignal(t, child.awaitExit(t)); signal != syscall.SIGKILL {
		t.Fatalf("the child died of %v, want SIGKILL", signal)
	}
	if Alive(child.pid()) {
		t.Fatal("Alive(reaped pid) = true, want false")
	}
}

func TestAliveRefusesAReapedPID(t *testing.T) {
	if pid := reapedPID(t); Alive(pid) {
		t.Fatalf("Alive(%d) = true for a reaped child, want false", pid)
	}
}

func TestAliveRefusesAnInvalidPID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		if Alive(pid) {
			t.Fatalf("Alive(%d) = true, want false", pid)
		}
	}
}

// TestTerminateHonoursItsOwnContext pins the seam's closure: Terminate once
// took no context, so a cancelled stop could only exit early through the
// isDead callback observing it indirectly — the wait's cancellation was
// the caller's job to thread. The context is the wait's own path now: a
// cancelled Terminate returns the cancellation between polls, before the
// SIGKILL escalation, with the SIGTERM standing.
func TestTerminateHonoursItsOwnContext(t *testing.T) {
	child := startGroupChild(t, "trap '' TERM")
	identity, ok := Identity(child.pid())
	if !ok {
		t.Fatalf("Identity(%d) unreadable for a live child", child.pid())
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	err := Terminate(cancelled, child.pid(), identity, 30*time.Second, func() bool { return false }, nil)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Terminate() with a cancelled context = %v, want the cancellation returned between polls", err)
	}
	// Nothing escalated: the child ignored SIGTERM (its trap) and still
	// lives, proving the exit came from the context, not the KILL.
	if !Alive(child.pid()) {
		t.Fatal("the child died from a Terminate whose context was cancelled; the wait must exit before the escalation")
	}
}

// TestTerminateExitsOnACancellationThatArrivesDuringThePollGap pins the
// poll gap's select in virtual time (testing/synctest): the cancellation
// lands 10ms into the 50ms gap, and the wait must return it at that
// instant — a gap that slept its interval out would return at 50ms. The
// clock is the bubble's, so the elapsed time is exact, never a race with
// the scheduler. The child is started outside the bubble; only the wait
// and its cancellation run inside.
func TestTerminateExitsOnACancellationThatArrivesDuringThePollGap(t *testing.T) {
	child := startGroupChild(t, "trap '' TERM")
	identity, ok := Identity(child.pid())
	if !ok {
		t.Fatalf("Identity(%d) unreadable for a live child", child.pid())
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
		}()
		started := time.Now()

		err := Terminate(ctx, child.pid(), identity, 30*time.Second, func() bool { return false }, nil)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Terminate() = %v, want the cancellation that arrived during the poll gap", err)
		}
		if elapsed := time.Since(started); elapsed != 10*time.Millisecond {
			t.Fatalf("Terminate() returned %v after the wait began, want exactly 10ms: the gap must end on the cancellation, not sleep its interval out", elapsed)
		}
	})
	if !Alive(child.pid()) {
		t.Fatal("the child died; a cancelled wait must exit before the SIGKILL escalation")
	}
}
