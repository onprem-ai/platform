package maintenance

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// fakeNode records what the controller does to the node, in order.
type fakeNode struct {
	mu     sync.Mutex
	record *state.MaintenanceRecord
	events []string
	// jobDone ends the one running job; nil: no job runs.
	jobDone chan struct{}
	// stopping, when set, receives once the replicas begin to stop, and the
	// stop then waits for stopped: a stop that takes its time.
	stopping chan struct{}
	stopped  chan struct{}
	// applyMu is the reconciler's: it applies one hold at a time, so a hold
	// change waits for a stop under way, as the real one does.
	applyMu sync.Mutex
	hold    reconciliation.MaintenanceHold
	// clearFails, when set, is the database's refusal to remove the record.
	clearFails error
	// setFailures is how many times the database refuses a record before it
	// takes one.
	setFailures int
}

func (n *fakeNode) Maintenance(context.Context) (*state.MaintenanceRecord, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.record == nil {
		return nil, nil
	}
	copied := *n.record
	return &copied, nil
}

func (n *fakeNode) SetMaintenance(_ context.Context, record state.MaintenanceRecord, _ *audit.PreparedRecord) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.setFailures > 0 && record.Phase == state.MaintenancePhaseIn {
		n.setFailures--
		return errors.New("___probe___ database is locked")
	}
	n.record = &record
	n.events = append(n.events, "record "+record.Phase)
	return nil
}

func (n *fakeNode) ClearMaintenance(context.Context, *audit.PreparedRecord) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.clearFails != nil {
		return n.clearFails
	}
	n.record = nil
	n.events = append(n.events, "record cleared")
	return nil
}

func (n *fakeNode) HoldForMaintenance(hold reconciliation.MaintenanceHold) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hold = hold
}

// ApplyMaintenanceHold applies the hold in force when it begins, one apply at a
// time, as the reconciler does.
func (n *fakeNode) ApplyMaintenanceHold(ctx context.Context) error {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	n.mu.Lock()
	hold := n.hold
	n.mu.Unlock()
	return n.applyHold(ctx, hold)
}

func (n *fakeNode) applyHold(_ context.Context, hold reconciliation.MaintenanceHold) error {
	if hold == reconciliation.MaintenanceHoldStopped && n.stopping != nil {
		n.stopping <- struct{}{}
		<-n.stopped
	}
	n.event(map[reconciliation.MaintenanceHold]string{
		reconciliation.MaintenanceHoldNone:      "replicas run",
		reconciliation.MaintenanceHoldNoNewWork: "replicas start nothing new",
		reconciliation.MaintenanceHoldStopped:   "replicas stopped",
	}[hold])
	return nil
}

func (n *fakeNode) PauseDownloads()  { n.event("downloads paused") }
func (n *fakeNode) ResumeDownloads() { n.event("downloads continue") }

func (n *fakeNode) WaitForRunningJobs(ctx context.Context) error {
	n.mu.Lock()
	done := n.jobDone
	n.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (n *fakeNode) StopAll(_ context.Context, cancellation *platformv1.ErrorDetail) error {
	n.event("jobs stopped: " + cancellation.GetCode())
	return nil
}

func (n *fakeNode) event(event string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, event)
}

func (n *fakeNode) recorded() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.events, " | ")
}

func newController(node *fakeNode) *Controller {
	return New(Dependencies{
		Store: node, Replicas: node, Downloads: node, Jobs: node,
		JobCancellation: func(reason string) *platformv1.ErrorDetail {
			return &platformv1.ErrorDetail{Code: "stopped-for-maintenance", Message: reason}
		},
	})
}

var operator = Requester{Kind: state.MaintenanceRequesterNodeCommandUser, Value: "___probe___-user"}

func TestAStartPausesDownloadsAtOnceAndStopsReplicasAfterTheGracePeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		maintenance, refusal := controller.Start(context.Background(), operator, "___probe___ replacing GPU 2", nil)
		if refusal != nil {
			t.Fatal(refusal)
		}
		if maintenance.GetPhase() != platformv1.MaintenancePhase_MAINTENANCE_PHASE_ENTERING_MAINTENANCE ||
			maintenance.GetReason() != platformv1.MaintenanceReason_MAINTENANCE_REASON_OPERATOR_REQUESTED ||
			maintenance.GetRequester().GetNodeCommandUser() != "___probe___-user" ||
			maintenance.GetGracePeriodEndsAt().AsTime().Sub(maintenance.GetChangedAt().AsTime()) != defaultGracePeriod {
			t.Fatalf("started maintenance = %v", maintenance)
		}
		synctest.Wait() // the pause and the hold run beside the answer
		if got, want := node.recorded(), "record entering-maintenance | downloads paused | replicas start nothing new"; got != want {
			t.Fatalf("at the start: %s, want %s", got, want)
		}
		time.Sleep(defaultGracePeriod - time.Second)
		synctest.Wait()
		if strings.Contains(node.recorded(), "replicas stopped") {
			t.Fatal("the replicas were stopped before the grace period ended")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got, want := node.recorded(), "record entering-maintenance | downloads paused | replicas start nothing new | "+
			"jobs stopped: stopped-for-maintenance | record in-maintenance | replicas stopped"; got != want {
			t.Fatalf("after the grace period: %s, want %s", got, want)
		}
		current, _ := controller.Current(context.Background())
		if current.GetPhase() != platformv1.MaintenancePhase_MAINTENANCE_PHASE_IN_MAINTENANCE || current.GetGracePeriodEndsAt() != nil {
			t.Fatalf("current = %v", current)
		}

		if _, refusal := controller.End(context.Background(), operator); refusal != nil {
			t.Fatal(refusal)
		}
		synctest.Wait() // the replicas' start runs on its own goroutine
		if got := node.recorded(); !strings.HasSuffix(got, "record cleared | downloads continue | replicas run") {
			t.Fatalf("after the end: %s", got)
		}
	})
}

func TestARunningJobKeepsTheReplicasServingToTheEndOfTheGracePeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{jobDone: make(chan struct{})}
		controller := newController(node)
		defer controller.Close()
		grace := 30 * time.Minute
		if _, refusal := controller.Start(context.Background(), operator, "", &grace); refusal != nil {
			t.Fatal(refusal)
		}
		// The job ends after 10 minutes: the replicas still serve until the
		// grace period ends, and no job is stopped.
		time.Sleep(10 * time.Minute)
		close(node.jobDone)
		synctest.Wait()
		if strings.Contains(node.recorded(), "replicas stopped") {
			t.Fatal("the replicas were stopped when the job ended, before the grace period")
		}
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		if !strings.Contains(node.recorded(), "record in-maintenance") {
			t.Fatalf("not in maintenance after the grace period: %s", node.recorded())
		}
	})
}

func TestAnEndDuringTheGracePeriodStopsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{jobDone: make(chan struct{})}
		controller := newController(node)
		defer controller.Close()
		if _, refusal := controller.Start(context.Background(), operator, "", nil); refusal != nil {
			t.Fatal(refusal)
		}
		time.Sleep(10 * time.Second)
		if _, refusal := controller.End(context.Background(), operator); refusal != nil {
			t.Fatal(refusal)
		}
		time.Sleep(defaultGracePeriod)
		synctest.Wait()
		if got := node.recorded(); strings.Contains(got, "replicas stopped") || strings.Contains(got, "jobs stopped") {
			t.Fatalf("an ended maintenance still stopped work: %s", got)
		}
	})
}

func TestTheRefusalsNameWhyAndChangeNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		if _, refusal := controller.End(context.Background(), operator); refusal.GetCode() != codeNotStarted {
			t.Fatalf("end while accepting work = %v", refusal)
		}
		negative := -time.Second
		if _, refusal := controller.Start(context.Background(), operator, "", &negative); refusal.GetCode() != codeInvalidRequest {
			t.Fatalf("a negative grace period = %v", refusal)
		}
		if _, refusal := controller.Start(context.Background(), operator, "", nil); refusal != nil {
			t.Fatal(refusal)
		}
		synctest.Wait()
		before := node.recorded()
		if _, refusal := controller.Start(context.Background(), operator, "", nil); refusal.GetCode() != codeAlreadyStarted {
			t.Fatalf("a second start = %v", refusal)
		}
		if node.recorded() != before {
			t.Fatal("a refused start changed the node")
		}
		node.mu.Lock()
		node.record.Reason = state.MaintenanceReasonSoftwareUpdate
		node.mu.Unlock()
		if _, refusal := controller.End(context.Background(), operator); refusal.GetCode() != codeEndedBySoftwareUpdate {
			t.Fatalf("end of a software update's maintenance = %v", refusal)
		}
	})
}

func TestALongNoteIsCroppedNotRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		maintenance, refusal := controller.Start(context.Background(), operator, strings.Repeat("x", 900), nil)
		if refusal != nil {
			t.Fatal(refusal)
		}
		if got := []rune(maintenance.GetNote()); len(got) != maximumNoteCharacters || got[len(got)-1] != '…' {
			t.Fatalf("note of %d characters", len(got))
		}
	})
}

func TestAStartAfterARestartContinuesTheMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ends := time.Now().Add(20 * time.Second)
		node := &fakeNode{record: &state.MaintenanceRecord{
			Phase: state.MaintenancePhaseEntering, Reason: state.MaintenanceReasonOperatorRequested,
			RequesterKind: state.MaintenanceRequesterNodeAutomatic, GracePeriodEndsAt: &ends, ChangedAt: time.Now(),
		}}
		controller := newController(node)
		defer controller.Close()
		if err := controller.Resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if got, want := node.recorded(), "downloads paused | replicas start nothing new | "+
			"jobs stopped: stopped-for-maintenance | record in-maintenance | replicas stopped"; got != want {
			t.Fatalf("after a restart: %s, want %s", got, want)
		}
	})
}

func TestTheControlPlanesRequestIsItsRequester(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		result := controller.Handle(context.Background(), &platformv1.MaintenanceRequest{
			RequestId: "___probe___-request",
			Command:   &platformv1.MaintenanceRequest_Start{Start: &platformv1.StartMaintenance{Note: "n"}},
		})
		if result.GetError() != nil || result.GetRequestId() != "___probe___-request" ||
			result.GetMaintenance().GetRequester().GetControlPlaneRequest().GetRequestId() != "___probe___-request" {
			t.Fatalf("result = %v", result)
		}
		refused := controller.Handle(context.Background(), &platformv1.MaintenanceRequest{
			RequestId: "___probe___-again",
			Command:   &platformv1.MaintenanceRequest_Start{Start: &platformv1.StartMaintenance{}},
		})
		if refused.GetError().GetCode() != codeAlreadyStarted ||
			refused.GetMaintenance().GetPhase() != platformv1.MaintenancePhase_MAINTENANCE_PHASE_ENTERING_MAINTENANCE {
			t.Fatalf("refused = %v", refused)
		}
	})
}

func TestTheNodesStartEndsAShutdownsMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{record: &state.MaintenanceRecord{
			Phase: state.MaintenancePhaseIn, Reason: state.MaintenanceReasonMachineShutdown,
			RequesterKind: state.MaintenanceRequesterNodeAutomatic, ChangedAt: time.Now(),
		}}
		controller := newController(node)
		defer controller.Close()
		if err := controller.Resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		if node.record != nil {
			t.Fatalf("a shutdown's maintenance survived the next start: %+v", node.record)
		}
		controller.Close() // joins the replicas' start
		if got := node.recorded(); got != "record cleared | downloads continue | replicas run" {
			t.Fatalf("at the start: %s", got)
		}
	})
}

func TestAShutdownStopsEverythingAtOnceAndTheNextStartEndsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{jobDone: make(chan struct{})}
		controller := newController(node)
		if err := controller.StartForShutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the downloads pause beside the stop
		// A shutdown applies no intermediate hold: it stops everything at once,
		// and the downloads pause beside it, in either order.
		got := strings.Replace(strings.Replace(node.recorded(), "downloads paused | ", "", 1), " | downloads paused", "", 1)
		if want := "record entering-maintenance | jobs stopped: stopped-for-maintenance | record in-maintenance | replicas stopped"; got != want ||
			!strings.Contains(node.recorded(), "downloads paused") {
			t.Fatalf("after a shutdown: %s, want %s and downloads paused", node.recorded(), want)
		}
		if node.record.Reason != state.MaintenanceReasonMachineShutdown || node.record.RequesterKind != state.MaintenanceRequesterNodeAutomatic {
			t.Fatalf("record = %+v", node.record)
		}
		controller.Close()

		restarted := newController(node)
		defer restarted.Close()
		if err := restarted.Resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		if node.record != nil {
			t.Fatalf("a shutdown's maintenance survived the next start: %+v", node.record)
		}
	})
}

func TestAShutdownKeepsAnOperatorsMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		if _, refusal := controller.Start(context.Background(), operator, "", nil); refusal != nil {
			t.Fatal(refusal)
		}
		if err := controller.StartForShutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if node.record.Reason != state.MaintenanceReasonOperatorRequested {
			t.Fatalf("the shutdown replaced the operator's maintenance: %+v", node.record)
		}
	})
}

func TestAnUpdateWaitsForItsMaintenanceThenSwitchesAndEndsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		entered := make(chan struct{}, 1)
		controller := New(Dependencies{
			Store: node, Replicas: node, Downloads: node, Jobs: node,
			JobCancellation: func(reason string) *platformv1.ErrorDetail {
				return &platformv1.ErrorDetail{Code: "stopped-for-maintenance", Message: reason}
			},
			Entered: func() { entered <- struct{}{} },
		})
		defer controller.Close()
		inMaintenance, err := controller.StartForUpdate(context.Background(), "5.6.0")
		if err != nil || inMaintenance {
			t.Fatalf("at the start: in maintenance = %v, %v; want entering", inMaintenance, err)
		}
		if node.record.Reason != state.MaintenanceReasonSoftwareUpdate || node.record.Note != "software update to 5.6.0" ||
			node.record.GracePeriodEndsAt.Sub(node.record.ChangedAt) != 3*time.Minute {
			t.Fatalf("record = %+v", node.record)
		}
		// An operator cannot end the update's maintenance.
		if _, refusal := controller.End(context.Background(), operator); refusal.GetCode() != codeEndedBySoftwareUpdate {
			t.Fatalf("an operator's end = %v", refusal)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		<-entered
		if inMaintenance, err := controller.StartForUpdate(context.Background(), "5.6.0"); err != nil || !inMaintenance {
			t.Fatalf("after the grace period: in maintenance = %v, %v", inMaintenance, err)
		}
		if err := controller.EndForUpdate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if node.record != nil {
			t.Fatalf("the update's maintenance did not end: %+v", node.record)
		}
	})
}

func TestAnUpdateKeepsAnOperatorsMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		zero := time.Duration(0)
		if _, refusal := controller.Start(context.Background(), operator, "___probe___ GPU swap", &zero); refusal != nil {
			t.Fatal(refusal)
		}
		synctest.Wait()
		inMaintenance, err := controller.StartForUpdate(context.Background(), "5.6.0")
		if err != nil || !inMaintenance {
			t.Fatalf("in an operator's maintenance: %v, %v; want to switch at once", inMaintenance, err)
		}
		if err := controller.EndForUpdate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if node.record == nil || node.record.Reason != state.MaintenanceReasonOperatorRequested {
			t.Fatalf("the update ended the operator's maintenance: %+v", node.record)
		}
	})
}

func TestAnEndDuringTheStopIsAnsweredAtOnceAndTheReplicasRunAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{stopping: make(chan struct{}), stopped: make(chan struct{})}
		controller := newController(node)
		defer controller.Close()
		zero := time.Duration(0)
		if _, refusal := controller.Start(context.Background(), operator, "", &zero); refusal != nil {
			t.Fatal(refusal)
		}
		<-node.stopping // the replicas are stopping, slowly
		// The end is answered while the stop is still under way.
		if _, refusal := controller.End(context.Background(), operator); refusal != nil {
			t.Fatalf("an end during the stop: %v", refusal)
		}
		if node.record != nil {
			t.Fatalf("the end did not clear the maintenance: %+v", node.record)
		}
		close(node.stopped)
		synctest.Wait()
		// The replicas run again once the stop gave way: the end's hold is
		// applied last, so none stays held.
		// The stop finishes; the end's apply, which follows it, starts the
		// replicas again, and the downloads follow the record.
		got := node.recorded()
		if !strings.HasSuffix(got, "replicas run") && !strings.HasSuffix(got, "downloads continue") {
			t.Fatalf("events: %s", got)
		}
		if strings.LastIndex(got, "replicas run") < strings.LastIndex(got, "replicas stopped") ||
			strings.LastIndex(got, "downloads continue") < strings.LastIndex(got, "downloads paused") {
			t.Fatalf("the end did not win: %s", got)
		}
	})
}

func TestAShutdownDuringTheGracePeriodStopsEverythingAndKeepsTheReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		if _, refusal := controller.Start(context.Background(), operator, "___probe___ GPU swap", nil); refusal != nil {
			t.Fatal(refusal)
		}
		if err := controller.StartForShutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if node.record.Phase != state.MaintenancePhaseIn || node.record.Reason != state.MaintenanceReasonOperatorRequested {
			t.Fatalf("after the shutdown: %+v", node.record)
		}
		if got := node.recorded(); !strings.Contains(got, "replicas stopped") {
			t.Fatalf("the shutdown stopped nothing: %s", got)
		}
		controller.Close()
		restarted := newController(node)
		defer restarted.Close()
		if err := restarted.Resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		if node.record == nil || node.record.Reason != state.MaintenanceReasonOperatorRequested {
			t.Fatalf("the operator's maintenance did not survive the restart: %+v", node.record)
		}
	})
}

func TestAStartDuringAnUpdatesMaintenanceDoesNotOfferToEndIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		if _, err := controller.StartForUpdate(context.Background(), "5.5.0"); err != nil {
			t.Fatal(err)
		}
		_, refusal := controller.Start(context.Background(), operator, "", nil)
		if refusal.GetCode() != codeAlreadyStarted {
			t.Fatalf("refusal = %v", refusal)
		}
		message := refusal.GetMessage()
		if strings.Contains(message, "End that maintenance") || strings.Contains(message, "software-update") ||
			!strings.Contains(message, "for its software update") {
			t.Fatalf("message = %q", message)
		}
	})
}

// slowReplicas stop only when their context ends: a stop that would outlast
// the machine's shutdown.
type slowReplicas struct{ *fakeNode }

func (s slowReplicas) ApplyMaintenanceHold(ctx context.Context) error {
	s.mu.Lock()
	hold := s.hold
	s.mu.Unlock()
	if hold == reconciliation.MaintenanceHoldStopped {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.fakeNode.ApplyMaintenanceHold(ctx)
}

func TestAShutdownStopIsBoundedByItsDeadlineAndSaysSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := New(Dependencies{
			Store: node, Replicas: slowReplicas{node}, Downloads: node, Jobs: node,
			JobCancellation: func(reason string) *platformv1.ErrorDetail {
				return &platformv1.ErrorDetail{Code: "stopped-for-maintenance", Message: reason}
			},
		})
		defer controller.Close()
		shutdown, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		started := time.Now()
		err := controller.StartForShutdown(shutdown)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != time.Minute {
			t.Fatalf("after %s: %v; want the deadline after exactly 1m", time.Since(started), err)
		}
		if node.record == nil || node.record.Phase != state.MaintenancePhaseIn {
			t.Fatalf("the shutdown did not record its maintenance: %+v", node.record)
		}
	})
}

// gatedJobs hold their stop until the test lets it finish.
type gatedJobs struct {
	*fakeNode
	stopping chan struct{}
	release  chan struct{}
}

func (g gatedJobs) StopAll(ctx context.Context, cancellation *platformv1.ErrorDetail) error {
	g.stopping <- struct{}{}
	<-g.release
	return g.fakeNode.StopAll(ctx, cancellation)
}

func TestAnEndDuringTheJobStopKeepsTheReplicasRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		jobs := gatedJobs{fakeNode: node, stopping: make(chan struct{}), release: make(chan struct{})}
		controller := New(Dependencies{
			Store: node, Replicas: node, Downloads: node, Jobs: jobs,
			JobCancellation: func(reason string) *platformv1.ErrorDetail {
				return &platformv1.ErrorDetail{Code: "stopped-for-maintenance", Message: reason}
			},
		})
		defer controller.Close()
		zero := time.Duration(0)
		if _, refusal := controller.Start(context.Background(), operator, "", &zero); refusal != nil {
			t.Fatal(refusal)
		}
		<-jobs.stopping // the jobs are stopping
		if _, refusal := controller.End(context.Background(), operator); refusal != nil {
			t.Fatalf("an end during the job stop: %v", refusal)
		}
		close(jobs.release)
		synctest.Wait()
		if node.record != nil {
			t.Fatalf("the stop recorded a maintenance the end had ended: %+v", node.record)
		}
		// The job stop and the replicas' start run on their own goroutines, in
		// either order; what matters is that the replicas were never held and
		// run again.
		got := node.recorded()
		if strings.Contains(got, "replicas stopped") || !strings.HasSuffix(strings.Replace(got, " | jobs stopped: stopped-for-maintenance", "", 1), "replicas run") {
			t.Fatalf("the replicas were held after the end: %s", got)
		}
	})
}

// An end that comes while the stop waits for the replicas' lock: the hold
// recorded last (None) is applied last, so the replicas run.
func TestAnEndWhileTheStopWaitsLeavesTheReplicasRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{stopping: make(chan struct{}), stopped: make(chan struct{})}
		controller := newController(node)
		defer controller.Close()
		zero := time.Duration(0)
		if _, refusal := controller.Start(context.Background(), operator, "", &zero); refusal != nil {
			t.Fatal(refusal)
		}
		<-node.stopping // the stop holds the replicas' lock
		if _, refusal := controller.End(context.Background(), operator); refusal != nil {
			t.Fatal(refusal)
		}
		close(node.stopped)
		synctest.Wait()
		if got := node.recorded(); strings.LastIndex(got, "replicas run") < strings.LastIndex(got, "replicas stopped") ||
			strings.LastIndex(got, "downloads continue") < strings.LastIndex(got, "downloads paused") {
			t.Fatalf("the replicas or downloads stayed held after the end: %s", got)
		}
		node.mu.Lock()
		hold := node.hold
		node.mu.Unlock()
		if hold != reconciliation.MaintenanceHoldNone {
			t.Fatalf("hold in force = %v, want none", hold)
		}
	})
}

func TestAShutdownDuringTheGracePeriodsStopIsBoundedByItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := New(Dependencies{
			Store: node, Replicas: slowReplicas{node}, Downloads: node, Jobs: node,
			JobCancellation: func(reason string) *platformv1.ErrorDetail {
				return &platformv1.ErrorDetail{Code: "stopped-for-maintenance", Message: reason}
			},
		})
		defer controller.Close()
		zero := time.Duration(0)
		if _, refusal := controller.Start(context.Background(), operator, "", &zero); refusal != nil {
			t.Fatal(refusal)
		}
		synctest.Wait() // the work's replica stop is under way, and slow
		shutdown, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		started := time.Now()
		if err := controller.StartForShutdown(shutdown); err != nil {
			t.Fatalf("the node in maintenance had nothing left to stop: %v", err)
		}
		if waited := time.Since(started); waited > time.Minute {
			t.Fatalf("the shutdown waited %s for the work's stop", waited)
		}
	})
}

func TestAFailedEndKeepsTheGracePeriodRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		if _, refusal := controller.Start(context.Background(), operator, "", nil); refusal != nil {
			t.Fatal(refusal)
		}
		node.mu.Lock()
		node.clearFails = errors.New("___probe___ disk full")
		node.mu.Unlock()
		if _, refusal := controller.End(context.Background(), operator); refusal.GetCode() != codeNotPersisted {
			t.Fatalf("a failed end = %v", refusal)
		}
		time.Sleep(defaultGracePeriod) // virtual time: the grace period ends
		synctest.Wait()
		if node.record == nil || node.record.Phase != state.MaintenancePhaseIn {
			t.Fatalf("the grace period stopped with the failed end: %+v", node.record)
		}
	})
}

func TestAnEndThenAStartLeavesTheDownloadsPaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{}
		controller := newController(node)
		defer controller.Close()
		if _, refusal := controller.Start(context.Background(), operator, "", nil); refusal != nil {
			t.Fatal(refusal)
		}
		if _, refusal := controller.End(context.Background(), operator); refusal != nil {
			t.Fatal(refusal)
		}
		if _, refusal := controller.Start(context.Background(), operator, "", nil); refusal != nil {
			t.Fatal(refusal)
		}
		synctest.Wait()
		got := node.recorded()
		if strings.LastIndex(got, "downloads paused") < strings.LastIndex(got, "downloads continue") {
			t.Fatalf("the downloads run in maintenance: %s", got)
		}
	})
}

// A database that refuses the record once must not leave the node entering its
// maintenance for good: an update waits for it, and nobody can end it.
func TestAMaintenanceTheDatabaseRefusedIsEnteredOnTheNextTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := &fakeNode{setFailures: 2}
		entered := make(chan struct{}, 1)
		controller := newController(node)
		controller.dependencies.Entered = func() { entered <- struct{}{} }
		if _, err := controller.StartForUpdate(t.Context(), "3.2.0"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(defaultGracePeriod + 5*time.Minute)
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("the node never entered maintenance, so its update waits for good")
		}
		if record, _ := node.Maintenance(t.Context()); record == nil || record.Phase != state.MaintenancePhaseIn {
			t.Fatalf("record = %+v, want in maintenance", record)
		}
		controller.Close()
	})
}
