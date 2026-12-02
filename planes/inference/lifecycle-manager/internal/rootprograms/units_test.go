package rootprograms

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRunWritesTheReleaseUnitsAndReloadsTheServiceManagerBeforeRestartingWhatRunsAsRoot(t *testing.T) {
	trial, distribution := newInstallTestRoot(t, "3.2.0")

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want an install that answered; the download service saw %v",
			err, distribution.requestsServed())
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeInstalled {
		t.Fatalf("outcome = %q, message = %q, want %q", written.Outcome, written.Message, outcomeInstalled)
	}

	// The units the release describes are on the machine, rendered by the installer
	// code this build carries: the request the inference node wrote is what the
	// watcher waits for, and the program this run installed is what starts.
	watcher := trial.readUnit(trial.layout.RootProgramsPathUnitFile)
	for _, want := range []string{
		"PathChanged=" + trial.layout.RootProgramsRequestFile,
		"Unit=onprem-ai-root-programs.service",
	} {
		if !strings.Contains(watcher, want) {
			t.Fatalf("the run wrote a watcher that lacks %q, so the request would never be answered by the next release:\n%s",
				want, watcher)
		}
	}
	updater := trial.readUnit(trial.layout.RootProgramsUnitFile)
	for _, want := range []string{
		"ExecStart=" + trial.layout.RootProgram(selfUpdateProgram),
		"OnFailure=" + filepath.Base(trial.layout.RootProgramsPreviousUnitFile),
	} {
		if !strings.Contains(updater, want) {
			t.Fatalf("the run wrote its own unit without %q, which is the line that makes the next release runnable:\n%s",
				want, updater)
		}
	}
	// The two services that run as root are restarted onto the programs installed
	// above, and the service manager has read their units first.
	for _, path := range []string{trial.layout.AdmissionControlUnitFile, trial.layout.IdentityUnitFile} {
		if _, err := os.Stat(trial.path(path)); err != nil {
			t.Fatalf("the unit of a service that runs as root, %s, was not written by the run: %v", path, err)
		}
	}
	want := [][]string{
		{"systemctl", "daemon-reload"},
		{"systemctl", "restart", filepath.Base(trial.layout.AdmissionControlUnitFile)},
		{"systemctl", "restart", filepath.Base(trial.layout.IdentityUnitFile)},
		// The watcher of a root program the release may have brought is
		// started; enabling one that runs changes nothing. So is the unit that
		// prepares the directories the node's containers read.
		{"systemctl", "enable", "--now", filepath.Base(trial.layout.DirectoryPreparationPathUnitFile)},
		{"systemctl", "enable", "--now", filepath.Base(trial.layout.ContainerDirectoriesUnitFile)},
		// And the unit that hands the newest kdump kernel log to the node.
		{"systemctl", "enable", "--now", filepath.Base(trial.layout.CrashKernelLogUnitFile)},
	}
	asked := trial.runner.serviceManagerCommands()
	if len(asked) != len(want) {
		t.Fatalf("the run asked the service manager %v, want %v: the reload comes first, the two services that run as "+
			"root are all it restarts, and the directory preparation's watcher is started", asked, want)
	}
	for index, one := range want {
		if !slices.Equal(asked[index], one) {
			t.Fatalf("the service manager was asked %v as its %dth command, want %v", asked[index], index+1, one)
		}
	}

	// The answer names the services it restarted: an operator reading the update
	// sees which services are now running the new programs.
	for _, unit := range restartedRootServices(trial.layout) {
		if !strings.Contains(written.Message, unit) {
			t.Fatalf("the answer (%q) does not name %s among the services it restarted", written.Message, unit)
		}
	}
}

func TestRunNeitherRestartsNorRewritesTheInferenceNodesOwnService(t *testing.T) {
	// Which version of the inference node runs, and when its models stop, is the
	// account it runs as. A root program restarting it, or rewriting the unit it is
	// started from, would take that decision away on the way to installing a few
	// programs (docs/architecture/inference-node-root-program-updates.md, step 6).
	trial, _ := newInstallTestRoot(t, "3.2.0")

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the install answered", err)
	}

	own := filepath.Base(trial.layout.ServiceFile)
	for _, command := range trial.runner.everyCommand() {
		if strings.Contains(command, own) || strings.Contains(command, trial.layout.ServiceLabel) {
			t.Fatalf("the run asked the machine to run %q, which reaches the inference node's own service", command)
		}
	}
	if _, err := os.Lstat(trial.path(trial.layout.ServiceFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the inference node's own unit %s was written by a run that installs programs (%v)",
			trial.layout.ServiceFile, err)
	}
}

func TestRunAnswersFailedWhenTheServiceManagerWillNotRestartTheServicesThatRunAsRoot(t *testing.T) {
	// The programs are on the machine and the units are written, so what stopped is
	// one service manager refusing one restart. That is a failure of this request,
	// not an install: the services are running versions the answer must not claim
	// they are not, and systemctl's own words are the reason an operator acts on.
	trial, _ := newInstallTestRoot(t, "3.2.0")
	const refusal = "Job for onprem-ai-container-admission-control.service failed because the control process exited with error code."
	trial.runner.restartRefusal = refusal

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want a failed restart answered in the result file rather than a run with no answer", err)
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want %q: the services are still running the versions they started with",
			written.Outcome, outcomeFailed)
	}
	for _, want := range []string{
		refusal,
		"systemctl restart " + strings.Join(restartedRootServices(trial.layout), " "),
		"--if-installed reinstall",
	} {
		if !strings.Contains(written.Message, want) {
			t.Fatalf("the reason (%q) lost %q, which is what the operator needs to finish what this run started",
				written.Message, want)
		}
	}
	// The programs and the release behind them stay: they really are installed, and
	// the record is what makes an older release refused afterwards whatever the
	// services are doing.
	for _, name := range programNames() {
		if _, err := os.Lstat(trial.path(trial.layout.RootProgram(name))); err != nil {
			t.Fatalf("%s is not installed although the reason says the programs are in place: %v", name, err)
		}
	}
	if got := trial.recordBody(); !strings.Contains(got, `"release":"3.2.0"`) {
		t.Fatalf("the record of the installed release is %s, want it to name the release whose programs are in place", got)
	}
	// The units that were written are still there: a later run of this release has
	// the same ones to put down again, and a half-written unit would be a service
	// the manager refuses to load at all.
	trial.readUnit(trial.layout.RootProgramsUnitFile)
}

// The units an update writes are the release's: the version of this program that
// runs the update is the one installed before it, so it asks the version it has just
// put in place to write them (--write-units). A unit the release changes reaches the
// machine in the same update, not the next one (found on host-a and host-b: a
// unit fix arrived one update late).
func TestRunHasTheInstalledVersionWriteTheUnits(t *testing.T) {
	trial, _ := newInstallTestRoot(t, "3.2.0")
	marker := "# ___probe___ written by the release's own version\n"
	trial.runner.writeUnits = func() error {
		unit := trial.path(trial.layout.RootProgramsUnitFile)
		if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
			return err
		}
		return os.WriteFile(unit, []byte(marker), 0o644)
	}
	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeInstalled {
		t.Fatalf("outcome = %q, message = %q, want %q", written.Outcome, written.Message, outcomeInstalled)
	}
	if got := trial.readUnit(trial.layout.RootProgramsUnitFile); got != marker {
		t.Fatalf("the root updater's unit is not the one the installed version wrote:\n%s", got)
	}
	var asked []string
	for _, line := range trial.runner.everyCommand() {
		if strings.HasSuffix(line, writeUnitsFlag) {
			asked = append(asked, line)
		}
	}
	if want := trial.path(trial.layout.RootProgram(selfUpdateProgram)) + " " + writeUnitsFlag; len(asked) != 1 || asked[0] != want {
		t.Fatalf("the run asked %v to write the units, want the installed version once: %q", asked, want)
	}
	// The reload and restarts still follow, after the units are written.
	commands := trial.runner.everyCommand()
	writeAt := slices.IndexFunc(commands, func(line string) bool { return strings.HasSuffix(line, writeUnitsFlag) })
	reloadAt := slices.Index(commands, "systemctl daemon-reload")
	if writeAt < 0 || reloadAt < writeAt {
		t.Fatalf("the units were not written before the service manager reloaded them: %v", commands)
	}
}

// A release's version of this program from before --write-units existed refuses it;
// the running version writes the units itself, says so in its log, and the update
// is installed: the units are then the release's at the next update.
func TestRunWritesTheUnitsItselfWhenTheInstalledVersionCannot(t *testing.T) {
	trial, _ := newInstallTestRoot(t, "3.2.0")
	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeInstalled {
		t.Fatalf("outcome = %q, message = %q, want %q", written.Outcome, written.Message, outcomeInstalled)
	}
	if updater := trial.readUnit(trial.layout.RootProgramsUnitFile); !strings.Contains(updater, "ExecStart="+trial.layout.RootProgram(selfUpdateProgram)) {
		t.Fatalf("the run did not write the root updater's unit itself:\n%s", updater)
	}
	said := strings.Join(trial.said, "\n")
	for _, want := range []string{"did not write the service units", "flag provided but not defined: -write-units", "at the next update"} {
		if !strings.Contains(said, want) {
			t.Fatalf("the run's log does not say %q:\n%s", want, said)
		}
	}
}

// TestWriteUnitsStartsTheWatcherOfAProgramTheEarlierUpdaterDidNotKnow is the
// update from 5.5: the 5.5 root updater installs directory-preparation from
// the release's set and asks the new version to write the units, then reloads
// and restarts only the two services it knows. The new version's write-units
// step is the one place the new program's watcher can start, so it starts it
// there; a second run, with the watcher enabled, asks the service manager
// nothing.
func TestWriteUnitsStartsTheWatcherOfAProgramTheEarlierUpdaterDidNotKnow(t *testing.T) {
	trial := newTestRoot(t)
	// The record a 5.5 root updater writes: its release and the set it installed.
	trial.writeFile(trial.layout.RootProgramsRecordFile, `{"release":"5.5.0","installed":{"programs":["container-admission-control","update-root-programs"],`+
		`"units":["onprem-ai-container-admission-control.service","onprem-ai-machine-identity.service","onprem-ai-root-programs-previous.service",`+
		`"onprem-ai-root-programs.path","onprem-ai-root-programs.service"]}}`+"\n", 0o600)
	trial.writeFile(trial.layout.RootProgram("directory-preparation"), "___probe___ directory preparation", 0o755)

	if err := WriteUnits(trial.deps); err != nil {
		t.Fatalf("WriteUnits() = %v", err)
	}
	watcher := filepath.Base(trial.layout.DirectoryPreparationPathUnitFile)
	containerDirectories := filepath.Base(trial.layout.ContainerDirectoriesUnitFile)
	crashKernelLog := filepath.Base(trial.layout.CrashKernelLogUnitFile)
	want := [][]string{{"systemctl", "daemon-reload"}, {"systemctl", "enable", "--now", watcher},
		{"systemctl", "enable", "--now", containerDirectories}, {"systemctl", "enable", "--now", crashKernelLog}}
	asked := trial.runner.serviceManagerCommands()
	if len(asked) != len(want) {
		t.Fatalf("the run asked the service manager %v, want %v", asked, want)
	}
	for index := range want {
		if strings.Join(asked[index], " ") != strings.Join(want[index], " ") {
			t.Fatalf("the run asked the service manager %v, want %v", asked, want)
		}
	}

	// The service manager's links for the enabled units, as enable leaves them:
	// the watcher for boot, the container directories unit for the node's start.
	trial.writeFile(filepath.Join(filepath.Dir(trial.layout.DirectoryPreparationPathUnitFile), "multi-user.target.wants", watcher), "", 0o644)
	trial.writeFile(filepath.Join(filepath.Dir(trial.layout.ContainerDirectoriesUnitFile),
		filepath.Base(trial.layout.ServiceFile)+".wants", containerDirectories), "", 0o644)
	trial.writeFile(filepath.Join(filepath.Dir(trial.layout.CrashKernelLogUnitFile),
		filepath.Base(trial.layout.ServiceFile)+".wants", crashKernelLog), "", 0o644)
	before := len(trial.runner.serviceManagerCommands())
	if err := WriteUnits(trial.deps); err != nil {
		t.Fatalf("a second WriteUnits() = %v", err)
	}
	if again := trial.runner.serviceManagerCommands()[before:]; len(again) != 0 {
		t.Fatalf("a second run with the watcher enabled asked the service manager %v, want nothing", again)
	}
}
