package modelweights

import (
	"sync"
	"testing"
)

// pausableQueue is a fakeQueue that records the pauses and starts it gets.
type pausableQueue struct {
	fakeQueue
	pauseMu sync.Mutex
	calls   []string
}

func (q *pausableQueue) PauseDownloads()  { q.record("pause") }
func (q *pausableQueue) ResumeDownloads() { q.record("resume") }
func (q *pausableQueue) Start()           { q.record("start") }
func (q *pausableQueue) Close()           { q.record("close") }

func (q *pausableQueue) record(call string) {
	q.pauseMu.Lock()
	defer q.pauseMu.Unlock()
	q.calls = append(q.calls, call)
}

func (q *pausableQueue) recorded() []string {
	q.pauseMu.Lock()
	defer q.pauseMu.Unlock()
	return append([]string(nil), q.calls...)
}

func TestPausedDownloadsStopAtOnceAndContinueOnResume(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	queue := &pausableQueue{}
	reconciler.SetQueue(queue)
	reconciler.PauseDownloads()
	reconciler.ResumeDownloads()
	if got := queue.recorded(); len(got) != 2 || got[0] != "pause" || got[1] != "resume" {
		t.Fatalf("queue calls = %v, want a pause then a resume", got)
	}
}

func TestAQueueOpenedWhileDownloadsArePausedDoesNotStart(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	queue := &pausableQueue{}
	reconciler.SetQueueFactory(func(StoragePolicy) (DownloadQueue, error) { return queue, nil })
	reconciler.PauseDownloads()
	reconciler.mu.Lock()
	reconciler.applyStoragePolicy(StoragePolicy{VerifySignatures: false})
	reconciler.mu.Unlock()
	if got := queue.recorded(); len(got) != 0 {
		t.Fatalf("queue calls while paused = %v, want none: the queue opens paused", got)
	}
	reconciler.ResumeDownloads()
	if got := queue.recorded(); len(got) != 1 || got[0] != "resume" {
		t.Fatalf("queue calls after the resume = %v, want the resume", got)
	}
}
