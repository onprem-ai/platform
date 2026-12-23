// The engine output capture: a launched engine's standard output and
// standard error, kept as a bounded ring of recent lines and fanned out to
// followers (docs/proposals/console-log-follow.md, "Direct-process
// replicas"). The engine process never waits on a follower: a follower that
// falls behind loses lines, and the count of what it lost is handed to it so
// the gap is said, never silent.

package engines

import (
	"bytes"
	"errors"
	"sync"
	"time"
)

// outputRingLines is how many recent lines of an engine's output are kept:
// the history a follower starts from. A bound with a reason, not a setting:
// the follow design asks for at most 1000 recent lines per output source,
// and twice that keeps a margin for a burst between two follows.
const outputRingLines = 2000

// outputLineMaximumBytes bounds one captured line, so a process that prints
// without a newline cannot grow the ring without bound. A longer line is cut
// into lines of this size. The console log redacts and caps every line far
// below this again; the bound here is only the memory one line may hold.
const outputLineMaximumBytes = 4096

// outputSubscriptionBufferLines is how many lines one follower may be behind
// before new lines are dropped for it (and counted).
const outputSubscriptionBufferLines = 1024

// ErrOutputNotCaptured says an engine's output cannot be followed because
// this process holds no pipe to it: the engine was adopted after a restart
// of the inference node's service (it was started by the previous process),
// or no engine was launched at all.
var ErrOutputNotCaptured = errors.New(
	"the output of this engine process is not captured: it was not started by this run of the inference node's service")

// OutputLine is one captured line and when the engine wrote it.
type OutputLine struct {
	At   time.Time
	Text string
}

// OutputCapture is one engine process's output: the ring of recent lines
// and the followers new lines are fanned out to. Safe for concurrent use;
// the executor publishes from the process's two reading goroutines
// (standard output and standard error).
type OutputCapture struct {
	mu          sync.Mutex
	ring        []OutputLine
	next        int
	full        bool
	subscribers map[*OutputSubscription]struct{}
	ended       bool
}

// NewOutputCapture creates an empty capture holding the newest 2000 lines.
func NewOutputCapture() *OutputCapture {
	return &OutputCapture{
		ring:        make([]OutputLine, outputRingLines),
		subscribers: map[*OutputSubscription]struct{}{},
	}
}

// Publish appends one line to the ring and offers it to every follower
// without blocking: a follower whose buffer is full misses the line, and
// the miss is counted on it.
func (c *OutputCapture) Publish(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	c.ring[c.next] = OutputLine{At: time.Now(), Text: line}
	c.next = (c.next + 1) % len(c.ring)
	if c.next == 0 {
		c.full = true
	}
	for subscription := range c.subscribers {
		select {
		case subscription.lines <- line:
		default:
			subscription.omittedLineCount++
		}
	}
}

// recentLocked is the newest lineCount lines of the ring, oldest first.
// Called with the mutex held.
func (c *OutputCapture) recentLocked(lineCount int) []OutputLine {
	held := c.next
	if c.full {
		held = len(c.ring)
	}
	lineCount = min(lineCount, held)
	recent := make([]OutputLine, 0, lineCount)
	for index := held - lineCount; index < held; index++ {
		position := index
		if c.full {
			position = (c.next + index) % len(c.ring)
		}
		recent = append(recent, c.ring[position])
	}
	return recent
}

// Recent is every line the ring holds, oldest first: a read of the engine's
// output that follows nothing. It answers after the output ended too.
func (c *OutputCapture) Recent() []OutputLine {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recentLocked(len(c.ring))
}

// Subscribe returns the newest historyLineCount lines and a subscription
// that receives every line after them. Taken under one lock, so no line
// falls between the history and the first live line, and none is in both.
func (c *OutputCapture) Subscribe(historyLineCount int) ([]string, *OutputSubscription) {
	c.mu.Lock()
	defer c.mu.Unlock()
	subscription := &OutputSubscription{
		capture: c,
		lines:   make(chan string, outputSubscriptionBufferLines),
	}
	recent := c.recentLocked(max(historyLineCount, 0))
	history := make([]string, 0, len(recent))
	for _, line := range recent {
		history = append(history, line.Text)
	}
	if c.ended {
		close(subscription.lines)
		return history, subscription
	}
	c.subscribers[subscription] = struct{}{}
	return history, subscription
}

// End closes every follower's channel: the process's output has ended.
// Later lines are dropped. Idempotent.
func (c *OutputCapture) End() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	c.ended = true
	for subscription := range c.subscribers {
		close(subscription.lines)
	}
	c.subscribers = map[*OutputSubscription]struct{}{}
}

// OutputSubscription is one follower of an engine's output.
type OutputSubscription struct {
	capture *OutputCapture
	lines   chan string
	// omittedLineCount is guarded by the capture's mutex.
	omittedLineCount int
}

// Lines delivers the engine's output lines as they are written. It is
// closed when the engine process's output ends: the process exited or was
// stopped.
func (s *OutputSubscription) Lines() <-chan string {
	return s.lines
}

// TakeOmittedLineCount returns how many lines this follower missed because
// it fell behind since the previous call, and resets the count.
func (s *OutputSubscription) TakeOmittedLineCount() int {
	s.capture.mu.Lock()
	defer s.capture.mu.Unlock()
	omitted := s.omittedLineCount
	s.omittedLineCount = 0
	return omitted
}

// Close ends this follow; the engine's output is no longer offered to it.
// Idempotent, and safe after the output ended.
func (s *OutputSubscription) Close() {
	s.capture.mu.Lock()
	defer s.capture.mu.Unlock()
	if _, subscribed := s.capture.subscribers[s]; !subscribed {
		return
	}
	delete(s.capture.subscribers, s)
	close(s.lines)
}

// outputLineWriter splits one of the process's streams into lines and
// publishes each; a trailing partial line is published by flush when the
// stream ends. It never blocks the process: publish is non-blocking.
type outputLineWriter struct {
	capture *OutputCapture
	carry   []byte
}

func (w *outputLineWriter) Write(data []byte) (int, error) {
	remaining := data
	for len(remaining) > 0 {
		index := bytes.IndexByte(remaining, '\n')
		if index < 0 {
			w.carry = append(w.carry, remaining...)
			for len(w.carry) >= outputLineMaximumBytes {
				w.capture.Publish(string(w.carry[:outputLineMaximumBytes]))
				w.carry = append(w.carry[:0], w.carry[outputLineMaximumBytes:]...)
			}
			break
		}
		w.carry = append(w.carry, remaining[:index]...)
		w.publishCarry()
		remaining = remaining[index+1:]
	}
	return len(data), nil
}

// publishCarry publishes the carried line, cut at the line bound, without
// its carriage return.
func (w *outputLineWriter) publishCarry() {
	line := bytes.TrimSuffix(w.carry, []byte{'\r'})
	for len(line) > outputLineMaximumBytes {
		w.capture.Publish(string(line[:outputLineMaximumBytes]))
		line = line[outputLineMaximumBytes:]
	}
	w.capture.Publish(string(line))
	w.carry = w.carry[:0]
}

// flush publishes a trailing line that had no newline.
func (w *outputLineWriter) flush() {
	if len(w.carry) > 0 {
		w.publishCarry()
	}
}

// boundedTail keeps the last limit bytes written to it: the engine's
// standard error as the exit diagnostics report it.
type boundedTail struct {
	mu        sync.Mutex
	limit     int
	collected []byte
}

func (t *boundedTail) Write(data []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.collected = append(t.collected, data...)
	if t.limit > 0 && len(t.collected) > t.limit {
		t.collected = append(t.collected[:0], t.collected[len(t.collected)-t.limit:]...)
	}
	return len(data), nil
}

func (t *boundedTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.collected)
}
