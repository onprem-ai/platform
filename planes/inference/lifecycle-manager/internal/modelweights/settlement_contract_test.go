package modelweights

import (
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
)

type cancellationAtCommitStore struct {
	*StoreAdapter
	injected bool
}

func (s *cancellationAtCommitStore) CancellationRequested(jobID, token string) (bool, error) {
	requested, err := s.StoreAdapter.CancellationRequested(jobID, token)
	if err == nil && !s.injected {
		s.injected = true
		if _, err := s.RequestCancel(jobID); err != nil {
			return false, err
		}
	}
	return requested, err // deliberately return the read from before cancellation
}

func TestDurableCancellationWinsBetweenTheOutcomeReadAndCommit(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		shutdown bool
		err      error
	}{
		{"completion", false, nil},
		{"shutdown release", true, nil},
		{"terminal failure", false, errors.New("invalid destination")},
		{"scheduled retry", false, &transferError{Message: "temporary refusal", Retryable: true}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			store, err := downloadqueue.Open(filepath.Join(t.TempDir(), "queue.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := store.Close(); err != nil {
					t.Error(err)
				}
			})
			job, err := store.Enqueue(onpremAiQueueSource("___probe___model"), "___probe___destination")
			if err != nil {
				t.Fatal(err)
			}
			_, token, err := store.Claim("___probe___worker", 120)
			if err != nil {
				t.Fatal(err)
			}
			// An empty inventory isolates the state/claim guard from byte transfer.
			if err := store.SaveSnapshot(job.ID, token, downloadqueue.ModelSnapshot{SnapshotSHA256: "___probe___snapshot"}); err != nil {
				t.Fatal(err)
			}
			if err := store.MarkVerifying(job.ID, token); err != nil {
				t.Fatal(err)
			}
			adapter := &cancellationAtCommitStore{StoreAdapter: NewStoreAdapter(store)}
			manager := newTestManager(t, DefaultManagerConfig(), adapter, nil)
			if err := manager.settleJob(jobToBoundary(job), token, scenario.err, scenario.shutdown); err != nil {
				t.Fatal(err)
			}
			result, err := store.Get(job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if result.State != jobStateCancelled || result.ClaimToken != nil {
				t.Fatalf("competing write result = %+v, want cancelled with its claim released", result)
			}
		})
	}
}

func TestAnOldWorkerCannotSettleANewOwnersClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := downloadqueue.Open(filepath.Join(t.TempDir(), "queue.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		}()
		job, err := store.Enqueue(onpremAiQueueSource("___probe___model"), "___probe___destination")
		if err != nil {
			t.Fatal(err)
		}
		_, oldToken, err := store.Claim("___probe___old_worker", 0)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(time.Microsecond)
		_, newToken, err := store.Claim("___probe___new_worker", 120)
		if err != nil {
			t.Fatal(err)
		}
		manager := newTestManager(t, DefaultManagerConfig(), NewStoreAdapter(store), nil)
		if err := manager.settleJob(jobToBoundary(job), oldToken, errors.New("old attempt ended"), false); !errors.Is(err, errClaimChanged) {
			t.Fatalf("old worker result = %v, want the fenced claim refusal", err)
		}
		result, err := store.Get(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if result.ClaimToken == nil || *result.ClaimToken != newToken || result.State != "snapshotting" {
			t.Fatalf("the old worker changed the new claim: %+v", result)
		}
	})
}
