package updater

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// probeRootProgramsRequestID is the identifier every request in these tests carries:
// unmistakably no real update's.
const probeRootProgramsRequestID = "___probe___root-programs-request"

// rootProgramsMachine is one machine's root program directory, the root updater's
// watcher and program, and the request and answer files, under a temporary root, with
// a virtual clock: Sleep advances it, and then plays the machine's root updater by
// calling answer with the request it finds, if one is set. No real time passes.
type rootProgramsMachine struct {
	t       *testing.T
	update  RootProgramsUpdate
	now     time.Time
	sleeps  int
	answer  func(request map[string]string) *RootProgramsResult
	written []map[string]string
}

func newRootProgramsMachine(t *testing.T) *rootProgramsMachine {
	t.Helper()
	root := t.TempDir()
	machine := &rootProgramsMachine{t: t, now: time.Date(2026, time.October, 8, 9, 0, 0, 0, time.UTC)}
	machine.update = RootProgramsUpdate{
		ProgramDirectory: filepath.Join(root, "opt", "onprem-ai", "libexec"),
		PathUnitFile:     filepath.Join(root, "etc", "systemd", "system", "onprem-ai-root-programs.path"),
		RequestFile:      filepath.Join(root, "var", "lib", "onprem-ai", "inference-node", "root-programs", "request.json"),
		ResultFile:       filepath.Join(root, "run", "onprem-ai", "root-programs-result.json"),
		ServiceName:      "onprem-ai-root-programs",
		Now:              func() time.Time { return machine.now },
		Sleep:            machine.sleep,
		NewRequestID:     func() string { return probeRootProgramsRequestID },
	}
	for _, directory := range []string{
		machine.update.ProgramDirectory, filepath.Dir(machine.update.PathUnitFile),
		filepath.Dir(machine.update.RequestFile), filepath.Dir(machine.update.ResultFile),
	} {
		if err := os.MkdirAll(directory, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return machine
}

// sleep is the virtual clock: it advances the time it was asked to wait, then lets the
// machine's root updater answer the request on the file, as the path unit would.
func (m *rootProgramsMachine) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.sleeps++
	m.now = m.now.Add(d)
	if m.answer == nil {
		return nil
	}
	body, err := os.ReadFile(m.update.RequestFile)
	if err != nil {
		m.t.Fatalf("the root updater was started with no request at %s: %v", m.update.RequestFile, err)
	}
	var request map[string]string
	if err := json.Unmarshal(body, &request); err != nil {
		m.t.Fatalf("the request is not the JSON the root updater reads: %v\n%s", err, body)
	}
	m.written = append(m.written, request)
	if answer := m.answer(request); answer != nil {
		m.writeAnswer(*answer)
	}
	return nil
}

func (m *rootProgramsMachine) writeAnswer(answer RootProgramsResult) {
	m.t.Helper()
	body, err := json.Marshal(answer)
	if err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(m.update.ResultFile, body, 0o640); err != nil {
		m.t.Fatal(err)
	}
}

// installRootUpdater puts the watcher and the program that answers in place.
func (m *rootProgramsMachine) installRootUpdater() {
	m.t.Helper()
	m.writeFile(m.update.PathUnitFile, "[Path]\n")
	m.writeFile(filepath.Join(m.update.ProgramDirectory, "update-root-programs"), "#!/bin/sh\necho update-root-programs installed\n")
}

func (m *rootProgramsMachine) writeFile(path, body string) {
	m.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil { //nolint:gosec // a fixture program
		m.t.Fatal(err)
	}
}

// installedProxy and releasedProxy are the container-admission-control the machine runs and the
// one the release under test carries.
const (
	installedProxy = "#!/bin/sh\necho container-admission-control installed\n"
	releasedProxy  = "#!/bin/sh\necho container-admission-control released\n"
	releasedUpdate = "#!/bin/sh\necho update-root-programs installed\n"
)

// rootProgramsUpdateUnderTest is one inference node running 3.1.0, pinned to a 3.2.0
// whose build carries the given programs that run as root, on the given machine.
type rootProgramsUpdateUnderTest struct {
	consumer *Consumer
	executor *Executor
	notices  *recordingNotices
	reports  []string
	restarts int
	pin      Pin
}

func newRootProgramsUpdate(t *testing.T, machine *rootProgramsMachine, proxy string) *rootProgramsUpdateUnderTest {
	t.Helper()
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	nodeBody := tarWithFiles(t, map[string]string{
		"onprem-ai-node":              "#!/bin/sh\necho node\n",
		"container-admission-control": proxy,
		"update-root-programs":        releasedUpdate,
	})
	fake.manifest.Files[0].SHA256 = digestOf(nodeBody)
	fake.manifest.Files[0].Size = int64(len(nodeBody))
	fake.nodeOverride = nodeBody
	manifestBytes, err := json.Marshal(fake.manifest)
	if err != nil {
		t.Fatal(err)
	}
	fake.manifestBody = manifestBytes
	pin.ManifestSHA256 = digestOf(manifestBytes)
	executor, installRoot, _ := newTestExecutor(t, fake)
	if err := os.MkdirAll(filepath.Join(installRoot, "3.1.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(installRoot, "3.1.0"), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
	trial := &rootProgramsUpdateUnderTest{executor: executor, notices: &recordingNotices{}, pin: pin}
	trial.consumer = &Consumer{
		Executor:       executor,
		RunningVersion: mustVersion(t, "3.1.0"),
		EmitNotice:     trial.notices.emit,
		Restart:        func(string) { trial.restarts++ },
		ReportUpdateFailure: func(err error) string {
			trial.reports = append(trial.reports, err.Error())
			return "___probe___error-report-1"
		},
		RootPrograms: machine.update,
	}
	return trial
}

func (u *rootProgramsUpdateUnderTest) activeVersion(t *testing.T) string {
	t.Helper()
	current, err := u.executor.CurrentVersion()
	if err != nil {
		t.Fatal(err)
	}
	return current.Exact()
}

// lastNotice is the last line the operator read about this update.
func (u *rootProgramsUpdateUnderTest) lastNotice(t *testing.T) string {
	t.Helper()
	lines := u.notices.lines()
	if len(lines) == 0 {
		t.Fatal("the update emitted no notice")
	}
	return lines[len(lines)-1]
}

// requireStoppedWithNothingSwitched holds the rule every outcome but installed shares:
// the node keeps running its version and nothing restarts.
func (u *rootProgramsUpdateUnderTest) requireStoppedWithNothingSwitched(t *testing.T, switching bool) {
	t.Helper()
	if switching || u.restarts != 0 {
		t.Fatalf("the update must stop with nothing switched: switching=%v restarts=%d", switching, u.restarts)
	}
	if active := u.activeVersion(t); active != "3.1.0" {
		t.Fatalf("the active version = %q, want the running 3.1.0", active)
	}
}

// requireNoInternalNames holds operator text to the operator's words.
func requireNoInternalNames(t *testing.T, text string) {
	t.Helper()
	for _, internal := range []string{"root updater", "lifecycle manager", "management stream", "update-root-programs", "request.json", "request_id"} {
		if strings.Contains(text, internal) {
			t.Fatalf("operator text names %q, an internal name: %q", internal, text)
		}
	}
}

func TestAnUpdateThatChangesARootProgramAsksTheMachineAndSwitchesOnInstalled(t *testing.T) {
	machine := newRootProgramsMachine(t)
	machine.installRootUpdater()
	machine.writeFile(filepath.Join(machine.update.ProgramDirectory, "container-admission-control"), installedProxy)
	// An earlier run's answer is still on the machine: it names another request and is
	// waited past, never taken for this update's.
	machine.writeAnswer(RootProgramsResult{
		RequestID: "___probe___an-earlier-request", Release: mustVersion(t, "3.1.0"),
		Outcome: RootProgramsOutcomeFailed, Message: "an earlier run's answer", CompletedAt: machine.now,
	})
	answered := 0
	machine.answer = func(request map[string]string) *RootProgramsResult {
		// The root updater answers on the third read: the wait polls the clock
		// seam until the answer names its request.
		answered++
		if answered < 3 {
			return nil
		}
		return &RootProgramsResult{
			RequestID: request["request_id"], Release: mustVersion(t, request["release"]),
			Outcome: RootProgramsOutcomeInstalled, Message: "the programs that run as root are now the ones release 3.2.0 carries",
			CompletedAt: machine.now,
		}
	}
	trial := newRootProgramsUpdate(t, machine, releasedProxy)

	switching, err := trial.consumer.HandlePin(context.Background(), 42, trial.pin)
	if err != nil {
		t.Fatalf("HandlePin() error = %v", err)
	}
	if !switching || trial.restarts != 1 || trial.activeVersion(t) != "3.2.0" {
		t.Fatalf("an installed answer switches as today: switching=%v restarts=%d active=%s", switching, trial.restarts, trial.activeVersion(t))
	}
	request := machine.written[0]
	if len(request) != 2 || request["request_id"] != probeRootProgramsRequestID || request["release"] != "3.2.0" {
		t.Fatalf("the request = %v, want exactly a new request id and the pinned release", request)
	}
	if machine.sleeps != 3 {
		t.Fatalf("the wait slept %d times, want 3: it reads until the answer names its request", machine.sleeps)
	}
	lines := strings.Join(trial.notices.lines(), "\n")
	for _, want := range []string{
		"42/installing: Release 3.2.0 changes programs this inference node runs as root (container-admission-control)",
		"42/installing: The machine installed the programs this inference node runs as root from release 3.2.0",
		"42/switching: Switching to 3.2.0",
	} {
		if !strings.Contains(lines, want) {
			t.Fatalf("the notices lack %q:\n%s", want, lines)
		}
	}
	if strings.Index(lines, "The machine installed") > strings.Index(lines, "42/switching") {
		t.Fatalf("the switch must come after the machine's answer:\n%s", lines)
	}
}

func TestARequestTheMachineMissedIsWrittenOnceMore(t *testing.T) {
	// systemd does not see a file that changes while it reloads its units.
	machine := newRootProgramsMachine(t)
	machine.installRootUpdater()
	machine.writeFile(filepath.Join(machine.update.ProgramDirectory, "container-admission-control"), installedProxy)
	started := machine.now
	var missed os.FileInfo
	machine.answer = func(request map[string]string) *RootProgramsResult {
		written, err := os.Stat(machine.update.RequestFile)
		if err != nil {
			t.Fatal(err)
		}
		if missed == nil {
			missed = written
		}
		if os.SameFile(missed, written) {
			return nil
		}
		return &RootProgramsResult{
			RequestID: request["request_id"], Release: mustVersion(t, request["release"]),
			Outcome: RootProgramsOutcomeInstalled, Message: "installed", CompletedAt: machine.now,
		}
	}
	trial := newRootProgramsUpdate(t, machine, releasedProxy)

	switching, err := trial.consumer.HandlePin(context.Background(), 42, trial.pin)
	if err != nil || !switching || trial.activeVersion(t) != "3.2.0" {
		t.Fatalf("the update must go on when the second request is answered: switching=%v active=%s error=%v", switching, trial.activeVersion(t), err)
	}
	if waited := machine.now.Sub(started); waited > 15*time.Second {
		t.Fatalf("the second request came after %v, want about 10 seconds", waited)
	}
	if first, last := machine.written[0], machine.written[len(machine.written)-1]; !maps.Equal(first, last) {
		t.Fatalf("the second request %v is not the first one %v", last, first)
	}
}

func TestAnUpdateThatChangesNoRootProgramAsksNothing(t *testing.T) {
	machine := newRootProgramsMachine(t)
	machine.installRootUpdater()
	machine.writeFile(filepath.Join(machine.update.ProgramDirectory, "container-admission-control"), releasedProxy)
	trial := newRootProgramsUpdate(t, machine, releasedProxy)

	switching, err := trial.consumer.HandlePin(context.Background(), 42, trial.pin)
	if err != nil || !switching || trial.activeVersion(t) != "3.2.0" {
		t.Fatalf("unchanged root programs switch as today: switching=%v err=%v", switching, err)
	}
	if _, err := os.Stat(machine.update.RequestFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no request may be written when no root program changed (%v)", err)
	}
	if machine.sleeps != 0 {
		t.Fatalf("nothing is waited for when nothing was asked, slept %d times", machine.sleeps)
	}
}

func TestARefusedAnswerStopsTheUpdateWithTheMachinesReason(t *testing.T) {
	machine := newRootProgramsMachine(t)
	machine.installRootUpdater()
	machine.writeFile(filepath.Join(machine.update.ProgramDirectory, "container-admission-control"), installedProxy)
	reason := "release 3.2.0 is older than release 3.3.0, which the programs that run as root on this inference node were last installed from"
	machine.answer = func(request map[string]string) *RootProgramsResult {
		return &RootProgramsResult{RequestID: request["request_id"], Release: mustVersion(t, request["release"]),
			Outcome: RootProgramsOutcomeRefused, Message: reason, CompletedAt: machine.now}
	}
	trial := newRootProgramsUpdate(t, machine, releasedProxy)

	switching, err := trial.consumer.HandlePin(context.Background(), 42, trial.pin)
	if err != nil {
		t.Fatalf("a refusal is an expected stop told in a notice, not a defect to report: %v", err)
	}
	trial.requireStoppedWithNothingSwitched(t, switching)
	if len(trial.reports) != 0 {
		t.Fatalf("a refusal writes no error report, got %q", trial.reports)
	}
	last := trial.lastNotice(t)
	if !strings.HasPrefix(last, "42/failed: The software update did not complete, so this inference node keeps running 3.1.0: "+
		"the machine refused to install the programs this inference node runs as root (container-admission-control) from release 3.2.0, so nothing was switched: ") ||
		!strings.Contains(last, reason) {
		t.Fatalf("the failed notice must carry the machine's complete reason, got %q", last)
	}
	requireNoInternalNames(t, last)
}

func TestAFailedAnswerStopsTheUpdateAndWritesAnErrorReportTheNoticeNames(t *testing.T) {
	machine := newRootProgramsMachine(t)
	machine.installRootUpdater()
	machine.writeFile(filepath.Join(machine.update.ProgramDirectory, "container-admission-control"), installedProxy)
	reason := "could not put container-admission-control from release 3.2.0 in place at /opt/onprem-ai/libexec/container-admission-control: no space left on device"
	machine.answer = func(request map[string]string) *RootProgramsResult {
		return &RootProgramsResult{RequestID: request["request_id"], Release: mustVersion(t, request["release"]),
			Outcome: RootProgramsOutcomeFailed, Message: reason, CompletedAt: machine.now}
	}
	trial := newRootProgramsUpdate(t, machine, releasedProxy)

	switching, err := trial.consumer.HandlePin(context.Background(), 42, trial.pin)
	if err != nil {
		t.Fatalf("the failure is reported by the update itself, so nothing returns for a second report: %v", err)
	}
	trial.requireStoppedWithNothingSwitched(t, switching)
	if len(trial.reports) != 1 || !strings.Contains(trial.reports[0], reason) {
		t.Fatalf("a failed answer writes exactly one error report with the machine's reason, got %q", trial.reports)
	}
	last := trial.lastNotice(t)
	if !strings.Contains(last, "42/failed: ") || !strings.Contains(last, reason) ||
		!strings.Contains(last, "error report ___probe___error-report-1 has the detail; contact support with the error report id") {
		t.Fatalf("the failed notice must carry the reason and name the error report, got %q", last)
	}
	requireNoInternalNames(t, last)

	// Without the update's own report seam the failure returns, unexpected, to
	// the caller's report path rather than vanishing.
	unreported := newRootProgramsUpdate(t, machine, releasedProxy)
	unreported.consumer.ReportUpdateFailure = nil
	switching, err = unreported.consumer.HandlePin(context.Background(), 43, unreported.pin)
	var failure *Failure
	if !errors.As(err, &failure) || failure.Retryable || failure.Code != rootProgramsFailedCode || !strings.Contains(failure.Message, reason) {
		t.Fatalf("a failed answer is unexpected and returned with its reason, got %v", err)
	}
	unreported.requireStoppedWithNothingSwitched(t, switching)
}

func TestNoAnswerWithinTwoMinutesStopsTheUpdateAndNamesTheMachinesService(t *testing.T) {
	machine := newRootProgramsMachine(t)
	machine.installRootUpdater()
	machine.writeFile(filepath.Join(machine.update.ProgramDirectory, "container-admission-control"), installedProxy)
	// The root updater never answers: nothing is ever written to the answer file.
	machine.answer = func(map[string]string) *RootProgramsResult { return nil }
	started := machine.now
	trial := newRootProgramsUpdate(t, machine, releasedProxy)

	switching, err := trial.consumer.HandlePin(context.Background(), 42, trial.pin)
	if err != nil {
		t.Fatalf("no answer is an expected stop with a next step, not a defect: %v", err)
	}
	trial.requireStoppedWithNothingSwitched(t, switching)
	if waited := machine.now.Sub(started); waited != rootProgramsAnswerTimeout || rootProgramsAnswerTimeout != 2*time.Minute {
		t.Fatalf("the wait lasted %v of virtual time, want exactly the 2-minute bound", waited)
	}
	last := trial.lastNotice(t)
	for _, want := range []string{
		"got no answer within 2 minutes, so nothing was switched",
		"The machine's service onprem-ai-root-programs installs them",
		"run 'sudo journalctl -u onprem-ai-root-programs' on the machine",
	} {
		if !strings.Contains(last, want) {
			t.Fatalf("the failed notice lacks %q: %q", want, last)
		}
	}
	requireNoInternalNames(t, last)
}

func TestARequestWrittenAfterAWipeRecreatesItsOwnDirectory(t *testing.T) {
	// The wipe of `onprem-ai-node remove-data` takes the request directory away with the data
	// directory it sits in: the node creates it itself before writing a request,
	// the only way a fresh directory in the tree the service account owns becomes
	// that account's (docs/architecture/inference-node-file-layout.md, L2).
	machine := newRootProgramsMachine(t)
	machine.installRootUpdater()
	machine.writeFile(filepath.Join(machine.update.ProgramDirectory, "container-admission-control"), installedProxy)
	if err := os.RemoveAll(filepath.Dir(machine.update.RequestFile)); err != nil {
		t.Fatal(err)
	}
	machine.answer = func(request map[string]string) *RootProgramsResult {
		return &RootProgramsResult{RequestID: request["request_id"], Release: mustVersion(t, request["release"]),
			Outcome: RootProgramsOutcomeInstalled, Message: "the programs that run as root are now the ones release 3.2.0 carries",
			CompletedAt: machine.now}
	}
	trial := newRootProgramsUpdate(t, machine, releasedProxy)

	switching, err := trial.consumer.HandlePin(context.Background(), 42, trial.pin)
	if err != nil {
		t.Fatalf("a wiped request directory is no failure to the node that writes into it: %v", err)
	}
	if !switching || trial.activeVersion(t) != "3.2.0" {
		t.Fatalf("the answer to a request written into the recreated directory switches as today: switching=%v active=%s", switching, trial.activeVersion(t))
	}
	if info, statErr := os.Stat(filepath.Dir(machine.update.RequestFile)); statErr != nil || !info.IsDir() {
		t.Fatalf("the request directory after the request = (%v, %v), want the directory the node made again", info, statErr)
	}
}

func TestAMachineWithoutTheRootUpdaterNamesTheOneTimeStepOnTheMachine(t *testing.T) {
	for _, missing := range []string{"watcher", "program"} {
		t.Run(missing, func(t *testing.T) {
			machine := newRootProgramsMachine(t)
			machine.installRootUpdater()
			missingPath := machine.update.PathUnitFile
			if missing == "program" {
				missingPath = filepath.Join(machine.update.ProgramDirectory, "update-root-programs")
			}
			if err := os.Remove(missingPath); err != nil {
				t.Fatal(err)
			}
			machine.writeFile(filepath.Join(machine.update.ProgramDirectory, "container-admission-control"), installedProxy)
			trial := newRootProgramsUpdate(t, machine, releasedProxy)

			switching, err := trial.consumer.HandlePin(context.Background(), 42, trial.pin)
			if err != nil {
				t.Fatalf("a missing root updater is an expected stop with its one-time step: %v", err)
			}
			trial.requireStoppedWithNothingSwitched(t, switching)
			if _, err := os.Stat(machine.update.RequestFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("no request may be written where nothing can answer it (%v)", err)
			}
			last := trial.lastNotice(t)
			for _, want := range []string{
				"release 3.2.0 changes programs this inference node runs as root (container-admission-control",
				missingPath + " is missing",
				"Inference nodes installed before that service existed get it with a reinstall",
				"--if-installed reinstall",
			} {
				if !strings.Contains(last, want) {
					t.Fatalf("the failed notice lacks %q: %q", want, last)
				}
			}
		})
	}
}
