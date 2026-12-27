package managementstream

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// The connection's liveness against work it carries (issue 95): nothing the
// node does for a message, and nothing the control plane withholds during
// the handshake, may hold the node's connection to the control plane
// without a deadline.

// shortRegistration shortens the registration deadline for one test.
func shortRegistration(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := registrationTimeout
	registrationTimeout = timeout
	t.Cleanup(func() { registrationTimeout = previous })
}

// A control plane that takes the registration and never confirms it ends
// the attempt at the registration deadline, with a reason naming it, and the
// node tries again: the wait never holds the connection loop silently.
func TestARegistrationNeverConfirmedEndsAtTheDeadlineAndIsTriedAgain(t *testing.T) {
	shortRegistration(t, 100*time.Millisecond)
	fake := startFake(t, fakecontrolplane.WithConfirmationWithheld())
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	recorder := &failureRecorder{}
	var reportsMu sync.Mutex
	var reports []string
	startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetConnectionRecorder(recorder)
		client.SetUnexpectedExceptionRecorder(func(_ context.Context, err error, operation string) string {
			reportsMu.Lock()
			defer reportsMu.Unlock()
			reports = append(reports, operation+": "+err.Error())
			return "report-1"
		})
	})

	// A third registration follows the second attempt's failure: two
	// failures of one streak have been handled.
	testwait.Eventually(t, func() bool { return len(fake.Registrations()) >= 3 },
		"the node to register a third time after two attempts' deadlines")
	failures, _ := recorder.snapshot()
	if len(failures) < 2 {
		t.Fatalf("%d failed attempts were recorded before the third registration, want 2", len(failures))
	}
	want := "did not confirm the node's registration within 100ms"
	if !strings.Contains(failures[0], want) {
		t.Fatalf("the failure reads %q, want it to contain %q", failures[0], want)
	}
	// One error report for the streak, naming its cause.
	reportsMu.Lock()
	defer reportsMu.Unlock()
	var connectionReports []string
	for _, report := range reports {
		if strings.HasPrefix(report, "node connection to the control plane: ") {
			connectionReports = append(connectionReports, report)
		}
	}
	if len(connectionReports) != 1 || !strings.Contains(connectionReports[0], want) {
		t.Fatalf("the streak wrote the connection reports %q, want one naming %q", connectionReports, want)
	}
}

// A desired state whose reconcilers take far longer than three heartbeat
// intervals keeps the node's connection to the control plane up (issue 95,
// the second trigger: revision 75's reconcile held the receive loop, the
// node read no message for 9 seconds and ended the connection, every ~18 s,
// for an hour). The stall itself is reported once, naming the message it
// waits on; the revision's RECONCILING result follows once the reconcile
// ends.
func TestADesiredStateThatTakesLongToApplyKeepsTheConnectionAndReportsTheStall(t *testing.T) {
	const interval = 50 * time.Millisecond
	shortenHeartbeats(t, interval)
	previousStall := messageHandlingStallReport
	messageHandlingStallReport = 4 * interval
	t.Cleanup(func() { messageHandlingStallReport = previousStall })

	fake := startFake(t)
	fake.SetHeartbeatInterval(interval)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	recorder := &failureRecorder{}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	var reportsMu sync.Mutex
	var reports []string
	t.Cleanup(func() {
		if t.Failed() {
			reportsMu.Lock()
			defer reportsMu.Unlock()
			t.Logf("reports written: %q", reports)
		}
	})
	startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetConnectionRecorder(recorder)
		client.SetUnexpectedExceptionRecorder(func(_ context.Context, err error, operation string) string {
			reportsMu.Lock()
			defer reportsMu.Unlock()
			reports = append(reports, operation+": "+err.Error())
			return "report-1"
		})
		client.SetDesiredStateObserver(func(context.Context, *platformv1.DesiredState) *ApplyError {
			entered <- struct{}{}
			<-release
			return nil
		})
	})
	testwait.Eventually(t, func() bool { return len(fake.SessionIDs()) == 1 }, "the node to connect")
	if !fake.PushDesiredState(testDesiredState(nodeID, 75).GetDesiredState()) {
		t.Fatal("the fake control plane could not push the desired state")
	}
	<-entered

	// Ten of the node's heartbeat intervals, more than three times the
	// silence after which it ends the connection, while the reconcile holds.
	beats := len(fake.ReceivedHeartbeats())
	testwait.Eventually(t, func() bool { return len(fake.ReceivedHeartbeats()) >= beats+10 },
		"ten more heartbeat intervals to pass while the desired state is still being applied")
	if failures, _ := recorder.snapshot(); len(failures) != 0 {
		t.Fatalf("the connection ended while the desired state was being applied: %v", failures)
	}
	if sessions := fake.SessionIDs(); len(sessions) != 1 {
		t.Fatalf("the node connected %d times, want one connection that stayed up", len(sessions))
	}
	stallReports := func() []string {
		reportsMu.Lock()
		defer reportsMu.Unlock()
		var found []string
		for _, report := range reports {
			if strings.Contains(report, "handling the control plane's desired_state message") {
				found = append(found, report)
			}
		}
		return found
	}
	testwait.Eventually(t, func() bool { return len(stallReports()) > 0 },
		"the stall to be reported, naming the message it waits on")
	if found := stallReports(); len(found) != 1 {
		t.Fatalf("the stall was reported %d times, want once: %v", len(found), found)
	}

	close(release)
	testwait.Eventually(t, func() bool {
		for _, result := range fake.ReceivedDesiredStateResults() {
			if result.DesiredStateRevision == 75 && strings.Contains(result.State, "RECONCILING") {
				return true
			}
		}
		return false
	}, "the revision's RECONCILING result once the reconcile ended")
}

// The control plane's heartbeats are noted while a message's handling holds:
// a reconcile that waits on the node's own database does not delay them,
// and neither does the acknowledgement of their event cursors, which waits
// on the same database.
func TestHeartbeatsAreNotedWhileTheNodeDatabaseIsBusy(t *testing.T) {
	const interval = 50 * time.Millisecond
	shortenHeartbeats(t, interval)
	fake := startFake(t)
	fake.SetHeartbeatInterval(interval)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	recorder := &failureRecorder{}
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	held := make(chan struct{}, 1)
	startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetConnectionRecorder(recorder)
	})
	// Registered after the client, so it runs before the client stops: the
	// client's own shutdown waits for the database.
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	// Not at the session's start: the node still records the connection in its
	// database then, and would wait there for the hold below.
	testwait.Eventually(t, func() bool { return len(fake.ReceivedHeartbeats()) > 0 }, "the node's first heartbeat")
	// Hold the node's database the way a long transaction does: every write
	// of the heartbeat's cursors waits behind it.
	go func() {
		_ = store.RunInTransaction(context.Background(), func(context.Context, *sql.Tx) error {
			held <- struct{}{}
			<-release
			return nil
		})
	}()
	<-held
	fake.SetHeartbeatEventSequences(fakecontrolplane.EventSequences{ReplicaEvents: 1})
	beats := len(fake.ReceivedHeartbeats())
	testwait.Eventually(t, func() bool { return len(fake.ReceivedHeartbeats()) >= beats+10 },
		"ten more heartbeat intervals to pass while the node's database is held")
	if failures, _ := recorder.snapshot(); len(failures) != 0 {
		t.Fatalf("the connection ended while the node's database was held: %v", failures)
	}
	if sessions := fake.SessionIDs(); len(sessions) != 1 {
		t.Fatalf("the node connected %d times, want one connection that stayed up", len(sessions))
	}
}
