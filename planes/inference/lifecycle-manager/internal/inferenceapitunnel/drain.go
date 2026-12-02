// A removed replica leaves the API gateway's routes before it stops, and
// the requests it is answering finish: the drain the reconciler runs between
// STOPPING and the release of the replica's workload.
//
// The order, for every removal (set-replicas, undeploy, a replaced
// predecessor, a node draining a GPU):
//
//  1. Withdraw: the replica is never advertised again, and the route
//     publisher sends the route set without it at once rather than on its
//     next poll.
//  2. Wait for the API gateway to acknowledge a route set that leaves it
//     out, bounded by acknowledgementTimeout. Without a connected API
//     gateway nothing routes to the replica, and the wait ends at once.
//  3. Wait for the requests the replica is answering to finish, bounded by
//     the grace the control plane sets (DesiredState
//     replica_removal_request_grace).
//
// Then the caller stops the workload. A bound that runs out is logged with
// what was still waiting, and the stop goes ahead: a removal is never held up
// for good by an API gateway that does not answer or a stream that never
// ends.

package inferenceapitunnel

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"
)

// DrainAcknowledgementTimeout bounds the wait for the API gateway to
// acknowledge the route set without a removed replica. A live gateway
// answers in milliseconds; past this bound it is not answering, and its
// own route table refresh withdraws the replica as well.
const DrainAcknowledgementTimeout = 5 * time.Second

// DrainOutcome is what one drain waited for, for the replica's status and
// the log.
type DrainOutcome struct {
	// Acknowledged: the API gateway acknowledged a route set without the
	// replica. False when no API gateway was connected (nothing routed to
	// it) or the acknowledgement did not come within the bound.
	Acknowledged bool
	// AcknowledgementTimedOut: an API gateway was connected and did not
	// acknowledge within DrainAcknowledgementTimeout.
	AcknowledgementTimedOut bool
	// RequestsAtStart is how many requests the replica was answering when
	// the route was withdrawn.
	RequestsAtStart int
	// RequestsLeft is how many were still running when the drain ended:
	// above zero only when the grace ran out.
	RequestsLeft int
}

// WithdrawRoute stops advertising the replica from now on and asks the
// route publisher to send the route set without it at once. Idempotent.
func (c *TunnelClient) WithdrawRoute(replicaID string) {
	c.mu.Lock()
	c.withdrawn[replicaID] = true
	c.mu.Unlock()
	select {
	case c.routeSetChanged <- struct{}{}:
	default:
	}
}

// ForgetWithdrawnRoute ends a withdrawal once the replica is gone (stopped
// and removed), so a replica that comes back under the same id is
// advertised again.
func (c *TunnelClient) ForgetWithdrawnRoute(replicaID string) {
	c.mu.Lock()
	delete(c.withdrawn, replicaID)
	c.mu.Unlock()
}

// isWithdrawn: the replica is being removed and takes no new request.
func (c *TunnelClient) isWithdrawn(replicaID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.withdrawn[replicaID]
}

// RequestsInFlight is how many requests the replica is answering now.
func (c *TunnelClient) RequestsInFlight(replicaID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inFlight[replicaID]
}

// DrainReplica withdraws the replica's route, waits for the API gateway to
// acknowledge it (at most DrainAcknowledgementTimeout), then waits for the
// replica's requests to finish (at most grace). progress is told the count
// of requests still running each time it changes. It returns when both
// waits are over, or when ctx ends (the outcome so far, and ctx's error).
func (c *TunnelClient) DrainReplica(ctx context.Context, replicaID string, grace time.Duration, progress func(requestsLeft int)) (DrainOutcome, error) {
	c.WithdrawRoute(replicaID)
	outcome := DrainOutcome{RequestsAtStart: c.RequestsInFlight(replicaID)}

	acknowledged, timedOut, err := c.awaitWithdrawalAcknowledged(ctx, replicaID)
	outcome.Acknowledged = acknowledged
	outcome.AcknowledgementTimedOut = timedOut
	if err != nil {
		outcome.RequestsLeft = c.RequestsInFlight(replicaID)
		return outcome, err
	}

	left, err := c.awaitRequestsFinished(ctx, replicaID, grace, progress)
	outcome.RequestsLeft = left
	return outcome, err
}

// awaitWithdrawalAcknowledged waits until the API gateway acknowledged a
// route set that leaves the replica out. It returns at once when no API
// gateway is connected, or when the replica was never advertised on the
// current session (nothing to withdraw there).
func (c *TunnelClient) awaitWithdrawalAcknowledged(ctx context.Context, replicaID string) (acknowledged, timedOut bool, err error) {
	deadline := time.NewTimer(DrainAcknowledgementTimeout)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		connected := c.sessionServing
		_, stillAdvertised := c.localRoutes[replicaID]
		done := c.acknowledgedRevision > 0 && c.acknowledgedRevision == c.routeSetRevision && !stillAdvertised
		wake := c.routesAcknowledged
		c.mu.Unlock()
		if !connected {
			return false, false, nil
		}
		if done {
			return true, false, nil
		}
		select {
		case <-wake:
		case <-deadline.C:
			return false, true, nil
		case <-ctx.Done():
			return false, false, ctx.Err()
		}
	}
}

// awaitRequestsFinished waits until the replica answers no request, at most
// grace; it returns the count still running.
func (c *TunnelClient) awaitRequestsFinished(ctx context.Context, replicaID string, grace time.Duration, progress func(int)) (int, error) {
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	reported := -1
	for {
		c.mu.Lock()
		left := c.inFlight[replicaID]
		wake := c.requestsFinished
		c.mu.Unlock()
		if left != reported && progress != nil {
			progress(left)
			reported = left
		}
		if left == 0 {
			return 0, nil
		}
		select {
		case <-wake:
		case <-deadline.C:
			return left, nil
		case <-ctx.Done():
			return left, ctx.Err()
		}
	}
}

// requestStarted counts one request the replica answers; the returned
// function ends it, exactly once.
func (c *TunnelClient) requestStarted(replicaID string) func() {
	c.mu.Lock()
	c.inFlight[replicaID]++
	c.mu.Unlock()
	ended := false
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ended {
			return
		}
		ended = true
		c.inFlight[replicaID]--
		if c.inFlight[replicaID] <= 0 {
			delete(c.inFlight, replicaID)
		}
		close(c.requestsFinished)
		c.requestsFinished = make(chan struct{})
	}
}

// noteRouteSetAcknowledged records the API gateway's acknowledgement of a
// route set and wakes every drain waiting for one. The caller holds mu.
func (c *TunnelClient) noteRouteSetAcknowledged(revision int64) {
	c.acknowledgedRevision = revision
	close(c.routesAcknowledged)
	c.routesAcknowledged = make(chan struct{})
}

// engineNeverTookTheRequest: the connection to the replica's engine was
// refused, reset, or broken before any response byte arrived. The engine
// either never accepted the connection or dropped it while the request was
// being written (an engine that is stopping), so it never started the work.
// A timeout is not among them: a slow engine may be working on the request.
func engineNeverTookTheRequest(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}

// DrainSummary is the outcome in one sentence an operator reads in the
// replica's status and the log line.
func (outcome DrainOutcome) DrainSummary(grace time.Duration) string {
	routes := "the API gateway acknowledged that it no longer routes requests to it"
	switch {
	case outcome.AcknowledgementTimedOut:
		routes = fmt.Sprintf("the API gateway did not confirm within %.0f seconds that it stopped routing requests to it",
			DrainAcknowledgementTimeout.Seconds())
	case !outcome.Acknowledged:
		routes = "no API gateway was connected, so no requests were routed to it"
	}
	requests := "no request was running on it"
	switch {
	case outcome.RequestsLeft > 0:
		requests = fmt.Sprintf("%d of its %d running request(s) did not finish within the %.0f-second grace and were stopped",
			outcome.RequestsLeft, outcome.RequestsAtStart, grace.Seconds())
	case outcome.RequestsAtStart > 0:
		requests = fmt.Sprintf("the %d request(s) running on it finished", outcome.RequestsAtStart)
	}
	return routes + "; " + requests
}
