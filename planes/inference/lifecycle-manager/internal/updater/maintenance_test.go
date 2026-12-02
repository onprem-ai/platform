package updater

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeMaintenance stands in for the node's maintenance.
type fakeMaintenance struct {
	inMaintenance bool
	starts        []string
	ends          int
}

func (m *fakeMaintenance) StartForUpdate(_ context.Context, release string) (bool, error) {
	m.starts = append(m.starts, release)
	return m.inMaintenance, nil
}

func (m *fakeMaintenance) EndForUpdate(context.Context) error {
	m.ends++
	return nil
}

func installedRelease(t *testing.T, installRoot, release string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(installRoot, release), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installRoot, release), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
}

func TestAPinThatNeedsMaintenanceInstallsThenWaitsForIt(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	pin.EnterMaintenanceBeforeSwitch = true
	executor, installRoot, _ := newTestExecutor(t, fake)
	installedRelease(t, installRoot, "3.1.0")
	maintenance := &fakeMaintenance{}
	restarts := 0
	consumer := &Consumer{
		Executor: executor, RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice: (&recordingNotices{}).emit, Restart: func(string) { restarts++ }, Maintenance: maintenance,
	}

	switching, err := consumer.HandlePin(context.Background(), 42, pin)
	if err != nil || switching || restarts != 0 {
		t.Fatalf("while the node enters maintenance: switching=%v restarts=%d err=%v; want no switch yet", switching, restarts, err)
	}
	if len(maintenance.starts) != 1 || maintenance.starts[0] != "3.2.0" {
		t.Fatalf("maintenance starts = %v, want one for 3.2.0", maintenance.starts)
	}
	if _, err := readInstalledBinary(installRoot, "3.2.0"); err != nil {
		t.Fatalf("the release is not installed while the models still serve: %v", err)
	}
	if current, _ := executor.CurrentVersion(); current.Exact() != "3.1.0" {
		t.Fatalf("the active version = %q before maintenance, want 3.1.0", current.Exact())
	}

	// In maintenance: the same pin switches.
	maintenance.inMaintenance = true
	switching, err = consumer.HandlePin(context.Background(), 42, pin)
	if err != nil || !switching || restarts != 1 {
		t.Fatalf("in maintenance: switching=%v restarts=%d err=%v; want the switch", switching, restarts, err)
	}
	if current, _ := executor.CurrentVersion(); current.Exact() != "3.2.0" {
		t.Fatalf("the active version = %q in maintenance, want 3.2.0", current.Exact())
	}
	if maintenance.ends != 0 {
		t.Fatal("the switch ended the maintenance; the new release's watch ends it once healthy")
	}
}

func TestAFailureBeforeTheSwitchEndsTheUpdatesMaintenance(t *testing.T) {
	fake := newFakeDistribution(t, "")
	executor, _, _ := newTestExecutor(t, fake)
	unpublished := Pin{Version: mustVersion(t, "9.9.9"), ManifestSHA256: digestOf([]byte("___probe___ absent")),
		EnterMaintenanceBeforeSwitch: true}
	maintenance := &fakeMaintenance{inMaintenance: true}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice: (&recordingNotices{}).emit, Maintenance: maintenance}
	if _, err := consumer.HandlePin(context.Background(), 42, unpublished); err != nil {
		t.Fatalf("an unpublished release is an expected failure: %v", err)
	}
	if maintenance.ends != 1 {
		t.Fatalf("maintenance ends = %d, want the update's maintenance ended", maintenance.ends)
	}
}

func TestAPinThatNeedsMaintenanceWithoutItFailsAndSwitchesNothing(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	pin.EnterMaintenanceBeforeSwitch = true
	executor, installRoot, _ := newTestExecutor(t, fake)
	installedRelease(t, installRoot, "3.1.0")
	notices := &recordingNotices{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"), EmitNotice: notices.emit}
	switching, err := consumer.HandlePin(context.Background(), 42, pin)
	if err != nil || switching {
		t.Fatalf("switching=%v err=%v", switching, err)
	}
	if current, _ := executor.CurrentVersion(); current.Exact() != "3.1.0" {
		t.Fatalf("the active version = %q, want 3.1.0", current.Exact())
	}
	lines := notices.lines()
	if last := lines[len(lines)-1]; !strings.Contains(last, "42/failed: The software update did not complete, so this inference node keeps running 3.1.0: "+
		"this update needs the inference node in maintenance before it switches") {
		t.Fatalf("the failed notice = %q", last)
	}
}

func TestAWatchWithNoPendingSwitchLeavesTheMaintenanceToThePin(t *testing.T) {
	// A restart while an update waited for maintenance: no switch is pending,
	// and the update's maintenance must not end before the desired state says
	// whether the pin is still in force.
	fake := newFakeDistribution(t, "")
	executor, _, _ := newTestExecutor(t, fake)
	settled := []bool{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice: (&recordingNotices{}).emit, SwitchSettled: func(restarting bool) { settled = append(settled, restarting) }}
	consumer.WatchPendingSwitch(context.Background(), nil, "http://___probe___.invalid/healthz", 0)
	if len(settled) != 0 {
		t.Fatalf("settled = %v, want none without a pending switch", settled)
	}
}

func TestAWithdrawnOrReplacedWaitingPinEndsItsMaintenance(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	pin.EnterMaintenanceBeforeSwitch = true
	executor, installRoot, _ := newTestExecutor(t, fake)
	installedRelease(t, installRoot, "3.1.0")
	maintenance := &fakeMaintenance{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice: (&recordingNotices{}).emit, Maintenance: maintenance}
	if _, err := consumer.HandlePin(context.Background(), 42, pin); err != nil || consumer.waiting == nil {
		t.Fatalf("the pin does not wait: %v", err)
	}
	// The same pin again (every revision carries it) changes nothing.
	if _, err := consumer.HandlePin(context.Background(), 43, pin); err != nil || maintenance.ends != 0 {
		t.Fatalf("the same pin ended its maintenance: %v, ends %d", err, maintenance.ends)
	}
	// The pin is withdrawn: its maintenance ends.
	if _, err := consumer.HandlePin(context.Background(), 44, Pin{}); err != nil {
		t.Fatal(err)
	}
	if maintenance.ends != 1 || consumer.waiting != nil {
		t.Fatalf("a withdrawn pin: ends %d, waits %v", maintenance.ends, consumer.waiting != nil)
	}
	if switching, err := consumer.HandleWaitingPin(context.Background()); err != nil || switching {
		t.Fatalf("nothing waits, yet: %v %v", switching, err)
	}
}

func TestAWaitingPinRunsAgainOnceTheNodeIsInMaintenance(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	pin.EnterMaintenanceBeforeSwitch = true
	executor, installRoot, _ := newTestExecutor(t, fake)
	installedRelease(t, installRoot, "3.1.0")
	maintenance := &fakeMaintenance{}
	restarts := 0
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice: (&recordingNotices{}).emit, Maintenance: maintenance, Restart: func(string) { restarts++ }}
	if _, err := consumer.HandlePin(context.Background(), 42, pin); err != nil {
		t.Fatal(err)
	}
	maintenance.inMaintenance = true
	switching, err := consumer.HandleWaitingPin(context.Background())
	if err != nil || !switching || restarts != 1 {
		t.Fatalf("the waiting pin: switching %v, restarts %d, %v", switching, restarts, err)
	}
	// A pin after the switch waits for the restart.
	again, err := consumer.HandlePin(context.Background(), 43, pin)
	if err != nil || !again || restarts != 1 {
		t.Fatalf("a pin after the switch: %v, restarts %d, %v", again, restarts, err)
	}
}

func TestAStoppingProcessIsNoUpdateFailure(t *testing.T) {
	fake := newFakeDistribution(t, "")
	executor, _, _ := newTestExecutor(t, fake)
	notices := &recordingNotices{}
	maintenance := &fakeMaintenance{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"), EmitNotice: notices.emit, Maintenance: maintenance}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	pin := Pin{Version: mustVersion(t, "9.9.9"), ManifestSHA256: digestOf([]byte("___probe___")), EnterMaintenanceBeforeSwitch: true}
	if switching, err := consumer.HandlePin(stopped, 42, pin); err != nil || switching {
		t.Fatalf("a stopping process: %v %v", switching, err)
	}
	if len(notices.lines()) != 0 || maintenance.ends != 0 {
		t.Fatalf("a stopping process reported %q, ended maintenance %d times", notices.lines(), maintenance.ends)
	}
}

func TestAWaitingPinIsNotDownloadedAgainOnTheNextRevision(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	pin.EnterMaintenanceBeforeSwitch = true
	executor, installRoot, _ := newTestExecutor(t, fake)
	installedRelease(t, installRoot, "3.1.0")
	notices := &recordingNotices{}
	maintenance := &fakeMaintenance{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"), EmitNotice: notices.emit, Maintenance: maintenance}
	if _, err := consumer.HandlePin(context.Background(), 42, pin); err != nil {
		t.Fatal(err)
	}
	before := len(notices.lines())
	if _, err := consumer.HandlePin(context.Background(), 43, pin); err != nil {
		t.Fatal(err)
	}
	if after := notices.lines(); len(after) != before {
		t.Fatalf("the next revision sent notices again: %q", after[before:])
	}
	if len(maintenance.starts) != 2 {
		t.Fatalf("maintenance asked %d times, want once per revision", len(maintenance.starts))
	}
	maintenance.inMaintenance = true
	if switching, err := consumer.HandleWaitingPin(context.Background()); err != nil || !switching {
		t.Fatalf("the waiting pin did not switch with its kept manifest: %v %v", switching, err)
	}
}

func TestAReleaseTheNodeRolledBackFromIsNotTakenAgainUntilTheControlPlaneStoredTheRollback(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)
	installedRelease(t, installRoot, "3.1.0")
	if err := executor.rememberRolledBack(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}
	stored := false
	restarts := 0
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice: (&recordingNotices{}).emit, Restart: func(string) { restarts++ },
		SoftwareUpdateNoticesStored: func(context.Context) (bool, error) { return stored, nil }}
	// The reconnect after the rollback: the control plane has not stored the
	// rollback yet, and still sends the pin.
	if switching, err := consumer.HandlePin(context.Background(), 42, pin); err != nil || switching || restarts != 0 {
		t.Fatalf("the rolled-back release was taken again: %v %v", switching, err)
	}
	// The control plane stored it: a pin for the release now is an operator's
	// new request, and is taken (an update_required node gets no pin-less
	// state, so this is its only way out).
	stored = true
	if switching, err := consumer.HandlePin(context.Background(), 43, pin); err != nil || !switching {
		t.Fatalf("a new request after the rollback: %v %v", switching, err)
	}
	if rolledBack, _ := executor.rolledBackFrom(); !rolledBack.IsZero() {
		t.Fatalf("the rollback record stayed: %s", rolledBack.Exact())
	}
}

func TestAStopDuringTheDownloadIsNoUpdateFailure(t *testing.T) {
	// The process stops while the release downloads: no failed notice, no
	// failure in the ledger, and the update's maintenance is left for the next
	// start, which handles the pin again.
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	pin.EnterMaintenanceBeforeSwitch = true
	stopped, stop := context.WithCancel(context.Background())
	defer stop()
	gate := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		stop() // the process stops while the request is in flight
		<-request.Context().Done()
	}))
	defer gate.Close()
	executor, installRoot, _ := newTestExecutor(t, fake)
	executor.DistributionBaseURL = gate.URL
	installedRelease(t, installRoot, "3.1.0")
	notices := &recordingNotices{}
	maintenance := &fakeMaintenance{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"), EmitNotice: notices.emit, Maintenance: maintenance}
	if switching, err := consumer.HandlePin(stopped, 42, pin); err != nil || switching {
		t.Fatalf("a stop during the download: %v %v", switching, err)
	}
	for _, line := range notices.lines() {
		if strings.Contains(line, "/failed:") {
			t.Fatalf("a stop was reported as a failed update: %q", notices.lines())
		}
	}
	if maintenance.ends != 0 {
		t.Fatalf("the stop ended the update's maintenance %d times", maintenance.ends)
	}
}
