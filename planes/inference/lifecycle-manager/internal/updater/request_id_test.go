package updater

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// healthEndpoint answers every health check with status; the watch under test
// reads it through the returned server's client.
func healthEndpoint(t *testing.T, status int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server
}

// Every notice of one update attempt names the request of the pin that started
// it: the progress lines (downloading, installing) and the switching line.
func TestNoticesCarryThePinsRequestID(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	pin.SoftwareUpdateRequestID = "req-1"
	executor, installRoot, _ := newTestExecutor(t, fake)
	if err := os.MkdirAll(filepath.Join(installRoot, "3.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installRoot, "3.1.0"), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
	notices := &recordingNotices{}
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     notices.emit,
		Restart:        func(string) {},
	}

	if _, err := consumer.HandlePin(context.Background(), 42, pin); err != nil {
		t.Fatalf("HandlePin() error = %v", err)
	}

	for _, phase := range []string{noticePhaseDownloading, noticePhaseInstalling, noticePhaseSwitching} {
		ids := notices.idsOf(phase)
		if len(ids) == 0 {
			t.Fatalf("no %s notice was sent: %q", phase, notices.lines())
		}
		for _, id := range ids {
			if id != "req-1" {
				t.Fatalf("a %s notice names request id %q, want req-1", phase, id)
			}
		}
	}
	for _, id := range notices.requestIDs {
		if id != "req-1" {
			t.Fatalf("a notice of the attempt names request id %q, want req-1: %q", id, notices.lines())
		}
	}
	marker, err := executor.readMarker()
	if err != nil || marker == nil || marker.SoftwareUpdateRequestID != "req-1" {
		t.Fatalf("the switch marker must record the request id for the notice after the restart (marker=%+v, err=%v)", marker, err)
	}
}

// A pin without a request id sends notices without one: the node never
// invents an id.
func TestNoticesOfAPinWithoutARequestIDNameNone(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)
	if err := os.MkdirAll(filepath.Join(installRoot, "3.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installRoot, "3.1.0"), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
	notices := &recordingNotices{}
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     notices.emit,
		Restart:        func(string) {},
	}

	if _, err := consumer.HandlePin(context.Background(), 42, pin); err != nil {
		t.Fatalf("HandlePin() error = %v", err)
	}

	if len(notices.requestIDs) == 0 {
		t.Fatal("no notice was sent")
	}
	for _, id := range notices.requestIDs {
		if id != "" {
			t.Fatalf("a notice names request id %q although the pin names none", id)
		}
	}
}

// The restarted process sends the healthy notice: it names the request the
// marker recorded when the switch began.
func TestHealthyNoticeAfterRestartCarriesTheMarkersRequestID(t *testing.T) {
	executor, _, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	notices := &recordingNotices{}
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.2.0"), // the restarted process IS the switched-to version
		EmitNotice:     notices.emit,
	}
	if err := executor.switchForRequest(mustVersion(t, "3.2.0"), "req-1"); err != nil {
		t.Fatal(err)
	}
	health := healthEndpoint(t, http.StatusOK)

	consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, 5*time.Second)

	ids := notices.idsOf(noticePhaseHealthy)
	if len(ids) != 1 || ids[0] != "req-1" {
		t.Fatalf("the healthy notice's request ids = %q, want [req-1]: %q", ids, notices.lines())
	}
}

// The surviving process sends the rolled-back notice: it names the request the
// marker recorded when the switch began.
func TestRolledBackNoticeCarriesTheMarkersRequestID(t *testing.T) {
	fake := newFakeDistribution(t, "")
	first := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	executor, _, _ := newTestExecutor(t, fake)
	manifest, err := executor.FetchManifest(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatal(err)
	}
	if err := executor.Switch(mustVersion(t, "3.1.0")); err != nil {
		t.Fatal(err)
	}
	notices := &recordingNotices{}
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.2.0"),
		EmitNotice:     notices.emit,
		Restart:        func(string) {},
	}
	// The marker names 3.2.0 as the target and 3.1.0 as the rollback target.
	if err := executor.switchForRequest(mustVersion(t, "3.2.0"), "req-1"); err != nil {
		t.Fatal(err)
	}
	health := healthEndpoint(t, http.StatusServiceUnavailable)

	consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, 100*time.Millisecond)

	ids := notices.idsOf(noticePhaseRolledBack)
	if len(ids) != 1 || ids[0] != "req-1" {
		t.Fatalf("the rolled-back notice's request ids = %q, want [req-1]: %q", ids, notices.lines())
	}
}

// A marker written by a release without the field (or by a switch from the
// local command line) still reads, and gives the empty id.
func TestMarkerWithoutARequestIDGivesAnEmptyID(t *testing.T) {
	executor, installRoot, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(installRoot, markerFile)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "SoftwareUpdateRequestID")
	older, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, older, 0o644); err != nil {
		t.Fatal(err)
	}

	marker, err := executor.readMarker()
	if err != nil || marker == nil {
		t.Fatalf("a marker without the request id must still read (marker=%+v, err=%v)", marker, err)
	}
	if marker.SoftwareUpdateRequestID != "" || marker.Target.Exact() != "3.2.0" {
		t.Fatalf("the older marker read wrongly: %+v", marker)
	}

	notices := &recordingNotices{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.2.0"), EmitNotice: notices.emit}
	health := healthEndpoint(t, http.StatusOK)
	consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, 5*time.Second)
	ids := notices.idsOf(noticePhaseHealthy)
	if len(ids) != 1 || ids[0] != "" {
		t.Fatalf("the healthy notice of an older marker names request ids %q, want [\"\"]: %q", ids, notices.lines())
	}
}

// waitingConsumerForRequest is a consumer holding a pin of release 3.2.0 that
// waits for the node's maintenance, with the request id req-1.
func waitingConsumerForRequest(t *testing.T) (*Consumer, *fakeMaintenance, Pin) {
	t.Helper()
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	pin.EnterMaintenanceBeforeSwitch = true
	pin.SoftwareUpdateRequestID = "req-1"
	executor, installRoot, _ := newTestExecutor(t, fake)
	installedRelease(t, installRoot, "3.1.0")
	maintenance := &fakeMaintenance{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice: (&recordingNotices{}).emit, Maintenance: maintenance}
	if _, err := consumer.HandlePin(context.Background(), 42, pin); err != nil || consumer.waiting == nil {
		t.Fatalf("the pin does not wait for maintenance: %v", err)
	}
	return consumer, maintenance, pin
}

// The same version asked again under another request id is a new pin: the
// maintenance of the waiting one ends and the new one is handled from the start.
func TestAWaitingPinReplacedByTheSameVersionWithAnotherRequestIDIsANewPin(t *testing.T) {
	consumer, maintenance, pin := waitingConsumerForRequest(t)
	replacement := pin
	replacement.SoftwareUpdateRequestID = "req-2"

	if _, err := consumer.HandlePin(context.Background(), 43, replacement); err != nil {
		t.Fatal(err)
	}

	if maintenance.ends != 1 {
		t.Fatalf("the replaced pin's maintenance ended %d times, want 1", maintenance.ends)
	}
	if len(maintenance.starts) != 2 {
		t.Fatalf("maintenance starts = %v, want one per pin (the new pin is handled as new)", maintenance.starts)
	}
	if consumer.waiting == nil || consumer.waiting.pin.SoftwareUpdateRequestID != "req-2" {
		t.Fatalf("the waiting pin is %+v, want the one of req-2", consumer.waiting)
	}
}

// The same pin sent again with every revision (same id) is unchanged.
func TestAWaitingPinSentAgainWithTheSameRequestIDIsUnchanged(t *testing.T) {
	consumer, maintenance, pin := waitingConsumerForRequest(t)

	if _, err := consumer.HandlePin(context.Background(), 43, pin); err != nil {
		t.Fatal(err)
	}

	if maintenance.ends != 0 {
		t.Fatalf("the same pin ended its maintenance %d times, want 0", maintenance.ends)
	}
	if consumer.waiting == nil || consumer.waiting.pin.SoftwareUpdateRequestID != "req-1" {
		t.Fatalf("the waiting pin is %+v, want the one of req-1", consumer.waiting)
	}
}
