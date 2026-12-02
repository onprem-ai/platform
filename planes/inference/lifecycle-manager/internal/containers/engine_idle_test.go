package containers

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The streaming-deadline regression tests (the flagged-gaps register's
// live finding): the streaming Docker calls time out only on IDLE — silence
// between progress events — never on a total deadline; the non-streaming
// calls keep their total deadline. The short call timeout comes through
// the client's constructor seam (Dial), so each case runs in milliseconds
// where the live failure ran minutes.

// The timeout tests run entirely inside synctest. A real socket is external
// I/O and prevents fake time from advancing; net.Pipe keeps the actual HTTP
// client/server protocol while making every blocking operation observable.
type idleTestListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func (l *idleTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *idleTestListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *idleTestListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "___probe___docker", Net: "unix"}
}

func (l *idleTestListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	}
}

func newEngineTestServerWithTimeout(t *testing.T, handler http.HandlerFunc, timeout time.Duration) *EngineClient {
	t.Helper()
	listener := &idleTestListener{connections: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: handler}
	serving := make(chan struct{})
	go func() {
		close(serving)
		_ = server.Serve(listener)
	}()
	<-serving
	t.Cleanup(func() { _ = server.Close() })
	client, err := Dial(listener.Addr().String(), timeout)
	if err != nil {
		t.Fatalf("could not dial the test daemon: %v", err)
	}
	client.http.Transport.(*http.Transport).DialContext = listener.dial
	t.Cleanup(client.Close)
	return client
}

// pullEventLine is one /images/create progress line.
func pullEventLine(sequence int) string {
	return fmt.Sprintf(`{"status":"Downloading","id":"layer-1","progressDetail":{"current":%d,"total":100}}`, sequence*10)
}

// streamingPullHandler answers /images/create with `events` progress lines
// `every` apart, then either closes the stream (when silence is false) or
// holds it open with nothing further (the silent case).
func streamingPullHandler(t *testing.T, events int, every time.Duration, silence bool, lastEventAt chan<- time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.44/images/create" && r.URL.Path != "/images/create" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		for sequence := 1; sequence <= events; sequence++ {
			_, _ = w.Write([]byte(pullEventLine(sequence) + "\n"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			// These are virtual-time progress intervals, not scheduler delays.
			select {
			case <-time.After(every):
			case <-r.Context().Done():
				return
			}
		}
		lastEventAt <- time.Now()
		if silence {
			// Remain silent until the client really cancels the request.
			<-r.Context().Done()
			return
		}
	}
}

func TestEnginePullImageOutlivesTheTotalTimeoutWhileFlowing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A slow-but-flowing stream — one progress event every 50ms — runs
		// 500ms in total under a 150ms call timeout and COMPLETES. A total
		// deadline would kill this pull at 150ms; the idle watchdog never
		// kills a stream that keeps producing events.
		const callTimeout = 150 * time.Millisecond
		lastEventAt := make(chan time.Time, 1)
		client := newEngineTestServerWithTimeout(t,
			streamingPullHandler(t, 10, 50*time.Millisecond, false, lastEventAt), callTimeout)
		started := time.Now()
		events, err := client.PullImage(context.Background(), "registry.example.com/big:20gb")
		if err != nil {
			t.Fatalf("PullImage() on a flowing stream = %v, want completion past the call timeout", err)
		}
		if len(events) != 10 {
			t.Fatalf("events = %d, want all 10", len(events))
		}
		flowed := time.Since(started)
		if flowed < 450*time.Millisecond {
			t.Fatalf("the stream completed after only %v, want the full 500ms flowing phase; a stream that outlives the %v call timeout", flowed, callTimeout)
		}
		if last := <-lastEventAt; last.Sub(started) < 450*time.Millisecond {
			t.Fatalf("the server only produced events for %v, want the full flowing phase", last.Sub(started))
		}
	})
}

func TestEnginePullImageTimesOutOnlyOnSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The same flowing stream first OUTLIVES the 150ms call timeout (six
		// events over 300ms), then goes silent — and only the silence cancels
		// it: the failure arrives one idle window after the LAST event, with
		// the complete reason, not at any total deadline.
		const callTimeout = 150 * time.Millisecond
		lastEventAt := make(chan time.Time, 1)
		client := newEngineTestServerWithTimeout(t,
			streamingPullHandler(t, 6, 50*time.Millisecond, true, lastEventAt), callTimeout)
		started := time.Now()
		type result struct {
			events []ImagePullEvent
			err    error
		}
		done := make(chan result, 1)
		go func() {
			events, err := client.PullImage(context.Background(), "registry.example.com/big:20gb")
			done <- result{events: events, err: err}
		}()
		select {
		case outcome := <-done:
			if outcome.err == nil {
				t.Fatal("PullImage() on a stream that went silent should fail")
			}
			detail := outcome.err.Error()
			if !strings.Contains(detail, "context deadline exceeded") {
				t.Fatalf("error = %q, want the deadline vocabulary a timed-out call surfaces", detail)
			}
			if !strings.Contains(detail, "no pull progress events for 150ms") {
				t.Fatalf("error = %q, want the silence window named", detail)
			}
			if len(outcome.events) != 6 {
				t.Fatalf("events before the failure = %d, want the 6 the stream produced", len(outcome.events))
			}
			lastEvent := <-lastEventAt
			if failureAt := time.Since(started); failureAt < lastEvent.Sub(started) {
				t.Fatalf("the failure arrived at %v, before the last event at %v; the idle window does not precede the silence", failureAt, lastEvent.Sub(started))
			}
			if failureAt := time.Since(started); failureAt < 6*50*time.Millisecond {
				t.Fatalf("the failure arrived at %v, inside the flowing phase; a total deadline is still in force", failureAt)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("the silent stream was not cancelled within the idle window")
		}
	})
}

func TestEnginePullImageEventsStreamOutlivesTheTotalTimeoutWhileFlowing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The IMAGE_PULLING fallback's stream (PullImageEventsStream) carries
		// the same semantics: every event reaches onEvent as it arrives and a
		// flowing stream completes past the call timeout.
		const callTimeout = 150 * time.Millisecond
		lastEventAt := make(chan time.Time, 1)
		client := newEngineTestServerWithTimeout(t,
			streamingPullHandler(t, 8, 50*time.Millisecond, false, lastEventAt), callTimeout)
		seen := 0
		started := time.Now()
		err := client.PullImageEventsStream(context.Background(), "registry.example.com/big:20gb",
			func(ImagePullEvent) error { seen++; return nil })
		if err != nil {
			t.Fatalf("PullImageEventsStream() on a flowing stream = %v, want completion", err)
		}
		if seen != 8 {
			t.Fatalf("onEvent calls = %d, want all 8", seen)
		}
		if flowed := time.Since(started); flowed < 350*time.Millisecond {
			t.Fatalf("the stream completed after only %v, want the full 400ms flowing phase; a stream that outlives the %v call timeout", flowed, callTimeout)
		}
	})
}

func TestEngineNonStreamingCallKeepsItsTotalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The per-request bound on a bounded payload: a call that never
		// answers still dies at the call timeout — the non-streaming
		// surface never gains the streaming calls' unbounded total.
		client := newEngineTestServerWithTimeout(t, func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, 150*time.Millisecond)
		started := time.Now()
		_, err := client.DaemonFacts(context.Background())
		if err == nil {
			t.Fatal("DaemonFacts() against a silent daemon should fail at the total deadline")
		}
		if !strings.Contains(err.Error(), "context deadline exceeded") {
			t.Fatalf("error = %q, want the total deadline's reason", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("Info() took %v, want the 150ms total deadline", elapsed)
		}
	})
}

func TestEngineStreamingCallStillHonoursTheCallersOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A caller's own deadline still bounds a streaming call — it sits
		// above the idle timeout: the pull dies at the CALLER's 250ms
		// deadline on a stream that keeps flowing, with the caller's
		// reason, not the idle watchdog's.
		const callTimeout = 5 * time.Second
		lastEventAt := make(chan time.Time, 1)
		client := newEngineTestServerWithTimeout(t,
			streamingPullHandler(t, 80, 50*time.Millisecond, true, lastEventAt), callTimeout)
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err := client.PullImage(ctx, "registry.example.com/big:20gb")
		if err == nil {
			t.Fatal("PullImage() under a caller deadline should fail at that deadline")
		}
		if !strings.Contains(err.Error(), "context deadline exceeded") {
			t.Fatalf("error = %q, want the caller's deadline reason", err)
		}
		if strings.Contains(err.Error(), "no pull progress events for") {
			t.Fatalf("error = %q, want the caller's deadline, not the idle watchdog's reason", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("PullImage() took %v, want the caller's 250ms deadline", elapsed)
		}
	})
}

func TestEngineContainerLogsTailTimesOutOnSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The error report collector's log tail: the response streams chunk
		// by chunk, so the bound is silence between chunks — a log that
		// trickles past the call timeout survives, and one that stops is
		// cancelled one idle window later with the complete reason.
		const callTimeout = 150 * time.Millisecond
		lastChunkAt := make(chan time.Time, 1)
		client := newEngineTestServerWithTimeout(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			for sequence := 0; sequence < 6; sequence++ {
				_, _ = w.Write(dockerLogFrame(1, fmt.Sprintf("engine line %d\n", sequence)))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				select {
				case <-time.After(50 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
			lastChunkAt <- time.Now()
			<-r.Context().Done() // silent until the idle watchdog cancels
		}, callTimeout)
		started := time.Now()
		type result struct {
			payload []byte
			err     error
		}
		done := make(chan result, 1)
		go func() {
			payload, err := client.ContainerLogsTail(context.Background(), "container-abc", 5000)
			done <- result{payload: payload, err: err}
		}()
		select {
		case outcome := <-done:
			if outcome.err == nil {
				t.Fatal("ContainerLogsTail() on a stream that went silent should fail")
			}
			detail := outcome.err.Error()
			if !strings.Contains(detail, "context deadline exceeded") {
				t.Fatalf("error = %q, want the deadline vocabulary", detail)
			}
			if !strings.Contains(detail, "no log bytes for 150ms") {
				t.Fatalf("error = %q, want the silence window named", detail)
			}
			// The partial body is discarded on a mid-stream failure: the
			// reason is the evidence, and the collector's guarded read
			// falls back to no log at all.
			if len(outcome.payload) != 0 {
				t.Fatalf("payload = %q, want none; a failed read carries its reason, not a partial log", string(outcome.payload))
			}
			if failureAt := time.Since(started); failureAt < 6*50*time.Millisecond {
				t.Fatalf("the failure arrived at %v, inside the flowing phase; a total deadline is still in force", failureAt)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("the silent log stream was not cancelled within the idle window")
		}
	})
}

func TestEngineDaemonEventsTimesOutOnSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The daemon's /events stream: the daemon holds the response open
		// until `until`, sending an event each time one occurs, and the
		// idle watchdog bounds each read — so a window whose events stop
		// mid-stream is cancelled one idle window later, while the events
		// that arrived are still parsed.
		const callTimeout = 150 * time.Millisecond
		client := newEngineTestServerWithTimeout(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1.44/events" && r.URL.Path != "/events" {
				t.Errorf("path = %q", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Type":"container","Action":"start","time":1700000000}` + "\n"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done() // no end until the client cancels
		}, callTimeout)
		started := time.Now()
		type result struct {
			events []RuntimeEvent
			err    error
		}
		done := make(chan result, 1)
		go func() {
			events, err := client.DaemonEvents(context.Background(), 1700000000, 1700000900)
			done <- result{events: events, err: err}
		}()
		select {
		case outcome := <-done:
			if outcome.err == nil {
				t.Fatal("DaemonEvents() on a stream that went silent should fail")
			}
			detail := outcome.err.Error()
			if !strings.Contains(detail, "context deadline exceeded") {
				t.Fatalf("error = %q, want the deadline vocabulary", detail)
			}
			if !strings.Contains(detail, "no daemon events for 150ms") {
				t.Fatalf("error = %q, want the silence window named", detail)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("the silent daemon events stream was not cancelled within the idle window")
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("DaemonEvents() took %v, want the idle window to bound it", elapsed)
		}
	})
}
