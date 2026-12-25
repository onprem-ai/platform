package updater

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every software update ends, and its end reaches the operator: these tests hold
// the ways an update once stayed "running" for good.

func lastNotice(t *testing.T, notices *recordingNotices) string {
	t.Helper()
	lines := notices.lines()
	if len(lines) == 0 {
		t.Fatal("no notice was sent")
	}
	return lines[len(lines)-1]
}

func TestAnUnexpectedFailureEndsTheAttemptWithItsReport(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	fake.brokenDigestFor = "manifest.json"
	executor, _, _ := newTestExecutor(t, fake)
	notices := &recordingNotices{}
	reports := 0
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"), EmitNotice: notices.emit,
		ReportUpdateFailure: func(error) string { reports++; return "___probe___report" }}

	if switching, err := consumer.HandlePin(t.Context(), 42, pin); err != nil || switching {
		t.Fatalf("HandlePin() = %v, %v; want the failure reported here, once", switching, err)
	}
	last := lastNotice(t, notices)
	if !strings.HasPrefix(last, "42/failed: ") || !strings.Contains(last, "keeps running 3.1.0") ||
		!strings.Contains(last, "___probe___report") {
		t.Fatalf("the last notice = %q, want failed, the release that stays, and the report id", last)
	}
	if reports != 1 {
		t.Fatalf("reports = %d, want one", reports)
	}
}

func TestAMalformedPinEndsTheAttempt(t *testing.T) {
	notices := &recordingNotices{}
	consumer := &Consumer{RunningVersion: mustVersion(t, "3.1.0"), EmitNotice: notices.emit,
		ReportUpdateFailure: func(error) string { return "___probe___report" }}
	if _, err := consumer.HandlePin(t.Context(), 1, Pin{Version: mustVersion(t, "3.2.0"), ManifestSHA256: "nothex"}); err != nil {
		t.Fatal(err)
	}
	if last := lastNotice(t, notices); !strings.HasPrefix(last, "1/failed: ") {
		t.Fatalf("the last notice = %q, want failed", last)
	}
}

func TestAPinOlderThanTheRunningReleaseIsAnsweredOnce(t *testing.T) {
	notices := &recordingNotices{}
	consumer := &Consumer{RunningVersion: mustVersion(t, "4.4.0-rc.4"), EmitNotice: notices.emit}
	pin := Pin{Version: mustVersion(t, "4.4.0-rc.3"), ManifestSHA256: digestOf([]byte("x"))}
	for revision := uint64(7); revision < 9; revision++ {
		if _, err := consumer.HandlePin(t.Context(), revision, pin); err != nil {
			t.Fatal(err)
		}
	}
	lines := notices.lines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "7/failed: ") || !strings.Contains(lines[0], "4.4.0-rc.4") {
		t.Fatalf("the notices = %q, want one that says the node stays on 4.4.0-rc.4", lines)
	}
}

func healthyServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(server.Close)
	return server
}

// The marker is what makes the next start send the notice again, so it goes only
// after the notice is on disk.
func TestTheHealthyNoticeIsRecordedBeforeTheMarkerGoes(t *testing.T) {
	executor, _, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}
	attempts, markerAtNotice := 0, true
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.2.0"), retryDelay: time.Millisecond,
		EmitNotice: func(_ context.Context, _ uint64, phase, _ string) error {
			if phase != noticePhaseHealthy {
				return nil
			}
			attempts++
			marker, _ := executor.readMarker()
			markerAtNotice = markerAtNotice && marker != nil
			if attempts == 1 {
				return errors.New("___probe___ database is locked")
			}
			return nil
		}}
	health := healthyServer(t)
	consumer.WatchPendingSwitch(t.Context(), health.Client(), health.URL, 5*time.Second)
	if attempts != 2 || !markerAtNotice {
		t.Fatalf("attempts = %d, marker present at each = %v; want a refused notice tried again before the marker goes", attempts, markerAtNotice)
	}
	if marker, _ := executor.readMarker(); marker != nil {
		t.Fatalf("the marker stayed: %+v", marker)
	}
}

// The first release's watch must not take the marker of a switch that followed it.
func TestAWatchLeavesTheMarkerOfALaterSwitch(t *testing.T) {
	executor, _, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}
	notices := &recordingNotices{}
	consumer := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.2.0"), EmitNotice: notices.emit}
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := executor.Switch(mustVersion(t, "3.3.0")); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer health.Close()
	consumer.WatchPendingSwitch(t.Context(), health.Client(), health.URL, 5*time.Second)
	if marker, _ := executor.readMarker(); marker == nil || marker.Target.Exact() != "3.3.0" {
		t.Fatalf("the marker = %+v, want the later switch's", marker)
	}
	if lines := notices.lines(); len(lines) != 0 {
		t.Fatalf("notices = %q, want none: the later switch's release reports", lines)
	}
}

func TestADownloadThatStopsSendingFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{"))
		w.(http.Flusher).Flush() //nolint:forcetypeassert // the test server's writer flushes
		<-request.Context().Done()
	}))
	defer server.Close()
	executor := &Executor{DistributionBaseURL: server.URL, InstallRoot: t.TempDir(), CacheDirectory: t.TempDir(),
		Target: RuntimeTarget(), stallLimit: 20 * time.Millisecond, retryDelay: time.Millisecond}
	stalled, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := executor.FetchManifest(stalled, Pin{Version: mustVersion(t, "3.2.0"), ManifestSHA256: digestOf([]byte("x"))})
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Retryable || !strings.Contains(failure.Message, "sent no data") {
		t.Fatalf("FetchManifest() error = %v, want a retryable failure that says the download stopped", err)
	}
}

// installedSwitch is a node that switched from 3.1.0 to 3.2.0.
func installedSwitch(t *testing.T) (*Executor, string) {
	t.Helper()
	executor, installRoot, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	installedRelease(t, installRoot, "3.1.0")
	if err := os.MkdirAll(filepath.Join(installRoot, "3.2.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := executor.Switch(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}
	return executor, installRoot
}

func TestAReleaseThatKeepsCrashingIsRolledBack(t *testing.T) {
	executor, installRoot := installedSwitch(t)
	for start := 1; start < MaximumUnprovenStarts; start++ {
		if from, _, err := RollBackCrashingRelease(installRoot); err != nil || !from.IsZero() {
			t.Fatalf("start %d: %+v, %v; want the release to get its chance", start, from, err)
		}
	}
	from, to, err := RollBackCrashingRelease(installRoot)
	if err != nil || from.Exact() != "3.2.0" || to.Exact() != "3.1.0" {
		t.Fatalf("the last start = %+v to %+v, %v; want a rollback from 3.2.0 to 3.1.0", from, to, err)
	}
	if current, _ := executor.CurrentVersion(); current.Exact() != "3.1.0" {
		t.Fatalf("current = %s, want 3.1.0", current.Exact())
	}
	if from, _ := executor.rolledBackFrom(); from.Exact() != "3.2.0" {
		t.Fatalf("rolled back from = %q, want 3.2.0, so the pin is not taken again", from.Exact())
	}

	// The release that takes over sends the notice the crashing one could not.
	notices := &recordingNotices{}
	survivor := &Consumer{Executor: executor, RunningVersion: mustVersion(t, "3.1.0"), EmitNotice: notices.emit}
	survivor.WatchPendingSwitch(t.Context(), http.DefaultClient, "http://127.0.0.1:1/healthz", time.Second)
	survivor.WatchPendingSwitch(t.Context(), http.DefaultClient, "http://127.0.0.1:1/healthz", time.Second)
	lines := notices.lines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "0/rolled-back: ") || !strings.Contains(lines[0], "3.2.0") {
		t.Fatalf("the survivor's notices = %q, want one rolled-back naming 3.2.0", lines)
	}
}

func TestStartsOfAProvenReleaseAreNotCounted(t *testing.T) {
	executor, installRoot := installedSwitch(t)
	if err := executor.clearMarker(); err != nil {
		t.Fatal(err)
	}
	for range 2 * MaximumUnprovenStarts {
		if from, _, err := RollBackCrashingRelease(installRoot); err != nil || !from.IsZero() {
			t.Fatalf("a proven release: %+v, %v; want nothing", from, err)
		}
	}
}

func TestTheReleaseARollbackCameFromIsKnownToTheNextStart(t *testing.T) {
	executor, installRoot := installedSwitch(t)
	if failed, err := FailedRelease(installRoot); err != nil || !failed.IsZero() {
		t.Fatalf("FailedRelease() before = %s, %v; want none", failed.Exact(), err)
	}
	if err := executor.rememberRolledBack(mustVersion(t, "3.2.0")); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.Rollback(); err != nil {
		t.Fatal(err)
	}
	if failed, err := FailedRelease(installRoot); err != nil || failed.Exact() != "3.2.0" {
		t.Fatalf("FailedRelease() = %q, %v; want 3.2.0: its database is restored", failed.Exact(), err)
	}
}
