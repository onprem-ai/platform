package processes

import (
	"context"
	"errors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func writeScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("writing the child script: %v", err)
	}
	return path
}

func newOSSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	supervisor, err := New(Dependencies{Start: StartChild, Jitter: func() float64 { return 0.5 }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := supervisor.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return supervisor
}

type childExit struct {
	code int
	err  error
}
type controlledChild struct {
	exit            chan childExit
	once            sync.Once
	ignoreTerminate bool
}

func newControlledChild() *controlledChild    { return &controlledChild{exit: make(chan childExit, 1)} }
func (c *controlledChild) PID() int           { return 123 }
func (c *controlledChild) Wait() (int, error) { result := <-c.exit; return result.code, result.err }
func (c *controlledChild) finish(code int, err error) {
	c.once.Do(func() { c.exit <- childExit{code, err} })
}
func (c *controlledChild) Terminate() error {
	if !c.ignoreTerminate {
		c.finish(-1, nil)
	}
	return nil
}
func (c *controlledChild) Kill() error { c.finish(-1, nil); return nil }

func TestReplaceRunsAHealthyChildAndStopsItCleanly(t *testing.T) {
	supervisor := newOSSupervisor(t)
	t.Cleanup(func() {
		if err := supervisor.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	script := writeScript(t, "child", "echo hello-stdout; echo hello-stderr >&2; sleep 30")
	spec := NewSpec("child", script)
	spec.StartupGraceSeconds = 0.3

	state, err := supervisor.Replace(context.Background(), &spec)
	if err != nil {
		t.Fatalf("Replace() error = %v, want nil", err)
	}
	if state.Phase != PhaseRunning || state.PID == 0 {
		t.Fatalf("state = %+v, want running with a pid", state)
	}
	testwait.Eventually(t, func() bool {
		state = supervisor.State()
		return strings.Contains(state.Stdout, "hello-stdout") && strings.Contains(state.Stderr, "hello-stderr")
	}, "the running child's output to be captured")
	if !strings.Contains(state.Stdout, "hello-stdout") {
		t.Fatalf("stdout = %q, want the child's output captured", state.Stdout)
	}
	if !strings.Contains(state.Stderr, "hello-stderr") {
		t.Fatalf("stderr = %q, want the child's error output captured", state.Stderr)
	}

	pid := state.PID
	if err := supervisor.Close(context.Background()); err != nil {
		t.Fatalf("Close() error = %v, want nil", err)
	}
	testwait.Eventually(t, func() bool {
		return syscall.Kill(pid, 0) != nil // the process is gone
	}, "the child to die at Close()")
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("the child (pid %d) survived Close()", pid)
	}
	if got := supervisor.State().Phase; got != PhaseDisabled {
		t.Fatalf("phase after Close() = %q, want disabled", got)
	}
}

func TestReplaceRefusesAMissingExecutableWithTheInstallHint(t *testing.T) {
	supervisor := newOSSupervisor(t)
	spec := NewSpec("child", filepath.Join(t.TempDir(), "does-not-exist"))
	_, err := supervisor.Replace(context.Background(), &spec)
	if err == nil || !strings.Contains(err.Error(), "managed executable is missing at") {
		t.Fatalf("error = %v, want the missing-executable refusal with the install hint", err)
	}
	if !strings.Contains(err.Error(), "install the package containing the pinned binary") {
		t.Fatalf("error = %v, want the pinned-binary hint", err)
	}
	if got := supervisor.State().Phase; got != PhaseFailed {
		t.Fatalf("phase = %q, want failed", got)
	}
}

func TestReplaceRefusesAChildThatDiesDuringStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		child := newControlledChild()
		supervisor, err := New(Dependencies{
			Jitter: func() float64 { return 0.5 },
			Start:  func(Spec, io.Writer, io.Writer) (Child, error) { return child, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := supervisor.Close(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		spec := NewSpec("___probe___child", "___probe___executable")
		done := make(chan error, 1)
		go func() { _, err := supervisor.Replace(t.Context(), &spec); done <- err }()
		synctest.Wait()
		synctest.Sleep(250*time.Millisecond - time.Nanosecond)
		child.finish(7, errors.New("dying-fast"))
		synctest.Wait()
		synctest.Sleep(time.Nanosecond)
		if err := <-done; err == nil {
			t.Fatal("Replace accepted a child that exited before the startup grace")
		}
		state := supervisor.State()
		if !strings.Contains(state.Detail, "exited unexpectedly with exit code 7") || !strings.Contains(state.Detail, "dying-fast") {
			t.Fatalf("startup failure lost the child exit and its reason: %+v", state)
		}
	})
}

// TestASignalledChildIsNamedByItsSignalNotAnExitCodeThatNeverExisted pins
// the review finding: Go reports a signalled child with exit code -1, and
// the failure detail once read "exited unexpectedly with exit code -1" —
// sending an operator hunting an exit code no program ever produced. The
// wait error from a REAL child that killed itself carries the genuine
// signal status, and the detail names the signal now.
func TestASignalledChildIsNamedByItsSignalNotAnExitCodeThatNeverExisted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A genuine *exec.ExitError whose wait status says SIGTERM: the
		// same shape the OS adapter's Wait returns for a signalled child.
		suicidal := exec.CommandContext(t.Context(), "sh", "-c", "kill -TERM $$")
		signalledExit := suicidal.Run()
		var exitError *exec.ExitError
		if !errors.As(signalledExit, &exitError) || exitError.ExitCode() != -1 {
			t.Skipf("this platform did not produce a signalled ExitError: %v", signalledExit)
		}

		child := newControlledChild()
		supervisor, err := New(Dependencies{
			Jitter: func() float64 { return 0.5 },
			Start:  func(Spec, io.Writer, io.Writer) (Child, error) { return child, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := supervisor.Close(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		spec := NewSpec("___probe___child", "___probe___executable")
		done := make(chan error, 1)
		go func() { _, err := supervisor.Replace(t.Context(), &spec); done <- err }()
		synctest.Wait()
		synctest.Sleep(250*time.Millisecond - time.Nanosecond)
		child.finish(-1, signalledExit)
		synctest.Wait()
		synctest.Sleep(time.Nanosecond)
		if err := <-done; err == nil {
			t.Fatal("Replace accepted a child that died during the startup grace")
		}
		state := supervisor.State()
		if !strings.Contains(state.Detail, "was terminated by signal") {
			t.Fatalf("the signalled child's detail = %q, want the signal named", state.Detail)
		}
		if strings.Contains(state.Detail, "exit code -1") {
			t.Fatalf("the signalled child's detail = %q still carries the exit code that never existed", state.Detail)
		}
	})
}

func TestSupervisorRestartsAChildThatFailsAfterItsGracePeriod(t *testing.T) {
	supervisor := newOSSupervisor(t)
	t.Cleanup(func() {
		if err := supervisor.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	counterPath := filepath.Join(t.TempDir(), "runs")
	// The child survives the startup grace, then exits: only then does the
	// restart loop own it, because a child that dies during startup fails
	// Replace and stops supervision.
	script := writeScript(t, "child", "echo run >> \""+counterPath+"\"; exec sleep 86400")
	spec := NewSpec("child", script)
	spec.StartupGraceSeconds = 0.1
	spec.RestartInitialSeconds = 0.05
	spec.RestartMaxSeconds = 0.1
	spec.StablePeriodSeconds = 0.05

	state, err := supervisor.Replace(context.Background(), &spec)
	if err != nil {
		t.Fatalf("Replace() error = %v, want nil (the child survives its grace period)", err)
	}
	if state.Phase != PhaseRunning {
		t.Fatalf("phase after Replace() = %q, want running", state.Phase)
	}
	// Force each failure after the startup grace rather than racing a
	// child's fixed sleep against Replace's timer.
	for run := 1; run <= 3; run++ {
		testwait.Eventually(t, func() bool {
			runsTotal, err := os.ReadFile(counterPath)
			return err == nil && strings.Count(string(runsTotal), "run") == run && supervisor.State().Phase == PhaseRunning
		}, "the expected child run to start")
		if run < 3 {
			if err := syscall.Kill(supervisor.State().PID, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}
	}
	if supervisor.State().RestartCount < 2 {
		t.Fatalf("restart count = %d, want the child restarted after its failures", supervisor.State().RestartCount)
	}
	if err := supervisor.Close(context.Background()); err != nil {
		t.Fatalf("Close() error = %v, want nil", err)
	}
}

func TestReplaceWithNilSpecDisablesTheChild(t *testing.T) {
	supervisor := newOSSupervisor(t)
	script := writeScript(t, "child", "sleep 30")
	spec := NewSpec("child", script)
	if _, err := supervisor.Replace(context.Background(), &spec); err != nil {
		t.Fatalf("Replace() error = %v, want nil", err)
	}
	state, err := supervisor.Replace(context.Background(), nil)
	if err != nil {
		t.Fatalf("Replace(nil) error = %v, want nil", err)
	}
	if state.Phase != PhaseDisabled {
		t.Fatalf("phase after Replace(nil) = %q, want disabled", state.Phase)
	}
}

func TestReplaceIsIdempotentForTheSameSpec(t *testing.T) {
	supervisor := newOSSupervisor(t)
	script := writeScript(t, "child", "sleep 30")
	spec := NewSpec("child", script)
	first, err := supervisor.Replace(context.Background(), &spec)
	if err != nil {
		t.Fatalf("first Replace() error = %v, want nil", err)
	}
	second, err := supervisor.Replace(context.Background(), &spec)
	if err != nil {
		t.Fatalf("second Replace() error = %v, want nil (same spec is a no-op)", err)
	}
	if first.PID != second.PID {
		t.Fatalf("the child was restarted for an unchanged spec: pid %d then %d", first.PID, second.PID)
	}
	if err := supervisor.Close(context.Background()); err != nil {
		t.Fatalf("Close() error = %v, want nil", err)
	}
}

// TestStartChildDeliversTheCompleteOutputBeforeWaitReturns pins the OS
// adapter's contract the retention policy relies on: Wait returns only after
// the child's exit AND the copy of its output have both completed, so the
// writers have seen every byte, including a final line with no newline, by
// the time Wait returns. The policy itself is pinned in output_retention_test.go
// with specified chunks; here the child is finite and joined, never polled.
func TestStartChildDeliversTheCompleteOutputBeforeWaitReturns(t *testing.T) {
	script := writeScript(t, "child",
		"printf 'X%.0s' $(seq 1 6144); printf '\\nlast-line-without-newline'; echo tail >&2; exit 3")
	var stdout, stderr strings.Builder
	child, err := StartChild(NewSpec("child", script), &stdout, &stderr)
	if err != nil {
		t.Fatalf("StartChild() error = %v, want nil", err)
	}
	code, waitError := child.Wait()
	if code != 3 {
		t.Fatalf("exit code = %d (wait error %v), want 3", code, waitError)
	}
	if got := stdout.String(); got != strings.Repeat("X", 6144)+"\nlast-line-without-newline" {
		t.Fatalf("stdout after Wait = %d bytes %q..., want the child's complete output", len(got), got[:min(40, len(got))])
	}
	if got := stderr.String(); got != "tail\n" {
		t.Fatalf("stderr after Wait = %q, want the child's complete error output", got)
	}
}

// TestSupervisorPublishesBoundedOutputWhenTheChildExits drives the whole
// supervisor over a controlled child so the writers, the retention policy,
// and the exit path are joined by contract: the exit-detail state is set
// only after Wait returns, and Wait returns only after the writes.
func TestSupervisorPublishesBoundedOutputWhenTheChildExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		child := newControlledChild()
		var stdout io.Writer
		supervisor, err := New(Dependencies{
			Jitter: func() float64 { return 0.5 },
			Start: func(_ Spec, out, _ io.Writer) (Child, error) {
				stdout = out
				return child, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := supervisor.Close(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		spec := NewSpec("___probe___child", "___probe___executable")
		spec.OutputLimitBytes = 2 * 1024
		spec.RestartInitialSeconds = 3600
		if _, err := supervisor.Replace(t.Context(), &spec); err != nil {
			t.Fatalf("Replace() error = %v, want nil", err)
		}
		// One pipe read larger than the cap, then the tail split across reads
		// with no newline at all, as a 4096-byte read into a 2048-byte cap does.
		for _, write := range [][]byte{
			[]byte(strings.Repeat("X", 4096)),
			[]byte(strings.Repeat("X", 1024)),
			[]byte(strings.Repeat("X", 1024)),
		} {
			if _, err := stdout.Write(write); err != nil {
				t.Fatal(err)
			}
		}
		if got := supervisor.State().Stdout; got != "" {
			t.Fatalf("an unterminated line was published before the stream ended: %d bytes", len(got))
		}
		child.finish(0, nil)
		synctest.Wait()
		state := supervisor.State()
		if state.Phase != PhaseRetrying {
			t.Fatalf("phase after exit = %q, want retrying", state.Phase)
		}
		if len(state.Stdout) != spec.OutputLimitBytes || strings.Trim(state.Stdout, "X") != "" {
			t.Fatalf("stdout holds %d bytes, want exactly the cap's worth of the newest X run", len(state.Stdout))
		}
	})
}

func TestStartupGraceUsesTheDeadlineAndHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		if err := waitStartupGrace(t.Context(), time.Second); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed != time.Second {
			t.Fatalf("grace = %s, want exactly one virtual second", elapsed)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		started = time.Now()
		if err := waitStartupGrace(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled grace = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("cancelled grace waited %s", elapsed)
		}
	})
}
