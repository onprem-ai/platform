// Package heartbeat is the application-level liveness of the inference
// node's two long-lived streams, the management stream and the inference API
// tunnel (docs/architecture/timeouts-and-liveness.md). Each side sends a
// heartbeat message every Interval once the stream is established, whatever
// else the stream carries, and a side that received no message of any kind
// from its peer for misses intervals treats the peer as dead and ends the
// stream.
//
// We do not rely on gRPC keepalive (HTTP/2 PING frames) for this, because
// the control plane's edge proxy terminates TLS and HTTP/2: a PING frame
// ends at the edge and says nothing about the control plane behind it,
// while a message crosses the edge like any other.
package heartbeat

import (
	"context"
	"fmt"
	"time"
)

const (
	// Interval is how often each side sends a heartbeat.
	Interval = 3 * time.Second
	// misses is how many intervals without any message from the peer end
	// the stream.
	misses = 3
)

// PeerSilentError ends a stream whose peer sent nothing for misses
// intervals.
type PeerSilentError struct {
	// Silence is how long nothing arrived.
	Silence time.Duration
}

func (e *PeerSilentError) Error() string {
	return fmt.Sprintf("no message of any kind arrived for %s (%d missed heartbeats)", e.SilenceText(), misses)
}

// SilenceText spells the silence for an operator: "9 seconds".
func (e *PeerSilentError) SilenceText() string { return seconds(e.Silence) }

// seconds spells a duration for an operator: "9 seconds".
func seconds(duration time.Duration) string {
	if duration%time.Second == 0 {
		return fmt.Sprintf("%d seconds", int64(duration/time.Second))
	}
	return duration.String()
}

// Monitor watches one stream: Received notes every message that arrived
// from the peer, and Run sends the heartbeats and answers the peer's
// silence.
type Monitor struct {
	interval time.Duration
	received chan struct{}
}

// NewMonitor is a monitor for one stream sending every interval (Interval
// in production; a package's own tests may shorten it).
func NewMonitor(interval time.Duration) *Monitor {
	return &Monitor{interval: interval, received: make(chan struct{}, 1)}
}

// silence is how long the peer may send nothing before Run gives up on it.
func (m *Monitor) silence() time.Duration { return misses * m.interval }

// Received notes that a message arrived from the peer. It never blocks: a
// note already pending covers this one.
func (m *Monitor) Received() {
	select {
	case m.received <- struct{}{}:
	default:
	}
}

// Run sends a heartbeat through send every interval, its sequence counting
// from 1, until ctx ends (answering nil) or send fails (answering its
// error). It answers a *PeerSilentError once no message arrived for
// Silence; the caller ends the stream with its own operator-readable
// reason.
func (m *Monitor) Run(ctx context.Context, send func(ctx context.Context, sequence uint64) error) error {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	silence := time.NewTimer(m.silence())
	defer silence.Stop()
	var sequence uint64
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.received:
			silence.Reset(m.silence())
		case <-silence.C:
			return &PeerSilentError{Silence: m.silence()}
		case <-ticker.C:
			sequence++
			if err := send(ctx, sequence); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
}
