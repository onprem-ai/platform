package filetransfers

import (
	"context"
	"sync"
	"time"
)

// uploadPacer holds this node's error report package uploads to a rate, all of
// them together: the packages travel to the control plane by themselves soon
// after each failure (docs/architecture/error-reports.md),
// and the machine's uplink also carries the inference traffic.
//
// It keeps one schedule: each chunk may start once the chunks before it,
// across every upload, have had their time at the rate. The first chunk goes
// at once, and a chunk whose wait ends with its context gives its time back.
// golang.org/x/time/rate's Limiter (with Reservation.Cancel) has the same
// semantics, but it is not a dependency of this module, and a dependency is
// never added for a few dozen lines (SECURITY.md, supply chain).
type uploadPacer struct {
	bytesPerSecond float64
	now            func() time.Time

	mu sync.Mutex
	// next is the moment the next chunk may start.
	next time.Time
}

// pacerBooking is one chunk's place in the schedule: it may start at start,
// and the schedule is held for it until end.
type pacerBooking struct {
	start time.Time
	end   time.Time
}

func newUploadPacer(bytesPerSecond int64) *uploadPacer {
	if bytesPerSecond <= 0 {
		return nil
	}
	return &uploadPacer{bytesPerSecond: float64(bytesPerSecond), now: time.Now}
}

// duration is how long size bytes take at the rate.
func (p *uploadPacer) duration(size int64) time.Duration {
	return time.Duration(float64(size) / p.bytesPerSecond * float64(time.Second))
}

// book places a chunk of size bytes in the schedule and is how long it must
// wait before it starts; zero when it may start now.
func (p *uploadPacer) book(size int) (pacerBooking, time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.next.Before(now) {
		p.next = now
	}
	booking := pacerBooking{start: p.next, end: p.next.Add(p.duration(int64(size)))}
	p.next = booking.end
	return booking, booking.start.Sub(now)
}

// reserve books a chunk of size bytes and is how long it must wait before it
// starts; zero when it may start now.
func (p *uploadPacer) reserve(size int) time.Duration {
	_, delay := p.book(size)
	return delay
}

// cancel gives back the part of a booking that no later booking stands on,
// the rule of x/time/rate's Reservation.Cancel: a later chunk keeps the turn
// it was given, and the schedule never moves back before now.
func (p *uploadPacer) cancel(booking pacerBooking) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if !booking.start.After(now) {
		// Its turn had come: the time is spent.
		return
	}
	giveBack := booking.end.Sub(booking.start) - p.next.Sub(booking.end)
	if giveBack <= 0 {
		return
	}
	p.next = p.next.Add(-giveBack)
	if p.next.Before(now) {
		p.next = now
	}
}

// wait books a chunk and waits for its turn; it ends early, with the
// context's error, when the context ends, and then gives the turn back. A
// nil pacer never waits.
func (p *uploadPacer) wait(ctx context.Context, size int) error {
	if p == nil {
		return nil
	}
	booking, delay := p.book(size)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		p.cancel(booking)
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
