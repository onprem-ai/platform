//go:build !windows

package controlplane

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

const keeperCompose = `name: onprem-ai-control-plane
services:
  postgres:
    image: "postgres"
    restart: on-failure
  init:
    image: "backend"
    restart: "no"
  backend:
    image: "backend"
    depends_on:
      postgres:
        condition: service_healthy
      init:
        condition: service_completed_successfully
    restart: on-failure
    labels:
      ai.onprem.keep-running: restart-when-unhealthy
volumes:
  postgres-data:
`

type keeperFixture struct {
	keeper  *Keeper
	fake    *engine.Fake
	machine *testMachine
	now     time.Time
	reports []KeeperFailure
	lines   []string
}

func newKeeperFixture(t *testing.T) *keeperFixture {
	t.Helper()
	machine := newTestMachine(t)
	layout := Layout{Directory: testDirectory}
	if err := machine.WriteFile(layout.ComposeFile(), []byte(keeperCompose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(layout.ReleaseFile(), []byte(`{"release": "4.5.0-rc.2"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture := &keeperFixture{fake: &engine.Fake{}, machine: machine, now: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	fixture.fake.Services = []engine.ServiceState{
		{Service: "postgres", State: "running", Health: "healthy"},
		{Service: "init", State: "exited", ExitCode: 0, Labels: map[string]string{}},
		{Service: "backend", State: "running", Health: "healthy", Labels: map[string]string{KeepRunningLabel: RestartWhenUnhealthy}},
	}
	fixture.keeper = &Keeper{
		Layout: layout, Machine: machine.Machine, Stack: fixture.fake,
		Now:    func() time.Time { return fixture.now },
		Logger: func(format string, arguments ...any) { fixture.lines = append(fixture.lines, format) },
		Report: func(failure KeeperFailure) string {
			fixture.reports = append(fixture.reports, failure)
			return "___probe___-report"
		},
	}
	return fixture
}

func (f *keeperFixture) round(t *testing.T) KeeperState {
	t.Helper()
	state, err := f.keeper.Round(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func (f *keeperFixture) set(service string, change func(*engine.ServiceState)) {
	for index := range f.fake.Services {
		if f.fake.Services[index].Service == service {
			change(&f.fake.Services[index])
		}
	}
}

func TestAHealthyStackIsLeftAlone(t *testing.T) {
	fixture := newKeeperFixture(t)
	state := fixture.round(t)
	if slices.ContainsFunc(fixture.fake.Calls, func(call string) bool { return call != "list" }) {
		t.Fatalf("a healthy stack was changed: %v", fixture.fake.Calls)
	}
	if state.Activity != "kept" || state.Release != "4.5.0-rc.2" || len(state.Recent) != 0 {
		t.Fatalf("state %+v", state)
	}
}

func TestAServiceRemovedByHandIsStartedAloneWithoutPulling(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.fake.Services = slices.DeleteFunc(fixture.fake.Services, func(s engine.ServiceState) bool { return s.Service == "backend" })
	state := fixture.round(t)
	if !slices.Contains(fixture.fake.Calls, "start-service backend") || fixture.fake.Ran("pull") {
		t.Fatalf("calls %v", fixture.fake.Calls)
	}
	if len(state.Recent) != 1 || state.Recent[0].Action != "started" || !strings.Contains(state.Recent[0].Reason, "removed") {
		t.Fatalf("recent %+v", state.Recent)
	}
}

func TestAStoppedServiceIsStartedAgain(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("postgres", func(s *engine.ServiceState) {
		s.State, s.Health, s.ExitCode, s.Status = "exited", "", 137, "Exited (137)"
	})
	fixture.round(t)
	if !slices.Contains(fixture.fake.Calls, "start-service postgres") {
		t.Fatalf("calls %v", fixture.fake.Calls)
	}
}

func TestAStatefulServiceThatStaysUnhealthyIsReportedOnceAndNeverRestarted(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("postgres", func(s *engine.ServiceState) { s.Health = "unhealthy" })
	fixture.round(t)
	fixture.now = fixture.now.Add(UnhealthyGrace + time.Second)
	fixture.round(t)
	fixture.now = fixture.now.Add(time.Minute)
	fixture.round(t)
	if fixture.fake.Ran("restart postgres") || fixture.fake.Ran("start-service postgres") {
		t.Fatalf("a stateful service was restarted for its health: %v", fixture.fake.Calls)
	}
	if len(fixture.reports) != 1 || fixture.reports[0].Code != "control-plane-service-unhealthy" ||
		!strings.Contains(fixture.reports[0].Message, "it is not restarted automatically") {
		t.Fatalf("reports %+v", fixture.reports)
	}
}

func TestAStatelessServiceIsRestartedOnlyAfterItStayedUnhealthy(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.Health = "unhealthy" })
	fixture.round(t)
	if fixture.fake.Ran("restart backend") {
		t.Fatal("restarted at once, before its grace")
	}
	fixture.now = fixture.now.Add(UnhealthyGrace + time.Second)
	fixture.round(t)
	if !fixture.fake.Ran("restart backend") {
		t.Fatalf("not restarted after its grace: %v", fixture.fake.Calls)
	}
}

// TestAServiceThatKeepsFailingIsReportedAtOnceAndThenWaits: the first failed
// repair writes the report (the support email has something to send at once);
// after three starts in 15 minutes the service is tried once after 15 minutes,
// then once every hour, never in between; once healthy, its count starts over.
func TestAServiceThatKeepsFailingIsReportedAtOnceAndThenWaits(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "exited", "", 1 })
	fixture.fake.Fail = func(operation string) error {
		if operation == "start-service backend" {
			return errors.New("___probe___ exits at once")
		}
		return nil
	}
	starts := func() int {
		count := 0
		for _, call := range fixture.fake.Calls {
			if call == "start-service backend" {
				count++
			}
		}
		return count
	}
	fixture.round(t)
	if len(fixture.reports) != 1 || fixture.reports[0].Code != "control-plane-service-keeps-failing" ||
		!strings.Contains(fixture.reports[0].Message, "___probe___ exits at once") {
		t.Fatalf("the first failed repair must be reported: %+v", fixture.reports)
	}
	for range RepairStreakLimit - 1 {
		fixture.now = fixture.now.Add(KeeperRound)
		fixture.round(t)
	}
	if starts() != RepairStreakLimit || !strings.Contains(fixture.reports[len(fixture.reports)-1].Message, "The next automatic start is at") {
		t.Fatalf("starts %d, reports %+v", starts(), fixture.reports)
	}
	// The waits: nothing for 15 minutes, one try, nothing for an hour, one try.
	for _, wait := range []time.Duration{backoffSteps[0], backoffSteps[1], backoffSteps[1]} {
		before := starts()
		for elapsed := KeeperRound; elapsed < wait; elapsed += KeeperRound {
			fixture.now = fixture.now.Add(KeeperRound)
			fixture.round(t)
		}
		if starts() != before {
			t.Fatalf("tried %d times during a wait of %s", starts()-before, wait)
		}
		fixture.now = fixture.now.Add(KeeperRound)
		fixture.round(t)
		if starts() != before+1 {
			t.Fatalf("after a wait of %s, %d tries, want 1", wait, starts()-before)
		}
	}
	state, _ := fixture.machine.ReadKeeperState(fixture.keeper.Layout)
	if !slices.ContainsFunc(state.Recent, func(r Repair) bool { return r.ErrorReportID == "___probe___-report" }) {
		t.Fatalf("the report is not named in the recent repairs: %+v", state.Recent)
	}
	// Healthy again: the next failure starts a new streak with a quick try.
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "running", "healthy", 0 })
	fixture.now = fixture.now.Add(KeeperRound)
	fixture.round(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "exited", "", 1 })
	before := starts()
	fixture.now = fixture.now.Add(KeeperRound)
	fixture.round(t)
	if starts() != before+1 {
		t.Fatal("a service healthy again did not start its count over")
	}
}

// TestSeveralServicesDownAreStartedOnceInTheirOrder: after the engine
// restarted, the database and the services that need it are down. One start
// of the whole release brings them up in their order, and nothing is counted
// against the services that only waited for the database.
func TestSeveralServicesDownAreStartedOnceInTheirOrder(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("postgres", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "exited", "", 0 })
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "exited", "", 0 })
	state := fixture.round(t)
	if !slices.Contains(fixture.fake.Calls, "start") || fixture.fake.Ran("start-service") {
		t.Fatalf("calls %v, want one start of the whole release", fixture.fake.Calls)
	}
	if len(state.Recent) != 1 || state.Recent[0].Service != StackService || len(fixture.reports) != 0 {
		t.Fatalf("recent %+v reports %+v", state.Recent, fixture.reports)
	}
}

// TestAServiceWhoseDependencyIsDownIsStartedWithIt: one service down whose
// dependency is unhealthy is started with the whole release, never alone
// before the service it needs.
func TestAServiceWhoseDependencyIsUnhealthyIsNotRestartedForIt(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("postgres", func(s *engine.ServiceState) { s.Health = "unhealthy" })
	fixture.set("backend", func(s *engine.ServiceState) { s.Health = "unhealthy" })
	fixture.round(t)
	fixture.now = fixture.now.Add(UnhealthyGrace + time.Minute)
	fixture.round(t)
	if fixture.fake.Ran("restart backend") {
		t.Fatalf("the backend was restarted for its database's health: %v", fixture.fake.Calls)
	}
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health = "exited", "" })
	fixture.now = fixture.now.Add(KeeperRound)
	fixture.round(t)
	if fixture.fake.Ran("start-service backend") || !slices.Contains(fixture.fake.Calls, "start") {
		t.Fatalf("a service whose dependency is unhealthy must start with the whole release: %v", fixture.fake.Calls)
	}
}

// TestACrashLoopIsReportedOnce: the engine restarts a crashing process itself
// (restart: on-failure); the keeper does not fight it, but a service that does
// not get past it for 3 minutes is reported, once.
func TestACrashLoopIsReportedOnce(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health = "restarting", "" })
	fixture.round(t)
	if len(fixture.reports) != 0 {
		t.Fatal("reported at once, before its grace")
	}
	for range 10 {
		fixture.now = fixture.now.Add(KeeperRound)
		fixture.round(t)
	}
	if len(fixture.reports) != 1 || !strings.Contains(fixture.reports[0].Message, "the container engine starts it again and again") ||
		fixture.fake.Ran("backend") {
		t.Fatalf("reports %+v calls %v", fixture.reports, fixture.fake.Calls)
	}
}

// TestTheRecordIsKeptInMemoryWhenItCannotBeWritten: a full disk must not
// reset the count of repairs, or the waits would never begin.
func TestTheRecordIsKeptInMemoryWhenItCannotBeWritten(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "exited", "", 1 })
	fixture.fake.Fail = func(operation string) error {
		if operation == "start-service backend" {
			return errors.New("___probe___ exits at once")
		}
		return nil
	}
	record := fixture.machine.Path(fixture.keeper.Layout.KeeperFile())
	if err := os.MkdirAll(record, 0o755); err != nil { // a directory where the file goes: every write fails
		t.Fatal(err)
	}
	for range RepairStreakLimit + 4 {
		fixture.round(t)
		fixture.now = fixture.now.Add(KeeperRound)
	}
	starts := 0
	for _, call := range fixture.fake.Calls {
		if call == "start-service backend" {
			starts++
		}
	}
	if starts != RepairStreakLimit {
		t.Fatalf("%d starts, want the wait to begin after %d although the record cannot be written", starts, RepairStreakLimit)
	}
}

// TestAClockThatJumpedBackDoesNotFreezeARepair: a wait recorded by a clock
// that was a year ahead ends at most one hour after the keeper reads it.
func TestAClockThatJumpedBackDoesNotFreezeARepair(t *testing.T) {
	fixture := newKeeperFixture(t)
	far := fixture.now.Add(365 * 24 * time.Hour)
	state := KeeperState{Services: map[string]*ServiceTrack{"backend": {NextRepair: &far, BackoffStep: 2}}}
	if err := fixture.machine.writeKeeperState(fixture.keeper.Layout, state); err != nil {
		t.Fatal(err)
	}
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "exited", "", 1 })
	fixture.round(t)
	fixture.now = fixture.now.Add(time.Hour + KeeperRound)
	fixture.round(t)
	if !fixture.fake.Ran("start-service backend") {
		t.Fatal("a wait from a clock a year ahead froze the repair")
	}
}

func TestAOneTimeStepThatFailedIsReportedNotRunAgain(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("init", func(s *engine.ServiceState) { s.ExitCode = 1 })
	fixture.round(t)
	fixture.round(t)
	if fixture.fake.Ran("init") || len(fixture.reports) != 1 || fixture.reports[0].Code != "control-plane-step-failed" {
		t.Fatalf("calls %v reports %+v", fixture.fake.Calls, fixture.reports)
	}
}

func TestNothingIsStartedWhileAnOperatorStoppedTheControlPlane(t *testing.T) {
	fixture := newKeeperFixture(t)
	if err := fixture.machine.WriteOperatorStop(fixture.keeper.Layout, OperatorStop{StoppedAt: fixture.now, Command: "onprem-ai-ctl stop"}); err != nil {
		t.Fatal(err)
	}
	fixture.set("backend", func(s *engine.ServiceState) { s.State = "exited" })
	state := fixture.round(t)
	if len(fixture.fake.Calls) != 0 || state.Activity != "stopped by an operator" {
		t.Fatalf("calls %v state %+v", fixture.fake.Calls, state)
	}
	if err := fixture.keeper.Start(context.Background()); err != nil || len(fixture.fake.Calls) != 0 {
		t.Fatalf("the start at boot started a stopped plane: %v %v", fixture.fake.Calls, err)
	}
}

func TestARoundIsSkippedWhileAnotherCommandHoldsTheLock(t *testing.T) {
	fixture := newKeeperFixture(t)
	lock, err := fixture.machine.AcquireLock(context.Background(), fixture.keeper.Layout, LockHolder{Command: "onprem-ai-ctl update", Place: "test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	fixture.set("backend", func(s *engine.ServiceState) { s.State = "exited" })
	fixture.round(t)
	if len(fixture.fake.Calls) != 0 || fixture.machine.Exists(fixture.keeper.Layout.KeeperFile()) {
		t.Fatalf("a skipped round must change nothing and write nothing: calls %v", fixture.fake.Calls)
	}
}

func TestAnUpdateThatDiedAfterItsSwitchIsReturnedBeforeTheStart(t *testing.T) {
	fixture := newKeeperFixture(t)
	layout := fixture.keeper.Layout
	if err := fixture.machine.SwitchRelease(layout, []byte("the next release"), ReleaseRecord{Release: "4.5.1"}); err != nil {
		t.Fatal(err)
	}
	status, _ := json.Marshal(UpdateStatus{UpdateRequestID: testRequestID, TargetRelease: "4.5.1", PreviousRelease: "4.5.0-rc.2", Phase: PhaseVerifying,
		ComposeSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("the next release")))})
	if err := fixture.machine.WriteFile(layout.UpdateStatusFile(), status, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := fixture.keeper.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(fixture.machine.read(t, layout.ReleaseFile()), "4.5.0-rc.2") || fixture.machine.read(t, layout.ComposeFile()) != keeperCompose {
		t.Fatal("the half-switched update was started instead of the previous release")
	}
	var closed UpdateStatus
	_ = json.Unmarshal([]byte(fixture.machine.read(t, layout.UpdateStatusFile())), &closed)
	if closed.Phase != PhaseFailed || closed.Cause != CauseUnexpected || !strings.Contains(closed.Message, "went back to 4.5.0-rc.2") {
		t.Fatalf("the update was not closed with its reason: %+v", closed)
	}
	if !slices.Contains(fixture.fake.Calls, "start") {
		t.Fatalf("the previous release was not started: %v", fixture.fake.Calls)
	}
}

func TestTheReleasesServicesAndTheirDependenciesAreReadFromItsComposeFile(t *testing.T) {
	if got := longRunningServices(keeperCompose); !slices.Equal(got, []string{"postgres", "backend"}) {
		t.Fatalf("got %v", got)
	}
	listed := keeperCompose + `  vmalert:
    depends_on:
      - victoria-metrics
      - vmalertmanager
    restart: on-failure
`
	definitions := releaseDefinitions(strings.Replace(listed, "volumes:\n  postgres-data:\n", "", 1) + "volumes:\n  postgres-data:\n")
	if !slices.Equal(definitions["backend"].dependsOn, []string{"postgres", "init"}) || definitions["init"].longRunning ||
		!slices.Equal(definitions["vmalert"].dependsOn, []string{"victoria-metrics", "vmalertmanager"}) {
		t.Fatalf("got %+v", definitions)
	}
}

func TestALongRunningServiceStoppedCleanlyByHandIsStartedAgain(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode, s.Status = "exited", "", 0, "Exited (0)" })
	fixture.round(t)
	if !slices.Contains(fixture.fake.Calls, "start-service backend") {
		t.Fatalf("a long-running service that exited with 0 was taken for a finished step: %v", fixture.fake.Calls)
	}
}

func TestAServiceOnItsWayBetweenTwoStatesIsLeftForTheNextRound(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.State = "stopping" })
	fixture.round(t)
	if slices.ContainsFunc(fixture.fake.Calls, func(call string) bool { return strings.Contains(call, "backend") }) {
		t.Fatalf("a stopping service was repaired: %v", fixture.fake.Calls)
	}
}

// TestTheKeepersMessagesSpeakTheOperatorsLanguage: every report the keeper
// writes stays under 1000 characters, names its next step, uses absolute
// times, and no internal word.
func TestTheKeepersMessagesSpeakTheOperatorsLanguage(t *testing.T) {
	long := errors.New(strings.Repeat("___probe___ engine output line\n", 80))
	messages := []string{
		streakMessage("backend", "started", "it had stopped with exit code 1", long, 1, 0, time.Now(), "sudo docker compose logs backend"),
		streakMessage("backend", "started", "it had stopped", long, 3, 0, time.Now(), "sudo docker compose logs backend"),
		streakMessage(StackService, "started", "these services had stopped or had been removed: a, b", nil, 3, 2, time.Now(), "x"),
		notHealthyMessage("4.5.0", &engine.NotHealthyError{Err: long, Services: []engine.ServiceState{{Service: "backend", Status: "Up (unhealthy)"}}}, &engine.Fake{}),
		notHealthyMessage("4.5.0", errors.New("___probe___ No such image: x"), &engine.Fake{}),
	}
	fixture := newKeeperFixture(t)
	fixture.set("postgres", func(s *engine.ServiceState) { s.Health = "unhealthy" })
	fixture.set("init", func(s *engine.ServiceState) { s.ExitCode = 1 })
	fixture.round(t)
	fixture.now = fixture.now.Add(UnhealthyGrace + time.Minute)
	fixture.round(t)
	for _, report := range fixture.reports {
		messages = append(messages, report.Message)
	}
	for _, message := range messages {
		lower := strings.ToLower(message)
		for _, word := range []string{"keeper", "15m0s", "seconds ago", "<service>", "context deadline", "update job", "phase "} {
			if strings.Contains(lower, word) {
				t.Errorf("%q in: %s", word, message)
			}
		}
		if len(message) > 1000 || (!strings.Contains(message, "sudo ") && !strings.Contains(message, "Read why")) {
			t.Errorf("%d characters, or no next step: %s", len(message), message)
		}
	}
}

func TestTheKeepersStartKeepsAControlPlaneThatRuns(t *testing.T) {
	fixture := newKeeperFixture(t)
	// As right after an update: the update brought the release up and found
	// it healthy, then the keeper's program was replaced and starts.
	fixture.fake.Services = []engine.ServiceState{
		{Service: "postgres", State: "running", Health: "healthy"},
		{Service: "init", State: "exited", ExitCode: 0},
		{Service: "backend", State: "running", Health: "healthy"},
	}

	if err := fixture.keeper.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	for _, call := range fixture.fake.Calls {
		if strings.HasPrefix(call, "start") {
			t.Fatalf("the keeper's start brought up a control plane that runs: %v", fixture.fake.Calls)
		}
	}
	if lines := strings.Join(fixture.lines, "\n"); !strings.Contains(lines, "runs already; nothing was started") {
		t.Errorf("the keeper did not say that it kept the running control plane:\n%s", lines)
	}
}

// TestTheKeepersStartKeepsPodmansNetworksAcrossFirewallReloads: the keeper
// starts after every install and update, also one from the web UI, whose job
// has no systemd of the host; so it enables netavark's reload unit, also for a
// control plane that runs. A failure is reported and starts nothing less.
func TestTheKeepersStartKeepsPodmansNetworksAcrossFirewallReloads(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.fake.Name = engine.Podman
	fixture.fake.Fail = func(operation string) error {
		if operation == "keep-networks-across-firewall-reloads" {
			return errors.New("systemctl enable exited with 1: Unit file netavark-firewalld-reload.service does not exist")
		}
		return nil
	}

	if err := fixture.keeper.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(fixture.fake.Calls, "keep-networks-across-firewall-reloads") {
		t.Fatalf("the keeper's start did not enable netavark's reload unit: %v", fixture.fake.Calls)
	}
	if len(fixture.reports) != 1 || fixture.reports[0].Code != "firewall-reload-unit-not-enabled" ||
		!strings.Contains(fixture.reports[0].Message, "does not exist") || !strings.Contains(fixture.reports[0].Message, "podman network reload --all") {
		t.Fatalf("want one report with systemd's reason and the command to run meanwhile, got %+v", fixture.reports)
	}
	if lines := strings.Join(fixture.lines, "\n"); !strings.Contains(lines, "runs already; nothing was started") {
		t.Errorf("the failure stopped the keeper's start:\n%s", lines)
	}
}

func TestTheKeepersStartBringsUpAControlPlaneThatDoesNotRunWhole(t *testing.T) {
	postgres := engine.ServiceState{Service: "postgres", State: "running", Health: "healthy"}
	initDone := engine.ServiceState{Service: "init", State: "exited", ExitCode: 0}
	backend := engine.ServiceState{Service: "backend", State: "running", Health: "healthy"}
	for name, test := range map[string]struct {
		services []engine.ServiceState
		fail     func(string) error
	}{
		"nothing runs, as after the machine started": {services: nil},
		"a service has no container":                 {services: []engine.ServiceState{postgres, initDone}},
		"a service stopped":                          {services: []engine.ServiceState{postgres, initDone, {Service: "backend", State: "exited", ExitCode: 0}}},
		"a service is still starting":                {services: []engine.ServiceState{postgres, initDone, {Service: "backend", State: "running", Health: "starting"}}},
		"a service is not healthy":                   {services: []engine.ServiceState{{Service: "postgres", State: "running", Health: "unhealthy"}, initDone, backend}},
		"a one-shot ended with an error":             {services: []engine.ServiceState{postgres, {Service: "init", State: "exited", ExitCode: 1}, backend}},
		"the services cannot be listed": {services: []engine.ServiceState{postgres, initDone, backend}, fail: func(operation string) error {
			if operation == "list" {
				return errors.New("___probe___ the engine did not answer")
			}
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newKeeperFixture(t)
			fixture.fake.Services, fixture.fake.Fail = test.services, test.fail
			// The start itself is what this test looks at; its result is the
			// engine's.
			_ = fixture.keeper.Start(context.Background())
			if !slices.Contains(fixture.fake.Calls, "start") {
				t.Fatalf("the keeper's start did not bring the control plane up: %v", fixture.fake.Calls)
			}
		})
	}
}

// TestTheFirstStartAfterTheMachineStartedAppliesTheConfigFile: the engine
// starts some containers itself while the machine starts, so what runs then
// does not tell a start from a repair; the machine's boot id does.
func TestTheFirstStartAfterTheMachineStartedAppliesTheConfigFile(t *testing.T) {
	postgres := engine.ServiceState{Service: "postgres", State: "running", Health: "healthy"}
	initDone := engine.ServiceState{Service: "init", State: "exited", ExitCode: 0}
	inPart := []engine.ServiceState{postgres, initDone}
	whole := []engine.ServiceState{postgres, initDone, {Service: "backend", State: "running", Health: "healthy"}}
	for name, test := range map[string]struct {
		services       []engine.ServiceState
		recorded, boot string
		applied        bool
	}{
		"the engine started a part":                         {services: inPart, recorded: "boot-1", boot: "boot-2", applied: true},
		"the engine started everything":                     {services: whole, recorded: "boot-1", boot: "boot-2", applied: true},
		"a repair since the machine started":                {services: inPart, recorded: "boot-1", boot: "boot-1"},
		"the first keeper that records it, after an update": {services: whole, boot: "boot-1"},
		"a system that names no boot":                       {services: inPart, recorded: "boot-1"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newKeeperFixture(t)
			fixture.withSettings(t)
			fixture.machine.withConfigFile(t, fixture.keeper.Layout, "ADMIN_HTTPS_PORT=9444\n")
			fixture.fake.Services = test.services
			fixture.keeper.BootID = func() (string, error) { return test.boot, nil }
			if err := fixture.machine.writeKeeperState(fixture.keeper.Layout, KeeperState{BootID: test.recorded}); err != nil {
				t.Fatal(err)
			}
			if err := fixture.keeper.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			environment, err := fixture.machine.ReadEnvironment(fixture.keeper.Layout.EnvironmentFile())
			if err != nil {
				t.Fatal(err)
			}
			if applied := environment["ADMIN_HTTPS_PORT"] == "9444"; applied != test.applied {
				t.Errorf("the config file was applied: %v, want %v", applied, test.applied)
			}
			if state, err := fixture.machine.ReadKeeperState(fixture.keeper.Layout); err != nil || state.BootID != cmp.Or(test.boot, test.recorded) {
				t.Errorf("the keeper recorded boot %q (%v)", state.BootID, err)
			}
		})
	}
}

func TestAControlPlaneAnOperatorStoppedStaysStoppedAfterTheMachineStarted(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.keeper.BootID = func() (string, error) { return "boot-2", nil }
	if err := fixture.machine.writeKeeperState(fixture.keeper.Layout, KeeperState{BootID: "boot-1"}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.machine.WriteOperatorStop(fixture.keeper.Layout, OperatorStop{Command: "onprem-ai-ctl stop", StoppedAt: fixture.now}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.keeper.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(fixture.fake.Calls, "start") {
		t.Errorf("the keeper started a control plane an operator stopped: %v", fixture.fake.Calls)
	}
}
