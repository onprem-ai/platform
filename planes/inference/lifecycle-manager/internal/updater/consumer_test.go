package updater

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/bootrecord"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// recordingNotices captures every notice one consumer emits.
type recordingNotices struct {
	mu         sync.Mutex
	entries    []string
	requestIDs []string
}

func (r *recordingNotices) emit(_ context.Context, revision uint64, softwareUpdateRequestID, phase, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, fmt.Sprintf("%d/%s: %s", revision, phase, message))
	r.requestIDs = append(r.requestIDs, softwareUpdateRequestID)
}

// idsOf is the software update request id of every notice recorded in phase,
// in order.
func (r *recordingNotices) idsOf(phase string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for index, entry := range r.entries {
		if strings.Contains(entry, "/"+phase+": ") {
			ids = append(ids, r.requestIDs[index])
		}
	}
	return ids
}

func (r *recordingNotices) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.entries...)
}

func TestHandlePinAbsentAndAlreadySatisfied(t *testing.T) {
	consumer := &Consumer{RunningVersion: mustVersion(t, "3.1.0")}
	switching, err := consumer.HandlePin(context.Background(), 7, Pin{})
	if err != nil || switching {
		t.Fatalf("an absent pin is no update: switching=%v err=%v", switching, err)
	}
	switching, err = consumer.HandlePin(context.Background(), 7, Pin{Version: mustVersion(t, "3.1.0"), ManifestSHA256: digestOf([]byte("x"))})
	if err != nil || switching {
		t.Fatalf("a pin equal to the running version is already satisfied: switching=%v err=%v", switching, err)
	}
}

// A node reinstalled on a newer release can be sent the pin of its earlier
// update by a control plane that still holds it; it stays on its release
// (host-a switched back from 4.4.0-rc.4 to its old pin 4.4.0-rc.3).
func TestHandlePinOlderThanTheRunningReleaseIsSatisfied(t *testing.T) {
	consumer := &Consumer{RunningVersion: mustVersion(t, "4.4.0-rc.4")}
	switching, err := consumer.HandlePin(context.Background(), 7,
		Pin{Version: mustVersion(t, "4.4.0-rc.3"), ManifestSHA256: digestOf([]byte("x"))})
	if err != nil || switching {
		t.Fatalf("a pin older than the running release switched: switching=%v err=%v", switching, err)
	}
}

func TestHandlePinSwitchesAndRestarts(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)
	// The running 3.1.0 is installed and active before the pin arrives.
	if err := os.MkdirAll(filepath.Join(installRoot, "3.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installRoot, "3.1.0"), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
	notices := &recordingNotices{}
	restarts := 0
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     notices.emit,
		Restart:        func(string) { restarts++ },
	}

	switching, err := consumer.HandlePin(context.Background(), 42, pin)
	if err != nil {
		t.Fatalf("HandlePin() error = %v", err)
	}
	if !switching {
		t.Fatal("a version switch must report switching=true so the revision's reconciliation is skipped")
	}
	if restarts != 1 {
		t.Fatalf("the consumer must request exactly one restart, got %d", restarts)
	}
	current, _ := executor.CurrentVersion()
	if current.Exact() != "3.2.0" {
		t.Fatalf("the active version = %q, want 3.2.0", current.Exact())
	}
	marker, _ := executor.readMarker()
	if marker == nil || marker.Previous.Exact() != "3.1.0" || marker.Target.Exact() != "3.2.0" {
		t.Fatalf("the switch marker is wrong (marker=%+v); the restart's watch needs it", marker)
	}
	if _, err := readInstalledBinary(installRoot, "3.2.0"); err != nil {
		t.Fatalf("the new version is not installed: %v", err)
	}
	lines := notices.lines()
	// The opening line, the per-file progress (downloading/verifying/
	// installing for both components), and the switching line.
	if len(lines) < 4 {
		t.Fatalf("the update must emit per-file progress and switching notices, got %q", lines)
	}
	foundSwitching := false
	for _, line := range lines {
		if strings.Contains(line, "42/switching: Switching to 3.2.0") {
			foundSwitching = true
		}
	}
	if !foundSwitching {
		t.Fatalf("the switching notice is missing: %q", lines)
	}
}

func TestHandlePinExpectedFailureIsANoticeAndKeepsRunning(t *testing.T) {
	fake := newFakeDistribution(t, "")
	executor, installRoot, _ := newTestExecutor(t, fake)
	// An unpublished release: the manifest is simply not there (HTTP 404) —
	// an expected refusal to download, retried then reported, not a defect.
	unpublishedPin := Pin{Version: mustVersion(t, "9.9.9"), ManifestSHA256: digestOf([]byte("any well-formed digest; the release is simply absent"))}
	notices := &recordingNotices{}
	restarts := 0
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     notices.emit,
		Restart:        func(string) { restarts++ },
	}

	switching, err := consumer.HandlePin(context.Background(), 42, unpublishedPin)
	if err != nil {
		t.Fatalf("an unpublishable pin is expected, not an error report: %v", err)
	}
	if switching {
		t.Fatal("a failed download must not report a switch")
	}
	if restarts != 0 {
		t.Fatal("a failed download must not restart the node")
	}
	if _, statErr := readInstalledBinary(installRoot, "3.2.0"); statErr == nil {
		t.Fatal("nothing may be installed when the pin cannot be resolved")
	}
	lines := notices.lines()
	if len(lines) != 2 || lines[0] != "42/downloading: Updating this inference node's software to 9.9.9; downloading the release by its digest" ||
		!strings.HasPrefix(lines[1], "42/failed: The software update did not complete, so this inference node keeps running 3.1.0: could not download the release manifest for 9.9.9 from "+fake.server.URL+"/v1/downloads/platform/releases/v9.9.9/manifest.json (HTTP 404). If the version is right, the release may not be published yet") {
		t.Fatalf("the failed notice must carry the operator wording and the next step, got %q", lines)
	}
}

func TestHandlePinUnexpectedFailureIsReturnedForTheReport(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	fake.brokenDigestFor = "manifest.json" // served bytes will not match the pin
	executor, _, _ := newTestExecutor(t, fake)
	notices := &recordingNotices{}
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     notices.emit,
		Restart:        func(string) { t.Fatal("a digest mismatch must not restart") },
	}

	switching, err := consumer.HandlePin(context.Background(), 42, pin)
	if err == nil {
		t.Fatal("a manifest digest mismatch is unexpected and must be returned for the error-report path")
	}
	if switching {
		t.Fatal("a digest mismatch must not report a switch")
	}
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("the returned error must be the classified failure, got %T", err)
	}
}

func TestHandlePinMalformedDigestIsUnexpected(t *testing.T) {
	// A pin's version arrives already parsed through the release vocabulary,
	// so the version shapes are refused at the parse edge (the version
	// package's tests); what reaches the consumer malformed is the digest.
	consumer := &Consumer{RunningVersion: mustVersion(t, "3.1.0")}
	for _, pin := range []Pin{
		{Version: mustVersion(t, "3.2.0"), ManifestSHA256: "nothex"},
		{Version: mustVersion(t, "3.2.0"), ManifestSHA256: ""},
		{Version: mustVersion(t, "3.2.0-rc.1"), ManifestSHA256: "z"},
	} {
		switching, handleErr := consumer.HandlePin(context.Background(), 1, pin)
		if handleErr == nil {
			t.Fatalf("pin %+v must be refused as unexpected (a control-plane defect)", pin)
		}
		if switching {
			t.Fatalf("a refused pin must not report a switch: %+v", pin)
		}
		var failure *Failure
		if !errors.As(handleErr, &failure) || failure.Retryable {
			t.Fatalf("pin %+v must be an unexpected failure, got %v", pin, handleErr)
		}
	}
}

func TestWatchPendingSwitchClearsOnHealthy(t *testing.T) {
	executor, _, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	notices := &recordingNotices{}
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.2.0"), // the restarted process IS the switched-to version
		EmitNotice:     notices.emit,
	}
	// A pending switch marker for the running version.
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}

	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer health.Close()

	done := make(chan struct{})
	go func() {
		consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, 5*time.Second)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not complete against a healthy endpoint")
	}
	if marker, _ := executor.readMarker(); marker != nil {
		t.Fatalf("the marker must be cleared once healthy (marker=%+v)", marker)
	}
	lines := notices.lines()
	if len(lines) != 1 || lines[0] != "0/healthy: The software update to 3.2.0 completed: the new version is running and healthy" {
		t.Fatalf("the healthy notice is wrong: %q", lines)
	}
}

func TestWatchPendingSwitchRollsBackPastTheWindow(t *testing.T) {
	fake := newFakeDistribution(t, "")
	first := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	executor, _, _ := newTestExecutor(t, fake)
	// Install 3.1.0 and switch to it, then pretend the process now running is
	// 3.2.0 (the switched-to version) that never becomes healthy.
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
	restarts := 0
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.2.0"),
		EmitNotice:     notices.emit,
		Restart:        func(string) { restarts++ },
	}
	// A marker naming 3.2.0 as the target with 3.1.0 as the rollback target:
	// write it directly, the same shape Switch writes.
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}

	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer health.Close()

	done := make(chan struct{})
	go func() {
		consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, 100*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not roll back past its window")
	}
	current, _ := executor.CurrentVersion()
	if current.Exact() != "3.1.0" {
		t.Fatalf("the watch must roll back to the marker's previous, got %q", current.Exact())
	}
	if marker, _ := executor.readMarker(); marker != nil {
		t.Fatalf("the rollback must clear the marker (marker=%+v)", marker)
	}
	if restarts != 1 {
		t.Fatalf("the rollback must request one restart, got %d", restarts)
	}
	lines := notices.lines()
	if len(lines) != 1 || lines[0] != "0/rolled-back: The new software version did not become healthy in time, so this inference node rolled back to 3.1.0; the previous version stays available for inspection" {
		t.Fatalf("the rolled-back notice is wrong: %q", lines)
	}
}

func TestWatchPendingSwitchClearsAStaleMarker(t *testing.T) {
	fake := newFakeDistribution(t, "")
	executor, _, _ := newTestExecutor(t, fake)
	if err := executor.Switch(mustVersion(t, "9.9.9")); err != nil {
		t.Fatal(err)
	}
	// The running version is not the marker's target: the switch resolved
	// some other way, and the marker is stale.
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0")}
	consumer.WatchPendingSwitch(context.Background(), &http.Client{Timeout: 2 * time.Second}, "http://127.0.0.1:1/healthz", time.Second)
	if marker, _ := executor.readMarker(); marker != nil {
		t.Fatalf("a stale marker must be cleared (marker=%+v)", marker)
	}
}

// TestWatchPendingSwitchFailureBranchesReportInsteadOfSwallowing pins the
// defect this change fixes: every failure branch of the watch once ended
// in a bare return — an unreadable marker discarded readMarker's own
// actionable reason, a failed rollback left the node running the
// never-healthy version with no notice and no report, and a malformed
// health URL exited the watch on the first poll. Every branch now emits
// the failed notice the operator reads and the error report the
// developers read, with its complete reason.
func TestWatchPendingSwitchFailureBranchesReportInsteadOfSwallowing(t *testing.T) {
	executor, _, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	notices := &recordingNotices{}
	var reports []string
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.2.0"),
		EmitNotice:     notices.emit,
		ReportUnexpected: func(err error) {
			reports = append(reports, err.Error())
		},
	}

	// A pending marker for the running version whose rollback fails: the
	// previous version directory does not exist, so Rollback's flip
	// refuses. The health URL answers nothing (port 1), so the window
	// closes and the rollback branch runs.
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatalf("Switch() error = %v", err)
	}
	// The marker names no previous: the rollback flips to the zero
	// version, which Switch's own guard refuses.
	consumer.WatchPendingSwitch(context.Background(), &http.Client{Timeout: 2 * time.Second}, "http://127.0.0.1:1/healthz", 100*time.Millisecond)

	entries := notices.entries
	if len(entries) == 0 {
		t.Fatal("the failed rollback produced no notice; the watch swallowed its branch")
	}
	failed := false
	for _, entry := range entries {
		if strings.Contains(entry, noticePhaseFailed+":") || strings.HasPrefix(entry, "0/"+noticePhaseFailed) {
			failed = true
			if !strings.Contains(entry, "rolling this inference node back") ||
				!strings.Contains(entry, "Point the current symlink at the previous version directory") {
				t.Fatalf("the rollback-failure notice = %q, want the complete reason and the break-glass next step", entry)
			}
		}
	}
	if !failed {
		t.Fatalf("the notices = %v, want a failed-phase entry for the rollback failure", entries)
	}
	if len(reports) == 0 {
		t.Fatal("the failed rollback produced no error report; the watch swallowed its branch")
	}
	if !strings.Contains(reports[len(reports)-1], "rolling this inference node back") {
		t.Fatalf("the error report = %q, want the same complete reason", reports[len(reports)-1])
	}

	// A malformed health URL: the watch names the defect instead of
	// exiting silently on the first poll.
	notices = &recordingNotices{}
	consumer.EmitNotice = notices.emit
	reports = reports[:0]
	consumer.ReportUnexpected = func(err error) { reports = append(reports, err.Error()) }
	// A health URL the watch cannot even build a request for (a control
	// character): the defect is named instead of a silent exit.
	consumer.WatchPendingSwitch(context.Background(), &http.Client{Timeout: 2 * time.Second}, "http://127.0.0.1:1/health\x7f", time.Second)
	if len(notices.entries) == 0 || !strings.Contains(notices.entries[len(notices.entries)-1], "could not build the health check") {
		t.Fatalf("the malformed-URL notices = %v, want the defect named", notices.entries)
	}
	if len(reports) == 0 {
		t.Fatal("the malformed health URL produced no error report")
	}
}

func TestWatchPendingSwitchWithoutMarkerDoesNothing(t *testing.T) {
	fake := newFakeDistribution(t, "")
	executor, _, _ := newTestExecutor(t, fake)
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0")}
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("without a marker the watch must not poll anything")
	}))
	defer health.Close()
	consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, time.Second)
}

func TestHandlePinUpdatesBetweenCandidates(t *testing.T) {
	// The vocabulary's candidate shape end to end: a node running one
	// candidate updates to the next by the exact release string, through the
	// same typed pin a stable update uses. This is the coverage whose absence
	// let the wrong-field and wrong-shape bugs ship.
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.1.0-rc.3", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)
	if err := os.MkdirAll(filepath.Join(installRoot, "3.1.0-rc.2"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installRoot, "3.1.0-rc.2"), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
	notices := &recordingNotices{}
	restarts := 0
	consumer := &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.1.0-rc.2"),
		EmitNotice:     notices.emit,
		Restart:        func(string) { restarts++ },
	}

	switching, err := consumer.HandlePin(context.Background(), 42, pin)
	if err != nil {
		t.Fatalf("HandlePin() error = %v", err)
	}
	if !switching || restarts != 1 {
		t.Fatalf("the candidate pin must switch and restart: switching=%v restarts=%d", switching, restarts)
	}
	current, err := executor.CurrentVersion()
	if err != nil || current.Exact() != "3.1.0-rc.3" {
		t.Fatalf("the active version = %q (err=%v), want 3.1.0-rc.3", current.Exact(), err)
	}
	marker, err := executor.readMarker()
	if err != nil || marker == nil || marker.Target.Exact() != "3.1.0-rc.3" || marker.Previous.Exact() != "3.1.0-rc.2" {
		t.Fatalf("the marker = %+v (err=%v), want target 3.1.0-rc.3 previous 3.1.0-rc.2", marker, err)
	}

	// The restarted process resolves its identity from the install: the same
	// pin is now satisfied, and no second switch happens — the loop the
	// baked-in-const identity would have produced cannot close here.
	restarted := &Consumer{
		Executor:       executor,
		RunningVersion: current,
		EmitNotice:     notices.emit,
		Restart:        func(string) { t.Fatal("a satisfied pin must not restart") },
	}
	switching, err = restarted.HandlePin(context.Background(), 43, pin)
	if err != nil || switching {
		t.Fatalf("the satisfied candidate pin must no-op: switching=%v err=%v", switching, err)
	}
}

// capturingRecorder captures the ledger rows one attempt writes, in order.
type capturingRecorder struct {
	rows []string
}

func (r *capturingRecorder) RecordSoftwareUpdatePinned(
	_ context.Context, revision uint64, release, _ string,
) error {
	r.rows = append(r.rows, fmt.Sprintf("pinned r%d %s", revision, release))
	return nil
}

func (r *capturingRecorder) RecordSoftwareUpdateInstalled(
	_ context.Context, release, previous string,
) error {
	r.rows = append(r.rows, fmt.Sprintf("installed %s (previous %s)", release, previous))
	return nil
}

func (r *capturingRecorder) RecordSoftwareUpdateSwitched(
	_ context.Context, release, previous string,
) error {
	r.rows = append(r.rows, fmt.Sprintf("switched %s (previous %s)", release, previous))
	return nil
}

func (r *capturingRecorder) RecordSoftwareUpdateHealthy(
	_ context.Context, release string,
) error {
	r.rows = append(r.rows, fmt.Sprintf("healthy %s", release))
	return nil
}

func (r *capturingRecorder) RecordSoftwareUpdateRolledBack(
	_ context.Context, release, previous string,
) error {
	r.rows = append(r.rows, fmt.Sprintf("rolled-back %s (to %s)", release, previous))
	return nil
}

func (r *capturingRecorder) RecordSoftwareUpdateFailed(
	_ context.Context, revision uint64, release, code, _ string, fromControlPlane bool,
) error {
	origin := "internal"
	if fromControlPlane {
		origin = "desired-state"
	}
	r.rows = append(r.rows, fmt.Sprintf("failed r%d %s %s %s", revision, release, code, origin))
	return nil
}

func (r *capturingRecorder) RecordSoftwareUpdatePruned(
	_ context.Context, release, kept string, removed []string, notRemoved map[string]string, _ int64,
) error {
	r.rows = append(r.rows, fmt.Sprintf("pruned %s kept=%s removed=%v not_removed=%d", release, kept, removed, len(notRemoved)))
	return nil
}

// refusingRecorder refuses every row with one complete reason, so the
// ledger seams' failure handling is provable: the row is never written,
// and the failure is logged with its complete reason instead of swallowed.
type refusingRecorder struct{}

func (refusingRecorder) RecordSoftwareUpdatePinned(context.Context, uint64, string, string) error {
	return errors.New("the audit log is closed for maintenance")
}

func (refusingRecorder) RecordSoftwareUpdateInstalled(context.Context, string, string) error {
	return errors.New("the audit log is closed for maintenance")
}

func (refusingRecorder) RecordSoftwareUpdateSwitched(context.Context, string, string) error {
	return errors.New("the audit log is closed for maintenance")
}

func (refusingRecorder) RecordSoftwareUpdateHealthy(context.Context, string) error {
	return errors.New("the audit log is closed for maintenance")
}

func (refusingRecorder) RecordSoftwareUpdateRolledBack(context.Context, string, string) error {
	return errors.New("the audit log is closed for maintenance")
}

func (refusingRecorder) RecordSoftwareUpdateFailed(context.Context, uint64, string, string, string, bool) error {
	return errors.New("the audit log is closed for maintenance")
}

func (refusingRecorder) RecordSoftwareUpdatePruned(context.Context, string, string, []string, map[string]string, int64) error {
	return errors.New("the audit log is closed for maintenance")
}

// TestTheLedgerSeamsLogAFailedRowInsteadOfSwallowingIt pins the defect this
// change fixes: every software-update ledger row once failed silently (the
// actions were absent from the ledger's closed vocabulary and the callers
// discarded the errors). A recorder that refuses every row must produce a
// log line per seam carrying the complete reason -- never a silent hole in
// the trail.
func TestTheLedgerSeamsLogAFailedRowInsteadOfSwallowingIt(t *testing.T) {
	release, err := version.ParseReleaseVersion("3.2.0")
	if err != nil {
		t.Fatal(err)
	}
	previous, err := version.ParseReleaseVersion("3.1.0")
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	consumer := &Consumer{
		Recorder:       refusingRecorder{},
		Logger:         slog.New(slog.NewTextHandler(&logged, nil)),
		RunningVersion: previous,
	}
	pin := Pin{Version: release, ManifestSHA256: strings.Repeat("a", 64)}

	consumer.recordPinned(context.Background(), 7, pin)
	consumer.recordInstalled(context.Background(), pin)
	consumer.recordSwitched(context.Background(), pin)
	consumer.recordFailed(context.Background(), 7, pin, errors.New("the reason"))
	consumer.recordHealthy(context.Background())
	consumer.recordRolledBack(context.Background(), previous)

	output := logged.String()
	for _, want := range []string{
		"could not record the software update's pin",
		"could not record the software update's install",
		"could not record the software update's switch",
		"could not record the software update's failure",
		"could not record the software update's healthy start",
		"could not record the software update's rollback",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("the audit log-failure log = %q, want it to contain %q", output, want)
		}
	}
	if !strings.Contains(output, "the audit log is closed for maintenance") {
		t.Fatalf("the audit log-failure log = %q, want the recorder's complete reason preserved", output)
	}
}

func TestTheUpdateAttemptWritesItsLedgerRows(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)
	if err := os.MkdirAll(filepath.Join(installRoot, "3.1.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installRoot, "3.1.0"), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
	recorder := &capturingRecorder{}
	consumer := &Consumer{
		Executor:       executor,
		Recorder:       recorder,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     func(context.Context, uint64, string, string, string) {},
		Restart:        func(string) {},
	}

	if _, err := consumer.HandlePin(context.Background(), 42, pin); err != nil {
		t.Fatalf("HandlePin() error = %v", err)
	}
	want := []string{
		"pinned r42 3.2.0",
		"installed 3.2.0 (previous 3.1.0)",
		"switched 3.2.0 (previous 3.1.0)",
	}
	if fmt.Sprint(recorder.rows) != fmt.Sprint(want) {
		t.Fatalf("the attempt's ledger rows = %q, want %q", recorder.rows, want)
	}
}

func TestAFailedAttemptWritesItsFailedRowAndNothingMore(t *testing.T) {
	executor, _, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	recorder := &capturingRecorder{}
	consumer := &Consumer{
		Executor:       executor,
		Recorder:       recorder,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     func(context.Context, uint64, string, string, string) {},
	}
	// An unpublished release: the expected refusal, row and notice, no
	// switch, and the pin's origin is the desired-state revision.
	unpublished := Pin{Version: mustVersion(t, "9.9.9"), ManifestSHA256: digestOf([]byte("absent"))}
	if _, err := consumer.HandlePin(context.Background(), 7, unpublished); err != nil {
		t.Fatalf("HandlePin() error = %v, want the expected notice path", err)
	}
	// The attempt honestly has a beginning and an end: the pin was
	// accepted (pinned, attributed to the revision), then the download
	// refused (failed, with the classified reason) -- two rows, not one.
	want := []string{
		"pinned r7 9.9.9",
		"failed r7 9.9.9 download-not-available desired-state",
	}
	if fmt.Sprint(recorder.rows) != fmt.Sprint(want) {
		t.Fatalf("the failed attempt's rows = %q, want %q", recorder.rows, want)
	}
}

func TestTheWatchWritesItsTerminalRows(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	executor, _, _ := newTestExecutor(t, fake)
	manifest, err := executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatal(err)
	}
	if err := executor.Switch(mustVersion(t, "3.1.0")); err != nil {
		t.Fatal(err)
	}
	recorder := &capturingRecorder{}
	consumer := &Consumer{
		Executor:       executor,
		Recorder:       recorder,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     func(context.Context, uint64, string, string, string) {},
		Restart:        func(string) {},
	}
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer health.Close()
	consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, 5*time.Second)
	if len(recorder.rows) != 1 || recorder.rows[0] != "healthy 3.1.0" {
		t.Fatalf("the healthy watch's rows = %q, want healthy", recorder.rows)
	}
}

func TestTheSurvivingReaderReportsEachBootRecordVerdict(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)
	manifest, err := executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatal(err)
	}
	// The running version is installed and active: the marker's rollback
	// target must be a real version directory.
	if err := os.MkdirAll(filepath.Join(installRoot, "3.1.0-rc.4"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installRoot, "3.1.0-rc.4"), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
	target := mustVersion(t, "3.1.0-rc.5")
	if err := executor.Switch(target); err != nil {
		t.Fatal(err)
	}

	dataDirectory := t.TempDir()
	runWatchOverUnhealthyEndpoint := func(report func(err error)) string {
		reports := ""
		consumer := &Consumer{
			Executor:       executor,
			DataDirectory:  dataDirectory,
			RunningVersion: target,
			EmitNotice:     func(context.Context, uint64, string, string, string) {},
			Restart:        func(string) {},
			ReportUnexpected: func(err error) {
				reports = err.Error()
			},
		}
		_ = report
		health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer health.Close()
		consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, 100*time.Millisecond)
		return reports
	}

	// The failed release wrote a record and failed a startup step.
	failed := bootrecord.Begin(dataDirectory, target.Exact())
	failed.StepError("state-store-open", errors.New("disk I/O error"))
	// The survivor's own boot preserves it as the previous record.
	survivor := bootrecord.Begin(dataDirectory, "3.1.0-rc.4")
	survivor.StepOK("configuration-loaded")
	reported := runWatchOverUnhealthyEndpoint(nil)
	if !strings.Contains(reported, "failed during startup") ||
		!strings.Contains(reported, "disk I/O error") ||
		!strings.Contains(reported, "error report") {
		t.Fatalf("the startup-failed report = %q, want the step's reason and the report id sentence", reported)
	}

	// A target that never wrote a record: the strongest finding.
	if err := executor.Switch(target); err != nil {
		t.Fatal(err)
	}
	_ = bootrecord.Begin(dataDirectory, "3.1.0-rc.4") // survivor only
	reported = runWatchOverUnhealthyEndpoint(nil)
	if !strings.Contains(reported, "never wrote a boot record") ||
		!strings.Contains(reported, "never ran at all") {
		t.Fatalf("the never-started report = %q, want the never-ran finding", reported)
	}
}

// TestAHealthySwitchPrunesEveryVersionButTheRunningAndThePrevious pins the
// pruning rule: once a switch proves healthy, only the running version and
// the one kept for rollback stay; the shared files in the install root and
// anything that is not a release version are never touched; the update cache
// is emptied; one ledger row names what went.
func TestAHealthySwitchPrunesEveryVersionButTheRunningAndThePrevious(t *testing.T) {
	executor, root, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	for _, name := range []string{"3.0.0", "3.0.1-rc.2", "3.1.0", "3.2.0", "not-a-release"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name, "onprem-ai-node"), []byte("binary"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, shared := range []string{"vmagent", "container-admission-control"} {
		if err := os.WriteFile(filepath.Join(root, shared), []byte("shared"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cache := filepath.Join(executor.CacheDirectory, "distribution-cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, strings.Repeat("b", 64)), []byte("archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "3.1.0"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}
	recorder := &capturingRecorder{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.2.0"), Recorder: recorder}
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer health.Close()
	consumer.WatchPendingSwitch(context.Background(), health.Client(), health.URL, 5*time.Second)

	for _, kept := range []string{"3.1.0", "3.2.0", "not-a-release", "vmagent", "container-admission-control", "current"} {
		if _, err := os.Lstat(filepath.Join(root, kept)); err != nil {
			t.Fatalf("%s was removed: %v", kept, err)
		}
	}
	for _, gone := range []string{"3.0.0", "3.0.1-rc.2"} {
		if _, err := os.Stat(filepath.Join(root, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived the prune (%v)", gone, err)
		}
	}
	if entries, _ := os.ReadDir(cache); len(entries) != 0 {
		t.Fatalf("the update cache was not emptied: %v", entries)
	}
	want := "pruned 3.2.0 kept=3.1.0 removed=[3.0.0 3.0.1-rc.2] not_removed=0"
	found := false
	for _, row := range recorder.rows {
		if row == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("ledger rows = %v, want %q", recorder.rows, want)
	}
}

// TestNoPruneWhileTheSwitchIsUnproven pins that pruning waits for health:
// a rollback (the never-healthy path) removes nothing.
func TestNoPruneWhileTheSwitchIsUnproven(t *testing.T) {
	executor, root, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	for _, name := range []string{"3.0.0", "3.1.0", "3.2.0"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "3.1.0"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.2.0")}
	consumer.WatchPendingSwitch(context.Background(), &http.Client{Timeout: 2 * time.Second}, "http://127.0.0.1:1/healthz", 10*time.Millisecond)
	if _, err := os.Stat(filepath.Join(root, "3.0.0")); err != nil {
		t.Fatalf("a rollback pruned 3.0.0: %v", err)
	}
}

// TestAnUpdateCacheTheNodeCannotWriteIsAnExpectedFailure: the first update of
// a node whose update cache root owns (the failure #139 was found by) fails
// as an expected failure naming the path, its owner and mode, and the fix,
// carried by the failed notice, and returns no error for an error report.
func TestAnUpdateCacheTheNodeCannotWriteIsAnExpectedFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory anyway")
	}
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	executor, installRoot, cacheDirectory := newTestExecutor(t, fake)
	cache := filepath.Join(cacheDirectory, "distribution-cache")
	if err := os.MkdirAll(cache, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cache, 0o550); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cache, 0o750) })
	notices := &recordingNotices{}
	recorder := &capturingRecorder{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"), EmitNotice: notices.emit, Recorder: recorder, Restart: func(string) {}}

	switching, err := consumer.HandlePin(context.Background(), 7, pin)
	if err != nil {
		t.Fatalf("a cache the node cannot write is an expected failure, not an error report: %v", err)
	}
	if switching {
		t.Fatal("a failed update reported a switch")
	}
	lines := notices.lines()
	last := lines[len(lines)-1]
	for _, want := range []string{"7/failed:", "update cache " + cache, "mode 0550", "sudo chown -R ", cache, "permission denied"} {
		if !strings.Contains(last, want) {
			t.Fatalf("the failed notice lacks %q:\n%s", want, last)
		}
	}
	for _, unwanted := range []string{"error report", "unexpected"} {
		if strings.Contains(last, unwanted) {
			t.Fatalf("the expected failure's notice speaks of %q:\n%s", unwanted, last)
		}
	}
	if _, statErr := os.Stat(filepath.Join(installRoot, "3.2.0")); statErr == nil {
		t.Fatal("a failed install left a version directory")
	}
	found := false
	for _, row := range recorder.rows {
		if strings.Contains(row, "inference-node-directory-not-writable") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the audit log's failed row lacks the directory code: %v", recorder.rows)
	}
}
