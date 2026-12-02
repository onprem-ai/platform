//go:build !windows

// The shared process-group lifecycle: launch a child in its own process
// group so it survives its parent's death (orphan adoption re-attaches on
// restart) and a stop reaches its descendants; stop it with the
// SIGTERM→timeout→SIGKILL escalation. Both the engine executor (replica
// processes) and the processes supervisor (vmagent) consume this — one
// implementation of one concept.

package processgroup

import (
	"context"
	"fmt"
	"log/slog"
	"syscall"
	"time"
)

// identityRefusal is Terminate's identity gate: nil means proceed, and
// an error names the refusal. A process that is simply gone is NOT a
// refusal — the signal path's own ESRCH branch returns for it — while a
// pid that exists but carries a different start identity is a reused pid,
// and signalling it would stop an unrelated process group. An expected
// identity of zero is unknown (the caller could not read one) and the
// existence checks govern alone.
func identityRefusal(pid int, expectedStartTicks int64, action string) error {
	if expectedStartTicks == 0 {
		return nil
	}
	current, ok := Identity(pid)
	if ok && current == expectedStartTicks {
		return nil
	}
	if !ok && syscall.Kill(pid, 0) == syscall.ESRCH {
		return nil // gone, not reused: the signal path's ESRCH branch answers
	}
	return fmt.Errorf(
		"the process %d is not the one this node started: its pid was reused by a different process, so nothing was %s",
		pid, action)
}

// AliveIdentified is Alive with the start identity: the process counts
// as alive only while the pid still carries the expected start ticks, so
// a watcher polling an adopted process ends when the pid names a
// different process (a reused pid once kept a stranger reported alive).
// An expected identity of zero is unknown — plain Alive's answer.
func AliveIdentified(pid int, expectedStartTicks int64) bool {
	if expectedStartTicks == 0 {
		return Alive(pid)
	}
	if !Alive(pid) {
		return false
	}
	current, ok := Identity(pid)
	return ok && current == expectedStartTicks
}

// Attr returns the SysProcAttr that starts a child in its own process
// group (Setpgid), leading a process group of its own.
func Attr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// Terminate stops a process group with the escalation: SIGTERM to the
// group, wait up to the timeout for the process to exit (polling isDead),
// then SIGKILL. ESRCH on either signal means the process is already gone —
// return immediately rather than waiting the timeout for a corpse. Any
// other signal error is logged with the pid and signal (the
// error-transparency rule: an operator needs the reason a stop was slow).
//
// The start identity is verified before each signal: a pid the kernel has
// reused names a different process now, and signalling it as the process
// this node once knew would stop an unrelated process group. An expected
// identity of zero is unknown (the caller could not read one), and the
// existence checks govern alone.
func Terminate(
	ctx context.Context,
	pid int,
	expectedStartTicks int64,
	timeout time.Duration,
	isDead func() bool,
	logger *slog.Logger,
) error {
	// The identity gate before SIGTERM.
	if err := identityRefusal(pid, expectedStartTicks, "signalled"); err != nil {
		return err
	}
	// SIGTERM to the process group.
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		if err == syscall.ESRCH {
			return nil // already gone
		}
		if logger != nil {
			logger.Warn("could not signal the process group",
				"pid", pid, "signal", "SIGTERM", "error", err.Error())
		}
	}

	// Wait up to the timeout for the exit, honouring the caller's context
	// between polls: a cancelled stop exits before the SIGKILL
	// escalation instead of sleeping its interval out — the context is
	// the wait's own cancellation path, not something only the isDead
	// callback observes indirectly.
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			// The SIGTERM stands; the caller classifies the cancellation
			// (a rollback, not a failure), exactly as an isDead-observed
			// cancellation once did.
			return err
		}
		if isDead() {
			return nil
		}
		// The poll gap selects on the context too, so a cancellation
		// exits within the round instead of after the interval.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}

	// The identity gate before SIGKILL: the wait above spanned the
	// timeout, and the pid may have died and been reused within it.
	if err := identityRefusal(pid, expectedStartTicks, "killed"); err != nil {
		return err
	}
	// The process did not exit in time: SIGKILL the group.
	if logger != nil {
		logger.Warn("the process did not stop in time; killing it", "pid", pid)
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		if err == syscall.ESRCH {
			return nil // died between the last check and now
		}
		return fmt.Errorf("could not kill the process group %d: %w", pid, err)
	}
	return nil
}
