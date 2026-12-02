package modelweights

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type managerLifecycleStore struct {
	fakePullStore
	job            Job
	claimed        bool
	heartbeatError error
	recordedErrors []string
}

func (s *managerLifecycleStore) Claim(string, int) (Job, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimed {
		return Job{}, "", nil
	}
	s.claimed = true
	return s.job, "___probe___claim", nil
}

func (s *managerLifecycleStore) Heartbeat(string, string, int) (bool, error) {
	return s.heartbeatError == nil, s.heartbeatError
}

func (s *managerLifecycleStore) RecordJobError(_, _, _, message string, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordedErrors = append(s.recordedErrors, message)
	return nil
}

func TestFinishedExecutionJoinsItsHeartbeatWithoutWaitingForAnotherTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakePullStore{}
		manager := newTestManager(t, DefaultManagerConfig(), store, func(context.Context, Job, string, func() bool) error { return errors.New("snapshot unavailable") })
		started := time.Now()
		// A provider failure is a terminal result with no additional I/O.
		if err := manager.execute(Job{ID: "___probe___job"}, "___probe___claim"); err != nil {
			t.Fatal(err)
		}
		if len(store.finishCalls) != 1 || store.finishCalls[0] != "___probe___job:failed" {
			t.Fatalf("terminal results = %v, want the snapshot refusal", store.finishCalls)
		}
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("execution waited %s for a heartbeat after finishing", elapsed)
		}
	})
}

func TestCancellationInterruptsABlockedSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requested atomic.Bool
		store := &fakePullStore{cancellationRequested: func(string, string) (bool, error) { return requested.Load(), nil }}
		entered := make(chan struct{})
		manager := newTestManager(t, DefaultManagerConfig(), store, func(ctx context.Context, _ Job, _ string, _ func() bool) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
		done := make(chan error, 1)
		go func() { done <- manager.execute(Job{ID: "___probe___job"}, "___probe___claim") }()
		<-entered
		requested.Store(true)
		manager.Cancel("___probe___job")
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(store.finishCalls) != 1 || store.finishCalls[0] != "___probe___job:cancelled" {
			t.Fatalf("terminal results = %v, want cancellation", store.finishCalls)
		}
	})
}

func TestShutdownInterruptsABlockedSnapshotAndJoinsTheWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &managerLifecycleStore{job: Job{ID: "___probe___job"}}
		entered := make(chan struct{})
		manager := newTestManager(t, DefaultManagerConfig(), store, func(ctx context.Context, _ Job, _ string, _ func() bool) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
		manager.Start()
		defer manager.Close()
		<-entered
		manager.Close()
		if len(store.releaseCalls) != 1 || store.releaseCalls[0] != store.job.ID {
			t.Fatalf("released jobs = %v, want the interrupted job", store.releaseCalls)
		}
		if len(store.finishCalls) != 0 {
			t.Fatalf("shutdown finished jobs instead of releasing them: %v", store.finishCalls)
		}
	})
}

func TestHeartbeatFailureInterruptsIOAndPreservesItsRedactedReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &managerLifecycleStore{heartbeatError: errors.New("lease renewal refused: Bearer ___probe___secret")}
		config := DefaultManagerConfig()
		config.LeaseSeconds = 3
		manager := newTestManager(t, config, store, func(ctx context.Context, _ Job, _ string, _ func() bool) error {
			<-ctx.Done()
			return ctx.Err()
		})
		if err := manager.execute(Job{ID: "___probe___job"}, "___probe___claim"); err != nil {
			t.Fatal(err)
		}
		message := strings.Join(store.recordedErrors, "\n")
		if !strings.Contains(message, "lease renewal refused") || !strings.Contains(message, "renewing the lease") {
			t.Fatalf("the heartbeat's actionable reason was lost: %q", message)
		}
		if strings.Contains(message, "___probe___secret") {
			t.Fatalf("the heartbeat error exposed a credential: %q", message)
		}
	})
}
