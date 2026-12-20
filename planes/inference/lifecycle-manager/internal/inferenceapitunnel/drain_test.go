package inferenceapitunnel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tunnelv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// TestARemovedReplicaFinishesItsStreamAndTakesNoNewRequest: a request that
// streams from the replica while it is removed finishes; a request sent after
// the withdrawal never reaches the engine; the drain ends when the stream ends.
func TestARemovedReplicaFinishesItsStreamAndTakesNoNewRequest(t *testing.T) {
	streamStarted := make(chan struct{})
	finishStream := make(chan struct{})
	var mu sync.Mutex
	engineRequests := 0
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		engineRequests++
		mu.Unlock()
		_, _ = w.Write([]byte("first "))
		w.(http.Flusher).Flush()
		close(streamStarted)
		<-finishStream
		_, _ = w.Write([]byte("last"))
	}))
	t.Cleanup(engine.Close)
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	routeTo(client, "replica-1", engine.URL)
	fixture := newReversedFixture(t, client)

	streamed := make(chan answer, 1)
	go func() { streamed <- fixture.send(t, context.Background(), "replica-1", "/v1/completions", "{}", nil) }()
	<-streamStarted
	if got := client.RequestsInFlight("replica-1"); got != 1 {
		t.Fatalf("requests in flight = %d, want 1", got)
	}

	// The withdrawal is DrainReplica's first step; taken here first (it is
	// idempotent) so the request below is sent after it, deterministically.
	client.WithdrawRoute("replica-1")
	var progressMu sync.Mutex
	var progress []int
	drained := make(chan DrainOutcome, 1)
	go func() {
		outcome, err := client.DrainReplica(context.Background(), "replica-1", time.Minute, func(left int) {
			progressMu.Lock()
			progress = append(progress, left)
			progressMu.Unlock()
		})
		if err != nil {
			t.Errorf("drain: %v", err)
		}
		drained <- outcome
	}()

	// After the withdrawal, a new request is refused before the engine.
	refused := fixture.send(t, context.Background(), "replica-1", "/v1/completions", "{}", nil)
	if refused.header.Get(transport.TunnelRefusalHeader) != codeReplicaNotRoutable ||
		!strings.Contains(refused.body, "is being removed") {
		t.Fatalf("a request after the withdrawal answered %d %q", refused.status, refused.body)
	}

	close(finishStream)
	if got := <-streamed; got.status != http.StatusOK || got.body != "first last" {
		t.Fatalf("the stream running at the removal answered %d %q", got.status, got.body)
	}
	outcome := <-drained
	if outcome.RequestsAtStart != 1 || outcome.RequestsLeft != 0 {
		t.Fatalf("outcome = %+v, want one request that finished", outcome)
	}
	// No API gateway session: nothing to acknowledge, and nothing waited for it.
	if outcome.Acknowledged || outcome.AcknowledgementTimedOut {
		t.Fatalf("outcome = %+v, want no acknowledgement wait without a session", outcome)
	}
	mu.Lock()
	defer mu.Unlock()
	if engineRequests != 1 {
		t.Fatalf("the engine received %d requests, want only the one before the removal", engineRequests)
	}
	progressMu.Lock()
	defer progressMu.Unlock()
	if len(progress) == 0 || progress[0] != 1 || progress[len(progress)-1] != 0 {
		t.Fatalf("progress = %v, want 1 then 0", progress)
	}
}

// TestTheGraceBoundsTheWaitForRunningRequests: a request that outlives the
// grace does not hold the stop up; the outcome counts it.
func TestTheGraceBoundsTheWaitForRunningRequests(t *testing.T) {
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	end := client.requestStarted("replica-1")
	defer end()
	outcome, err := client.DrainReplica(context.Background(), "replica-1", 10*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.RequestsLeft != 1 {
		t.Fatalf("outcome = %+v, want one request left at the end of the grace", outcome)
	}
	if !strings.Contains(outcome.DrainSummary(10*time.Millisecond), "1 of its 1 running request(s) did not finish") {
		t.Fatalf("summary = %q", outcome.DrainSummary(10*time.Millisecond))
	}
}

// TestTheDrainWaitsForTheGatewaysAcknowledgementOfTheRouteSetWithoutTheReplica:
// with a session, the route set without the replica goes out at once, and the
// drain waits until the API gateway acknowledged it.
func TestTheDrainWaitsForTheGatewaysAcknowledgementOfTheRouteSetWithoutTheReplica(t *testing.T) {
	client := NewTunnelClient("node-1", "v1.0", readyReplicaObservation, nil, nil)
	stream := newFakeGatewayStream()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handlerDone := make(chan error, 1)
	go func() {
		handlerDone <- client.HandleStream(ctx, stream, readyReplicaObservation, GatewayEndpoint{}, nil)
	}()
	stream.send(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_Welcome{Welcome: &tunnelv1.TunnelWelcome{InferenceGatewaySessionId: "session-1"}},
	})
	stream.waitForSent(t, 2, "hello + route set 1")

	drained := make(chan DrainOutcome, 1)
	go func() {
		outcome, err := client.DrainReplica(ctx, "replica-1", time.Minute, nil)
		if err != nil {
			t.Errorf("drain: %v", err)
		}
		drained <- outcome
	}()

	// The route set without the replica, sent at once on the withdrawal; the
	// replica's phase still reads READY.
	revision2 := waitForRouteSet(t, stream, 2)
	if len(revision2.GetRoutes()) != 0 {
		t.Fatalf("route set 2 = %v, want no route", revision2.GetRoutes())
	}
	select {
	case outcome := <-drained:
		t.Fatalf("the drain ended before the acknowledgement: %+v", outcome)
	default:
	}
	stream.send(&tunnelv1.GatewayTunnelMessage{
		Payload: &tunnelv1.GatewayTunnelMessage_RouteSetResult{RouteSetResult: &tunnelv1.InferenceGatewayRouteSetResult{RouteSetRevision: 2}},
	})
	outcome := <-drained
	if !outcome.Acknowledged || outcome.AcknowledgementTimedOut {
		t.Fatalf("outcome = %+v, want acknowledged", outcome)
	}
	stream.close()
	<-handlerDone
}

// TestAForgottenWithdrawalIsAdvertisedAgain: once the replica is gone, a
// replica of the same id is advertised again.
func TestAForgottenWithdrawalIsAdvertisedAgain(t *testing.T) {
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	routes := routesFromObservation(nil, readyReplicaObservation())
	client.WithdrawRoute("replica-1")
	if kept := client.withoutWithdrawn(routes); len(kept) != 0 {
		t.Fatalf("a withdrawn replica was kept: %v", kept)
	}
	client.ForgetWithdrawnRoute("replica-1")
	if kept := client.withoutWithdrawn(routes); len(kept) != 1 {
		t.Fatalf("a forgotten withdrawal still hides the replica: %v", kept)
	}
}

func waitForRouteSet(t *testing.T, stream *fakeGatewayStream, revision uint64) *tunnelv1.InferenceGatewayRouteSet {
	t.Helper()
	var found *tunnelv1.InferenceGatewayRouteSet
	testwait.Eventually(t, func() bool {
		for _, message := range stream.sentMessages() {
			if set := message.GetRouteSet(); set != nil && set.GetRouteSetRevision() == revision {
				found = set
				return true
			}
		}
		return false
	}, "the route set without the withdrawn replica")
	return found
}

// TestAnEngineThatRefusesTheConnectionIsReportedAsNotDelivered: the node says
// the engine never took the request, so the API gateway may retry elsewhere.
func TestAnEngineThatRefusesTheConnectionIsReportedAsNotDelivered(t *testing.T) {
	// A port nothing listens on: the connection is refused.
	closed := httptest.NewServer(http.NotFoundHandler())
	address := closed.URL
	closed.Close()
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	routeTo(client, "replica-1", address)
	fixture := newReversedFixture(t, client)
	response := fixture.send(t, context.Background(), "replica-1", "/v1/completions", "{}", nil)
	if response.header.Get(transport.TunnelRefusalHeader) != codeRequestNotDelivered {
		t.Fatalf("refusal = %q (%d %q), want %s", response.header.Get(transport.TunnelRefusalHeader),
			response.status, response.body, codeRequestNotDelivered)
	}
	if !strings.Contains(response.body, "refused") {
		t.Fatalf("the engine's own words are missing: %q", response.body)
	}
}

func TestATimeoutIsNotNotDelivered(t *testing.T) {
	if engineNeverTookTheRequest(context.DeadlineExceeded) {
		t.Fatal("a timeout was classed as never delivered; a slow engine may be working on it")
	}
}
