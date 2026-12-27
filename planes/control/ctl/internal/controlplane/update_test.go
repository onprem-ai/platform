package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

const testRequestID = "0199e1a2-7c3d-7e4f-8a1b-2c3d4e5f6a7b"

// installedForUpdate is a control plane installed at 4.5.0 with 4.5.1 published.
func installedForUpdate(t *testing.T) (*Updater, *testMachine, *engine.Fake, string) {
	t.Helper()
	installer, machine, docker, distribution := newTestInstaller(t)
	first := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first}); err != nil {
		t.Fatal(err)
	}
	machine.withCompleteConfigFile(t, installer.Layout)
	docker.Calls = nil
	next := distribution.publish(t, "4.5.1")
	updater := &Updater{Installer: installer, Now: func() time.Time { return time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC) }}
	return updater, machine, docker, next
}

// callOrder fails unless each part is recorded, each after the one before.
func callOrder(t *testing.T, fake *engine.Fake, parts ...string) {
	t.Helper()
	last := -1
	for _, part := range parts {
		index := slices.IndexFunc(fake.Calls[last+1:], func(call string) bool { return call == part || strings.HasPrefix(call, part+" ") })
		if index < 0 {
			t.Fatalf("want %q in this order, %q missing after position %d: %q", parts, part, last, fake.Calls)
		}
		last += 1 + index
	}
}

const restoreCall = "exec postgres sh -c"

func readStatus(t *testing.T, machine *testMachine, layout Layout) UpdateStatus {
	t.Helper()
	var status UpdateStatus
	if err := json.Unmarshal([]byte(machine.read(t, layout.UpdateStatusFile())), &status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestAnUpdateSwitchesMigratesFirstAndRecordsTheRelease(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	layout := updater.Layout
	status := readStatus(t, machine, layout)
	if status.Phase != PhaseHealthy || status.PreviousRelease != "4.5.0" || status.UpdateRequestID != testRequestID ||
		status.Message != "The control plane runs 4.5.1 (was 4.5.0)." {
		t.Errorf("status %+v", status)
	}
	if !strings.Contains(machine.read(t, layout.ComposeFile()), "4.5.1") || !strings.Contains(machine.read(t, layout.PreviousComposeFile()), "4.5.0") {
		t.Error("the compose files are not the new release and the kept previous one")
	}
	if machine.read(t, layout.Program()) != "onprem-ai-ctl 4.5.1" || machine.read(t, layout.PreviousProgram()) != "onprem-ai-ctl 4.5.0" {
		t.Error("the program was not replaced with the previous one kept")
	}
	if !strings.Contains(machine.read(t, layout.ReleaseFile()), `"release": "4.5.1"`) ||
		!strings.Contains(machine.read(t, layout.ReleaseFile()), "sha256:"+digest([]byte("load-generator 4.5.1"))) {
		t.Error("the release is not recorded with its on-demand images")
	}
	if machine.Exists(layout.NextComposeFile()) {
		t.Error("compose.next.yaml was left behind")
	}
	migrated, switched := -1, -1
	for index, call := range docker.Calls {
		if strings.HasPrefix(call, "run init (") && strings.Contains(call, "compose.next.yaml") {
			migrated = index
		}
		if call == "start" {
			switched = index
		}
	}
	if migrated < 0 || switched < migrated {
		t.Errorf("the database must be migrated with the next release before the switch: %v", docker.Calls)
	}
	if !strings.Contains(machine.read(t, layout.UpdatesDirectory()+"/"+testRequestID+".log"), "[healthy]") {
		t.Error("the update's log does not record the outcome")
	}
}

func TestAFailureBeforeTheSwitchChangesNothingAndIsClassified(t *testing.T) {
	for name, scenario := range map[string]struct {
		fail  string
		cause string
		code  string
	}{
		"the images cannot be downloaded": {fail: "pull (", cause: CauseExpected, code: "images-not-downloaded"},
		"the migration fails":             {fail: "run init (", cause: CauseUnexpected, code: "migration-failed"},
		"the release does not fit":        {fail: "validate (", cause: CauseUnexpected, code: "release-does-not-fit"},
	} {
		t.Run(name, func(t *testing.T) {
			updater, machine, docker, sha := installedForUpdate(t)
			docker.Fail = func(command string) error {
				if strings.Contains(command, scenario.fail) {
					return errors.New("___probe___ " + scenario.code)
				}
				return nil
			}
			err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

			var failure *UpdateFailure
			if !errors.As(err, &failure) || failure.Phase != PhaseFailed || failure.Cause != scenario.cause {
				t.Fatalf("want failed/%s, got %v", scenario.cause, err)
			}
			if !strings.Contains(failure.Message, "___probe___") {
				t.Errorf("the message lost docker's reason: %s", failure.Message)
			}
			if !strings.Contains(machine.read(t, updater.Layout.ComposeFile()), "4.5.0") || machine.Exists(updater.Layout.NextComposeFile()) ||
				slices.Contains(docker.Calls, "start") || machine.read(t, updater.Layout.Program()) != "onprem-ai-ctl 4.5.0" {
				t.Error("something was switched before the failure")
			}
			if status := readStatus(t, machine, updater.Layout); status.Phase != PhaseFailed || status.Cause != scenario.cause {
				t.Errorf("status %+v", status)
			}
		})
	}
}

func TestAReleaseThatDoesNotMatchItsRecordIsUnexpectedAndChangesNothing(t *testing.T) {
	updater, machine, _, _ := installedForUpdate(t)

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: strings.Repeat("a", 64), UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Cause != CauseUnexpected {
		t.Fatalf("want an unexpected failure, got %v", err)
	}
	if !strings.Contains(machine.read(t, updater.Layout.ComposeFile()), "4.5.0") {
		t.Error("the running release was replaced")
	}
}

func TestAnUnhealthyReleaseIsRolledBackAndTheProgramStays(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	ups := 0
	docker.Fail = func(command string) error {
		if strings.Contains(command, "start") {
			ups++
			if ups == 1 {
				return errors.New("___probe___ backend unhealthy")
			}
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseRolledBack || failure.Cause != CauseUnexpected {
		t.Fatalf("want rolled-back, got %v", err)
	}
	if !strings.Contains(failure.Message, "went back to 4.5.0") || !strings.Contains(failure.Message, "___probe___ backend unhealthy") {
		t.Errorf("the message names the release it went back to and why: %s", failure.Message)
	}
	layout := updater.Layout
	if !strings.Contains(machine.read(t, layout.ComposeFile()), "4.5.0") || machine.read(t, layout.Program()) != "onprem-ai-ctl 4.5.0" ||
		!strings.Contains(machine.read(t, layout.ReleaseFile()), `"release": "4.5.0"`) {
		t.Error("the previous release, its program and its record are not what runs")
	}
}

func TestARollbackThatFailsTooSaysToReinstall(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	// Every start of the whole stack fails, the new release's and the previous
	// one's; the database service alone starts, so the database is put back.
	docker.Fail = func(command string) error {
		if command == "start" {
			return errors.New("___probe___ unhealthy")
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed || !strings.Contains(failure.Message, "onprem-ai-ctl install") ||
		!strings.Contains(failure.Message, "your data is kept") {
		t.Fatalf("want failed naming the reinstall, got %v", err)
	}
	if readStatus(t, machine, updater.Layout).Phase != PhaseFailed {
		t.Error("the status does not say failed")
	}
}

func TestAnUpdateMovesTheOldRouterSettingAndMakesNewSecretsKeepingTheRest(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	layout := updater.Layout
	environment := strings.Replace(machine.read(t, layout.EnvironmentFile()), "API_TRUSTED_PROXY_ADDRESSES=\n", "EDGE_TRUSTED_ROUTER_ADDRESSES=10.0.0.1\n", 1)
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte(environment), 0o600); err != nil {
		t.Fatal(err)
	}
	machine.withCompleteConfigFile(t, layout)
	session := machine.read(t, layout.SecretsDirectory()+"/session_key")
	if err := machine.WriteFile(layout.SecretsDirectory()+"/control_plane_api_key_digest", nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(layout.SecretsDirectory()+"/"+gatewayKeyDigest, nil, 0o400); err != nil {
		t.Fatal(err)
	}

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	after := machine.read(t, layout.EnvironmentFile())
	if !strings.Contains(after, "API_TRUSTED_PROXY_ADDRESSES=10.0.0.1") || strings.Contains(after, "EDGE_TRUSTED_ROUTER_ADDRESSES") {
		t.Errorf("the router setting was not moved:\n%s", after)
	}
	if machine.read(t, layout.SecretsDirectory()+"/session_key") != session {
		t.Error("an existing secret was replaced")
	}
	key := machine.read(t, layout.SecretsDirectory()+"/"+gatewayKey)
	if machine.read(t, layout.SecretsDirectory()+"/"+gatewayKeyDigest) != digest([]byte(key)) {
		t.Error("the API gateway's key pair that lost its digest was not made again as a pair")
	}
}

func TestTheUpdatePlacesTheProgramForTheMachineTheInstallRecorded(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	updater.Target = "darwin-arm64" // the update job's own platform, not the machine's
	if !strings.Contains(machine.read(t, updater.Layout.ReleaseFile()), `"program_target": "linux-amd64"`) {
		t.Fatalf("the install does not record the machine's target: %s", machine.read(t, updater.Layout.ReleaseFile()))
	}

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatalf("the update must place the recorded target's program: %v", err)
	}
	if machine.read(t, updater.Layout.Program()) != "onprem-ai-ctl 4.5.1" {
		t.Error("the program was not replaced")
	}
}

func TestUpdatingAMachineWithNoControlPlaneSaysToInstall(t *testing.T) {
	installer, _, _, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.1")
	updater := &Updater{Installer: installer}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected || !strings.Contains(failure.Message, "onprem-ai-ctl install") {
		t.Fatalf("want the expected refusal naming install, got %v", err)
	}
}

func TestAnUpdateGivesNoOwnerToTheSecretsItDidNotCreate(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	machine.owners = map[string]int{}
	updater.Machine = machine.Machine

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}
	if len(machine.owners) != 0 {
		t.Fatalf("the update changed the owner of secrets that already had the right one: %v", machine.owners)
	}
}

func TestAnUpdateGivesASecretTheUserItsServiceNowRunsAs(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	// The release before ran the database as root, so its password was root's.
	password := filepath.Join(updater.Layout.SecretsDirectory(), "postgres_password")
	if err := machine.Chown(machine.path(password), 0, 0); err != nil {
		t.Fatal(err)
	}
	machine.owners = map[string]int{}
	updater.Machine = machine.Machine

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}
	if machine.owners[password] != PostgresUID || len(machine.owners) != 1 {
		t.Fatalf("want only the database password given to %d, got %v", PostgresUID, machine.owners)
	}
}

// TestAnUpdateOnPodmanOpensThePortsAnEarlierInstallLeftClosed: a Podman
// control plane installed before the install opened its ports gets them
// opened by its next healthy update, in the log, and the update still succeeds
// when firewalld refuses (the log says what to run instead).
func TestAnUpdateOnPodmanOpensThePortsAnEarlierInstallLeftClosed(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	environment := machine.read(t, updater.Layout.EnvironmentFile())
	if err := machine.WriteFile(updater.Layout.EnvironmentFile(),
		[]byte(environment+"CONTAINER_ENGINE=podman\nCONTAINER_ENGINE_SOCKET=/run/podman/podman.sock\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	firewall := &fakeFirewall{running: true, allowed: map[string]bool{}}
	updater.Firewall = firewall
	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}
	if !firewall.ran("--permanent --zone=public --add-port=443/tcp") || !firewall.ran("--permanent --zone=public --add-port=3443/tcp") {
		t.Fatalf("the update did not open the ports: %v", firewall.calls)
	}
	if log := machine.read(t, updater.Layout.UpdatesDirectory()+"/"+testRequestID+".log"); !strings.Contains(log, "Opened 443/tcp in the firewalld zone public") {
		t.Fatalf("the update's log does not say it opened the ports:\n%s", log)
	}
}

// TestTheReleaseRecordSwitchesWithItsComposeFileAndComesBackWithIt: #302. The
// record names the release the compose file runs, from the switch on; a return
// to the previous release puts the previous record back with its compose
// file, so the control plane never reports a release it does not run.
func TestTheReleaseRecordSwitchesWithItsComposeFileAndComesBackWithIt(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	layout := updater.Layout
	var recordAtStart string
	docker.Fail = func(command string) error {
		if command == "start" && recordAtStart == "" {
			recordAtStart = machine.read(t, layout.ReleaseFile())
			return errors.New("___probe___ unhealthy")
		}
		return nil
	}

	_ = updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	if !strings.Contains(recordAtStart, `"release": "4.5.1"`) {
		t.Fatalf("while the new release started, the record named %s", recordAtStart)
	}
	if !strings.Contains(machine.read(t, layout.ReleaseFile()), `"release": "4.5.0"`) ||
		!strings.Contains(machine.read(t, layout.ComposeFile()), "4.5.0") {
		t.Fatal("the return to the previous release did not bring its record back with its compose file")
	}
}

func TestTheDatabaseIsSavedBeforeTheMigrationsAndPutBackWhenGoingBack(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	docker.Answer = func(operation string) string {
		if strings.HasPrefix(operation, "exec postgres pg_dump") {
			return "___probe___ dump bytes"
		}
		return addressesInConfigFile(operation)
	}
	ups := 0
	var composeAtRestore string
	docker.Fail = func(command string) error {
		if strings.HasPrefix(command, restoreCall) {
			composeAtRestore = machine.read(t, updater.Layout.ComposeFile())
		}
		if command == "start" {
			ups++
			if ups == 1 {
				return errors.New("___probe___ backend unhealthy")
			}
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseRolledBack {
		t.Fatalf("want rolled-back, got %v", err)
	}
	if !strings.Contains(failure.Message, "database as it was before the update") {
		t.Errorf("the message says the database went back: %s", failure.Message)
	}
	dump := updater.Layout.DatabaseDumpsDirectory() + "/" + testRequestID + ".dump"
	if machine.read(t, dump) != "___probe___ dump bytes" {
		t.Errorf("the dump holds what pg_dump wrote: %q", machine.read(t, dump))
	}
	// The dump, the migrations, the new release's failed start; then its
	// services stopped, the database service alone, the restore, and only
	// then the previous release's start.
	callOrder(t, docker, "exec postgres pg_dump", "run init", "start", "stop", "start postgres", restoreCall, "start")
	if !strings.Contains(composeAtRestore, "4.5.0") {
		t.Errorf("the database was put back while the compose file in place was not the previous release's: %q", composeAtRestore)
	}
}

// TestTheStatusNamesTheDumpBeforeTheMigrationsRun: an update that stops
// from its migrations on without its outcome has its database put back, so
// the dump must be in its status before the database changes.
// TestTheRestoreReplacesTheWholeSchemaInOneTransaction pins the restore:
// pg_restore --clean alone keeps what a newer release's migrations added,
// and the next update with the same migration then fails on it.
func TestTheRestoreReplacesTheWholeSchemaInOneTransaction(t *testing.T) {
	if restoreCommand[0] != "sh" || restoreCommand[1] != "-c" || restoreCommand[2] != restoreScript {
		t.Fatalf("the restore runs restoreScript in a shell: %q", restoreCommand)
	}
	// In this order: the dump becomes SQL before anything changes, then one
	// transaction drops the schema, makes it as a fresh database has it, and
	// applies the SQL.
	want := []string{
		"set -eu",
		"pg_restore --no-owner -f \"$sql\"",
		"-v ON_ERROR_STOP=1",
		"--single-transaction",
		"DROP SCHEMA public CASCADE",
		"CREATE SCHEMA public AUTHORIZATION pg_database_owner",
		"GRANT USAGE ON SCHEMA public TO PUBLIC",
		"-f \"$sql\"",
	}
	at := 0
	for _, part := range want {
		next := strings.Index(restoreScript[at:], part)
		if next < 0 {
			t.Fatalf("restoreScript lacks %q after position %d:\n%s", part, at, restoreScript)
		}
		at += next + len(part)
	}
	if strings.Contains(restoreScript, "--clean") {
		t.Errorf("the restore must not rely on pg_restore --clean: %s", restoreScript)
	}
}

func TestTheStatusNamesTheDumpBeforeTheMigrationsRun(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	var atMigration UpdateStatus
	docker.Fail = func(command string) error {
		if strings.HasPrefix(command, "run init") {
			atMigration = readStatus(t, machine, updater.Layout)
		}
		return nil
	}

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	if atMigration.Phase != PhaseMigrating || atMigration.DatabaseDump != updater.Layout.DatabaseDumpFile(testRequestID) {
		t.Fatalf("when the migrations started the status was %+v", atMigration)
	}
}

// busyLine is the init step's own line (initialize.py, migrate_giving_way).
const busyLine = "WARNING [control_plane.initialize] The database is busy: attempt 4 of 20 follows in 7.9 s; nothing was changed so far. In the way: ___probe___-session. PostgreSQL said: ___probe___"

func TestABusyDatabaseShowsTheAttemptWhileTheUpdateWaits(t *testing.T) {
	updater, machine, _, _ := installedForUpdate(t)
	updater.request.UpdateRequestID = testRequestID
	lines := &lineWriter{line: func(line string) { updater.databaseUpdateLine(Release{Name: "4.5.1"}, line) }}

	// The line arrives in two pieces: the status changes once it is whole.
	_, _ = lines.Write([]byte(busyLine[:70]))
	if machine.Exists(updater.Layout.UpdateStatusFile()) {
		t.Fatal("half a line changed the status")
	}
	_, _ = lines.Write([]byte(busyLine[70:] + "\nINFO the next line"))

	status := readStatus(t, machine, updater.Layout)
	if status.Phase != PhaseMigrating ||
		status.Message != "Updating the database for 4.5.1: the database is busy, attempt 4 of 20; the control plane keeps serving." {
		t.Fatalf("status %+v", status)
	}
}

// TestAnInitStepThatFailsAfterItsMigrationsHasTheDatabasePutBack: the release
// before would refuse the migrated database at its next start.
func TestAnInitStepThatFailsAfterItsMigrationsHasTheDatabasePutBack(t *testing.T) {
	const committed = "INFO [control_plane.initialize] The database schema is now at revision 0142_probe."
	for name, scenario := range map[string]struct {
		said    string
		putBack bool
	}{
		"after them":                   {said: committed + "\n___probe___ the schema differs", putBack: true},
		"before they were committed":   {said: "Applying 2 schema revision(s)\n___probe___ a migration"},
		"with nothing left to migrate": {said: "The database schema is already at revision 0142_probe; nothing to apply.\n___probe___ the role"},
	} {
		t.Run(name, func(t *testing.T) {
			updater, machine, docker, sha := installedForUpdate(t)
			docker.Answer = func(operation string) string {
				if operation == "run init" {
					return scenario.said + "\n"
				}
				return ""
			}
			docker.Fail = func(operation string) error {
				if strings.HasPrefix(operation, "run init") {
					return errors.New("docker compose exited with 1: " + scenario.said)
				}
				return nil
			}

			err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

			var failure *UpdateFailure
			if !errors.As(err, &failure) || failure.Phase != PhaseFailed || !strings.Contains(failure.Message, "___probe___") {
				t.Fatalf("want a failed update that says why, got %v", err)
			}
			if !strings.Contains(machine.read(t, updater.Layout.ComposeFile()), "4.5.0") {
				t.Error("the release was switched")
			}
			if restored := docker.Ran(restoreCall); restored != scenario.putBack {
				t.Errorf("the database was put back: %v, want %v: %v", restored, scenario.putBack, docker.Calls)
			}
			if lost := strings.Contains(failure.Message, "changes made in the control plane while the update ran are not kept"); lost != scenario.putBack {
				t.Errorf("the message %q", failure.Message)
			}
			if scenario.putBack {
				callOrder(t, docker, "run init", "stop", "start postgres", restoreCall, "start")
			}
		})
	}
}

func TestADatabaseThatStayedBusyFailsWithItsOwnMessageOnly(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	const stayedBusy = "The database stayed busy, so its update was not applied. Nothing was changed.\nCause: ___probe___-session\nFix: 1. Start the update again."
	docker.Answer = func(operation string) string {
		if operation == "run init" {
			return busyLine + "\n" + stayedBusy
		}
		return ""
	}
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "run init") {
			return errors.New("docker compose exited with 1: " + busyLine + "\n" + stayedBusy)
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed {
		t.Fatalf("want a failed update, got %v", err)
	}
	if !strings.Contains(failure.Message, stayedBusy) || strings.Contains(failure.Message, "attempt 4 of 20") {
		t.Errorf("the message is not the reason alone: %s", failure.Message)
	}
	log := machine.read(t, updater.Layout.UpdatesDirectory()+"/"+testRequestID+".log")
	if !strings.Contains(log, busyLine) || !strings.Contains(log, "attempt 4 of 20; the control plane keeps serving") {
		t.Errorf("the update's log lost the attempts: %s", log)
	}
}

// TestARollbackWhoseDatabaseCannotBePutBackDoesNotStartThePreviousRelease:
// the previous release refuses the migrated database; it is not started, and
// the message names the save, the guide and the start.
func TestARollbackWhoseDatabaseCannotBePutBackDoesNotStartThePreviousRelease(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	starts := 0
	docker.Fail = func(command string) error {
		switch {
		case command == "start":
			starts++
			return errors.New("___probe___ backend unhealthy")
		case strings.HasPrefix(command, restoreCall):
			return errors.New("___probe___ restore refused")
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed || failure.Cause != CauseUnexpected {
		t.Fatalf("want failed, unexpected, got %v", err)
	}
	if starts != 1 {
		t.Errorf("the previous release was started on the migrated database: %q", docker.Calls)
	}
	for _, want := range []string{"___probe___ restore refused", updater.Layout.DatabaseDumpFile(testRequestID), "Backing up and restoring", "sudo onprem-ai-ctl start"} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the message lacks %q: %s", want, failure.Message)
		}
	}
	if len(failure.Message) > 1000 || readStatus(t, machine, updater.Layout).Phase != PhaseFailed {
		t.Errorf("%d characters, or the status is not failed: %s", len(failure.Message), failure.Message)
	}
}

func TestAnUpdateWhoseDatabaseCannotBeSavedChangesNothing(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "exec postgres pg_dump") {
			return errors.New("___probe___ no space left")
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed || !strings.Contains(failure.Message, "___probe___ no space left") {
		t.Fatalf("want failed with the reason, got %v", err)
	}
	if docker.Ran("run init") || !strings.Contains(machine.read(t, updater.Layout.ComposeFile()), "4.5.0") {
		t.Error("the migrations ran or the release was switched although the database was not saved")
	}
	if machine.Exists(updater.Layout.DatabaseDumpsDirectory() + "/" + testRequestID + ".dump") {
		t.Error("a failed dump left a file under the name a later update looks for")
	}
}

func TestOnlyTheNewestDatabaseDumpsAreKept(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	directory := updater.Layout.DatabaseDumpsDirectory()
	if err := machine.Directory(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	// Four dumps of earlier updates, oldest first by when each was written.
	older := []string{"___probe___-a", "___probe___-b", "___probe___-c", "___probe___-d"}
	for index, name := range older {
		path := directory + "/" + name + ".dump"
		if err := machine.WriteFile(path, []byte("___probe___"), 0o600); err != nil {
			t.Fatal(err)
		}
		written := time.Date(2026, 11, 1, index, 0, 0, 0, time.UTC)
		if err := os.Chtimes(machine.Path(path), written, written); err != nil {
			t.Fatal(err)
		}
	}

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	// Five dumps after the update's own: the three newest stay, the update's and
	// the two latest of the earlier ones.
	for _, name := range older[:2] {
		if machine.Exists(directory + "/" + name + ".dump") {
			t.Errorf("%s should have been removed", name)
		}
	}
	for _, name := range []string{older[2], older[3], testRequestID} {
		if !machine.Exists(directory + "/" + name + ".dump") {
			t.Errorf("%s should stay", name)
		}
	}
}

func TestAnUpdateRefusesAMachineWithSettingsTheConfigFileDoesNotName(t *testing.T) {
	updater, machine, docker, sha := installedForUpdate(t)
	layout := updater.Layout
	// A machine installed before the config file was the settings' only
	// place: the router's address and a sign-in setting are in effect from
	// the generated files alone.
	environment := strings.Replace(machine.read(t, layout.EnvironmentFile()),
		"API_TRUSTED_PROXY_ADDRESSES=\n", "API_TRUSTED_PROXY_ADDRESSES=10.0.0.10\n", 1)
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte(environment), 0o600); err != nil {
		t.Fatal(err)
	}
	services := machine.read(t, layout.SettingsFile()) + "LOGIN_METHODS=oidc\n"
	if err := machine.WriteFile(layout.SettingsFile(), []byte(services), 0o600); err != nil {
		t.Fatal(err)
	}
	before := machine.read(t, layout.EnvironmentFile())
	docker.Calls = nil

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed || failure.Cause != CauseExpected {
		t.Fatalf("want the expected refusal before anything changed, got %v", err)
	}
	if status := readStatus(t, machine, layout); status.Cause != CauseExpected || !strings.Contains(status.Message, "API_TRUSTED_PROXY_ADDRESSES") {
		t.Errorf("the update's status does not carry the refusal: %+v", status)
	}
	for _, want := range []string{"API_TRUSTED_PROXY_ADDRESSES, LOGIN_METHODS", layout.AdministratorConfigFile(),
		"Cause:", "Fix:", "sudo grep -hE '^(API_TRUSTED_PROXY_ADDRESSES|LOGIN_METHODS)='", "Run " + applyOnTheReleaseBefore} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, failure.Message)
		}
	}
	if strings.Contains(failure.Message, "10.0.0.10") {
		t.Errorf("the refusal prints a value; it names the settings and the command that prints them:\n%s", failure.Message)
	}
	// Nothing was changed: the release, the generated file and the stack.
	if machine.read(t, layout.EnvironmentFile()) != before || machine.read(t, layout.Program()) != "onprem-ai-ctl 4.5.0" {
		t.Error("the refused update changed the machine")
	}
	for _, call := range docker.Calls {
		if strings.HasPrefix(call, "start") || strings.HasPrefix(call, "pull") {
			t.Errorf("the refused update ran %q", call)
		}
	}

	// The lines written into the config file: the update runs.
	machine.withCompleteConfigFile(t, layout)
	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatalf("the update with the settings in the config file: %v", err)
	}
	if after := machine.read(t, updater.Layout.EnvironmentFile()); !strings.Contains(after, "API_TRUSTED_PROXY_ADDRESSES=10.0.0.10\n") {
		t.Errorf("the update lost the router's address:\n%s", after)
	}
}

// TestTheRefusalNamesTheSettingsAsTheReleaseBeforeWritesThem: that release runs
// the fix, and it knows neither the names of today in its config file nor finds
// them in its generated files.
func TestTheRefusalNamesTheSettingsAsTheReleaseBeforeWritesThem(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	layout := updater.Layout
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte("INFERENCE_PORT=8443\nCONTROL_PLANE_PORT=3443\nTRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.10\nDISTRIBUTION_BASE_URL="+
		updater.Distribution.BaseURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(layout.SettingsFile(), []byte("DATABASE_URL=___probe___\nMINIMUM_TLS_VERSION_INFERENCE_PORT=1.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	machine.withConfigFile(t, layout, "DISTRIBUTION_BASE_URL="+updater.Distribution.BaseURL+"\n")
	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})
	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Cause != CauseExpected {
		t.Fatalf("want the refusal, got %v", err)
	}
	for _, want := range []string{"INFERENCE_PORT, MINIMUM_TLS_VERSION_INFERENCE_PORT, TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT",
		"grep -hE '^(INFERENCE_PORT|MINIMUM_TLS_VERSION_INFERENCE_PORT|TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT)='"} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, failure.Message)
		}
	}
	if strings.Contains(failure.Message, "API_") {
		t.Errorf("the refusal has a name the installed release does not know:\n%s", failure.Message)
	}
}

// TestPlainHTTPOnItsDefaultPortIsNoSettingOutsideTheConfigFile: allow-http alone
// opens port 80, which the generated file names.
func TestPlainHTTPOnItsDefaultPortIsNoSettingOutsideTheConfigFile(t *testing.T) {
	updater, machine, _, _ := installedForUpdate(t)
	layout := updater.Layout
	machine.withConfigFile(t, layout, machine.read(t, layout.AdministratorConfigFile())+"API_TLS_MODE=allow-http\n")
	if _, err := machine.generate(layout, true, closeAdminPortBefore, t.Logf); err != nil {
		t.Fatal(err)
	}
	if environment := machine.read(t, layout.EnvironmentFile()); !strings.Contains(environment, "\nAPI_HTTP_PORT=80\n") {
		t.Fatalf("the generated file:\n%s", environment)
	}
	if names, _, err := machine.SettingsOutsideTheConfigFile(layout); err != nil || len(names) != 0 {
		t.Fatalf("want none, got %v %v", names, err)
	}

	// Switched off in the file, and not applied yet: the port of before is no
	// setting that the update would lose.
	config := machine.read(t, layout.AdministratorConfigFile())
	machine.withConfigFile(t, layout, strings.Replace(config, "API_TLS_MODE=allow-http", "API_TLS_MODE=https-only", 1))
	if names, _, err := machine.SettingsOutsideTheConfigFile(layout); err != nil || len(names) != 0 {
		t.Fatalf("want none, got %v %v", names, err)
	}
	// The line is gone: the port alone would not keep plain HTTP open.
	machine.withConfigFile(t, layout, strings.Replace(config, "API_TLS_MODE=allow-http\n", "", 1))
	if err := machine.RefuseSettingsOutsideTheConfigFile(layout, "4.5.1"); err == nil ||
		!strings.Contains(err.Error(), "To keep plain HTTP, write API_TLS_MODE=allow-http beside API_HTTP_PORT.") {
		t.Fatalf("the refusal: %v", err)
	}
}

func TestSettingsWithTheirDefaultsAndWaitingEditsAreNotOutsideTheConfigFile(t *testing.T) {
	updater, machine, _, _ := installedForUpdate(t)
	layout := updater.Layout
	// The config file names another port than the one in effect: an edit
	// that waits for apply, not a setting from an earlier release.
	file := machine.read(t, layout.AdministratorConfigFile()) + "ADMIN_HTTPS_PORT=9443\n"
	if err := machine.WriteFile(layout.AdministratorConfigFile(), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	names, _, err := machine.SettingsOutsideTheConfigFile(layout)
	if err != nil || len(names) != 0 {
		t.Fatalf("want no setting outside the config file, got %v %v", names, err)
	}
	// Without the config file, the default ports are no settings either; the
	// test's own release server is not a default, so it is one.
	machine.withoutConfigFile(t, layout)
	names, files, err := machine.SettingsOutsideTheConfigFile(layout)
	if err != nil || len(names) != 1 || names[0] != "SOFTWARE_RELEASE_URL" || len(files) != 1 || files[0] != layout.EnvironmentFile() {
		t.Fatalf("want only SOFTWARE_RELEASE_URL from %s, got %v %v %v", layout.EnvironmentFile(), names, files, err)
	}
}
