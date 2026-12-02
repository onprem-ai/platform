//go:build !windows

package controlplane

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// installedInTheInstallDirectory installs 4.5.0 the way releases before the
// data folder did, everything in the install directory, and answers an
// updater for 4.5.1, whose program keeps its data in the data folder.
func installedInTheInstallDirectory(t *testing.T) (*Updater, *testMachine, *engine.Fake, string) {
	t.Helper()
	installer, machine, docker, distribution := newTestInstaller(t)
	installer.Layout.Data = installer.Layout.Directory
	// A release before the data folder: its program keeps the data where it is.
	installer.Layout.DataFolder = installer.Layout.Directory
	first := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first}); err != nil {
		t.Fatal(err)
	}
	if !machine.Exists(filepath.Join(testDirectory, "secrets")) || !machine.Exists(filepath.Join(testDirectory, "state")) {
		t.Fatal("the install did not keep its data in the install directory")
	}
	docker.Calls = nil
	next := distribution.publish(t, "4.5.1")
	installer.Layout = machine.WhereTheDataIs(Layout{Directory: testDirectory})
	if installer.Layout.DataDirectory() != testDirectory {
		t.Fatalf("the data of this machine is in %s, want the install directory", installer.Layout.DataDirectory())
	}
	machine.withCompleteConfigFile(t, installer.Layout)
	updater := &Updater{Installer: installer, Now: func() time.Time { return time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC) }}
	return updater, machine, docker, next
}

func TestAnUpdateToTheFirstDataFolderReleaseMovesTheDataOutOfTheInstallDirectory(t *testing.T) {
	updater, machine, _, sha := installedInTheInstallDirectory(t)
	secret := machine.read(t, filepath.Join(testDirectory, "secrets", "postgres_password"))

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	data := (Layout{Directory: testDirectory}).DataDirectory()
	if updater.Layout.DataDirectory() != data {
		t.Fatalf("the update ends with the data in %s, want %s", updater.Layout.DataDirectory(), data)
	}
	for _, name := range InstallFolderEntries {
		if machine.Exists(filepath.Join(testDirectory, name)) {
			entries, _ := os.ReadDir(machine.Path(filepath.Join(testDirectory, name)))
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			t.Errorf("%s is still in the install directory: %v", name, names)
		}
	}
	if got := machine.read(t, filepath.Join(data, "secrets", "postgres_password")); got != secret {
		t.Error("the secret was not moved as it was")
	}
	if mode := machine.mode(t, filepath.Join(data, "secrets", "postgres_password")); mode.Perm() != 0o400 {
		t.Errorf("the secret's mode is %v after the move, want 0400", mode)
	}
	if !strings.Contains(machine.read(t, filepath.Join(data, "state", "installed-release", "release.json")), "4.5.1") {
		t.Error("the installed release is not recorded in the data folder")
	}
	if !strings.Contains(machine.read(t, filepath.Join(data, "config.generated.env")), "CONTROL_PLANE_DATA_DIRECTORY="+data+"\n") {
		t.Error("the compose variables do not name the data folder")
	}
}

func TestAnUpdateThatGoesBackMovesTheDataBackIntoTheInstallDirectory(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	starts := 0
	docker.Fail = func(command string) error {
		if strings.Contains(command, "start") {
			starts++
			if starts == 1 {
				return errors.New("___probe___ backend unhealthy")
			}
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseRolledBack {
		t.Fatalf("want rolled back, got %v", err)
	}
	for _, name := range []string{"secrets", "state", "config.generated.env"} {
		if !machine.Exists(filepath.Join(testDirectory, name)) {
			t.Errorf("%s is not back in the install directory", name)
		}
	}
	if updater.Layout.DataDirectory() != testDirectory {
		t.Errorf("the update ends with the data in %s, want the install directory", updater.Layout.DataDirectory())
	}
	if !strings.Contains(machine.read(t, filepath.Join(testDirectory, "state", "update-status.json")), "rolled-back") {
		t.Error("the outcome is not where the release before reads it")
	}
}

func TestAFailedUpdateBeforeTheSwitchMovesTheDataBack(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	docker.Fail = func(command string) error {
		if strings.HasPrefix(command, "pull") {
			return errors.New("___probe___ registry unreachable")
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})
	if err == nil || !strings.Contains(err.Error(), "___probe___ registry unreachable") {
		t.Fatalf("want the update to stop at the download, got %v", err)
	}
	if !machine.Exists(filepath.Join(testDirectory, "secrets")) || machine.Exists(filepath.Join((Layout{Directory: testDirectory}).DataDirectory(), "secrets")) {
		t.Errorf("the data is not back in the install directory (install directory: %t, data folder: %t, layout %s): %v", machine.Exists(filepath.Join(testDirectory, "secrets")), machine.Exists(filepath.Join((Layout{Directory: testDirectory}).DataDirectory(), "secrets")), updater.Layout.DataDirectory(), err)
	}
}

func TestAMoveThatFindsAFileInBothFoldersMovesNothing(t *testing.T) {
	machine := newTestMachine(t)
	layout := Layout{Directory: testDirectory}
	for path, content := range map[string]string{
		filepath.Join(testDirectory, "config.generated.env"):            "A=1\n",
		filepath.Join(testDirectory, "secrets", "session_key"):          "___probe___\n",
		filepath.Join(layout.DataDirectory(), "secrets", "session_key"): "___probe___ other\n",
	} {
		if err := machine.Directory(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := machine.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := machine.MoveDataOutOfInstallDirectory(layout); err == nil || !strings.Contains(err.Error(), "session_key exists in both folders") {
		t.Fatalf("want the refusal naming the file, got %v", err)
	}
	if !machine.Exists(filepath.Join(testDirectory, "config.generated.env")) || machine.Exists(layout.EnvironmentFile()) {
		t.Error("what was moved before the refusal was not moved back")
	}
}

func TestARefusedUpdateWritesItsReasonAndChangesNothing(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	updater.Refusal = "___probe___ the data folder is not mounted"

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Cause != CauseExpected || !strings.Contains(failure.Message, "___probe___ the data folder is not mounted") {
		t.Fatalf("want the expected refusal, got %v", err)
	}
	if !strings.Contains(machine.read(t, filepath.Join(testDirectory, "state", "update-status.json")), "___probe___ the data folder is not mounted") {
		t.Error("the refusal is not where the running release reads the update's outcome")
	}
	if len(docker.Calls) != 0 || !machine.Exists(filepath.Join(testDirectory, "secrets")) {
		t.Errorf("the refused update changed something: %v", docker.Calls)
	}
}

// fileOfTheReleaseBefore is config.generated.env as 5.7.1 wrote it on a
// machine installed with 5.6.0 and no administrator's config file: no line for
// the data folder, and the machine trust store's empty stand-in named by its
// path in the install directory.
func fileOfTheReleaseBefore() string {
	return "CONTROL_PLANE_INSTALL_DIRECTORY=" + testDirectory + "\n" +
		"DISTRIBUTION_BASE_URL=https://___probe___.example\n" +
		"UPDATE_JOB_EXTRA_HOSTS=\n" +
		"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.10\n" +
		"TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT=10.0.0.10\n" +
		"INFERENCE_PORT=443\nCONTROL_PLANE_PORT=3443\n" +
		"CONTAINER_ENGINE=docker\nCONTAINER_ENGINE_SOCKET=\n" +
		"TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY=/etc/onprem-ai/trusted-certificate-authorities\n" +
		"MACHINE_TRUST_STORE_DIRECTORY=" + testDirectory + "/state/no-machine-trust-store\nMACHINE_TRUST_STORE_FILE=\n"
}

// TestAnUpdateWithoutAConfigFileWritesTheComposeVariablesWhole is the update
// of platform-a6a1 (5.6.0, then 5.7.1, no config.env) that 5.8.0-rc.1 refused:
// the update job writes config.generated.env whole, with the folder the data
// belongs in and the settings in effect, whatever lines the file before had.
func TestAnUpdateWritesTheComposeVariablesWhole(t *testing.T) {
	updater, machine, _, sha := installedInTheInstallDirectory(t)
	updater.InJob = true
	writeMachineFile(t, machine.Machine, filepath.Join(testDirectory, "config.generated.env"), fileOfTheReleaseBefore())
	machine.withCompleteConfigFile(t, updater.Layout)

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	home := (Layout{Directory: testDirectory}).Home()
	written := machine.read(t, filepath.Join(home, "config.generated.env"))
	for _, want := range []string{
		"CONTROL_PLANE_DATA_DIRECTORY=" + home + "\n",
		"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.10\n",
		"TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT=10.0.0.10\n",
		"CONTROL_PLANE_PORT=3443\n",
		"DISTRIBUTION_BASE_URL=https://___probe___.example\n",
	} {
		if !strings.Contains(written, want) {
			t.Errorf("config.generated.env lacks %q:\n%s", want, written)
		}
	}
	if strings.Contains(written, "no-machine-trust-store") {
		t.Errorf("config.generated.env names the empty stand-in by a path, which the move made wrong:\n%s", written)
	}
}

// TestAnUpdateThatGoesBackPutsTheGeneratedFilesBackUnchanged: the generated
// files belong to the release that wrote them; the release before starts
// again with its own, byte for byte.
func TestAnUpdateThatGoesBackPutsTheGeneratedFilesBackUnchanged(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	updater.InJob = true
	writeMachineFile(t, machine.Machine, filepath.Join(testDirectory, "config.generated.env"), fileOfTheReleaseBefore())
	machine.withCompleteConfigFile(t, updater.Layout)
	before := map[string]string{}
	for _, name := range []string{"config.generated.env", "backend.generated.env", "machine-identity.generated.env"} {
		before[name] = machine.read(t, filepath.Join(testDirectory, name))
	}
	starts := 0
	docker.Fail = func(command string) error {
		if strings.Contains(command, "start") {
			starts++
			if starts == 1 {
				return errors.New("___probe___ backend unhealthy")
			}
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseRolledBack {
		t.Fatalf("want rolled back, got %v", err)
	}
	for name, content := range before {
		if got := machine.read(t, filepath.Join(testDirectory, name)); got != content {
			t.Errorf("%s is not as the release before wrote it:\ngot:\n%s\nwant:\n%s", name, got, content)
		}
	}
}

// TestAFailedUpdateBeforeTheSwitchPutsTheGeneratedFilesBack: "nothing was
// changed" holds for the generated files too.
func TestAFailedUpdateBeforeTheSwitchPutsTheGeneratedFilesBack(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	updater.InJob = true
	writeMachineFile(t, machine.Machine, filepath.Join(testDirectory, "config.generated.env"), fileOfTheReleaseBefore())
	machine.withCompleteConfigFile(t, updater.Layout)
	docker.Fail = func(command string) error {
		if strings.HasPrefix(command, "pull") {
			return errors.New("___probe___ registry unreachable")
		}
		return nil
	}

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err == nil {
		t.Fatal("want the update to stop at the download")
	}
	if got := machine.read(t, filepath.Join(testDirectory, "config.generated.env")); got != fileOfTheReleaseBefore() {
		t.Errorf("config.generated.env changed:\n%s", got)
	}
}

// TestAMoveBackThatFailsLeavesTheNewReleasesFiles: the generated files of the
// release before go back only beside its data; data that could not be moved
// back keeps the new release's files.
func TestAMoveBackThatFailsLeavesTheNewReleasesFiles(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	updater.InJob = true
	writeMachineFile(t, machine.Machine, filepath.Join(testDirectory, "config.generated.env"), fileOfTheReleaseBefore())
	machine.withCompleteConfigFile(t, updater.Layout)
	docker.Fail = func(command string) error {
		if strings.HasPrefix(command, "pull") {
			// Something writes into the install directory meanwhile: the
			// move back finds the entry in both folders and moves nothing.
			writeMachineFile(t, machine.Machine, filepath.Join(testDirectory, "secrets", "postgres_password"), "___probe___\n")
			return errors.New("___probe___ registry unreachable")
		}
		return nil
	}

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err == nil {
		t.Fatal("want the update to stop")
	}
	home := (Layout{Directory: testDirectory}).Home()
	if !machine.Exists(filepath.Join(home, "secrets", "postgres_password")) {
		t.Fatal("the move back succeeded; this test needs it to fail")
	}
	{
		for _, name := range []string{".env", "settings.env", "machine.env"} {
			if machine.Exists(filepath.Join(home, name)) {
				t.Errorf("%s of the release before was written beside the data it cannot read", name)
			}
		}
		if machine.Exists(filepath.Join(home, "config.generated.env")) &&
			strings.Contains(machine.read(t, filepath.Join(home, "config.generated.env")), "no-machine-trust-store") {
			t.Error("the release before's config.generated.env was put beside the moved data")
		}
	}
}

// theReleaseBefore is the layout the programs of a release before the data
// folder have: everything in the install directory, the lock in its state/.
func theReleaseBefore() Layout {
	return Layout{Directory: testDirectory, Data: testDirectory, DataFolder: testDirectory}
}

// keeperOfTheReleaseBefore makes every engine command of the update a moment
// at which the keeper of the release before starts a repair round: it takes
// the lock where that release keeps it. It answers the commands at which the
// keeper got the lock.
func keeperOfTheReleaseBefore(t *testing.T, machine *testMachine, docker *engine.Fake, fail func(command string) error) *[]string {
	t.Helper()
	var got []string
	docker.Fail = func(command string) error {
		lock, held, err := machine.TryLock(theReleaseBefore(), LockHolder{Command: "onprem-ai-ctl run (repair round)"})
		if err != nil {
			t.Errorf("the keeper of the release before could not ask for the lock: %v", err)
		}
		if held {
			got = append(got, command)
			lock.Release()
		}
		if fail != nil {
			return fail(command)
		}
		return nil
	}
	return &got
}

// The keeper on the host is the release before's until the update places the
// new program. It takes the lock in the install directory's state/. 5.8.0-rc.2
// moved that file away with the data: the keeper made a new one, took it, and
// started the release before while the update started the new one.
func TestAnUpdateThatMovesTheDataKeepsTheLockOfTheReleaseBefore(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	got := keeperOfTheReleaseBefore(t, machine, docker, nil)

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	if len(docker.Calls) == 0 {
		t.Fatal("the update ran no engine command; this test needs them")
	}
	if len(*got) > 0 {
		t.Errorf("the keeper of the release before took the lock during the update, at %d commands, first %q", len(*got), (*got)[0])
	}
	if machine.Exists(filepath.Join(testDirectory, "state")) {
		t.Error("state/ is still in the install directory after the update")
	}
	data := (Layout{Directory: testDirectory}).DataDirectory()
	if !machine.Exists(filepath.Join(data, "state", "update-status.json")) {
		t.Error("the update's status is not in the data folder")
	}
}

func TestAnUpdateThatGoesBackKeepsTheLockOfTheReleaseBeforeUntilItEnds(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	starts := 0
	got := keeperOfTheReleaseBefore(t, machine, docker, func(command string) error {
		if strings.Contains(command, "start") {
			starts++
			if starts == 1 {
				return errors.New("___probe___ backend unhealthy")
			}
		}
		return nil
	})

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseRolledBack {
		t.Fatalf("want rolled back, got %v", err)
	}
	if starts < 2 {
		t.Fatal("the release before was not started again; this test needs it")
	}
	if len(*got) > 0 {
		t.Errorf("the keeper of the release before took the lock during the update, at %d commands, first %q", len(*got), (*got)[0])
	}
	if machine.Exists(filepath.Join((Layout{Directory: testDirectory}).DataDirectory(), "state")) {
		t.Error("state/ is still in the data folder: the next update would look for the data there")
	}
	if !strings.Contains(machine.read(t, filepath.Join(testDirectory, "state", "update-status.json")), "rolled-back") {
		t.Error("the outcome is not where the release before reads it")
	}
	// The update ended: the keeper of the release before works again.
	lock, held, err := machine.TryLock(theReleaseBefore(), LockHolder{Command: "onprem-ai-ctl run (repair round)"})
	if err != nil || !held {
		t.Fatalf("the keeper of the release before cannot take the lock after the update ended (held %t): %v", held, err)
	}
	lock.Release()
}

func TestAFailedUpdateBeforeTheSwitchKeepsTheLockOfTheReleaseBefore(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	got := keeperOfTheReleaseBefore(t, machine, docker, func(command string) error {
		if strings.HasPrefix(command, "pull") {
			return errors.New("___probe___ registry unreachable")
		}
		return nil
	})

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err == nil {
		t.Fatal("want the update to stop at the download")
	}
	if len(*got) > 0 {
		t.Errorf("the keeper of the release before took the lock during the update, at %d commands, first %q", len(*got), (*got)[0])
	}
	if !machine.Exists(filepath.Join(testDirectory, "state", "installed-release", "release.json")) {
		t.Error("the installed release's record is not back in the install directory")
	}
	lock, held, err := machine.TryLock(theReleaseBefore(), LockHolder{Command: "onprem-ai-ctl run (repair round)"})
	if err != nil || !held {
		t.Fatalf("the keeper of the release before cannot take the lock after the update ended (held %t): %v", held, err)
	}
	lock.Release()
}

// An update that was ended (the machine restarted) after it moved the data
// leaves the lock file of the release before in the install directory, and
// that release's keeper on the machine, which takes it. The next update finds
// the data moved: it takes that lock too.
func TestAnUpdateAfterAnEndedOneTakesTheLockLeftInTheInstallDirectory(t *testing.T) {
	updater, machine, docker, sha := installedInTheInstallDirectory(t)
	home := Layout{Directory: testDirectory}
	if _, err := machine.MoveDataOutOfInstallDirectory(home); err != nil {
		t.Fatal(err)
	}
	if !machine.Exists(theReleaseBefore().LockFile()) {
		t.Fatal("the move did not leave the lock file in the install directory")
	}
	// The keeper of the release before ran a round meanwhile: its record.
	writeMachineFile(t, machine.Machine, filepath.Join(testDirectory, "state", "keeper.json"), "{}\n")
	updater.Layout = machine.WhereTheDataIs(Layout{Directory: testDirectory})
	if updater.Layout.DataDirectory() != home.DataDirectory() {
		t.Fatalf("the data of this machine is in %s, want the data folder", updater.Layout.DataDirectory())
	}
	var log strings.Builder
	updater.Log = &log
	got := keeperOfTheReleaseBefore(t, machine, docker, nil)

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	if len(*got) > 0 {
		t.Errorf("the keeper of the release before took the lock during the update, at %d commands, first %q", len(*got), (*got)[0])
	}
	if machine.Exists(theReleaseBefore().LockFile()) {
		t.Error("the lock file of the release before is still in the install directory")
	}
	if !machine.Exists(filepath.Join(testDirectory, "state", "keeper.json")) {
		t.Error("the update removed a file from the install directory that it did not put there")
	}
	if !strings.Contains(log.String(), filepath.Join(testDirectory, "state")+" was not removed") {
		t.Errorf("the update's log does not name the folder it left:\n%s", log.String())
	}
}

// An install of the release the machine has, by the program that keeps the
// data in the data folder, moves the data as an update does.
func TestAnInstallOverDataInTheInstallDirectoryKeepsTheLockOfTheReleaseBefore(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	installer.Layout = theReleaseBefore()
	sha := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	docker.Calls = nil
	installer.Layout = machine.WhereTheDataIs(Layout{Directory: testDirectory})
	if installer.Layout.DataDirectory() != testDirectory {
		t.Fatalf("the data of this machine is in %s, want the install directory", installer.Layout.DataDirectory())
	}
	got := keeperOfTheReleaseBefore(t, machine, docker, nil)

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}

	if len(docker.Calls) == 0 {
		t.Fatal("the install ran no engine command; this test needs them")
	}
	if len(*got) > 0 {
		t.Errorf("the keeper of the release before took the lock during the install, at %d commands, first %q", len(*got), (*got)[0])
	}
	if machine.Exists(filepath.Join(testDirectory, "state")) {
		t.Error("state/ is still in the install directory after the install")
	}
	if !machine.Exists(filepath.Join((Layout{Directory: testDirectory}).DataDirectory(), "state", "installed-release", "release.json")) {
		t.Error("the installed release's record is not in the data folder")
	}
}

// TestEveryStartAfterAMoveRecreatesTheContainers: compose does not count a
// secret file's path when it compares a container with the release, so after
// the move it would keep a container whose files are in the old place
// ("Could not find the file / in container", 5.8.0-rc.2 and rc.4 on
// platform-a6a1). The new release's start recreates them all.
func TestEveryStartAfterAMoveRecreatesTheContainers(t *testing.T) {
	updater, _, docker, sha := installedInTheInstallDirectory(t)

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}
	var starts []string
	for _, call := range docker.Calls {
		if strings.HasPrefix(call, "start") {
			starts = append(starts, call)
		}
	}
	if len(starts) == 0 {
		t.Fatalf("no start: %v", docker.Calls)
	}
	for _, start := range starts {
		if !strings.Contains(start, "(recreate)") {
			t.Errorf("%q after the move keeps containers that name the install directory", start)
		}
	}
}

// TestTheWayBackAfterAMoveRecreatesTheContainers: the containers the new
// release started name the data folder; the database put-back and the release
// before's start recreate them.
func TestTheWayBackAfterAMoveRecreatesTheContainers(t *testing.T) {
	updater, _, docker, sha := installedInTheInstallDirectory(t)
	starts := 0
	docker.Fail = func(command string) error {
		if strings.HasPrefix(command, "start") {
			starts++
			if starts == 1 {
				return errors.New("___probe___ backend unhealthy")
			}
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseRolledBack {
		t.Fatalf("want rolled back, got %v", err)
	}
	var back []string
	seenFailure := false
	for _, call := range docker.Calls {
		if !strings.HasPrefix(call, "start") {
			continue
		}
		if !seenFailure {
			seenFailure = true
			continue
		}
		back = append(back, call)
	}
	if len(back) == 0 {
		t.Fatalf("no start on the way back: %v", docker.Calls)
	}
	for _, start := range back {
		if !strings.Contains(start, "(recreate)") {
			t.Errorf("%q on the way back keeps containers that name the data folder", start)
		}
	}
}
