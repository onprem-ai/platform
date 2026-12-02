// A download that makes no progress for the no-progress timeout across its
// automatic retries fails for good, with an expected, operator-worded
// reason; time spent queued or with the node down never counts.
package modelweights

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
)

func openNoProgressQueue(t *testing.T) *downloadqueue.Store {
	t.Helper()
	store, err := downloadqueue.Open(filepath.Join(t.TempDir(), "queue.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func retryableTransferFailure() error {
	return &transferError{Message: "GET https://storage.example/model/shard-1?X-Amz-Signature=___probe___secret: connection reset by peer", Retryable: true}
}

// claimAndSettle claims the next job and settles it with failure, the way
// one worker round does.
func claimAndSettle(t *testing.T, manager *Manager, store *downloadqueue.Store, failure error) downloadqueue.DownloadJob {
	t.Helper()
	claimed, token, err := store.Claim("___probe___worker", 120)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ID == "" {
		t.Fatal("no job was claimable")
	}
	if err := manager.settleJob(jobToBoundary(claimed), token, failure, false); err != nil {
		t.Fatalf("settleJob() error = %v", err)
	}
	settled, err := store.Get(claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	return settled
}

func TestADownloadWithoutProgressForTheTimeoutFailsForGood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openNoProgressQueue(t)
		manager := newTestManager(t, DefaultManagerConfig(), NewStoreAdapter(store), nil)
		if _, err := store.Enqueue(onpremAiQueueSource("___probe___model"), "___probe___destination"); err != nil {
			t.Fatal(err)
		}

		// The first failure is a retry: the streak just started.
		first := claimAndSettle(t, manager, store, retryableTransferFailure())
		if first.State != JobStateRetryWait {
			t.Fatalf("state after the first failure = %s, want retry_wait", first.State)
		}

		// An hour of automatic retries without a byte: the next failure ends
		// the download for good.
		time.Sleep(time.Hour)
		failed := claimAndSettle(t, manager, store, retryableTransferFailure())
		if failed.State != jobStateFailed {
			t.Fatalf("state after an hour without progress = %s, want failed", failed.State)
		}
		if failed.ErrorCode == nil || *failed.ErrorCode != "model-weight-download-no-progress" {
			t.Fatalf("error code = %v, want model-weight-download-no-progress", failed.ErrorCode)
		}
		message := *failed.ErrorMessage
		for _, want := range []string{
			"Download of ___probe___model from the model storage",
			"made no progress for 1 hour",
			"stopped retrying it",
			"\nCause: ",
			"connection reset by peer",
		} {
			if !strings.Contains(message, want) {
				t.Errorf("the message %q does not say %q", message, want)
			}
		}
		if strings.Contains(message, "___probe___secret") {
			t.Fatalf("the message leaks the signed URL: %q", message)
		}
		for _, internal := range []string{"download queue", "retry_wait", "transferError", "lifecycle manager"} {
			if strings.Contains(message, internal) {
				t.Errorf("the operator message names an internal component %q: %q", internal, message)
			}
		}
	})
}

func TestTimeSpentQueuedDoesNotCountAsNoProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openNoProgressQueue(t)
		manager := newTestManager(t, DefaultManagerConfig(), NewStoreAdapter(store), nil)
		if _, err := store.Enqueue(onpremAiQueueSource("___probe___model"), "___probe___destination"); err != nil {
			t.Fatal(err)
		}
		// The job waits two hours in the queue (other downloads ran, or
		// the node was down): its first failure is still only a retry.
		time.Sleep(2 * time.Hour)
		settled := claimAndSettle(t, manager, store, retryableTransferFailure())
		if settled.State != JobStateRetryWait {
			t.Fatalf("state after the first failure of a long-queued job = %s, want retry_wait", settled.State)
		}
	})
}

func TestAnOperatorRetryStartsTheNoProgressClockAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openNoProgressQueue(t)
		manager := newTestManager(t, DefaultManagerConfig(), NewStoreAdapter(store), nil)
		job, err := store.Enqueue(onpremAiQueueSource("___probe___model"), "___probe___destination")
		if err != nil {
			t.Fatal(err)
		}
		claimAndSettle(t, manager, store, retryableTransferFailure())
		time.Sleep(time.Hour)
		if failed := claimAndSettle(t, manager, store, retryableTransferFailure()); failed.State != jobStateFailed {
			t.Fatalf("state = %s, want failed", failed.State)
		}
		// The operator retries from the Downloads page: the next failure is
		// the first of a new streak.
		if _, err := store.Retry(job.ID); err != nil {
			t.Fatal(err)
		}
		if settled := claimAndSettle(t, manager, store, retryableTransferFailure()); settled.State != JobStateRetryWait {
			t.Fatalf("state after the first failure following a retry = %s, want retry_wait", settled.State)
		}
	})
}

func TestATerminalFailureIsNotRewordedAsNoProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openNoProgressQueue(t)
		manager := newTestManager(t, DefaultManagerConfig(), NewStoreAdapter(store), nil)
		if _, err := store.Enqueue(onpremAiQueueSource("___probe___model"), "___probe___destination"); err != nil {
			t.Fatal(err)
		}
		claimAndSettle(t, manager, store, retryableTransferFailure())
		time.Sleep(time.Hour)
		failed := claimAndSettle(t, manager, store, errors.New("existing destination does not match model snapshot"))
		if failed.ErrorCode != nil && *failed.ErrorCode == noProgressCode {
			t.Fatal("a failure that is terminal on its own was reported as no progress")
		}
	})
}

func TestNoProgressMessageNamesAHuggingFaceSource(t *testing.T) {
	job := Job{Source: JobSource{Provider: huggingFaceProvider, Repository: "qwen/qwen-7b"}}
	message := noProgressMessage(job, 90*time.Minute, errors.New("HTTP 503"))
	for _, want := range []string{
		"from the Hugging Face repository qwen/qwen-7b",
		"made no progress for 90 minutes",
		"\nCause: HTTP 503",
	} {
		if !strings.Contains(message, want) {
			t.Errorf("the message %q does not say %q", message, want)
		}
	}
	if len(message) > 1000 {
		t.Errorf("the message is %d characters, want at most 1000", len(message))
	}
}

func TestDurationWords(t *testing.T) {
	cases := map[time.Duration]string{
		time.Hour:        "1 hour",
		3 * time.Hour:    "3 hours",
		90 * time.Minute: "90 minutes",
		time.Minute:      "1 minute",
	}
	for duration, want := range cases {
		if got := durationWords(duration); got != want {
			t.Errorf("durationWords(%s) = %q, want %q", duration, got, want)
		}
	}
}
