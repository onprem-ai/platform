package testwait

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type recordingT struct {
	testing.TB
	fatalfs []string
}

// Helper is the one testing.TB method the waits call besides Fatalf; a
// no-op stands in for the real one the embedded nil interface cannot.
func (r *recordingT) Helper() {}

func (r *recordingT) Fatalf(format string, args ...any) {
	r.fatalfs = append(r.fatalfs, fmt.Sprintf(format, args...))
}

func TestEventuallyReturnsWhenTheConditionHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		Eventually(&recordingT{}, func() bool {
			attempts++
			return attempts == 3
		}, "the third attempt")
		if attempts != 3 {
			t.Fatalf("attempts = %d, want 3", attempts)
		}
	})
}

func TestEventuallyFailsNamingTheConditionAndTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &recordingT{}
		EventuallyWithin(recorder, 20*time.Millisecond, func() bool { return false },
			"the condition that never holds")
		if len(recorder.fatalfs) != 1 {
			t.Fatalf("fatalfs = %d, want 1", len(recorder.fatalfs))
		}
		want := "timed out after 20ms waiting for the condition that never holds"
		if recorder.fatalfs[0] != want {
			t.Fatalf("message = %q, want %q", recorder.fatalfs[0], want)
		}
	})
}

func TestEventuallyInContextEndsWithTheContextReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &recordingT{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		EventuallyInContext(ctx, recorder, time.Minute, func() bool { cancel(); return false },
			"the wait its caller cancelled")
		if len(recorder.fatalfs) != 1 {
			t.Fatalf("fatalfs = %d, want 1", len(recorder.fatalfs))
		}
		// The message names the context's reason and the deadline; the elapsed
		// share is whatever the cancel timing produced, so the assertion checks
		// the parts that are the contract, not the clock.
		got := recorder.fatalfs[0]
		for _, want := range []string{
			"the wait for the wait its caller cancelled ended with its context: context canceled",
			"of the 1m0s deadline",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("message = %q, want it to contain %q", got, want)
			}
		}
	})
}

func TestNeverFailsTheMomentTheConditionHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &recordingT{}
		neverHeld := true
		Never(recorder, 50*time.Millisecond, func() bool {
			if neverHeld {
				neverHeld = false
				return false
			}
			return true
		}, "the bad thing")
		if len(recorder.fatalfs) != 1 {
			t.Fatalf("fatalfs = %d, want 1", len(recorder.fatalfs))
		}
		want := "the bad thing happened within 50ms, and the test promised it would not"
		if recorder.fatalfs[0] != want {
			t.Fatalf("message = %q, want %q", recorder.fatalfs[0], want)
		}
	})
}

func TestNeverPassesWhenTheConditionNeverHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &recordingT{}
		started := time.Now()
		Never(recorder, 10*time.Millisecond, func() bool { return false },
			"the bad thing that never happens")
		if len(recorder.fatalfs) != 0 {
			t.Fatalf("fatalfs = %d, want 0", len(recorder.fatalfs))
		}
		if elapsed := time.Since(started); elapsed != 10*time.Millisecond {
			t.Fatalf("the observation exceeded its virtual-time window: %s", elapsed)
		}
	})
}
