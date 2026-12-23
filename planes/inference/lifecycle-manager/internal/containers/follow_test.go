// The container log follow over the same unix-socket test daemon the engine
// tests use: the follow query, lines handed over as frames arrive (a frame
// torn across two writes included), the end of the log, the caller's
// cancellation, and a refusal carrying Docker's complete reason.
package containers

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// dockerFrame is one multiplexed log frame: the stream type, three zero
// bytes, the big-endian size, and the payload.
func dockerFrame(streamType byte, payload string) []byte {
	frame := make([]byte, 8, 8+len(payload))
	frame[0] = streamType
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload))) //nolint:gosec // test payloads are tiny
	return append(frame, payload...)
}

// lineRecorder collects followed lines and wakes a waiter per line.
type lineRecorder struct {
	mu    sync.Mutex
	lines []LogLine
	wake  chan struct{}
}

func newLineRecorder() *lineRecorder { return &lineRecorder{wake: make(chan struct{}, 1)} }

func (r *lineRecorder) record(line LogLine) {
	r.mu.Lock()
	r.lines = append(r.lines, line)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *lineRecorder) snapshot() []LogLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]LogLine(nil), r.lines...)
}

// waitFor blocks until count lines were recorded; the follow's own error
// channel ending first is a failure.
func (r *lineRecorder) waitFor(t *testing.T, count int, followDone <-chan error) []LogLine {
	t.Helper()
	for {
		if lines := r.snapshot(); len(lines) >= count {
			return lines
		}
		select {
		case <-r.wake:
		case err := <-followDone:
			t.Fatalf("the follow ended (%v) with %d lines, want %d", err, len(r.snapshot()), count)
		case <-t.Context().Done():
			t.Fatalf("the test ended waiting for %d lines", count)
		}
	}
}

func TestFollowContainerLogsHandsOverLinesAsTheyArriveUntilCancelled(t *testing.T) {
	queries := make(chan string, 1)
	releaseLive := make(chan struct{})
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = w.Write(dockerFrame(1, "history one\nhistory two\n"))
		// A stderr frame torn across two writes: the decoder must hold the
		// first half until the rest arrives.
		frame := dockerFrame(2, "a warning\n")
		_, _ = w.Write(frame[:5])
		flusher.Flush()
		<-releaseLive
		_, _ = w.Write(frame[5:])
		_, _ = w.Write(dockerFrame(1, "live line\n"))
		flusher.Flush()
		<-r.Context().Done()
	})
	recorder := newLineRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.FollowContainerLogs(ctx, "c1", 500, recorder.record) }()

	query := <-queries
	for _, want := range []string{"follow=1", "stdout=1", "stderr=1", "tail=500", "timestamps=0"} {
		if !strings.Contains(query, want) {
			t.Fatalf("query = %q, want %s", query, want)
		}
	}
	history := recorder.waitFor(t, 2, done)
	if history[0] != (LogLine{Stream: LogStreamStdout, Text: "history one"}) || history[1].Text != "history two" {
		t.Fatalf("history = %+v", history)
	}
	close(releaseLive)
	lines := recorder.waitFor(t, 4, done)
	if lines[2] != (LogLine{Stream: LogStreamStderr, Text: "a warning"}) || lines[3].Text != "live line" {
		t.Fatalf("live lines = %+v", lines[2:])
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("FollowContainerLogs() = %v, want the cancellation", err)
	}
}

func TestFollowContainerLogsEndsWhenTheLogEnds(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// A TTY container's raw text, its last line without a newline.
		_, _ = w.Write([]byte("raw one\nraw two"))
	})
	recorder := newLineRecorder()
	if err := client.FollowContainerLogs(context.Background(), "c1", 10, recorder.record); err != nil {
		t.Fatalf("FollowContainerLogs() = %v, want nil at the log's end", err)
	}
	lines := recorder.snapshot()
	if len(lines) != 2 || lines[0].Text != "raw one" || lines[1].Text != "raw two" || lines[1].Stream != LogStreamUnspecified {
		t.Fatalf("lines = %+v", lines)
	}
}

func TestFollowContainerLogsSaysAMissingContainerIsGone(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("No such container: c1"))
	})
	err := client.FollowContainerLogs(context.Background(), "c1", 10, func(LogLine) {})
	var notFound *DockerNotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("FollowContainerLogs() = %v, want a DockerNotFoundError", err)
	}
	if !strings.Contains(err.Error(), "HTTP 404") || !strings.Contains(err.Error(), "No such container: c1") {
		t.Fatalf("FollowContainerLogs() = %v, want the status and Docker's complete body", err)
	}
}

func TestFollowContainerLogsCarriesAnyOtherRefusalWhole(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("daemon is confused"))
	})
	err := client.FollowContainerLogs(context.Background(), "c1", 10, func(LogLine) {})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "daemon is confused") {
		t.Fatalf("FollowContainerLogs() = %v, want the status and Docker's complete body", err)
	}
}

func TestFollowLogDecoderCutsAnEndlessLineAtTheBound(t *testing.T) {
	var lines []LogLine
	decoder := &followLogDecoder{onLine: func(line LogLine) { lines = append(lines, line) }}
	if err := decoder.feed(dockerFrame(1, strings.Repeat("x", followLineMaximumBytes+10))); err != nil {
		t.Fatal(err)
	}
	decoder.flush()
	if len(lines) != 2 || len(lines[0].Text) != followLineMaximumBytes || len(lines[1].Text) != 10 {
		t.Fatalf("got %d lines, want the bound's piece and the rest", len(lines))
	}
}

func TestReadContainerLogsAnswersTheWindowsLinesWithTheirTimes(t *testing.T) {
	queries := make(chan url.Values, 1)
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(dockerFrame(1, "2026-12-01T07:51:43.123456789Z loading weights\n"))
		_, _ = w.Write(dockerFrame(2, "2026-12-01T07:51:44.000000000Z \n2026-12-01T07:51:45.000000000Z out of memory\n"))
	})
	since := time.Date(2026, 12, 1, 7, 45, 0, 0, time.UTC)
	var lines []TimedLogLine
	err := client.ReadContainerLogs(context.Background(), "c1",
		ContainerLogWindow{Since: since, Until: since.Add(time.Hour), Tail: 11},
		func(line TimedLogLine) { lines = append(lines, line) })
	if err != nil {
		t.Fatalf("ReadContainerLogs() = %v", err)
	}
	query := <-queries
	for name, want := range map[string]string{
		"timestamps": "1", "tail": "11", "since": "1796111100.000000000", "until": "1796114700.000000000", "follow": "",
	} {
		if got := query.Get(name); got != want {
			t.Errorf("query %s = %q, want %q", name, got, want)
		}
	}
	if len(lines) != 2 || lines[0].Text != "loading weights" || lines[1].Text != "out of memory" ||
		lines[1].Stream != LogStreamStderr {
		t.Fatalf("lines = %+v", lines)
	}
	if want := time.Date(2026, 12, 1, 7, 51, 43, 123456789, time.UTC); !lines[0].At.Equal(want) {
		t.Fatalf("the first line's time = %s, want %s", lines[0].At, want)
	}
}
