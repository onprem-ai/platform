package telemetry

import (
	"testing"
	"testing/synctest"
	"time"
)

type lateAnswerLog struct {
	starts []time.Duration
	ends   []int
	lasted []time.Duration
}

func watchedBy(log *lateAnswerLog) *LateAnswerWatch {
	return NewLateAnswerWatch(ScrapeInterval,
		func(limit time.Duration) { log.starts = append(log.starts, limit) },
		func(lateAnswers int, lasted time.Duration) {
			log.ends = append(log.ends, lateAnswers)
			log.lasted = append(log.lasted, lasted)
		})
}

func answerAfter(wait time.Duration) func() []byte {
	return func() []byte {
		time.Sleep(wait) // virtual time inside synctest: the answer takes this long
		return []byte("metrics")
	}
}

func TestAnswersInTimeReportNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &lateAnswerLog{}
		watch := watchedBy(log)
		if body := watch.Answer(answerAfter(time.Second)); string(body) != "metrics" {
			t.Fatalf("Answer() = %q, want the prepared answer", body)
		}
		synctest.Wait()
		if len(log.starts) != 0 || len(log.ends) != 0 {
			t.Fatalf("an answer in time reported %+v", log)
		}
	})
}

// One streak of late answers is reported once when it starts and once when
// it ends, however many answers it holds: the node's log and its error
// reports name the streak, never each scrape.
func TestAStreakOfLateAnswersIsReportedOnceAtItsStartAndOnceAtItsEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &lateAnswerLog{}
		watch := watchedBy(log)

		watch.Answer(answerAfter(3 * time.Second))
		synctest.Wait()
		if len(log.starts) != 1 || log.starts[0] != ScrapeInterval {
			t.Fatalf("after the first late answer: starts = %v, want one naming the %s limit", log.starts, ScrapeInterval)
		}
		watch.Answer(answerAfter(3 * time.Second))
		synctest.Wait()
		if len(log.starts) != 1 || len(log.ends) != 0 {
			t.Fatalf("a second late answer of the same streak reported again: %+v", log)
		}

		watch.Answer(answerAfter(time.Second))
		synctest.Wait()
		// Late from 2 s into the first answer; in time again 7 s after it
		// started (3 s + 3 s + 1 s).
		if len(log.ends) != 1 || log.ends[0] != 2 || log.lasted[0] != 5*time.Second {
			t.Fatalf("the streak's end = %v answers over %v, want 2 answers over 5s", log.ends, log.lasted)
		}

		watch.Answer(answerAfter(3 * time.Second))
		synctest.Wait()
		if len(log.starts) != 2 {
			t.Fatalf("a new streak after an answer in time was not reported: %+v", log)
		}
	})
}

// An answer that never finishes is late the moment the limit passes: a
// render that hangs is reported while it hangs.
func TestAnAnswerThatDoesNotFinishIsReportedWhenTheLimitPasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &lateAnswerLog{}
		watch := watchedBy(log)
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			watch.Answer(func() []byte { <-release; return nil })
		}()
		time.Sleep(ScrapeInterval + time.Millisecond)
		synctest.Wait()
		if len(log.starts) != 1 {
			t.Fatalf("starts = %v while the answer hangs, want one", log.starts)
		}
		close(release)
		<-done
	})
}
