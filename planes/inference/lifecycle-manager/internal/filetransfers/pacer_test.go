package filetransfers

import (
	"context"
	"testing"
	"time"
)

// The schedule is shared: two uploads of one node together keep to the rate,
// and the first chunk goes at once.
func TestUploadPacerKeepsAllUploadsToTheRateTogether(t *testing.T) {
	moment := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	pacer := &uploadPacer{bytesPerSecond: 2_000_000, now: func() time.Time { return moment }}

	if delay := pacer.reserve(1_000_000); delay != 0 {
		t.Fatalf("first chunk waits %s, want none", delay)
	}
	if delay := pacer.reserve(1_000_000); delay != 500*time.Millisecond {
		t.Fatalf("second chunk waits %s, want 500ms", delay)
	}
	// Another upload's chunk queues behind both.
	if delay := pacer.reserve(2_000_000); delay != time.Second {
		t.Fatalf("third chunk waits %s, want 1s", delay)
	}
	// Time passed beyond the schedule: no debt is carried into idle time.
	moment = moment.Add(10 * time.Second)
	if delay := pacer.reserve(1_000_000); delay != 0 {
		t.Fatalf("chunk after an idle period waits %s, want none", delay)
	}
}

func TestANilPacerNeverWaitsAndAZeroRateHasNone(t *testing.T) {
	var pacer *uploadPacer
	if err := pacer.wait(context.Background(), 1<<20); err != nil {
		t.Fatalf("nil pacer: %v", err)
	}
	if newUploadPacer(0) != nil {
		t.Fatal("a zero rate made a pacer")
	}
}

func TestAPacedWaitEndsWithItsContext(t *testing.T) {
	moment := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	pacer := &uploadPacer{bytesPerSecond: 1, now: func() time.Time { return moment }}
	pacer.reserve(1_000_000)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pacer.wait(ctx, 1); err == nil {
		t.Fatal("wait returned nil after its context ended")
	}
}

// A wait its context ended before its turn gives its booking back: cancelled
// and timed-out attempts must not push the shared schedule out and starve
// the uploads still running.
func TestCancelledWaitsDoNotDelayTheNextChunk(t *testing.T) {
	moment := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	pacer := &uploadPacer{bytesPerSecond: 1_000_000, now: func() time.Time { return moment }}
	if delay := pacer.reserve(1_000_000); delay != 0 {
		t.Fatalf("first chunk waits %s, want none", delay)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 5 {
		if err := pacer.wait(ctx, 1_000_000); err == nil {
			t.Fatal("wait returned nil after its context ended")
		}
	}
	if delay := pacer.reserve(1_000_000); delay != time.Second {
		t.Fatalf("the next chunk waits %s after five cancelled waits, want 1s", delay)
	}
}

// A cancelled booking with a later booking behind it gives back only the
// time no later booking stands on, the rule of x/time/rate's
// Reservation.Cancel: the later chunk keeps its turn, and nothing is booked
// on top of it.
func TestACancelledBookingKeepsTheTurnOfTheBookingBehindIt(t *testing.T) {
	moment := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	pacer := &uploadPacer{bytesPerSecond: 1_000_000, now: func() time.Time { return moment }}
	pacer.reserve(1_000_000)           // [0s, 1s)
	middle, _ := pacer.book(1_000_000) // [1s, 2s)
	last, _ := pacer.book(1_000_000)   // [2s, 3s)
	pacer.cancel(middle)
	if delay := pacer.reserve(1_000_000); delay != 3*time.Second {
		t.Fatalf("a chunk after a cancelled middle booking waits %s, want 3s", delay)
	}
	// The last two are given back in turn, newest first: the schedule
	// returns to the end of the middle booking, which stays spent because a
	// later booking stood on it when it was cancelled (the Limiter's rule).
	pacer.cancel(pacerBooking{start: moment.Add(3 * time.Second), end: moment.Add(4 * time.Second)})
	pacer.cancel(last)
	if delay := pacer.reserve(1_000_000); delay != 2*time.Second {
		t.Fatalf("a chunk after the bookings behind it were cancelled waits %s, want 2s", delay)
	}
}
