//go:build !windows

package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

var recoveryNow = time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)

// interruptedUpdate leaves the machine as an update leaves it when its process
// ends in phase: the status file in that phase, its log, and, from the switch
// on, the new pair in place with the old one kept as the previous pair.
func interruptedUpdate(t *testing.T, phase string, switched bool) (*testMachine, Layout) {
	t.Helper()
	machine := newTestMachine(t)
	layout := Layout{Directory: testDirectory}
	if err := machine.SwitchRelease(layout, []byte("the running release"), ReleaseRecord{Release: "4.5.0"}); err != nil {
		t.Fatal(err)
	}
	next := []byte("the next release")
	status := UpdateStatus{UpdateRequestID: testRequestID, TargetRelease: "4.5.1", PreviousRelease: "4.5.0", Phase: phase}
	if switched {
		status.ComposeSHA256 = fmt.Sprintf("%x", sha256.Sum256(next))
		if err := machine.SwitchRelease(layout, next, ReleaseRecord{Release: "4.5.1"}); err != nil {
			t.Fatal(err)
		}
	} else if err := machine.WriteFile(layout.NextComposeFile(), next, 0o644); err != nil {
		t.Fatal(err)
	}
	content, _ := json.Marshal(status)
	if err := machine.WriteFile(layout.UpdateStatusFile(), content, 0o644); err != nil {
		t.Fatal(err)
	}
	log := "line 1\nline 2\n\nline 3\nline 4\nline 5\nline 6 ___probe___ the last line\n"
	if err := machine.WriteFile(filepath.Join(layout.UpdatesDirectory(), testRequestID+".log"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	return machine, layout
}

func TestAnUpdateThatStoppedAfterItsSwitchGoesBackToThePreviousPair(t *testing.T) {
	machine, layout := interruptedUpdate(t, PhaseVerifying, true)

	result, err := RecoverInterruptedUpdate(context.Background(), machine.Machine, layout, &engine.Fake{}, recoveryNow)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Closed || !result.WentBack {
		t.Fatalf("result %+v", result)
	}
	if machine.read(t, layout.ComposeFile()) != "the running release" || !strings.Contains(machine.read(t, layout.ReleaseFile()), `"4.5.0"`) {
		t.Fatal("the previous pair is not back")
	}
	status := readStatus(t, machine, layout)
	if status.Phase != PhaseFailed || status.Cause != CauseUnexpected {
		t.Fatalf("status %+v", status)
	}
	for _, want := range []string{"while it was checking the new release", "went back to 4.5.0", "state/updates/" + testRequestID + ".log", "Start the update again", "line 6 ___probe___ the last line", "line 2"} {
		if !strings.Contains(status.Message, want) {
			t.Errorf("the message lacks %q: %s", want, status.Message)
		}
	}
	if strings.Contains(status.Message, "line 1 ") || len(status.Message) >= 1000 {
		t.Errorf("the message names more than the last 5 lines, or is too long (%d): %s", len(status.Message), status.Message)
	}
}

// TestAPowerLossBetweenTheTwoRenamesIsTakenBack: the new compose file is in
// place, but the record still names the old release. The content decides, not
// the record: the new file goes back.
func TestAPowerLossBetweenTheTwoRenamesIsTakenBack(t *testing.T) {
	machine, layout := interruptedUpdate(t, PhaseSwitching, true)
	if err := machine.WriteFile(layout.ReleaseFile(), []byte(`{"release": "4.5.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := RecoverInterruptedUpdate(context.Background(), machine.Machine, layout, &engine.Fake{}, recoveryNow)

	if err != nil || !result.WentBack || machine.read(t, layout.ComposeFile()) != "the running release" {
		t.Fatalf("a half switch was left in place: %+v %v", result, err)
	}
}

func TestAnUpdateThatStoppedBeforeItsSwitchChangesNothingAndIsClosed(t *testing.T) {
	for _, phase := range []string{PhaseQueued, PhaseDownloading, PhaseMigrating} {
		t.Run(phase, func(t *testing.T) {
			machine, layout := interruptedUpdate(t, phase, false)

			result, err := RecoverInterruptedUpdate(context.Background(), machine.Machine, layout, &engine.Fake{}, recoveryNow)

			if err != nil || !result.Closed || result.WentBack {
				t.Fatalf("result %+v %v", result, err)
			}
			if machine.read(t, layout.ComposeFile()) != "the running release" || machine.Exists(layout.NextComposeFile()) {
				t.Fatal("the running release changed, or compose.next.yaml stayed")
			}
			status := readStatus(t, machine, layout)
			if status.Phase != PhaseFailed || !strings.Contains(status.Message, "the control plane still runs 4.5.0") {
				t.Fatalf("status %+v", status)
			}
		})
	}
}

func TestAnUpdateThatEndedOrStillRunsIsLeftAlone(t *testing.T) {
	ended, layout := interruptedUpdate(t, PhaseHealthy, true)
	if result, err := RecoverInterruptedUpdate(context.Background(), ended.Machine, layout, &engine.Fake{}, recoveryNow); err != nil || result.Closed {
		t.Fatalf("an update that ended was closed again: %+v %v", result, err)
	}

	running, layout := interruptedUpdate(t, PhaseQueued, false)
	alive, err := running.holdUpdateAlive(layout)
	if err != nil {
		t.Fatal(err)
	}
	defer alive.release()
	result, err := RecoverInterruptedUpdate(context.Background(), running.Machine, layout, &engine.Fake{}, recoveryNow)
	if err != nil || result.Closed || readStatus(t, running, layout).Phase != PhaseQueued {
		t.Fatalf("an update that waits for the lock was closed: %+v %v", result, err)
	}
}

func TestNoStatusFileIsNothingToRecover(t *testing.T) {
	machine := newTestMachine(t)
	if result, err := RecoverInterruptedUpdate(context.Background(), machine.Machine, Layout{Directory: testDirectory}, &engine.Fake{}, recoveryNow); err != nil || result.Closed {
		t.Fatalf("%+v %v", result, err)
	}
}

// TestTheUpdateNamesItsRequestBeforeItWaitsForTheLock: the control plane must
// see the update it asked for at once, as queued, also while another command
// holds the lock; and the update counts as running while it waits.
func TestTheUpdateNamesItsRequestBeforeItWaitsForTheLock(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	lock, err := machine.AcquireLock(context.Background(), updater.Layout, LockHolder{Command: "onprem-ai-ctl start", Place: "test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The update writes its queued status, then logs it: the log line is the
	// signal that the status is on the disk.
	queued := make(chan struct{})
	var once sync.Once
	updater.Log = writerFunc(func(line []byte) (int, error) {
		if strings.Contains(string(line), "[queued]") {
			once.Do(func() { close(queued) })
		}
		return len(line), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- updater.Update(ctx, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})
	}()
	<-queued
	status := readStatus(t, machine, updater.Layout)
	if status.Phase != PhaseQueued || status.UpdateRequestID != testRequestID {
		t.Fatalf("status %+v", status)
	}
	if runs, err := machine.AnUpdateRuns(updater.Layout); err != nil || !runs {
		t.Fatalf("a waiting update does not count as running: %v %v", runs, err)
	}
	cancel()
	lock.Release()
	<-done
}

// TestANewUpdateFirstTakesBackAnEarlierOneThatStoppedAfterItsSwitch: the
// control plane may start a new update once the earlier one's process is
// gone; the new one must not keep the half-switched release as its previous.
func TestANewUpdateFirstTakesBackAnEarlierOneThatStoppedAfterItsSwitch(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	layout := updater.Layout
	running := machine.read(t, layout.ComposeFile())
	half := []byte("an earlier update's release")
	if err := machine.SwitchRelease(layout, half, ReleaseRecord{Release: "4.5.9"}); err != nil {
		t.Fatal(err)
	}
	status, _ := json.Marshal(UpdateStatus{UpdateRequestID: "0193f2a1-0000-7000-8000-00000000abcd", TargetRelease: "4.5.9",
		PreviousRelease: "4.5.0", Phase: PhaseVerifying, ComposeSHA256: fmt.Sprintf("%x", sha256.Sum256(half))})
	if err := machine.WriteFile(layout.UpdateStatusFile(), status, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	if machine.read(t, layout.PreviousComposeFile()) != running {
		t.Fatal("the new update kept the earlier update's half switch as the previous release")
	}
	if status := readStatus(t, machine, layout); status.PreviousRelease != "4.5.0" {
		t.Fatalf("the new update names %q as the release it replaced, not 4.5.0", status.PreviousRelease)
	}
}

// withDatabaseDump makes the interrupted update one that took its dump before
// its migrations and recorded it in its status, as Updater.carryOut does.
func withDatabaseDump(t *testing.T, machine *testMachine, layout Layout) string {
	t.Helper()
	dump := layout.DatabaseDumpFile(testRequestID)
	if err := machine.Directory(layout.DatabaseDumpsDirectory(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(dump, []byte("___probe___ dump bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	status := readStatus(t, machine, layout)
	status.DatabaseDump = dump
	content, _ := json.Marshal(status)
	if err := machine.WriteFile(layout.UpdateStatusFile(), content, 0o644); err != nil {
		t.Fatal(err)
	}
	return dump
}

func TestAnUpdateThatStoppedAfterItsSwitchPutsTheDatabaseBackBeforeThePreviousReleaseStarts(t *testing.T) {
	machine, layout := interruptedUpdate(t, PhaseVerifying, true)
	dump := withDatabaseDump(t, machine, layout)
	fake := &engine.Fake{}
	// The compose file each engine call runs with: the database service starts
	// from the previous release's, never from the new one's.
	composeAt := map[string]string{}
	fake.Fail = func(operation string) error {
		content, _ := machine.ReadFile(layout.ComposeFile())
		composeAt[operation] = string(content)
		return nil
	}

	result, err := RecoverInterruptedUpdate(context.Background(), machine.Machine, layout, fake, recoveryNow)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Closed || !result.WentBack || !result.DatabasePutBack {
		t.Fatalf("result %+v", result)
	}
	callOrder(t, fake, "stop", "start postgres", restoreCall)
	if slices.Contains(fake.Calls, "start") {
		t.Fatalf("the recovery started the whole stack itself; its caller starts it after the restore: %q", fake.Calls)
	}
	if composeAt["stop"] != "the next release" || composeAt["start postgres"] != "the running release" {
		t.Fatalf("want the new release stopped with its own compose file and the database started from the previous one, got %q", composeAt)
	}
	status := readStatus(t, machine, layout)
	for _, want := range []string{"while it was checking the new release", "put back to how it was before the update", dump, "4.5.0 is started on it again", "Start the update again under Configuration → Updates"} {
		if !strings.Contains(status.Message, want) {
			t.Errorf("the message lacks %q: %s", want, status.Message)
		}
	}
	if status.Phase != PhaseFailed || status.Cause != CauseUnexpected || len(status.Message) > 1000 {
		t.Errorf("status %+v (%d characters)", status, len(status.Message))
	}
}

// TestAnUpdateThatStoppedWhileUpdatingTheDatabaseHasItPutBack: the update
// recorded its dump, then its migrations may have run; the running release
// would refuse the migrated database at its next start.
func TestAnUpdateThatStoppedWhileUpdatingTheDatabaseHasItPutBack(t *testing.T) {
	machine, layout := interruptedUpdate(t, PhaseMigrating, false)
	dump := withDatabaseDump(t, machine, layout)
	fake := &engine.Fake{}

	result, err := RecoverInterruptedUpdate(context.Background(), machine.Machine, layout, fake, recoveryNow)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Closed || result.WentBack || !result.DatabasePutBack {
		t.Fatalf("result %+v", result)
	}
	callOrder(t, fake, "stop", "start postgres", restoreCall)
	if machine.read(t, layout.ComposeFile()) != "the running release" || machine.Exists(layout.NextComposeFile()) {
		t.Fatal("the running release changed, or compose.next.yaml stayed")
	}
	status := readStatus(t, machine, layout)
	if strings.Contains(status.Message, "Nothing of") || strings.Contains(status.Message, "was installed") {
		t.Errorf("the message says nothing was installed although the database was put back: %s", status.Message)
	}
	for _, want := range []string{"while it was updating the database", "Its database update may have run", "put back to how it was before the update", dump, "Configuration → Updates"} {
		if !strings.Contains(status.Message, want) {
			t.Errorf("the message lacks %q: %s", want, status.Message)
		}
	}
	lower := strings.ToLower(status.Message)
	for _, word := range []string{"pg_restore", "postgres", "migration", "dump", "compose", "init "} {
		if strings.Contains(strings.ReplaceAll(lower, strings.ToLower(dump), ""), word) {
			t.Errorf("the operator message names %q: %s", word, status.Message)
		}
	}
	if len(status.Message) > 1000 {
		t.Errorf("%d characters: %s", len(status.Message), status.Message)
	}
}

// TestAStatusWithoutTheDumpRecordedUsesTheUpdatesOwnDump: an update whose
// status names no dump (an updater that did not record it) but that reached
// its switch ran its migrations; its request's dump is the one to restore.
func TestAStatusWithoutTheDumpRecordedUsesTheUpdatesOwnDump(t *testing.T) {
	machine, layout := interruptedUpdate(t, PhaseSwitching, true)
	dump := withDatabaseDump(t, machine, layout)
	status := readStatus(t, machine, layout)
	status.DatabaseDump = ""
	content, _ := json.Marshal(status)
	if err := machine.WriteFile(layout.UpdateStatusFile(), content, 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &engine.Fake{}

	result, err := RecoverInterruptedUpdate(context.Background(), machine.Machine, layout, fake, recoveryNow)

	if err != nil || !result.DatabasePutBack || !strings.Contains(result.Message, dump) {
		t.Fatalf("the update's own dump was not put back: %+v %v", result, err)
	}
	callOrder(t, fake, "stop", "start postgres", restoreCall)
}

func TestAnUpdateThatStoppedBeforeItsDumpRestoresNothing(t *testing.T) {
	for _, phase := range []string{PhaseQueued, PhaseDownloading} {
		t.Run(phase, func(t *testing.T) {
			machine, layout := interruptedUpdate(t, phase, false)
			fake := &engine.Fake{}

			result, err := RecoverInterruptedUpdate(context.Background(), machine.Machine, layout, fake, recoveryNow)

			if err != nil || !result.Closed || result.DatabasePutBack || len(fake.Calls) != 0 {
				t.Fatalf("result %+v %v, engine calls %q", result, err, fake.Calls)
			}
			if status := readStatus(t, machine, layout); !strings.Contains(status.Message, "Nothing of 4.5.1 was installed; the control plane still runs 4.5.0.") {
				t.Fatalf("status %+v", status)
			}
		})
	}
}

// TestADatabaseThatCannotBePutBackKeepsThePreviousReleaseStopped: a missing
// dump, or one the database refuses, never lets the previous release start on
// the migrated database: the control plane stays stopped until
// onprem-ai-ctl start, and the message names the save and the guide.
func TestADatabaseThatCannotBePutBackKeepsThePreviousReleaseStopped(t *testing.T) {
	for name, scenario := range map[string]struct {
		prepare func(t *testing.T, machine *testMachine, dump string, fake *engine.Fake)
		want    string
	}{
		"the dump is missing": {
			prepare: func(t *testing.T, machine *testMachine, dump string, _ *engine.Fake) {
				if err := os.Remove(machine.Path(dump)); err != nil {
					t.Fatal(err)
				}
			},
			want: "is missing; use the backup you made before the update",
		},
		"the restore fails": {
			prepare: func(_ *testing.T, _ *testMachine, _ string, fake *engine.Fake) {
				fake.Fail = func(operation string) error {
					if strings.HasPrefix(operation, restoreCall) {
						return errors.New("___probe___ restore refused")
					}
					return nil
				}
			},
			want: "___probe___ restore refused",
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newKeeperFixture(t)
			layout := fixture.keeper.Layout
			next := []byte("the next release")
			if err := fixture.machine.SwitchRelease(layout, next, ReleaseRecord{Release: "4.5.1"}); err != nil {
				t.Fatal(err)
			}
			dump := layout.DatabaseDumpFile(testRequestID)
			if err := fixture.machine.Directory(layout.DatabaseDumpsDirectory(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := fixture.machine.WriteFile(dump, []byte("___probe___"), 0o600); err != nil {
				t.Fatal(err)
			}
			status, _ := json.Marshal(UpdateStatus{UpdateRequestID: testRequestID, TargetRelease: "4.5.1", PreviousRelease: "4.5.0-rc.2",
				Phase: PhaseVerifying, ComposeSHA256: fmt.Sprintf("%x", sha256.Sum256(next)), DatabaseDump: dump})
			if err := fixture.machine.WriteFile(layout.UpdateStatusFile(), status, 0o644); err != nil {
				t.Fatal(err)
			}
			scenario.prepare(t, fixture.machine, dump, fixture.fake)

			if err := fixture.keeper.Start(context.Background()); err != nil {
				t.Fatal(err)
			}

			if slices.Contains(fixture.fake.Calls, "start") {
				t.Fatalf("the previous release was started on a database that was not put back: %q", fixture.fake.Calls)
			}
			stop, err := fixture.machine.ReadOperatorStop(layout)
			if err != nil || stop == nil {
				t.Fatalf("the control plane is not kept stopped: %v %v", stop, err)
			}
			closed := readStatus(t, fixture.machine, layout)
			if len(fixture.reports) != 1 || fixture.reports[0].Message != closed.Message || fixture.reports[0].Code != "database-not-put-back" {
				t.Fatalf("want one report with the status's message, got %+v", fixture.reports)
			}
			for _, want := range []string{scenario.want, dump, "Backing up and restoring", "sudo onprem-ai-ctl start", "4.5.0-rc.2 refuses a database the update changed"} {
				if !strings.Contains(closed.Message, want) {
					t.Errorf("the message lacks %q: %s", want, closed.Message)
				}
			}
			if closed.Phase != PhaseFailed || closed.Cause != CauseUnexpected || len(closed.Message) > 1000 {
				t.Errorf("status %+v (%d characters)", closed, len(closed.Message))
			}

			// A round leaves it stopped, and the update is closed: nothing runs again.
			fixture.fake.Reset()
			fixture.round(t)
			if slices.ContainsFunc(fixture.fake.Calls, func(call string) bool { return strings.HasPrefix(call, "start") }) {
				t.Fatalf("a round started the control plane: %q", fixture.fake.Calls)
			}
		})
	}
}

// TestANewUpdatePutsBackTheDatabaseOfAnEarlierOneFirst: the next update finds
// the earlier one stopped after its switch; it goes back, restores the
// earlier dump and starts the release before it, before its own work.
func TestANewUpdatePutsBackTheDatabaseOfAnEarlierOneFirst(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	layout := updater.Layout
	earlier := "0193f2a1-0000-7000-8000-00000000abcd"
	half := []byte("an earlier update's release")
	if err := machine.SwitchRelease(layout, half, ReleaseRecord{Release: "4.5.9"}); err != nil {
		t.Fatal(err)
	}
	dump := layout.DatabaseDumpFile(earlier)
	if err := machine.Directory(layout.DatabaseDumpsDirectory(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(dump, []byte("___probe___ the earlier save"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, _ := json.Marshal(UpdateStatus{UpdateRequestID: earlier, TargetRelease: "4.5.9", PreviousRelease: "4.5.0",
		Phase: PhaseVerifying, ComposeSHA256: fmt.Sprintf("%x", sha256.Sum256(half)), DatabaseDump: dump})
	if err := machine.WriteFile(layout.UpdateStatusFile(), status, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	// The earlier update's way back, then this update's own steps.
	callOrder(t, docker, "stop", "start postgres", restoreCall, "start", "pull", "exec postgres pg_dump", "run init")
	if !strings.Contains(machine.read(t, layout.PreviousComposeFile()), "4.5.0") {
		t.Fatal("the new update kept the earlier update's half switch as the previous release")
	}
}

// TestTheKeepersRoundStartsTheReleaseAfterPuttingTheDatabaseBack: a round
// that finds an interrupted update leaves only the database running after the
// restore, so it starts the whole release.
func TestTheKeepersRoundStartsTheReleaseAfterPuttingTheDatabaseBack(t *testing.T) {
	fixture := newKeeperFixture(t)
	layout := fixture.keeper.Layout
	dump := layout.DatabaseDumpFile(testRequestID)
	if err := fixture.machine.Directory(layout.DatabaseDumpsDirectory(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := fixture.machine.WriteFile(dump, []byte("___probe___"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, _ := json.Marshal(UpdateStatus{UpdateRequestID: testRequestID, TargetRelease: "4.5.1", PreviousRelease: "4.5.0-rc.2",
		Phase: PhaseMigrating, DatabaseDump: dump})
	if err := fixture.machine.WriteFile(layout.UpdateStatusFile(), status, 0o644); err != nil {
		t.Fatal(err)
	}

	state := fixture.round(t)

	callOrder(t, fixture.fake, "stop", "start postgres", restoreCall, "start", "list")
	if state.Activity != "kept" || len(fixture.reports) != 0 {
		t.Fatalf("state %+v, reports %+v", state, fixture.reports)
	}
}

// TestStartPutsBackTheDatabaseOfAnInterruptedUpdateFirst: onprem-ai-ctl start
// on a machine where no keeper ran (no systemd, or before its first round)
// closes the interrupted update the same way before it starts anything.
func TestStartPutsBackTheDatabaseOfAnInterruptedUpdateFirst(t *testing.T) {
	machine, layout := interruptedUpdate(t, PhaseVerifying, true)
	withDatabaseDump(t, machine, layout)
	fake := &engine.Fake{}
	operator := Operator{Layout: layout, Machine: machine.Machine, Stack: fake, Now: func() time.Time { return recoveryNow }}

	if err := operator.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	callOrder(t, fake, "stop", "start postgres", restoreCall, "start")
	if machine.read(t, layout.ComposeFile()) != "the running release" || readStatus(t, machine, layout).Phase != PhaseFailed {
		t.Fatal("start did not go back to the release before the update and close the update")
	}
}
