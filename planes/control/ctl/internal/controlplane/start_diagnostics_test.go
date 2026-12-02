package controlplane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// notHealthyStart is a start the engine answers as not healthy, with what the
// services said: what engine.Command reads at that moment.
func notHealthyStart() error {
	return &engine.NotHealthyError{
		Services: []engine.ServiceState{{Service: "api-gateway", State: "running", Health: "unhealthy", Status: "Up 1 minute (unhealthy)"}},
		Err:      errors.New("dependency failed to start"),
		Diagnostics: []engine.DiagnosticFile{
			{Name: "services.txt", Description: "Every service.", Text: "api-gateway Up 1 minute (unhealthy)"},
			{Name: "service-api-gateway.log", Description: "The gateway's log.", Text: "password=hunter2\n___probe___ the gateway's last line\n"},
		},
	}
}

// TestAnInstallThatDoesNotBecomeHealthyReportsWhatTheServicesSaid: the failure
// names the operator's next step, and also writes an error report that keeps
// every service's log.
func TestAnInstallThatDoesNotBecomeHealthyReportsWhatTheServicesSaid(t *testing.T) {
	installer, _, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	docker.Fail = func(command string) error {
		if command == "start" {
			return notHealthyStart()
		}
		return nil
	}

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha})

	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "control-plane-not-healthy" || !failure.IsExpected || !failure.AlsoReported {
		t.Fatalf("want the expected failure that also writes a report, got %#v", err)
	}
	if len(failure.Diagnostics) != 2 || failure.Diagnostics[1].Name != "service-api-gateway.log" {
		t.Errorf("the failure carries what the services said: %v", failure.Diagnostics)
	}
}

// TestAStartThatFailsWithoutDiagnosticsStillWritesAReport: support needs a
// report for every failed start; when the engine said nothing more, the
// report says why it holds no service logs.
func TestAStartThatFailsWithoutDiagnosticsStillWritesAReport(t *testing.T) {
	failure := notHealthyFailure("not healthy", errors.New("___probe___ No such image"))
	if !failure.AlsoReported || len(failure.Diagnostics) != 1 || failure.Diagnostics[0].Name != "services-not-read.txt" ||
		!strings.Contains(failure.Diagnostics[0].Text, "___probe___ No such image") {
		t.Errorf("got %#v", failure)
	}
}

// TestARolledBackUpdateKeepsWhatTheServicesSaidBeforeItStopsThem: going back
// stops and replaces the containers of the release that did not become
// healthy; their logs are kept first, in the update's own directory, without
// the secrets a log can hold, and the update's log names the directory.
func TestARolledBackUpdateKeepsWhatTheServicesSaidBeforeItStopsThem(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	starts := 0
	keptBeforeTheStop := false
	directory := updater.Layout.UpdatesDirectory() + "/" + testRequestID + "/failed-start"
	docker.Fail = func(command string) error {
		if command == "stop" {
			keptBeforeTheStop = machine.Exists(directory + "/service-api-gateway.log")
		}
		if strings.HasPrefix(command, "start") {
			if starts++; starts == 1 {
				return notHealthyStart()
			}
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseRolledBack {
		t.Fatalf("want rolled-back, got %v", err)
	}
	log := machine.read(t, directory+"/service-api-gateway.log")
	if !strings.Contains(log, "___probe___ the gateway's last line") || strings.Contains(log, "hunter2") {
		t.Errorf("the gateway's log is kept without its secret: %q", log)
	}
	if !strings.Contains(machine.read(t, directory+"/services.txt"), "unhealthy") {
		t.Error("the list of the services is kept")
	}
	if docker.Ran("stop") && !keptBeforeTheStop {
		t.Error("the services were stopped before their logs were kept")
	}
	if updateLog := machine.read(t, updater.Layout.UpdatesDirectory()+"/"+testRequestID+".log"); !strings.Contains(updateLog, directory) {
		t.Errorf("the update's log names where the services' logs are kept: %s", updateLog)
	}
}

// TestTheKeepersReportOfAFailedStartCarriesWhatTheServicesSaid.
func TestTheKeepersReportOfAFailedStartCarriesWhatTheServicesSaid(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "exited", "", 1 })
	fixture.fake.Fail = func(operation string) error {
		if operation == "start-service backend" {
			return notHealthyStart()
		}
		return nil
	}
	fixture.round(t)
	if len(fixture.reports) != 1 || len(fixture.reports[0].Diagnostics) != 2 ||
		fixture.reports[0].Diagnostics[1].Name != "service-api-gateway.log" {
		t.Fatalf("the keeper's report carries the services' logs: %#v", fixture.reports)
	}
}

// TestOnlyTheFirstReportsOfAStreakCarryTheServicesLogs: a service that keeps
// failing is reported at its first failure and at every wait after it, for
// hours. The first StreakReportsWithLogs reports keep the services' logs; the
// later ones repeat the message without them, so the disk does not fill.
func TestOnlyTheFirstReportsOfAStreakCarryTheServicesLogs(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.set("backend", func(s *engine.ServiceState) { s.State, s.Health, s.ExitCode = "exited", "", 1 })
	fixture.fake.Fail = func(operation string) error {
		if operation == "start-service backend" {
			return notHealthyStart()
		}
		return nil
	}
	want := StreakReportsWithLogs + 3
	for rounds := 0; len(fixture.reports) < want; rounds++ {
		if rounds > 10000 {
			t.Fatalf("only %d reports after %d rounds", len(fixture.reports), rounds)
		}
		fixture.round(t)
		fixture.now = fixture.now.Add(KeeperRound)
	}
	for index, report := range fixture.reports {
		if carries := len(report.Diagnostics) > 0; carries != (index < StreakReportsWithLogs) {
			t.Errorf("report %d of the streak carries the logs: %v, want %v", index+1, carries, index < StreakReportsWithLogs)
		}
	}
}

// TestTheUpdatesKeepOnlyTheNewestFailedStarts: every failed update keeps the
// services' logs in its own folder; only the newest KeptFailedStarts folders
// stay, and the update's log names each one it removed.
func TestTheUpdatesKeepOnlyTheNewestFailedStarts(t *testing.T) {
	updater, machine, _, _ := installedForUpdate(t)
	updates := updater.Layout.UpdatesDirectory()
	// The earlier failed starts are days old; the new one is written now.
	start := time.Now().Add(-72 * time.Hour)
	for index := range KeptFailedStarts + 2 {
		folder := fmt.Sprintf("%s/___probe___-update-%d/failed-start", updates, index)
		if err := machine.WriteFile(folder+"/services.txt", []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		modified := start.Add(time.Duration(index) * time.Hour)
		if err := os.Chtimes(machine.Path(folder), modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	var updateLog strings.Builder
	updater.Log = &updateLog
	updater.work = updates + "/" + testRequestID
	updater.keepStartDiagnostics("failed-start", "4.5.1", notHealthyStart())

	if !machine.Exists(updater.work + "/failed-start/service-api-gateway.log") {
		t.Fatal("the new failed start is kept")
	}
	for index := range KeptFailedStarts + 2 {
		folder := fmt.Sprintf("%s/___probe___-update-%d/failed-start", updates, index)
		if kept, want := machine.Exists(folder), index >= 3; kept != want {
			t.Errorf("the failed start %d is kept: %v, want %v (the newest %d with the new one)", index, kept, want, KeptFailedStarts)
		}
	}
	if log := updateLog.String(); !strings.Contains(log, "___probe___-update-0/failed-start") || !strings.Contains(log, "the updates keep the newest 5") {
		t.Errorf("the update's log names the removed folders: %s", log)
	}
}

// TestAnUpdateWithNowhereToGoBackKeepsWhatTheServicesSaid: with no previous
// release to go back to, the update stops, and the services' logs are kept
// all the same.
func TestAnUpdateWithNowhereToGoBackKeepsWhatTheServicesSaid(t *testing.T) {
	updater, machine, _, _ := installedForUpdate(t)
	if machine.Exists(updater.Layout.PreviousComposeFile()) {
		t.Fatal("the fixture has a previous release; this test needs none")
	}
	updater.work = updater.Layout.UpdatesDirectory() + "/" + testRequestID

	err := updater.rollBack(context.Background(), Release{Name: "4.5.1"}, notHealthyStart())

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed {
		t.Fatalf("want failed, got %v", err)
	}
	if !machine.Exists(updater.work + "/failed-start/service-api-gateway.log") {
		t.Error("the services' logs are kept also when there is nothing to go back to")
	}
}
