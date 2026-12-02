package heartbeat

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// TestHeartbeatsGoOutEveryIntervalCountingFromOne: virtual time makes the
// cadence exact. A peer that keeps talking keeps the stream up.
func TestHeartbeatsGoOutEveryIntervalCountingFromOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		monitor := NewMonitor(Interval)
		started := time.Now()
		var sent []uint64
		var at []time.Duration
		tenth := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- monitor.Run(ctx, func(_ context.Context, sequence uint64) error {
				sent = append(sent, sequence)
				at = append(at, time.Since(started))
				monitor.Received() // the peer answers every heartbeat
				if sequence == 10 {
					close(tenth)
				}
				return nil
			})
		}()
		<-tenth
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run() = %v, want nil after cancellation", err)
		}
		if len(sent) != 10 || sent[0] != 1 || sent[9] != 10 {
			t.Fatalf("heartbeats = %v, want 1..10", sent)
		}
		for index, moment := range at {
			if want := time.Duration(index+1) * Interval; moment != want {
				t.Fatalf("heartbeat %d went out at %s, want %s", index+1, moment, want)
			}
		}
	})
}

// TestASilentPeerIsDeadAfterThreeIntervals: with nothing received, Run gives
// up exactly at misses intervals, while still having sent its own
// heartbeats; one message received in between restarts the count.
func TestASilentPeerIsDeadAfterThreeIntervals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		monitor := NewMonitor(Interval)
		started := time.Now()
		sent := 0
		err := monitor.Run(t.Context(), func(context.Context, uint64) error {
			sent++
			if sent == 2 {
				monitor.Received() // the peer's only message, at 6 s
			}
			return nil
		})
		var silent *PeerSilentError
		if !errors.As(err, &silent) {
			t.Fatalf("Run() = %v, want the silent-peer verdict", err)
		}
		// Silent since 6 s: dead at 6 s + 9 s.
		if elapsed := time.Since(started); elapsed != 2*Interval+misses*Interval {
			t.Fatalf("the peer was declared dead after %s, want %s", elapsed, 2*Interval+misses*Interval)
		}
		if silent.Error() != "no message of any kind arrived for 9 seconds (3 missed heartbeats)" {
			t.Fatalf("the verdict reads %q", silent.Error())
		}
	})
}

// TestASendFailureEndsTheMonitorWithItsReason: the stream is gone; the
// failure is the caller's to report.
func TestASendFailureEndsTheMonitorWithItsReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broken := errors.New("___probe___ the stream broke")
		err := NewMonitor(Interval).Run(t.Context(), func(context.Context, uint64) error { return broken })
		if !errors.Is(err, broken) {
			t.Fatalf("Run() = %v, want the send failure", err)
		}
	})
}
