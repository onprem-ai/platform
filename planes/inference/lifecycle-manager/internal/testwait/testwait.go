// Package testwait is the one wait-on-a-condition helper the Go tests share.
//
// Tests wait on signals, never on clocks: the only deadline in a test is the
// one that FAILS it, and it is generous, because a slow CI runner (two cores,
// the race detector at 2-5x overhead) is a normal runner, not an exception.
// A completed observation establishes the result; elapsed time never does.
// In-memory concurrent tests should prefer testing/synctest, and operations
// with completion channels should join those channels directly. These polling
// helpers are for externally observed state that has no completion signal.
package testwait

import (
	"context"
	"testing"
	"time"
)

// DefaultTimeout is the watchdog for an unqualified wait. Expiration fails
// the test; it does not establish whether the cause is code or infrastructure.
const DefaultTimeout = 30 * time.Second

// pollFloor is the shortest interval between condition checks; pollCeiling
// is the longest. The interval grows between the two so a fast condition is
// caught quickly without busy-looping a thirty-second wait.
const (
	pollFloor   = 5 * time.Millisecond
	pollCeiling = 100 * time.Millisecond
)

// Eventually waits until the condition holds, failing the test with the
// description and the elapsed time if it never does.
//
// The condition runs on the test's goroutine, so it may read the test's own
// state; every shared value it reads must be synchronized the way the test's
// other code synchronizes it (the race detector holds for waits too).
func Eventually(t testing.TB, condition func() bool, description string) {
	t.Helper()
	EventuallyWithin(t, DefaultTimeout, condition, description)
}

// EventuallyWithin is Eventually with an explicit deadline, for the test that
// has a reason to name one (an externally bounded operation, a deadline the
// code under test itself carries). A deadline chosen because the machine
// might be slow is the bug this package exists to remove: use the default.
func EventuallyWithin(
	t testing.TB, timeout time.Duration, condition func() bool, description string,
) {
	t.Helper()
	EventuallyInContext(context.Background(), t, timeout, condition, description)
}

// EventuallyInContext is EventuallyWithin with a context the caller can
// cancel: the wait ends when the context does, failing with that reason, so
// a test's own teardown can always stop its waits.
func EventuallyInContext(
	ctx context.Context,
	t testing.TB,
	timeout time.Duration,
	condition func() bool,
	description string,
) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	interval := pollFloor
	for {
		if condition() {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf(
				"timed out after %s waiting for %s",
				timeout, description,
			)
			return
		}
		if interval > remaining {
			interval = remaining
		}
		select {
		case <-time.After(interval):
			interval *= 2
			if interval > pollCeiling {
				interval = pollCeiling
			}
		case <-ctx.Done():
			t.Fatalf(
				"the wait for %s ended with its context: %v (after %s of the %s deadline)",
				description, ctx.Err(), timeout-remaining, timeout,
			)
			return
		}
	}
}

// Never waits the whole timeout for the condition to hold, failing the
// moment it does. This asserts absence only within the observed window; it
// cannot prove absence forever. Prefer a completed operation, a barrier, or
// synctest quiescence whenever the test can control the work under observation.
func Never(
	t testing.TB, timeout time.Duration, condition func() bool, description string,
) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if condition() {
			t.Fatalf(
				"%s happened within %s, and the test promised it would not",
				description, timeout,
			)
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		time.Sleep(min(pollCeiling, remaining))
	}
}
