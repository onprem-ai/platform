package downloadqueue

import (
	"context"
	"path/filepath"
	"testing"
)

// A paused job is never claimed, and a resumed one is claimable again.
func TestAPausedJobIsNotClaimedUntilResumed(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("___probe___paused"), "/weights/onprem-ai/___probe___paused")
	if err != nil {
		t.Fatal(err)
	}
	paused, err := store.SetPaused(job.ID, true)
	if err != nil || !paused.Paused {
		t.Fatalf("SetPaused(true) = %+v (%v), want a paused job", paused, err)
	}
	claimed, _, err := store.Claim("___probe___worker", 120)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ID != "" {
		t.Fatalf("Claim() took the paused job %s, want none", claimed.ID)
	}
	if requested, err := store.PauseRequested(job.ID); err != nil || !requested {
		t.Fatalf("PauseRequested() = %v (%v), want true", requested, err)
	}

	resumed, err := store.SetPaused(job.ID, false)
	if err != nil || resumed.Paused {
		t.Fatalf("SetPaused(false) = %+v (%v), want a running job", resumed, err)
	}
	claimed, _, err = store.Claim("___probe___worker", 120)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("Claim() after resume = %q (%v), want %s", claimed.ID, err, job.ID)
	}
}

// A paused job keeps its place for the others: the next job in the queue
// is claimed in its stead.
func TestAPausedJobLetsTheNextJobRun(t *testing.T) {
	store := openTestStore(t)
	first, err := store.Enqueue(onpremAiSource("___probe___first"), "/weights/onprem-ai/___probe___first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Enqueue(onpremAiSource("___probe___second"), "/weights/onprem-ai/___probe___second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPaused(first.ID, true); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := store.Claim("___probe___worker", 120)
	if err != nil || claimed.ID != second.ID {
		t.Fatalf("Claim() = %q (%v), want the second job %s", claimed.ID, err, second.ID)
	}
}

// A running job that is paused stays leased to its worker until the worker
// releases it; its lease expiring (the node stopped meanwhile) never makes
// it claimable while it is paused.
func TestARunningPausedJobIsNotReclaimedWhenItsLeaseExpires(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("___probe___running"), "/weights/onprem-ai/___probe___running")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Claim("___probe___worker", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPaused(job.ID, true); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := store.Claim("___probe___other", 120)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ID != "" {
		t.Fatalf("Claim() took the paused job %s after its lease expired, want none", claimed.ID)
	}
}

// The worker's release keeps the pause: the job is queued and still paused.
func TestReleaseKeepsThePause(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("___probe___release"), "/weights/onprem-ai/___probe___release")
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := store.Claim("___probe___worker", 120)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPaused(job.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := store.Release(job.ID, token); err != nil {
		t.Fatal(err)
	}
	released, err := store.Get(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if released.State != stateQueued || !released.Paused {
		t.Fatalf("released job = state %s paused %v, want queued and paused", released.State, released.Paused)
	}
}

// A job paused while it waited out a retry backoff starts at once when it
// is resumed, with a new streak: the paused time is not a stalled download.
func TestResumingARetryWaitingJobStartsItAtOnce(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("___probe___retry"), "/weights/onprem-ai/___probe___retry")
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := store.Claim("___probe___worker", 120)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleRetry(job.ID, token, 3600, "download-failed", "the connection was reset"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPaused(job.ID, true); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.SetPaused(job.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.State != stateQueued || resumed.ConsecutiveFailures != 0 || resumed.NextRetryAt != nil || resumed.ErrorMessage != nil {
		t.Fatalf("resumed job = %+v, want queued with no failure streak", resumed)
	}
	claimed, _, err := store.Claim("___probe___worker", 120)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("Claim() = %q (%v), want the resumed job at once", claimed.ID, err)
	}
}

// A terminal job has nothing to pause: SetPaused leaves it as it is.
func TestATerminalJobIsNotPaused(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("___probe___done"), "/weights/onprem-ai/___probe___done")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RequestCancel(job.ID); err != nil {
		t.Fatal(err)
	}
	unchanged, err := store.SetPaused(job.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Paused || unchanged.State != stateCancelled {
		t.Fatalf("SetPaused on a cancelled job = %+v, want it unchanged", unchanged)
	}
}

// A database written before the paused column gains it on open, and its
// jobs stay with every byte they counted.
func TestOpenAddsThePausedColumnAndKeepsTheJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".downloads.sqlite")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.Enqueue(onpremAiSource("___probe___kept"), "/weights/onprem-ai/___probe___kept")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(context.Background(),
		"UPDATE download_jobs SET completed_bytes = 4096 WHERE id = ?", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(context.Background(), "ALTER TABLE download_jobs DROP COLUMN paused"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open() of a database without the paused column = %v, want it opened", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	kept, err := reopened.Get(job.ID)
	if err != nil {
		t.Fatalf("the job written before the column = %v, want it kept", err)
	}
	if kept.CompletedBytes != 4096 || kept.Paused {
		t.Fatalf("kept job = %+v, want 4096 bytes and not paused", kept)
	}
}
