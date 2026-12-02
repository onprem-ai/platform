package containers

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The idle watchdog's classification rides its context's cancellation
// cause: only the watchdog's own expiry reports idleDeadlineExpired, and a
// parent cancellation or a natural stop never does. Each case joins on the
// watchdog's own done channel — the goroutine's exit is the fact asserted
// on, never a sleep.

func TestTheIdleWatchdogClassifiesItsOwnExpiry(t *testing.T) {
	ctx, watchdog := withIdleTimeout(context.Background(), time.Millisecond)
	<-watchdog.done // the watchdog's goroutine exits once it has fired

	if !watchdog.idleDeadlineExpired() {
		t.Fatal("idleDeadlineExpired() = false after the idle window passed silent, want true")
	}
	if !errors.Is(context.Cause(ctx), errIdleDeadlineExpired) {
		t.Fatalf("context.Cause() = %v, want the idle-deadline cause", context.Cause(ctx))
	}
	watchdog.stop()
	if !watchdog.idleDeadlineExpired() {
		t.Fatal("a stop after the expiry replaced the recorded cause; the first cause must stand")
	}
}

func TestTheIdleWatchdogDoesNotClaimAParentCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	_, watchdog := withIdleTimeout(parent, time.Hour)
	cancelParent()
	<-watchdog.done

	if watchdog.idleDeadlineExpired() {
		t.Fatal("idleDeadlineExpired() = true after the parent was cancelled, want false: the caller's cancellation keeps its own reason")
	}
}

func TestTheIdleWatchdogDoesNotClaimANaturalStop(t *testing.T) {
	_, watchdog := withIdleTimeout(context.Background(), time.Hour)
	watchdog.stop()

	if watchdog.idleDeadlineExpired() {
		t.Fatal("idleDeadlineExpired() = true after a natural stop, want false")
	}
}
