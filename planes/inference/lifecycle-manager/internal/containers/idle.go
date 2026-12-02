// The streaming Docker calls' idle watchdog. A streaming call's timeout is
// a PER-READ bound — a bound on SILENCE between progress events, never a
// total deadline: a healthy 20 GB image pull that keeps streaming for an
// hour never times out; a stream that goes silent for the call timeout is
// cancelled. The non-streaming calls keep the total deadline (withTimeout),
// a per-request bound on a bounded payload, which is where a total deadline
// is the correct shape.

package containers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// errIdleDeadlineExpired is the watchdog's own cancellation cause: the
// idle window passed without a read. It is the one record of why the
// watchdog's context ended — context.Cause answers it, so a stop, a
// parent cancellation, and an idle expiry stay distinguishable without a
// hand-kept flag beside the context.
var errIdleDeadlineExpired = errors.New("the stream's idle deadline expired")

// idleWatchdog cancels its context once the configured interval passes
// without a read notification. The stream loop notifies on every event or
// chunk read; the watchdog's goroutine resets its timer on each
// notification and fires the cancellation when the timer expires.
type idleWatchdog struct {
	// notify carries read notifications to the watchdog goroutine; one
	// buffered slot is enough — a pending notification restarts the idle
	// window exactly like a fresh one.
	notify chan struct{}
	// ctx is the watchdog's own context; its cause says whether the idle
	// deadline fired (errIdleDeadlineExpired), and context.Cause gives
	// the ordering a reader needs: the cause is set before the context
	// reports done.
	ctx    context.Context
	done   chan struct{}
	cancel context.CancelCauseFunc
}

// withIdleTimeout starts the idle watchdog over parent: the returned
// context is cancelled when interval passes without a read notification,
// when stop runs, or when the parent is cancelled — a caller's own
// deadline still bounds the call, sitting above the idle timeout. The
// stream reader must call notifyRead for every event or chunk it reads.
func withIdleTimeout(parent context.Context, interval time.Duration) (context.Context, *idleWatchdog) {
	if interval <= 0 {
		interval = DockerCallTimeout
	}
	ctx, cancel := context.WithCancelCause(parent)
	watchdog := &idleWatchdog{
		notify: make(chan struct{}, 1),
		ctx:    ctx,
		done:   make(chan struct{}),
		cancel: cancel,
	}
	go watchdog.loop(ctx, interval)
	return ctx, watchdog
}

// loop is the watchdog's goroutine: reset the timer on every notification,
// cancel when the idle window expires. It returns when the context is
// cancelled — by stop, by the parent, or by its own firing.
func (w *idleWatchdog) loop(ctx context.Context, interval time.Duration) {
	defer close(w.done)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-w.notify:
			// Bytes arrived: the idle window restarts. The drain handles a
			// timer that fired concurrently with this notification.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(interval)
		case <-timer.C:
			w.cancel(errIdleDeadlineExpired)
			return
		case <-ctx.Done():
			return
		}
	}
}

// notifyRead records that the stream produced something — an event, a
// chunk, any bytes. Never blocks: a pending notification is enough to
// restart the idle window.
func (w *idleWatchdog) notifyRead() {
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

// idleDeadlineExpired reports whether the idle deadline itself expired —
// as opposed to the caller's cancellation or the stream's natural end.
func (w *idleWatchdog) idleDeadlineExpired() bool {
	return errors.Is(context.Cause(w.ctx), errIdleDeadlineExpired)
}

// stop cancels the watchdog's context and waits for its goroutine to exit,
// so a finished stream leaves nothing running.
func (w *idleWatchdog) stop() {
	w.cancel(context.Canceled)
	<-w.done
}

// notifyingReader wraps one streaming response body so every underlying
// read that delivered bytes notifies the watchdog. Notification happens at
// the byte level, not the line level: a line scanner that returns only on
// complete lines would otherwise miss the activity of a single huge line
// still trickling in.
type notifyingReader struct {
	body     io.Reader
	watchdog *idleWatchdog
}

func (r *notifyingReader) Read(buffer []byte) (int, error) {
	read, err := r.body.Read(buffer)
	if read > 0 {
		r.watchdog.notifyRead()
	}
	return read, err
}

// idleTimeoutDetail is the complete reason a stream was cancelled by the
// idle watchdog: the deadline vocabulary the total-deadline path produces
// (a timed-out Docker call reports one deadline vocabulary whichever bound
// fired), what the silence was, and the underlying transport error.
func idleTimeoutDetail(what string, window time.Duration, cause error) string {
	return fmt.Sprintf("context deadline exceeded: no %s for %s: %s", what, window, cause)
}

// streamFailureDetail picks the failure detail for one streaming read
// error: the idle watchdog's complete reason when the idle deadline
// expired, the error's own complete text otherwise (a caller cancellation
// or a transport failure keeps its reason).
func streamFailureDetail(what string, window time.Duration, err error, idleExpired bool) string {
	if idleExpired {
		return idleTimeoutDetail(what, window, err)
	}
	return err.Error()
}
