package modelweights

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"
	"testing/synctest"
)

func TestJobOutcomePolicy(t *testing.T) {
	failure := errors.New("invalid destination")
	retry := &transferError{Message: "temporary refusal", Retryable: true}
	for _, scenario := range []struct {
		name                string
		shutdown, cancelled bool
		err                 error
		consecutiveFailures int64
		want                string
		delay               float64
	}{
		{"success", false, false, nil, 0, jobStateCompleted, 0},
		{"terminal failure", false, false, failure, 0, jobStateFailed, 0},
		{"retry", false, false, retry, 0, JobStateRetryWait, 1},
		// The backoff grows with the job's consecutive failures: with
		// initial 4, maximum 60, and a jitter sample of 0.25, the delay
		// is 0.25 times the doubling curve — 8 after one failure, 32
		// after three, flat at the maximum 60 from four on, and the same
		// flat maximum for a count no real job reaches (the attempt index
		// is bounded, so the conversion cannot overflow).
		{"retry after one failure", false, false, retry, 1, JobStateRetryWait, 2},
		{"retry after three failures", false, false, retry, 3, JobStateRetryWait, 8},
		{"retry after four failures", false, false, retry, 4, JobStateRetryWait, 15},
		{"retry after an impossible failure count", false, false, retry, math.MaxInt64, JobStateRetryWait, 15},
		{"shutdown", true, false, context.Canceled, 0, JobStateQueued, 0},
		{"cancellation", false, true, context.Canceled, 0, jobStateCancelled, 0},
		{"durable cancellation during shutdown", true, true, context.Canceled, 0, jobStateCancelled, 0},
		{"cancellation after bytes finish", false, true, nil, 0, jobStateCancelled, 0},
		{"shutdown before settlement", true, false, nil, 0, JobStateQueued, 0},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			got := decideJobOutcome(scenario.shutdown, scenario.cancelled, scenario.err, scenario.consecutiveFailures, 4, 60, 0.25)
			if got.state != scenario.want || got.retryDelay != scenario.delay {
				t.Fatalf("decision = %+v, want %s with delay %g", got, scenario.want, scenario.delay)
			}
		})
	}
}

func TestManagerRequiresCompleteDependenciesBeforeStarting(t *testing.T) {
	base := ManagerDependencies{
		Store: &fakePullStore{}, WorkerID: "___probe___worker",
		ExecuteJob: func(context.Context, Job, string, func() bool) error {
			t.Fatal("construction started a job")
			return nil
		},
		Jitter: func() float64 { t.Fatal("construction sampled randomness"); return 0 },
	}
	for _, scenario := range []struct {
		name   string
		remove func(*ManagerDependencies)
	}{
		{"store", func(d *ManagerDependencies) { d.Store = nil }},
		{"executor", func(d *ManagerDependencies) { d.ExecuteJob = nil }},
		{"worker identity", func(d *ManagerDependencies) { d.WorkerID = "" }},
		{"jitter", func(d *ManagerDependencies) { d.Jitter = nil }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			deps := base
			scenario.remove(&deps)
			if _, err := NewManager(DefaultManagerConfig(), deps); err == nil {
				t.Fatal("incomplete dependencies were accepted")
			}
		})
	}
	if _, err := NewManager(DefaultManagerConfig(), base); err != nil {
		t.Fatal(err)
	}
}

type settlementFailureStore struct {
	managerLifecycleStore
	historyError    error
	finishError     error
	finishAttempted chan struct{}
}

func (s *settlementFailureStore) RecordJobError(jobID, token, code, message string, retryable bool) error {
	if err := s.managerLifecycleStore.RecordJobError(jobID, token, code, message, retryable); err != nil {
		return err
	}
	return s.historyError
}

func (s *settlementFailureStore) Finish(jobID, token, state string, code, message *string) error {
	if err := s.fakePullStore.Finish(jobID, token, state, code, message); err != nil {
		return err
	}
	if s.finishAttempted != nil {
		close(s.finishAttempted)
	}
	return s.finishError
}

func TestSettlementPreservesHistoryAndStateFailuresAndStillAttemptsBoth(t *testing.T) {
	historyErr := errors.New("error-history disk is read-only")
	finishErr := errors.New("job state write refused: database is full")
	store := &settlementFailureStore{historyError: historyErr, finishError: finishErr}
	manager := newTestManager(t, DefaultManagerConfig(), store, nil)
	cause := errors.New("download response has an invalid checksum")
	err := manager.settleJob(Job{ID: "___probe___job"}, "___probe___claim", cause, false)
	for _, want := range []error{cause, historyErr, finishErr} {
		if !errors.Is(err, want) {
			t.Fatalf("settlement lost %v: %v", want, err)
		}
	}
	if len(store.finishCalls) != 1 {
		t.Fatalf("state writes = %v, want the terminal attempt despite history failure", store.finishCalls)
	}
}

func TestWorkerLogsTheCompleteSanitizedSettlementFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &settlementFailureStore{
			managerLifecycleStore: managerLifecycleStore{job: Job{ID: "___probe___job"}},
			finishError:           errors.New("job state write refused: database is full"), finishAttempted: make(chan struct{}),
		}
		var log bytes.Buffer
		manager, err := NewManager(DefaultManagerConfig(), ManagerDependencies{
			Store: store, WorkerID: "___probe___worker", Jitter: func() float64 { return 0.5 },
			Logger: slog.New(slog.NewTextHandler(&log, nil)),
			ExecuteJob: func(context.Context, Job, string, func() bool) error {
				return errors.New("provider refused artifact: Bearer ___probe___credential")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		manager.Start()
		defer manager.Close()
		<-store.finishAttempted
		manager.Close()
		for _, want := range []string{"provider refused artifact", "database is full", "could not settle the download job"} {
			if !strings.Contains(log.String(), want) {
				t.Fatalf("log lost %q: %s", want, log.String())
			}
		}
		if strings.Contains(log.String(), "___probe___credential") {
			t.Fatalf("log exposed a credential: %s", log.String())
		}
	})
}
