package telemetry

import (
	"sync"
	"time"
)

// LateAnswerWatch notices when the node's metrics take longer to prepare
// than vmagent waits for them (ScrapeInterval). vmagent says so only in its
// own output, so without this watch a node whose metrics are late stops
// delivering every metric family and reports nothing: its log is quiet and
// it writes no error report.
//
// Late answers come in streaks, one per scrape while the cause lasts. The
// watch reports a streak's start and its end, never each answer.
type LateAnswerWatch struct {
	limit time.Duration
	// onStreakStart is called once when an answer passes the limit and the
	// one before it did not; limit is how long vmagent waited.
	onStreakStart func(limit time.Duration)
	// onStreakEnd is called when an answer is in time again: lateAnswers is
	// how many were late, lasted how long the streak took.
	onStreakEnd func(lateAnswers int, lasted time.Duration)

	mu          sync.Mutex
	lateAnswers int
	lateSince   time.Time
}

// NewLateAnswerWatch creates the watch for answers that take longer than
// limit. Both functions are called from the goroutine that noticed, with no
// lock held.
func NewLateAnswerWatch(
	limit time.Duration,
	onStreakStart func(limit time.Duration),
	onStreakEnd func(lateAnswers int, lasted time.Duration),
) *LateAnswerWatch {
	return &LateAnswerWatch{limit: limit, onStreakStart: onStreakStart, onStreakEnd: onStreakEnd}
}

// Answer prepares one answer with prepare and returns it. An answer is late
// the moment the limit passes, not when it finishes, so an answer that never
// finishes is reported too.
func (w *LateAnswerWatch) Answer(prepare func() []byte) []byte {
	late := time.AfterFunc(w.limit, w.answerIsLate)
	body := prepare()
	if late.Stop() {
		w.answerWasInTime()
	}
	return body
}

func (w *LateAnswerWatch) answerIsLate() {
	w.mu.Lock()
	w.lateAnswers++
	first := w.lateAnswers == 1
	if first {
		w.lateSince = time.Now()
	}
	w.mu.Unlock()
	if first && w.onStreakStart != nil {
		w.onStreakStart(w.limit)
	}
}

func (w *LateAnswerWatch) answerWasInTime() {
	w.mu.Lock()
	lateAnswers, lateSince := w.lateAnswers, w.lateSince
	w.lateAnswers = 0
	w.mu.Unlock()
	if lateAnswers > 0 && w.onStreakEnd != nil {
		w.onStreakEnd(lateAnswers, time.Since(lateSince))
	}
}
