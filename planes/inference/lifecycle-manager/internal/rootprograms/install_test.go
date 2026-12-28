package rootprograms

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
)

// newInstallTestRoot is one machine set up to answer a real request: the request the
// inference node wrote for one release, the configuration file naming the fake
// download service for it, a command runner that says a staged new version starts, and
// no SELinux. The answer that produces installs the release, so a test that wants a
// failure changes one fact of this machine first.
func newInstallTestRoot(t *testing.T, release string) (*testRoot, *fakeDistribution) {
	t.Helper()
	trial := newTestRoot(t)
	distribution := newFakeDistribution(t, release)
	trial.deps.HTTP = distribution.client()
	trial.writeConfiguration(distribution.configuration())
	trial.writeRequestForRelease(release)
	return trial, distribution
}

// programNames are the programs that run as root, in the order a run installs them.
// These tests read them from the same list the run reads, so a release that gains a
// program is a test that notices rather than one that quietly stops checking it.
func programNames() []string { return slices.Sorted(maps.Keys(updater.RootPrograms)) }

func TestRunRefusesAReleaseOlderThanTheOneThisMachineRecorded(t *testing.T) {
	trial := newTestRoot(t)
	distribution := newFakeDistribution(t, "3.1.0")
	trial.deps.HTTP = distribution.client()
	trial.writeConfiguration(distribution.configuration())
	trial.writeRecord("3.2.0")
	trial.writeRequestForRelease("3.1.0")

	// A refusal is an answer, so the run ends well.
	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the refusal answered rather than a run with no answer", err)
	}

	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeRefused {
		t.Fatalf("outcome = %q, want %q", written.Outcome, outcomeRefused)
	}
	// The reason an operator reads names both releases: the one asked for and the one
	// this machine is already running.
	for _, want := range []string{"3.1.0", "3.2.0"} {
		if !strings.Contains(written.Message, want) {
			t.Fatalf("the refusal (%q) does not name release %s", written.Message, want)
		}
	}
	if written.Release.Exact() != "3.1.0" {
		t.Fatalf("the answer lost the release the request named: %q", written.Release.Exact())
	}
	// The refusal is decided from the record alone: nothing was downloaded to find it
	// out, and nothing was written to the directory only root may write.
	if served := distribution.requestsServed(); len(served) != 0 {
		t.Fatalf("a refused request still downloaded %v from the download service", served)
	}
	if _, err := os.Lstat(trial.path(trial.layout.LibexecDirectory)); !os.IsNotExist(err) {
		t.Fatalf("root's program directory appeared for a refused request (%v)", err)
	}
	if body := trial.recordBody(); !strings.Contains(body, "3.2.0") {
		t.Fatalf("the record of what is installed changed over a refused request: %s", body)
	}
}

func TestRunInstallsTheReleaseAlreadyRecordedOnThisMachine(t *testing.T) {
	// The same release is not an older one: a request naming what is already
	// installed is a repair, and it installs.
	trial, distribution := newInstallTestRoot(t, "3.2.0")
	trial.writeRecord("3.2.0")

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want a request for the release already installed to install it again; "+
			"the download service saw %v", err, distribution.requestsServed())
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeInstalled {
		t.Fatalf("outcome = %q, message = %q, want %q", written.Outcome, written.Message, outcomeInstalled)
	}
}

func TestRunInstallsNothingForARequestThatHasItsAnswer(t *testing.T) {
	trial, _ := newInstallTestRoot(t, "3.2.0")
	const before = "#!/bin/sh\necho the version before the update\n"
	trial.writeRootProgram(selfUpdateProgram, before)
	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatal(err)
	}
	_, answer := trial.readWrittenResult()
	commands := len(trial.runner.everyCommand())

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the second run of an answered request to end well", err)
	}
	if got := trial.readKeptRootProgram(selfUpdateProgram); got != before {
		t.Fatalf("the kept previous version of %s was replaced:\n%s", selfUpdateProgram, got)
	}
	if again := trial.runner.everyCommand()[commands:]; len(again) != 0 {
		t.Fatalf("the second run started %v, want no command", again)
	}
	if _, now := trial.readWrittenResult(); now != answer {
		t.Fatalf("the second run changed the answer:\n%s", now)
	}
}

func TestRunFailsWhenTheManifestDoesNotMatchTheDigestPublishedBesideIt(t *testing.T) {
	trial, distribution := newInstallTestRoot(t, "3.2.0")
	distribution.tamperWithManifest()

	// An install that could not be carried out is an answer too: the inference node is
	// waiting on this file, and a run that ended without one would leave it waiting
	// for a timeout instead of reading why.
	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the failure answered in the result file", err)
	}

	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want %q", written.Outcome, outcomeFailed)
	}
	// The reason is the whole reason the manifest check gave, with both digests in it:
	// what the published digest said and what the served file hashed to. Without them
	// the message says something is wrong without saying what.
	for _, want := range []string{"manifest", distribution.publishedDigest, "does not match"} {
		if !strings.Contains(written.Message, want) {
			t.Fatalf("the reason an operator reads (%q) lost the detail of the mismatch (%q)", written.Message, want)
		}
	}
	if written.RequestID != probeRequestID {
		t.Fatalf("the answer does not name the request it answers: %q", written.RequestID)
	}
	if _, err := os.Lstat(trial.path(trial.layout.LibexecDirectory)); !os.IsNotExist(err) {
		t.Fatalf("root's program directory appeared for a release that failed its manifest check (%v)", err)
	}
	if trial.recordIsThere() {
		t.Fatalf("the run recorded a release it did not install:\n%s", trial.recordBody())
	}
}

func TestRunFailsWhenTheBuildDoesNotMatchTheDigestTheManifestPublishes(t *testing.T) {
	trial, distribution := newInstallTestRoot(t, "3.2.0")
	distribution.tamperWithBuild()

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the failure answered in the result file", err)
	}

	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want %q", written.Outcome, outcomeFailed)
	}
	for _, want := range []string{distribution.buildName, "does not match"} {
		if !strings.Contains(written.Message, want) {
			t.Fatalf("the reason an operator reads (%q) does not name the file that failed its check (%q)",
				written.Message, want)
		}
	}
	if _, err := os.Lstat(trial.path(trial.layout.LibexecDirectory)); !os.IsNotExist(err) {
		t.Fatalf("root's program directory appeared for a build that failed its digest check (%v)", err)
	}
	if trial.recordIsThere() {
		t.Fatalf("the run recorded a release it did not install:\n%s", trial.recordBody())
	}
}

func TestRunKeepsTheRunningRootUpdaterAndItsPreviousWhenTheNewVersionFailsItsSelfCheck(t *testing.T) {
	trial, _ := newInstallTestRoot(t, "3.2.0")
	const running = "#!/bin/sh\necho the version of the root updater that is running\n"
	const kept = "#!/bin/sh\necho the version kept from the update before it\n"
	trial.writeRootProgram(selfUpdateProgram, running)
	trial.writeRootProgram(trial.keptProgramName(selfUpdateProgram), kept)
	// The staged version starts and refuses: this is the release that cannot run,
	// which is what the whole gate exists for.
	trial.runner.selfCheckRefusal = "this version cannot read its configuration, so it will not run"

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the failed install answered in the result file", err)
	}

	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want %q", written.Outcome, outcomeFailed)
	}
	// The new version's own words survive into the answer: which check failed, in the
	// words of the program that failed it.
	for _, want := range []string{"cannot read its configuration", "3.2.0", selfUpdateProgram} {
		if !strings.Contains(written.Message, want) {
			t.Fatalf("the reason an operator reads (%q) lost the failure of the self-check (%q)", written.Message, want)
		}
	}
	// The version this inference node is running is byte for byte the one that was
	// running, and so is the one kept beside it: a run that could not check the new
	// version has no business moving either of them.
	if got := trial.readRootProgram(selfUpdateProgram); got != running {
		t.Fatalf("the running version of %s was replaced by a release that failed its own check:\n%s", selfUpdateProgram, got)
	}
	if got := trial.readKeptRootProgram(selfUpdateProgram); got != kept {
		t.Fatalf("the kept previous version of %s was moved aside by a run that installed nothing:\n%s", selfUpdateProgram, got)
	}
	// Nothing was installed, and no staged file was left in root's directory.
	for _, name := range programNames() {
		if name == selfUpdateProgram {
			continue
		}
		if _, err := os.Lstat(trial.path(trial.layout.RootProgram(name))); !os.IsNotExist(err) {
			t.Fatalf("%s was installed by a run that failed its self-check (%v)", name, err)
		}
	}
	if names, want := trial.rootProgramDirectoryNames(), []string{selfUpdateProgram,
		trial.keptProgramName(selfUpdateProgram)}; !slices.Equal(names, want) {
		t.Fatalf("root's program directory holds %v, want the running version and its kept previous and nothing else", names)
	}
	if trial.recordIsThere() {
		t.Fatalf("the run recorded a release it did not install:\n%s", trial.recordBody())
	}
	// And the new version was really asked to check itself, with the one argument the
	// design names.
	checks := trial.runner.selfChecks()
	if len(checks) != 1 || len(checks[0]) != 2 || checks[0][1] != selfCheckFlag {
		t.Fatalf("the run started the staged version of itself as %v, want one run with %s", checks, selfCheckFlag)
	}
}

func TestRunInstallsEveryProgramOfTheReleaseIntoRootsDirectoryAndRecordsTheRelease(t *testing.T) {
	trial, distribution := newInstallTestRoot(t, "3.2.0")
	const running = "#!/bin/sh\necho the version of the root updater that is running\n"
	trial.writeRootProgram(selfUpdateProgram, running)

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want an install that answered; the download service saw %v",
			err, distribution.requestsServed())
	}

	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeInstalled {
		t.Fatalf("outcome = %q, message = %q, want %q", written.Outcome, written.Message, outcomeInstalled)
	}
	if written.RequestID != probeRequestID || written.Release.Exact() != "3.2.0" {
		t.Fatalf("the answer does not echo the request it answers: %+v", written)
	}
	if !written.CompletedAt.Equal(testClock()) {
		t.Fatalf("completed_at = %s, want the moment the answer was written", written.CompletedAt)
	}
	// The message names the programs it put in place, so an operator can see what
	// changed on the machine rather than that something happened.
	for _, name := range programNames() {
		if !strings.Contains(written.Message, name) {
			t.Fatalf("the answer (%q) does not name %s among the programs it installed", written.Message, name)
		}
	}

	// Every program of the release is in root's directory with the bytes the release
	// carried and the mode a program systemd starts needs.
	for name, body := range distribution.programs {
		if got := trial.readRootProgram(name); got != string(body) {
			t.Fatalf("%s was installed with the wrong bytes:\nwant %q\ngot  %q", name, body, got)
		}
		if mode := trial.rootProgramMode(name); mode != 0o755 {
			t.Fatalf("the mode of %s is %o, want 0755", name, mode)
		}
	}
	// The version this program was running is kept beside the new one, which is the
	// version systemd starts if this one cannot.
	if got := trial.readKeptRootProgram(selfUpdateProgram); got != running {
		t.Fatalf("the replaced version of %s was not kept as %s:\n%s",
			selfUpdateProgram, trial.layout.PreviousRootProgram(selfUpdateProgram), got)
	}
	want := append(programNames(), trial.keptProgramName(selfUpdateProgram))
	slices.Sort(want)
	if names := trial.rootProgramDirectoryNames(); !slices.Equal(names, want) {
		t.Fatalf("root's program directory holds %v, want %v", names, want)
	}

	// The release is recorded, so the next request naming an older one is refused.
	if got := trial.recordBody(); !strings.Contains(got, `"release":"3.2.0"`) {
		t.Fatalf("the record of the installed release is %s, want it to name release 3.2.0", got)
	}
	if info, err := os.Stat(trial.path(trial.layout.RootProgramsRecordFile)); err != nil {
		t.Fatal(err)
	} else if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("the record of the installed release is mode %o, want 0600: it is root's own fact", mode)
	}

	// What the release was verified from is in root's own cache, and nothing at all
	// landed in the inference node's: this program never reads or writes through the
	// service account's cache directory.
	cacheEntries, err := os.ReadDir(filepath.Join(trial.path(trial.layout.RootProgramsCacheDirectory), "distribution-cache"))
	if err != nil {
		t.Fatalf("the release was not fetched into root's own cache at %s: %v",
			trial.layout.RootProgramsCacheDirectory, err)
	}
	if len(cacheEntries) != 1 || cacheEntries[0].Name() != digestOf(distribution.buildBody) {
		names := make([]string, 0, len(cacheEntries))
		for _, entry := range cacheEntries {
			names = append(names, entry.Name())
		}
		t.Fatalf("root's cache holds %v, want the one build the manifest published under its digest", names)
	}
	if trial.serviceCacheDirectoryWritten() {
		t.Fatalf("the root updater wrote into the inference node's cache directory %s", trial.layout.CacheDirectory)
	}

	// The staged version of this program was started once, with its own check, and
	// this machine has no SELinux, so no relabelling was asked for.
	if checks := trial.runner.selfChecks(); len(checks) != 1 {
		t.Fatalf("the staged version of this program was started %v times for its check, want once", len(checks))
	}
	if restores := trial.runner.labelRestores(); len(restores) != 0 {
		t.Fatalf("the run relabelled root's programs on a machine that does not have SELinux: %v", restores)
	}
}

func TestRunRestoresTheLabelsOfRootsProgramsOnlyOnAMachineWithSELinux(t *testing.T) {
	// The rule is the installer's, and the run goes through it: a file root wrote
	// carries the label of the process that wrote it, and only a machine with SELinux
	// has labels to put right.
	for _, enabled := range []bool{true, false} {
		name := "a machine without SELinux"
		if enabled {
			name = "a machine with SELinux"
		}
		t.Run(name, func(t *testing.T) {
			trial, distribution := newInstallTestRoot(t, "3.2.0")
			trial.deps.SELinuxEnabled = func() bool { return enabled }

			if err := Run(t.Context(), trial.deps); err != nil {
				t.Fatalf("Run() error = %v, want the install answered; the download service saw %v",
					err, distribution.requestsServed())
			}
			written, _ := trial.readWrittenResult()
			if written.Outcome != outcomeInstalled {
				t.Fatalf("outcome = %q, message = %q, want %q", written.Outcome, written.Message, outcomeInstalled)
			}

			restores := trial.runner.labelRestores()
			if !enabled {
				if len(restores) != 0 {
					t.Fatalf("the run relabelled root's programs where it has nothing to relabel: %v", restores)
				}
				return
			}
			want := []string{"restorecon", "-R", filepath.Join(trial.root, trial.layout.LibexecDirectory)}
			if len(restores) != 1 || !slices.Equal(restores[0], want) {
				t.Fatalf("the run relabelled root's programs as %v, want %v", restores, want)
			}
		})
	}
}

func TestRunFailsOnAReleaseThatDoesNotCarryAProgramRootRuns(t *testing.T) {
	trial, distribution := newInstallTestRoot(t, "3.2.0")
	// An incomplete release: the manifest is sound, the build is what it hashed to,
	// and one of the programs root runs is simply not in it.
	dropped := selfUpdateProgram
	distribution.dropsProgram(t, dropped)

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the failure answered in the result file", err)
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want %q: %q would be a fact about a program that never arrived",
			written.Outcome, outcomeFailed, outcomeInstalled)
	}
	if !strings.Contains(written.Message, dropped) {
		t.Fatalf("the reason (%q) does not name the program the release does not carry", written.Message)
	}
	if trial.recordIsThere() {
		t.Fatalf("the run recorded a release it did not install:\n%s", trial.recordBody())
	}
}

// carriesRootSet publishes the release with a root-programs.json of the given
// body in its build, beside the programs.
func (f *fakeDistribution) carriesRootSet(t *testing.T, body string) {
	t.Helper()
	f.programs[installer.RootSetFileName] = []byte(body)
	f.publish(t)
}

// TestRunReadsARootSetWithAFieldThisVersionDoesNotKnow: a newer release writes
// root-programs.json and this installed version reads it, so one field added
// later must not stop the update. The field is ignored, and the set this
// version knows is installed and recorded.
func TestRunReadsARootSetWithAFieldThisVersionDoesNotKnow(t *testing.T) {
	trial, distribution := newInstallTestRoot(t, "3.2.0")
	known, err := PrintRootSet("linux")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(known, &document); err != nil {
		t.Fatal(err)
	}
	document["___probe___field_of_a_later_release"] = map[string]any{"___probe___": true}
	body, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	distribution.carriesRootSet(t, string(body))

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want an install that answered", err)
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeInstalled {
		t.Fatalf("outcome = %q, message = %q, want %q: an unknown field is ignored", written.Outcome, written.Message, outcomeInstalled)
	}
	for _, name := range programNames() {
		if got := trial.readRootProgram(name); got != string(distribution.programs[name]) {
			t.Fatalf("%s was installed with the wrong bytes: %q", name, got)
		}
	}
	// Only the programs of the set are installed: the file that names them and
	// its unknown field put nothing in root's directory.
	if names := trial.rootProgramDirectoryNames(); !slices.Equal(names, programNames()) {
		t.Fatalf("root's program directory holds %v, want %v", names, programNames())
	}
	var recorded struct {
		Installed *installer.RootSet `json:"installed"`
	}
	if err := json.Unmarshal([]byte(trial.recordBody()), &recorded); err != nil {
		t.Fatal(err)
	}
	if recorded.Installed == nil || !slices.Equal(recorded.Installed.Programs, programNames()) {
		t.Fatalf("the record is %s, want the set the release names", trial.recordBody())
	}
	if strings.Contains(trial.recordBody(), "___probe___") {
		t.Fatalf("the unknown field reached root's record: %s", trial.recordBody())
	}
}

// TestRunRefusesARootSetWithABadName: the tolerant read keeps every check of
// the names it does read. A program name with a path in it, or a unit that is
// not of this platform, fails the run, also beside an unknown field, and
// nothing is installed or recorded.
func TestRunRefusesARootSetWithABadName(t *testing.T) {
	for name, set := range map[string]struct{ body, wantPart string }{
		"a program name with a path": {
			`{"programs":["../../bin/sh","update-root-programs"],"units":[],"___probe___field_of_a_later_release":1}`,
			`"../../bin/sh"`,
		},
		"a unit that is not of this platform": {
			`{"programs":["update-root-programs"],"units":["sshd.service"],"___probe___field_of_a_later_release":1}`,
			`"sshd.service"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			trial, distribution := newInstallTestRoot(t, "3.2.0")
			distribution.carriesRootSet(t, set.body)

			if err := Run(t.Context(), trial.deps); err != nil {
				t.Fatalf("Run() error = %v, want the failure answered in the result file", err)
			}
			written, _ := trial.readWrittenResult()
			if written.Outcome != outcomeFailed || !strings.Contains(written.Message, set.wantPart) {
				t.Fatalf("outcome = %q, message = %q, want %q naming %s", written.Outcome, written.Message, outcomeFailed, set.wantPart)
			}
			for _, program := range programNames() {
				if _, err := os.Lstat(trial.path(trial.layout.RootProgram(program))); !os.IsNotExist(err) {
					t.Fatalf("the refused release put %s in root's program directory (%v)", program, err)
				}
			}
			if trial.recordIsThere() {
				t.Fatalf("the run recorded a release it did not install:\n%s", trial.recordBody())
			}
		})
	}
}

func TestRunFailsWhenTheRecordOfWhatIsInstalledCannotBeRead(t *testing.T) {
	// A record that cannot be read is not "no record": answering as though nothing
	// were installed yet is how the downgrade this file exists to stop gets through, so
	// the run stops and says why rather than picking a reading that suits it.
	trial, _ := newInstallTestRoot(t, "3.2.0")
	trial.writeFile(trial.layout.RootProgramsRecordFile, "release 3.2.0 (written by hand)\n", 0o600)

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the failure answered in the result file", err)
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want %q", written.Outcome, outcomeFailed)
	}
	for _, want := range []string{trial.layout.RootProgramsRecordFile, "--if-installed reinstall"} {
		if !strings.Contains(written.Message, want) {
			t.Fatalf("the reason (%q) neither names the record that could not be read (%q) nor says what to do next",
				written.Message, want)
		}
	}
	for _, name := range programNames() {
		if _, err := os.Lstat(trial.path(trial.layout.RootProgram(name))); !os.IsNotExist(err) {
			t.Fatalf("%s was installed while the record of what is installed could not be read (%v)", name, err)
		}
	}
}

// The run records the persistent container label rule for the directory the
// release it switches to renames the model weights directory to, and touches
// nothing else: the rename keeps the labels, and a directory created here
// would stop the rename at the node's next start.
func TestRunRecordsTheContainerLabelRuleForTheCachedFileSetDirectory(t *testing.T) {
	trial, distribution := newInstallTestRoot(t, "3.2.0")
	trial.deps.SELinuxEnabled = func() bool { return true }
	trial.runner.dockerSecurityOptions = `["name=selinux"]`

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the install answered; the download service saw %v",
			err, distribution.requestsServed())
	}
	spec := modelweights.DefaultDirectory(trial.layout.DataDirectory) + "(/.*)?"
	recorded := false
	for _, command := range trial.runner.commands {
		joined := strings.Join(command, " ")
		if joined == "semanage fcontext -a -t container_file_t "+spec {
			recorded = true
		}
		if command[0] == "restorecon" && strings.Contains(joined, "cached-file-sets") {
			t.Fatalf("the run relabelled the cached file set directory, whose labels the rename keeps: %v", command)
		}
	}
	if !recorded {
		t.Fatalf("the run did not record the container label rule for the cached file set directory: %v", trial.runner.commands)
	}
	if _, err := os.Stat(filepath.Join(trial.root, modelweights.DefaultDirectory(trial.layout.DataDirectory))); !os.IsNotExist(err) {
		t.Fatalf("the run created the cached file set directory, which would stop the rename at the node's next start: %v", err)
	}
}
