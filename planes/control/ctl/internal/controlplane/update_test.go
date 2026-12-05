package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

const testRequestID = "0199e1a2-7c3d-7e4f-8a1b-2c3d4e5f6a7b"

// installedForUpdate is a control plane installed at 4.5.0 with 4.5.1 published.
func installedForUpdate(t *testing.T) (*Updater, *testMachine, *engine.Fake, string) {
	t.Helper()
	updater, machine, docker, next, _ := installedForUpdateOver(t)
	return updater, machine, docker, next
}

// installedForUpdateOver is installedForUpdate that also answers the
// distribution the releases are published on.
func installedForUpdateOver(t *testing.T) (*Updater, *testMachine, *engine.Fake, string, *fakeDistribution) {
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
	return updater, machine, docker, next, distribution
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
	environment := strings.Replace(machine.read(t, layout.EnvironmentFile()), "TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=\n", "EDGE_TRUSTED_ROUTER_ADDRESSES=10.0.0.1\n", 1)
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
	if !strings.Contains(after, "TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.1") || strings.Contains(after, "EDGE_TRUSTED_ROUTER_ADDRESSES") {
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
		return ""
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
		"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=\n", "TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.10\n", 1)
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
	if status := readStatus(t, machine, layout); status.Cause != CauseExpected || !strings.Contains(status.Message, "TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT") {
		t.Errorf("the update's status does not carry the refusal: %+v", status)
	}
	for _, want := range []string{"LOGIN_METHODS, TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT", layout.AdministratorConfigFile(),
		"Cause:", "Fix:", "sudo grep -hE '^(LOGIN_METHODS|TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT)='", "sudo onprem-ai-ctl apply"} {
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
	if after := machine.read(t, updater.Layout.EnvironmentFile()); !strings.Contains(after, "TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.10\n") {
		t.Errorf("the update lost the router's address:\n%s", after)
	}
}

func TestSettingsWithTheirDefaultsAndWaitingEditsAreNotOutsideTheConfigFile(t *testing.T) {
	updater, machine, _, _ := installedForUpdate(t)
	layout := updater.Layout
	// The config file names another port than the one in effect: an edit
	// that waits for apply, not a setting from an earlier release.
	file := machine.read(t, layout.AdministratorConfigFile()) + "CONTROL_PLANE_PORT=9443\n"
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
	if err != nil || len(names) != 1 || names[0] != "DISTRIBUTION_BASE_URL" || len(files) != 1 || files[0] != layout.EnvironmentFile() {
		t.Fatalf("want only DISTRIBUTION_BASE_URL from %s, got %v %v %v", layout.EnvironmentFile(), names, files, err)
	}
}

// handlerTransport answers a request from a handler in memory: no socket, so
// nothing in a synctest bubble waits on the network.
type handlerTransport struct{ handler http.Handler }

func (transport handlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	transport.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

// updateInVirtualTime runs the update in a synctest bubble: the update's time
// limits pass in virtual time as soon as every goroutine waits, so no test
// waits for a real limit, and it answers how much virtual time the update
// took. The distribution is answered in memory (handlerTransport): the bubble
// holds no network I/O.
func updateInVirtualTime(t *testing.T, updater *Updater, distribution *fakeDistribution, request UpdateRequest) (elapsed time.Duration, err error) {
	t.Helper()
	updater.Distribution.Client = &http.Client{Transport: handlerTransport{distribution}}
	synctest.Test(t, func(*testing.T) {
		started := time.Now()
		err = updater.Update(context.Background(), request)
		elapsed = time.Since(started)
	})
	return elapsed, err
}

// databaseSessionAnswers answers the database service's session questions: the
// sessions were ended and none is left open.
func databaseSessionAnswers(operation string) string {
	switch {
	case strings.Contains(operation, "count(*)"):
		return "0\n"
	case strings.Contains(operation, "pg_terminate_backend"):
		return "1\n"
	}
	return ""
}

// assertUpdateEndedAtItsLimit checks what every limit promises: the update failed
// as an expected failure whose message names the limit and the next step and
// keeps the ended step's own text, the status says the same, and nothing was
// switched or stopped.
func assertUpdateEndedAtItsLimit(t *testing.T, updater *Updater, machine *testMachine, docker *engine.Fake, err error, limit string) UpdateFailure {
	t.Helper()
	var failure *UpdateFailure
	// A reached limit is the update job's own: unexpected, so the control plane
	// writes the error report; the message says it is not the operator's error.
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed || failure.Cause != CauseUnexpected {
		t.Fatalf("want failed/%s, got %v", CauseUnexpected, err)
	}
	for _, want := range []string{limit, "Cause:", "Fix:", "1. ", "2. ", "not an error of yours", "keeps serving", "Start the update again: this is safe.", "error report of this update", "context deadline exceeded"} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the message lacks %q: %s", want, failure.Message)
		}
	}
	if len(failure.Message) > 1000 {
		t.Errorf("the message has %d characters, over the 1000 an operator message is designed for: %s", len(failure.Message), failure.Message)
	}
	if strings.Contains(failure.Message, "Nothing was changed") {
		t.Errorf("the message claims more than the job checked: %s", failure.Message)
	}
	status := readStatus(t, machine, updater.Layout)
	if status.Phase != PhaseFailed || status.Cause != CauseUnexpected || status.Message != failure.Message {
		t.Errorf("status %+v", status)
	}
	// The complete facts for the error report ride in the status: the limit, how
	// long the parts took, and the ended step's complete words.
	for _, want := range []string{"Time limit reached (", limit, "The limits of the update job", "The ended step said (complete): ", "context deadline exceeded"} {
		if !strings.Contains(status.Detail, want) {
			t.Errorf("the status detail lacks %q: %s", want, status.Detail)
		}
	}
	if !strings.Contains(machine.read(t, updater.Layout.ComposeFile()), "4.5.0") || machine.Exists(updater.Layout.NextComposeFile()) ||
		slices.Contains(docker.Calls, "start") || slices.Contains(docker.Calls, "stop") ||
		machine.read(t, updater.Layout.Program()) != "onprem-ai-ctl 4.5.0" {
		t.Errorf("something was switched or stopped: %q", docker.Calls)
	}
	return *failure
}

func blockOperation(prefix string) func(string) bool {
	return func(operation string) bool { return strings.HasPrefix(operation, prefix) }
}

func TestUpdateFailsWhenTheImagePullPassesItsLimit(t *testing.T) {
	updater, machine, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = blockOperation("pull")

	elapsed, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	failure := assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "60 minutes")
	if elapsed != UpdateImagePullTimeout {
		t.Errorf("the download ended after %s, want exactly its limit %s", elapsed, UpdateImagePullTimeout)
	}
	if docker.Ran("run init") || docker.Ran("pg_dump") || docker.Ran("stop-run-once") || docker.Ran("pg_terminate_backend") {
		t.Errorf("the update went on, or ended a database session, after the download passed its limit: %q", docker.Calls)
	}
	if len(failure.Message) > 1000 || !strings.Contains(failure.Message, "slow connection to the release server") {
		t.Errorf("%d characters, or no word about a slow connection: %s", len(failure.Message), failure.Message)
	}
}

func TestUpdateFailsWhenTheDatabaseSavePassesItsLimit(t *testing.T) {
	updater, machine, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = blockOperation("exec postgres pg_dump")
	docker.Answer = databaseSessionAnswers

	elapsed, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	failure := assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "30 minutes")
	if elapsed != UpdateDatabaseSaveTimeout {
		t.Errorf("the save ended after %s, want exactly its limit %s", elapsed, UpdateDatabaseSaveTimeout)
	}
	// The save's session is ended by its own name and checked gone before the
	// message says so; the migrations never started.
	callOrder(t, docker, "exec postgres pg_dump", "exec postgres psql", "exec postgres psql")
	if !docker.Ran("application_name = '"+UpdateDatabaseSaveApplicationName+"'") || docker.Ran("run init") || docker.Ran("stop-run-once") {
		t.Errorf("the save's session was not ended by its name, or the migrations started: %q", docker.Calls)
	}
	if !strings.Contains(failure.Message, "database session is gone") || len(failure.Message) > 1000 {
		t.Errorf("%d characters: %s", len(failure.Message), failure.Message)
	}
}

func TestUpdateFailsWhenTheMigrationsPassTheirLimit(t *testing.T) {
	updater, machine, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = blockOperation("run init")
	docker.Answer = databaseSessionAnswers

	elapsed, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	failure := assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "30 minutes")
	if elapsed != UpdateMigrationTimeout {
		t.Errorf("the migrations ended after %s, want exactly their limit %s", elapsed, UpdateMigrationTimeout)
	}
	// The container is removed, then the migration's database session is ended
	// by its name and checked gone, before the failure is answered.
	callOrder(t, docker, "exec postgres pg_dump", "run init", "stop-run-once init", "exec postgres psql", "exec postgres psql")
	detail := readStatus(t, machine, updater.Layout).Detail
	for _, want := range []string{"The database save took ", "The migrations took 30m0s before the limit ended them.", "Ended by the job: the migration's container is removed"} {
		if !strings.Contains(detail, want) {
			t.Errorf("the report's detail lacks %q: %s", want, detail)
		}
	}
	if !docker.Ran("application_name = '" + UpdateMigrationApplicationName + "'") {
		t.Errorf("the migration's session was not ended by its name: %q", docker.Calls)
	}
	for _, want := range []string{"container is removed and its database session is gone", "the new one if the update had finished"} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the message lacks %q: %s", want, failure.Message)
		}
	}
	if len(failure.Message) > 1000 {
		t.Errorf("%d characters: %s", len(failure.Message), failure.Message)
	}
}

// TestTheMigrationsClockStartsAfterTheSave: a save that takes a while leaves the
// migrations their own whole limit.
func TestTheMigrationsClockStartsAfterTheSave(t *testing.T) {
	updater, _, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = blockOperation("run init")
	docker.Answer = databaseSessionAnswers
	const saveTook = 10 * time.Minute
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "exec postgres pg_dump") {
			// Stands for the work of the save: virtual time in the bubble, no real wait.
			time.Sleep(saveTook)
		}
		return nil
	}

	elapsed, _ := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	if want := saveTook + UpdateMigrationTimeout; elapsed != want {
		t.Errorf("the update ended after %s, want the save's %s plus the migrations' own limit: %s", elapsed, saveTook, want)
	}
}

func TestAMigrationWhoseContainerCannotBeRemovedAtItsLimitSaysSoAndHowToFindIt(t *testing.T) {
	updater, machine, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = blockOperation("run init")
	docker.Answer = databaseSessionAnswers
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "stop-run-once") {
			return errors.New("___probe___ cannot remove the container")
		}
		return nil
	}

	_, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	failure := assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "30 minutes")
	for _, want := range []string{"___probe___ cannot remove the container", "may still run", "End by hand", updater.updateLogFile()} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the message lacks %q: %s", want, failure.Message)
		}
	}
	if strings.Contains(failure.Message, "is gone") {
		t.Errorf("the message says the update ended: %s", failure.Message)
	}
	// The exact command is in the update's log, which the message names.
	if log := machine.read(t, updater.updateLogFile()); !strings.Contains(log, "End by hand: "+docker.RunOnceContainersHint("init")) {
		t.Errorf("the update's log lacks the command to remove the container: %s", log)
	}
}

// TestTheWorstCleanupFailureStaysWithinTheMessageLimit: both the container
// removal and the session end fail with long engine answers; the message stays
// within its length (assertUpdateEndedAtItsLimit), and the complete texts and
// both commands are in the update's log.
func TestTheWorstCleanupFailureStaysWithinTheMessageLimit(t *testing.T) {
	updater, machine, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = blockOperation("run init")
	docker.Answer = databaseSessionAnswers
	long := strings.Repeat("the engine said something long about the cause ", 12)
	docker.Fail = func(operation string) error {
		switch {
		case strings.HasPrefix(operation, "stop-run-once"):
			return errors.New("___probe___ remove: " + long)
		case strings.Contains(operation, "pg_terminate_backend"):
			return errors.New("___probe___ terminate: " + long)
		}
		return nil
	}

	_, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "30 minutes")
	log := machine.read(t, updater.updateLogFile())
	for _, want := range []string{"End by hand: " + docker.RunOnceContainersHint("init"), "End by hand: " + docker.ExecHint(databaseService, databaseSessionCommand(endSessionsStatement(UpdateMigrationApplicationName))), "___probe___ remove: ", "___probe___ terminate: "} {
		if !strings.Contains(log, want) {
			t.Errorf("the update's log lacks %q", want)
		}
	}
}

func TestADatabaseSessionThatCannotBeEndedAtALimitReachesTheMessage(t *testing.T) {
	for name, scenario := range map[string]struct {
		block   string
		session string
	}{
		"the save":       {block: "exec postgres pg_dump", session: UpdateDatabaseSaveApplicationName},
		"the migrations": {block: "run init", session: UpdateMigrationApplicationName},
	} {
		t.Run(name, func(t *testing.T) {
			updater, machine, docker, sha, distribution := installedForUpdateOver(t)
			docker.Block = blockOperation(scenario.block)
			docker.Answer = databaseSessionAnswers
			docker.Fail = func(operation string) error {
				if strings.Contains(operation, "pg_terminate_backend") {
					return errors.New("___probe___ permission denied")
				}
				return nil
			}

			_, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

			failure := assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "30 minutes")
			for _, want := range []string{"___probe___ permission denied", "may still run", "End by hand"} {
				if !strings.Contains(failure.Message, want) {
					t.Errorf("the message lacks %q: %s", want, failure.Message)
				}
			}
			if log := machine.read(t, updater.updateLogFile()); !strings.Contains(log, "pg_terminate_backend") || !strings.Contains(log, scenario.session) {
				t.Errorf("the update's log lacks the command to end the session %s: %s", scenario.session, log)
			}
		})
	}
}

func TestASessionStillOpenWhenTheCleanupEndsIsNotReportedAsEnded(t *testing.T) {
	updater, machine, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = blockOperation("run init")
	docker.Answer = func(operation string) string {
		if strings.Contains(operation, "count(*)") {
			return "1\n"
		}
		return "0\n"
	}

	elapsed, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	failure := assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "30 minutes")
	if !strings.Contains(failure.Message, "1 database sessions named "+UpdateMigrationApplicationName+" were still open") ||
		strings.Contains(failure.Message, "is gone") {
		t.Errorf("the message does not say the session is still open: %s", failure.Message)
	}
	if want := UpdateMigrationTimeout + UpdateLimitCleanupTimeout; elapsed != want {
		t.Errorf("the update ended after %s, want its limit plus the cleanup's: %s", elapsed, want)
	}
}

func TestWhenNoSessionWasLeftTheMessageSaysWhatWasChecked(t *testing.T) {
	for name, scenario := range map[string]struct {
		block string
		want  string
	}{
		"the save":       {block: "exec postgres pg_dump", want: "no database session of the save is left"},
		"the migrations": {block: "run init", want: "no database session of the migration is left"},
	} {
		t.Run(name, func(t *testing.T) {
			updater, machine, docker, sha, distribution := installedForUpdateOver(t)
			docker.Block = blockOperation(scenario.block)
			docker.Answer = func(string) string { return "0\n" }

			_, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

			failure := assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "30 minutes")
			if !strings.Contains(failure.Message, scenario.want) || strings.Contains(failure.Message, "session is gone") {
				t.Errorf("the message claims more than the check found, or lacks %q: %s", scenario.want, failure.Message)
			}
		})
	}
}

// TestASessionThatAppearsLateIsEndedToo: the database is asked to end the
// sessions on every round of the wait, not once.
func TestASessionThatAppearsLateIsEndedToo(t *testing.T) {
	updater, machine, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = blockOperation("run init")
	opened := 1
	docker.Answer = func(operation string) string {
		switch {
		case strings.Contains(operation, "count(*)"):
			// The first count still finds the session that appeared after the first end.
			defer func() { opened = 0 }()
			return fmt.Sprintf("%d\n", opened)
		case strings.Contains(operation, "pg_terminate_backend"):
			return "1\n"
		}
		return ""
	}

	_, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	failure := assertUpdateEndedAtItsLimit(t, updater, machine, docker, err, "30 minutes")
	ends := 0
	for _, call := range docker.Calls {
		if strings.Contains(call, "pg_terminate_backend") {
			ends++
		}
	}
	if ends != 2 || !strings.Contains(failure.Message, "its database session is gone") {
		t.Errorf("the sessions were asked to end %d times, want 2, and the message says: %s", ends, failure.Message)
	}
}

func TestTheSessionStatementsReachOnlyThisDatabase(t *testing.T) {
	for _, statement := range []string{endSessionsStatement("x"), countSessionsStatement("x")} {
		if !strings.Contains(statement, "datname = current_database()") {
			t.Errorf("the statement can reach another database: %s", statement)
		}
	}
}

// TestEachLimitHasItsOwnStableCode: the code is on the failure each phase
// answers. It is observable nowhere after that: the job's result (UpdateFailure
// and the status file) carries phase, cause and message, never the code.
func TestEachLimitHasItsOwnStableCode(t *testing.T) {
	for name, scenario := range map[string]struct {
		block string
		run   func(*Updater) error
		code  string
	}{
		"the download": {block: "pull", code: "image-download-limit-reached", run: func(u *Updater) error {
			return u.pullImages(context.Background(), Release{Name: "4.5.1"}, engine.Release{})
		}},
		"the save": {block: "exec postgres pg_dump", code: "database-save-limit-reached", run: func(u *Updater) error {
			return u.saveAndMigrateDatabase(context.Background(), Release{Name: "4.5.1"}, engine.Release{})
		}},
		"the migrations": {block: "run init", code: "migration-limit-reached", run: func(u *Updater) error {
			return u.saveAndMigrateDatabase(context.Background(), Release{Name: "4.5.1"}, engine.Release{})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			updater, _, docker, _ := installedForUpdate(t)
			updater.request = UpdateRequest{Release: "4.5.1", UpdateRequestID: testRequestID}
			docker.Block = blockOperation(scenario.block)
			docker.Answer = databaseSessionAnswers
			var err error
			synctest.Test(t, func(*testing.T) { err = scenario.run(updater) })

			var failure *Failure
			if !errors.As(err, &failure) || failure.Code != scenario.code || failure.IsExpected {
				t.Fatalf("want the unexpected failure %s, got %v", scenario.code, err)
			}
		})
	}
}

func TestAnOrdinaryMigrationFailureEndsNothing(t *testing.T) {
	updater, _, docker, sha := installedForUpdate(t)
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "run init") {
			return errors.New("___probe___ migration failed")
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed {
		t.Fatalf("want failed, got %v", err)
	}
	if docker.Ran("stop-run-once") || docker.Ran("pg_terminate_backend") {
		t.Errorf("something was ended after an ordinary failure: %q", docker.Calls)
	}
}

func TestUpdateWithinTheLimitsIsUnchanged(t *testing.T) {
	updater, machine, docker, sha, distribution := installedForUpdateOver(t)
	docker.Block = func(string) bool { return false }

	elapsed, err := updateInVirtualTime(t, updater, distribution, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	if err != nil {
		t.Fatal(err)
	}
	if elapsed != 0 {
		t.Errorf("an update with nothing slow took %s of virtual time", elapsed)
	}
	if status := readStatus(t, machine, updater.Layout); status.Phase != PhaseHealthy {
		t.Errorf("status %+v", status)
	}
	callOrder(t, docker, "pull", "run init", "start")
}

// TestTheInitStepNamesItsMigrationSession: the update job ends the migration's
// database session by an application name the init step sets; the two texts
// are one.
func TestTheInitStepNamesItsMigrationSession(t *testing.T) {
	source, err := os.ReadFile("../../../backend/control_plane/initialize.py")
	if err != nil {
		t.Fatal(err)
	}
	want := `MIGRATION_APPLICATION_NAME = "` + UpdateMigrationApplicationName + `"`
	if !strings.Contains(string(source), want) {
		t.Errorf("control_plane/initialize.py does not hold %s", want)
	}
}
