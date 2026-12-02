package transport

import (
	"errors"
	"math/rand/v2"
	"sync"
	"time"
)

// Reconnect timing, the one policy of every connection an inference node
// opens. After a connection that was established ends, the first attempt is
// immediate: a small deployment recovers at once. Only a failed attempt
// waits, with full jitter: a uniform draw between zero and a ceiling that
// doubles from FirstRetryCeiling to MaxRetryCeiling (1, 2, 4, 8, 10 s), so a
// node that cannot connect tries again within 10 seconds, 5 on average. At
// scale, a mass reconnect after a control plane restart is spread by the
// jitter and by the transport endpoint's admission refusal and its
// Retry-After, not by a long wait on every node.
const (
	FirstRetryCeiling = 1 * time.Second
	MaxRetryCeiling   = 10 * time.Second
)

// Backoff is the reconnect timing of one connection's run loop. It is not
// safe for concurrent use: each run loop owns one.
//
// grpc-go's own connection backoff (base 1 s, factor 1.6, 20 % jitter, cap
// 120 s) was considered and is not used: its jitter is proportional, so
// nodes that failed together retry together, and its cap is far above
// MaxRetryCeiling.
type Backoff struct {
	ceiling time.Duration
	random  func() float64
}

// NewBackoff is a Backoff at its start: the next Wait answers zero.
func NewBackoff() *Backoff { return &Backoff{} }

// Wait is how long to wait before the next attempt, given how the previous
// one ended: nil error after an established connection ended (or before the
// first attempt), or the attempt's failure. A failure that asked for a wait
// (an UpgradeRefusedError with RetryAfter) is honored, with jitter on top so
// every refused node does not return at the same second.
func (b *Backoff) Wait(previous error) time.Duration {
	if previous == nil {
		b.ceiling = 0
		return 0
	}
	if b.ceiling == 0 {
		b.ceiling = FirstRetryCeiling
	} else {
		b.ceiling = min(b.ceiling*2, MaxRetryCeiling)
	}
	jittered := time.Duration(b.sample() * float64(b.ceiling))
	var refused *UpgradeRefusedError
	if errors.As(previous, &refused) && refused.RetryAfter > 0 {
		return refused.RetryAfter + time.Duration(b.sample()*float64(refused.RetryAfter))
	}
	return jittered
}

// Established tells the backoff a connection came up: the next ending starts
// over at an immediate attempt.
func (b *Backoff) Established() { b.ceiling = 0 }

func (b *Backoff) sample() float64 {
	if b.random != nil {
		return b.random()
	}
	return rand.Float64() //nolint:gosec // reconnect jitter, never credential material
}

// RateAdmission admits at most a fixed number of new connections per
// second (a token bucket), and asks the refused to come back after a random
// wait between one and MaxRefusedWait, so they do not return together.
type RateAdmission struct {
	mu       sync.Mutex
	perSec   float64
	burst    float64
	tokens   float64
	last     time.Time
	now      func() time.Time
	random   func() float64
	maxDelay time.Duration
}

// MaxRefusedWait bounds the Retry-After an admission refusal asks for.
const MaxRefusedWait = 5 * time.Second

// NewRateAdmission admits perSecond connections per second on average, and
// up to that many at once.
func NewRateAdmission(perSecond int) *RateAdmission {
	return &RateAdmission{
		perSec:   float64(perSecond),
		burst:    float64(perSecond),
		tokens:   float64(perSecond),
		now:      time.Now,
		maxDelay: MaxRefusedWait,
	}
}

// Allow implements Admission.
func (r *RateAdmission) Allow() (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if !r.last.IsZero() {
		r.tokens = min(r.burst, r.tokens+now.Sub(r.last).Seconds()*r.perSec)
	}
	r.last = now
	if r.tokens >= 1 {
		r.tokens--
		return true, 0
	}
	sample := rand.Float64() //nolint:gosec // admission jitter, never credential material
	if r.random != nil {
		sample = r.random()
	}
	return false, time.Second + time.Duration(sample*float64(r.maxDelay-time.Second))
}
