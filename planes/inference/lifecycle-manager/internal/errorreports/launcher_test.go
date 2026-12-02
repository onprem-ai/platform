// Stage 2's parent-side tests: a crashing child, a hanging child, a
// child that cannot be started, bounded captured output, the standard-output
// fallback, and the never-raise-into-the-seed guarantee. The children are
// re-execs of this test binary routed through TestMain's dispatch
// (launcher_child_test.go), so no build step is needed; the store and outbox
// are the writer tests' fakes.
package errorreports

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// launcherFixture is one seeded error report plus a launcher over it.
type launcherFixture struct {
	launcher         *Launcher
	store            *fakeSeedStore
	outbox           *recordingEventOutbox
	log              *recordingLog
	dataDirectory    string
	packageDirectory string
	errorReportID    string
}

type launcherOptions struct {
	command []string
	timeout time.Duration
	// unwireOutbox leaves the outbox seam unset.
	unwireOutbox bool
	// storeOverride replaces the store, for the store that cannot record.
	storeOverride launcherStore
}

func newLauncherFixture(t *testing.T, options launcherOptions) *launcherFixture {
	t.Helper()
	dataDirectory := t.TempDir()
	errorReportID := "7e8d9c01-2345-7f6a-8b9c-0d1e2f3a4b5c"
	packageDirectory := filepath.Join(dataDirectory, "error-reports", errorReportID)
	if err := os.MkdirAll(packageDirectory, 0o755); err != nil {
		t.Fatalf("creating the package directory: %v", err)
	}
	seedTrace := filepath.Join(packageDirectory, "stack_trace.txt")
	if err := os.WriteFile(seedTrace, []byte("boom\n"), 0o644); err != nil {
		t.Fatalf("writing the seed's stack trace: %v", err)
	}
	store := newFakeSeedStore()
	store.rows[errorReportID] = LocalRecord{
		Report: Report{
			ErrorReportID:   errorReportID,
			OccurredAt:      time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC),
			Domain:          DomainInferenceServices,
			Operation:       "reconcile inference service replica",
			Error:           ErrorDetail{Code: "container-exited", Message: "refused", Retryable: true},
			OccurrenceCount: 1,
			PackageState:    PackageStatePending,
			PackageFiles: []PackageFile{{
				Path: "stack_trace.txt", ByteSize: 5, Description: "seed file",
			}},
		},
		CoalescingKey: "launcher-fixture-key",
		PackagePath:   packageDirectory,
	}
	outbox := &recordingEventOutbox{}
	if options.unwireOutbox {
		outbox = nil
	}
	storeForLauncher := launcherStore(store)
	if options.storeOverride != nil {
		storeForLauncher = options.storeOverride
	}
	log := &recordingLog{}
	return &launcherFixture{
		launcher: NewLauncher(LauncherDependencies{
			DataDirectory: dataDirectory,
			DatabasePath:  filepath.Join(dataDirectory, "inference-node.sqlite3"),
			Store:         storeForLauncher,
			Outbox:        outbox,
			Command:       options.command,
			Timeout:       options.timeout,
			Log:           slog.New(log),
		}),
		store:            store,
		outbox:           outbox,
		log:              log,
		dataDirectory:    dataDirectory,
		packageDirectory: packageDirectory,
		errorReportID:    errorReportID,
	}
}

// testBinary is this test binary itself, the child the launcher re-execs.
func testBinary() string { return os.Args[0] }

func (f *launcherFixture) launch(t *testing.T) {
	t.Helper()
	if err := f.launcher.Launch(context.Background(), f.errorReportID); err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
}

func (f *launcherFixture) row() LocalRecord { return f.store.row(f.errorReportID) }

func TestACollectorThatCrashesLeavesAPartialRowWithItsStderr(t *testing.T) {
	fixture := newLauncherFixture(t, launcherOptions{
		command: []string{testBinary(), "--child-write-stderr", "KABOOM", "3"},
	})
	fixture.launch(t)

	row := fixture.row()
	if row.PackageState() != PackageStatePartial {
		t.Fatalf("the row's package state = %q, want PARTIAL", row.PackageState())
	}
	if !strings.Contains(row.PackageStateReason(), "exit status 3") {
		t.Fatalf("the reason does not name the exit status: %q", row.PackageStateReason())
	}
	if !strings.Contains(row.PackageStateReason(), "KABOOM") {
		t.Fatalf("the reason does not carry the child's stderr: %q", row.PackageStateReason())
	}
	if _, err := os.Stat(filepath.Join(fixture.packageDirectory, "stack_trace.txt")); err != nil {
		t.Fatalf("the seed's stack trace did not survive: %v", err)
	}
	// Send 3 of up to 4 on the failing path: PARTIAL and the reason, never a
	// row left on PENDING with nothing to explain it.
	reports := fixture.outbox.errorReports()
	if len(reports) != 1 {
		t.Fatalf("the outbox holds %d error reports, want the PARTIAL resend", len(reports))
	}
	if state := reports[0].GetPackageState(); state != platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PARTIAL {
		t.Fatalf("the resend's package state = %v, want PARTIAL", state)
	}
	if !strings.Contains(reports[0].GetPackageStateReason(), "KABOOM") {
		t.Fatalf("the resend's reason = %q", reports[0].GetPackageStateReason())
	}
}

func TestACollectorThatHangsIsKilledAndTheRowSaysSo(t *testing.T) {
	fixture := newLauncherFixture(t, launcherOptions{
		command: []string{testBinary(), "--child-sleep", "120"},
		timeout: 500 * time.Millisecond,
	})
	fixture.launch(t)

	row := fixture.row()
	if row.PackageState() != PackageStatePartial {
		t.Fatalf("the row's package state = %q, want PARTIAL", row.PackageState())
	}
	if !strings.Contains(row.PackageStateReason(), "0.5 seconds") {
		t.Fatalf("the reason does not name the budget: %q", row.PackageStateReason())
	}
	if !strings.Contains(strings.ToLower(row.PackageStateReason()), "killed") {
		t.Fatalf("the reason does not say the child was killed: %q", row.PackageStateReason())
	}
}

func TestCapturedStderrIsBounded(t *testing.T) {
	fixture := newLauncherFixture(t, launcherOptions{
		command: []string{testBinary(), "--child-flood-stderr", "500000", "1"},
	})
	fixture.launch(t)

	if reason := fixture.row().PackageStateReason(); len(reason) > capturedStderrLimitBytes+512 {
		t.Fatalf("the reason is %d bytes, want at most the captured tail plus its sentence",
			len(reason))
	}
}

func TestACollectorThatCannotBeStartedLeavesAPartialRow(t *testing.T) {
	fixture := newLauncherFixture(t, launcherOptions{
		command: []string{filepath.Join(t.TempDir(), "no-such-collector-binary")},
	})
	fixture.launch(t)

	row := fixture.row()
	if row.PackageState() != PackageStatePartial {
		t.Fatalf("the row's package state = %q, want PARTIAL", row.PackageState())
	}
	if !strings.Contains(row.PackageStateReason(), "no-such-collector-binary") {
		t.Fatalf("the reason does not name the command: %q", row.PackageStateReason())
	}
}

func TestACollectorThatCannotBeStartedRedactsTheReason(t *testing.T) {
	fixture := newLauncherFixture(t, launcherOptions{
		command: []string{
			filepath.Join(t.TempDir(), "no-such-collector-binary"),
			"--endpoint=https://example.test/collect?token=sk-live-SECRET",
		},
	})
	fixture.launch(t)

	row := fixture.row()
	if row.PackageState() != PackageStatePartial {
		t.Fatalf("the row's package state = %q, want PARTIAL", row.PackageState())
	}
	if !strings.Contains(row.PackageStateReason(), "no-such-collector-binary") {
		t.Fatalf("the reason does not name the command: %q", row.PackageStateReason())
	}
	if strings.Contains(row.PackageStateReason(), "sk-live-SECRET") {
		t.Fatalf("the reason carries the secret: %q", row.PackageStateReason())
	}
}

func TestThePartialReasonFallsBackToTheChildsStandardOutput(t *testing.T) {
	fixture := newLauncherFixture(t, launcherOptions{
		command: []string{testBinary(), "--child-write-stdout", "ONLY ON STDOUT", "4"},
	})
	fixture.launch(t)

	row := fixture.row()
	if row.PackageState() != PackageStatePartial {
		t.Fatalf("the row's package state = %q, want PARTIAL", row.PackageState())
	}
	reason := row.PackageStateReason()
	if !strings.Contains(reason, "exit status 4") ||
		!strings.Contains(reason, "ONLY ON STDOUT") ||
		!strings.Contains(reason, "standard output") {
		t.Fatalf("the reason does not fall back to standard output: %q", reason)
	}
}

// storeThatCannotRecordPartial is a store whose package update fails,
// delegating everything else to the real fake.
type storeThatCannotRecordPartial struct{ *fakeSeedStore }

func (s storeThatCannotRecordPartial) UpdateErrorReportPackage(
	context.Context, string, PackageState, string, int64, []PackageFile,
) (*LocalRecord, error) {
	return nil, errors.New("database is locked by another writer")
}

func TestAStoreThatCannotRecordPartialNeverRaisesIntoTheSeed(t *testing.T) {
	base := newLauncherFixture(t, launcherOptions{
		command: []string{testBinary(), "--child-write-stderr", "quiet", "3"},
	})
	fixture := &launcherFixture{
		launcher: NewLauncher(LauncherDependencies{
			DataDirectory: base.dataDirectory,
			DatabasePath:  filepath.Join(base.dataDirectory, "inference-node.sqlite3"),
			Store:         storeThatCannotRecordPartial{base.store},
			Outbox:        base.outbox,
			Command:       []string{testBinary(), "--child-write-stderr", "quiet", "3"},
			Log:           slog.New(base.log),
		}),
		store:            base.store,
		outbox:           base.outbox,
		log:              base.log,
		dataDirectory:    base.dataDirectory,
		packageDirectory: base.packageDirectory,
		errorReportID:    base.errorReportID,
	}
	// The whole point: this must not panic and must not return an error.
	fixture.launch(t)

	logged := fixture.log.text()
	if !strings.Contains(logged, "database is locked by another writer") {
		t.Fatalf("the recording failure was not logged in full: %q", logged)
	}
	if !strings.Contains(logged, "exit status 3") {
		t.Fatalf("the child's own exit status was not logged: %q", logged)
	}
	if row := fixture.row(); row.PackageState() != PackageStatePending {
		t.Fatalf("a row that could not be marked PARTIAL was changed to %q", row.PackageState())
	}
}

// heldChild is one --child-hold collector the test admits and releases
// itself: the child creates entered once it runs and exits 0 once release
// exists, so the test, not the clock, decides how long it occupies a slot.
type heldChild struct {
	id       string
	entered  string
	release  string
	done     chan error
	joinOnce sync.Once
	result   error
}

func (c *heldChild) hasEntered() bool {
	_, err := os.Stat(c.entered)
	return err == nil
}

// join returns the launch's result, receiving it once however many callers
// ask; the cleanup and the test body both join every child.
func (c *heldChild) join() error {
	c.joinOnce.Do(func() { c.result = <-c.done })
	return c.result
}

// returned reports whether the launch has ended, without consuming it.
func (c *heldChild) returned() bool {
	select {
	case result := <-c.done:
		c.joinOnce.Do(func() { c.result = result })
		return true
	default:
		return false
	}
}

func TestTheLauncherBoundsConcurrencyAtTwoChildren(t *testing.T) {
	// The bound is occupancy, not duration: with two slots, two held children
	// enter and the third does not, until one of the first two is released.
	// Each launcher below has its own command (the held child's own files)
	// and they share one slot channel, the launcher's actual bound.
	holdDirectory := t.TempDir()
	fixture := newLauncherFixture(t, launcherOptions{})
	ids := []string{
		fixture.errorReportID,
		"8f9e0d12-3456-7a8b-9c0d-1e2f3a4b5c6d",
		"9a0f1e23-4567-7b8c-9d0e-2f3a4b5c6d7e",
	}
	for _, id := range ids[1:] {
		row := fixture.row()
		row.Report.ErrorReportID = id
		fixture.store.rows[id] = row
	}
	sharedSlots := fixture.launcher.slots
	children := make([]*heldChild, 0, len(ids))
	for _, id := range ids {
		child := &heldChild{
			id:      id,
			entered: filepath.Join(holdDirectory, id+".entered"),
			release: filepath.Join(holdDirectory, id+".release"),
			done:    make(chan error, 1),
		}
		children = append(children, child)
		launcher := NewLauncher(LauncherDependencies{
			DataDirectory: fixture.dataDirectory,
			DatabasePath:  filepath.Join(fixture.dataDirectory, "inference-node.sqlite3"),
			Store:         fixture.store,
			Outbox:        fixture.outbox,
			Command:       []string{testBinary(), "--child-hold", child.entered, child.release},
			Timeout:       30 * time.Second,
			Log:           slog.New(fixture.log),
		})
		launcher.slots = sharedSlots
		go func() { child.done <- launcher.Launch(context.Background(), child.id) }()
	}
	t.Cleanup(func() {
		// A failed assertion must not leave three children waiting on files
		// nobody will write: release them all and join every launch.
		for _, child := range children {
			_ = os.WriteFile(child.release, nil, 0o644)
		}
		for _, child := range children {
			_ = child.join()
		}
	})
	enteredChildren := func() (entered, waiting []*heldChild) {
		for _, child := range children {
			if child.hasEntered() {
				entered = append(entered, child)
			} else {
				waiting = append(waiting, child)
			}
		}
		return entered, waiting
	}

	// Two children enter; which two the scheduler admits is not the contract.
	testwait.Eventually(t, func() bool {
		entered, _ := enteredChildren()
		return len(entered) >= collectorConcurrency
	}, "two held children to enter their slots")
	entered, waiting := enteredChildren()
	if len(entered) != collectorConcurrency || len(waiting) != 1 {
		t.Fatalf("%d children entered, want exactly the %d slots occupied", len(entered), collectorConcurrency)
	}
	if held := len(sharedSlots); held != collectorConcurrency {
		t.Fatalf("held slots = %d, want %d", held, collectorConcurrency)
	}
	third := waiting[0]
	// The third launch is parked on the slot: it has neither started its
	// child nor returned. Nothing so far released a slot, so this is a direct
	// observation, not a quiet window.
	if third.returned() {
		t.Fatalf("Launch(%s) returned (%v) while both slots were held", third.id, third.join())
	}
	if third.hasEntered() {
		t.Fatalf("the third child %s entered while both slots were held", third.id)
	}

	// Release one held child: its launch completes, its slot returns, and
	// only then can the third enter.
	released := entered[0]
	if err := os.WriteFile(released.release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := released.join(); err != nil {
		t.Fatalf("Launch(%s) error = %v", released.id, err)
	}
	testwait.Eventually(t, third.hasEntered, "the third child to enter the released slot")

	// Join every launch.
	for _, child := range children {
		if child == released {
			continue
		}
		if err := os.WriteFile(child.release, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := child.join(); err != nil {
			t.Fatalf("Launch(%s) error = %v", child.id, err)
		}
	}
	if held := len(sharedSlots); held != 0 {
		t.Fatalf("held slots after every launch = %d, want 0", held)
	}
	for _, id := range ids {
		if row := fixture.store.row(id); row.PackageState() != PackageStatePending {
			t.Fatalf("the row of %s became %q; a child that exited cleanly writes nothing",
				id, row.PackageState())
		}
	}
}

func TestLaunchReturnsTheContextCancellationWithoutStartingAChild(t *testing.T) {
	fixture := newLauncherFixture(t, launcherOptions{
		command: []string{testBinary(), "--child-sleep", "120"},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := fixture.launcher.Launch(ctx, fixture.errorReportID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Launch() error = %v, want the cancellation", err)
	}
	if row := fixture.row(); row.PackageState() != PackageStatePending {
		t.Fatalf("a cancelled launch marked the row %q", row.PackageState())
	}
}

func TestTheEntryPointRejectsABadArgument(t *testing.T) {
	previous := childStderr
	captured := &bytes.Buffer{}
	childStderr = captured
	t.Cleanup(func() { childStderr = previous })

	if code := RunCollectorChild([]string{"not-a-uuid"}, CollectorChildDependencies{}); code != 2 {
		t.Fatalf("RunCollectorChild(not-a-uuid) = %d, want usage exit 2", code)
	}
	if !strings.Contains(captured.String(), "not-a-uuid") {
		t.Fatalf("the usage error does not name the argument: %q", captured.String())
	}
	captured.Reset()
	if code := RunCollectorChild([]string{}, CollectorChildDependencies{}); code != 2 {
		t.Fatalf("RunCollectorChild with no arguments = %d, want usage exit 2", code)
	}
	if !strings.Contains(captured.String(), "exactly one error report id") {
		t.Fatalf("the usage error does not say what it wanted: %q", captured.String())
	}
}

func TestTheChildBoundsTheAddressSpaceTheParentDocuments(t *testing.T) {
	// The child's bound is applied through the runtime's own setter, so the
	// round trip through it is the honest assertion: set a known limit, apply
	// the child's bound, restore, and read back what the child applied. This
	// keeps the two limits in step: what is pinned is that the bound the
	// child applies is the one this package documents.
	previous := debug.SetMemoryLimit(1 << 30)
	boundChildAddressSpace()
	applied := debug.SetMemoryLimit(previous)
	if applied != collectorAddressSpaceLimitBytes {
		t.Fatalf("the child's bound = %d, want the documented %d",
			applied, collectorAddressSpaceLimitBytes)
	}
}

// TestKillAndWaitTellsAChildThatExitedOnItsOwnFromOneItKilled pins the
// distinction the timeout branches rest on: a child that exited in the
// window between the timer and the kill completed on its own -- its
// AVAILABLE row and complete file list were already written and sent, and
// relabeling it "was killed" once overwrote a completed collection with a
// false PARTIAL reason. Both arms run real children and are joined, never
// timed.
func TestKillAndWaitTellsAChildThatExitedOnItsOwnFromOneItKilled(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// A child that already exited and was waited: the kill reports
	// ErrProcessDone and the child's own wait result (success) rides
	// through unchanged.
	exited := exec.CommandContext(context.Background(), "sh", "-c", "exit 0") //nolint:gosec // a fixed test child, never operator input
	if err := exited.Start(); err != nil {
		t.Skipf("could not start a shell child: %v", err)
	}
	exitedDone := make(chan error, 1)
	exitedDone <- exited.Wait()
	exitedByItself, waitErr := killAndWait(logger, exited, exitedDone, "the exited child")
	if !exitedByItself {
		t.Fatal("a child that exited before the kill reports exitedByItself=false, want true")
	}
	if waitErr != nil {
		t.Fatalf("the exited child's wait result = %v, want its own nil (it exited 0)", waitErr)
	}

	// A child still running: the kill ends it, and the wait result is the
	// killed exit status, not a completed collection.
	running := exec.CommandContext(context.Background(), "sh", "-c", "sleep 30") //nolint:gosec // a fixed test child, never operator input; killAndWait ends it
	if err := running.Start(); err != nil {
		t.Skipf("could not start a shell child: %v", err)
	}
	runningDone := make(chan error, 1)
	go func() { runningDone <- running.Wait() }()
	exitedByItself, waitErr = killAndWait(logger, running, runningDone, "the running child")
	if exitedByItself {
		t.Fatal("a child the kill ended reports exitedByItself=true, want false")
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		t.Fatalf("the killed child's wait result = %v, want its killed exit status", waitErr)
	}
}
