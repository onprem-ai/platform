package modelweights

import (
	"errors"
)

var errClaimChanged = errors.New("download claim or state changed")

func isRetryable(err error) bool {
	var transfer *transferError
	if errors.As(err, &transfer) && transfer.Retryable {
		return true
	}
	var classified interface {
		error
		Retryable() bool
	}
	// The retry classification is the error's own: every transfer failure
	// the download path raises is a *transferError carrying Retryable, and
	// matching the message text once made the classification hinge on
	// prose any refactor could reword.
	if errors.As(err, &classified) {
		return classified.Retryable()
	}
	return false
}

// jobOutcome is a persistence action expressed in the queue's state vocabulary.
// Queued means release for a later start; retry_wait means schedule backoff.
type jobOutcome struct {
	state      string
	retryDelay float64
}

// retryAttemptIndex maps the job's consecutive-failure count onto the
// backoff curve's attempt axis. The count is a small non-negative number by
// construction (it resets on every success and manual retry); the bound
// only keeps the int64-to-int conversion overflow-free on 32-bit platforms,
// and past it the curve is already flat at the maximum backoff — the
// doubling in retryDelay caps after at most 64 rounds of any positive
// initial delay.
func retryAttemptIndex(consecutiveFailures int64) int {
	return int(min(consecutiveFailures, 64)) //nolint:gosec // the min bounds the value to 64, so the conversion to int cannot overflow on any platform this builds for
}

// decideJobOutcome is the domain policy: cancellation committed by the control
// plane wins over shutdown; shutdown releases unfinished work; successful
// work completes; failures are retried only when their classification allows.
// The retry backoff grows with the job's consecutive failures, so a
// persistently failing download settles toward the maximum instead of
// hammering at the floor — the same doubling curve the chunk-level retry
// policy uses. There is no I/O, clock, or random source in this decision.
func decideJobOutcome(shutdown, cancelled bool, err error, consecutiveFailures int64, initial, maximum, jitter float64) jobOutcome {
	switch {
	case cancelled:
		return jobOutcome{state: jobStateCancelled}
	case shutdown:
		return jobOutcome{state: JobStateQueued}
	case err == nil:
		return jobOutcome{state: jobStateCompleted}
	case isRetryable(err):
		return jobOutcome{state: JobStateRetryWait, retryDelay: retryDelay(retryAttemptIndex(consecutiveFailures), initial, maximum, nil, jitter)}
	default:
		return jobOutcome{state: jobStateFailed}
	}
}
