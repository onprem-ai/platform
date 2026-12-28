package installer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/selinuxrules"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newSELinuxInstaller is newTestInstaller with the machine's SELinux fact
// answered instead of probed: on these test machines SELinux is absent, and
// the labeling steps are exactly the ones that depend on it. It also hands
// back what the installer said, which the removal's transparency asserts.
func newSELinuxInstaller(t *testing.T, runner *fakeRunner, selinux bool) (*Installer, Layout, string, *bytes.Buffer) {
	t.Helper()
	layout, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	said := &bytes.Buffer{}
	install, err := New(layout, Dependencies{
		Runner: runner,
		Say:    func(format string, args ...any) { fmt.Fprintf(said, format+"\n", args...) },
		Sleep:  func(context.Context, time.Duration) error { return nil },
		FSRoot: root,
		SELinuxEnabled: func() bool {
			return selinux
		},
		LookPath: dockerOnlyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	return install, layout, root, said
}

func testWeightsDirectory(layout Layout) string {
	return filepath.Join(layout.DataDirectory, "model-weights")
}

func TestLabelCachedFileSetDirectoryEnforcingDockerAddsTheRuleAndRelabels(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux","name=seccomp,profile=builtin"]`
	install, layout, root, _ := newSELinuxInstaller(t, runner, true)
	if err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install"); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(layout.DataDirectory, "model-weights") + "(/.*)?"
	if got := runner.callsMatching("semanage fcontext -a -t container_file_t "); len(got) != 1 || got[0] != "semanage fcontext -a -t container_file_t "+spec {
		t.Fatalf("the persistent rule was not added exactly once: %v", runner.calls)
	}
	if got := runner.callsMatching("restorecon "); len(got) != 1 || got[0] != "restorecon -R "+filepath.Join(root, layout.DataDirectory, "model-weights") {
		t.Fatalf("the rule was not applied to the directory: %v", runner.calls)
	}
	// The directory itself is the service account's like every directory of
	// its own, and it exists so weights created later are labelled from
	// the rule too.
	info, err := os.Stat(filepath.Join(root, layout.DataDirectory, "model-weights"))
	if err != nil || !info.IsDir() {
		t.Fatalf("the weights directory was not created: %v", err)
	}
	if len(runner.callsMatching("chown -h onprem-ai")) == 0 {
		t.Fatalf("the directory was not given to the service account: %v", runner.calls)
	}
}

func TestLabelCachedFileSetDirectoryDockerWithoutEnforcementChangesNothing(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=seccomp,profile=builtin","name=rootless"]`
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	if err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install"); err != nil {
		t.Fatal(err)
	}
	if len(runner.callsMatching("semanage")) != 0 || len(runner.callsMatching("restorecon")) != 0 {
		t.Fatalf("Docker CE's default is no enforcement and no change, got %v", runner.calls)
	}
}

func TestLabelCachedFileSetDirectoryPodmanEnforcesWhenDockerCannotAnswer(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerInfoFails = true
	runner.podmanPresent = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	if err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install"); err != nil {
		t.Fatal(err)
	}
	if len(runner.callsMatching("semanage fcontext -a")) != 1 || len(runner.callsMatching("restorecon")) != 1 {
		t.Fatalf("Podman enforces always, the rule and the relabel must follow: %v", runner.calls)
	}
}

// TestLabelCachedFileSetDirectoryStopsWhenDockerDoesNotAnswer: a Docker that
// is installed but not running (Fedora installs moby-engine without starting
// it) is exactly the enforcing machine the label is for, so the install stops
// with Docker's own words and the next step instead of skipping the label.
func TestLabelCachedFileSetDirectoryStopsWhenDockerDoesNotAnswer(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerInfoFails = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install")
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Expected {
		t.Fatalf("err = %v, want an expected failure", err)
	}
	for _, want := range []string{"Cannot connect to the Docker daemon", "sudo systemctl enable --now docker", "run the install again"} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("message %q lacks %q", failure.Message, want)
		}
	}
	if len(runner.callsMatching("semanage")) != 0 {
		t.Fatalf("nothing is labelled before Docker answered: %v", runner.calls)
	}
}

// TestLabelCachedFileSetDirectoryWithoutAnyRuntimeChangesNothing: a machine
// with neither Docker nor Podman confines no container, so nothing is
// labelled and nothing is refused.
func TestLabelCachedFileSetDirectoryWithoutAnyRuntimeChangesNothing(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerMissing = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	if err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install"); err != nil {
		t.Fatal(err)
	}
	if len(runner.callsMatching("semanage")) != 0 {
		t.Fatalf("a machine without a container runtime confines nothing: %v", runner.calls)
	}
}

func TestLabelCachedFileSetDirectoryWithoutSELinuxAsksNothing(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _, _ := newSELinuxInstaller(t, runner, false)
	if err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install"); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("a machine without SELinux is asked nothing, not even about its runtime: %v", runner.calls)
	}
}

func TestLabelCachedFileSetDirectoryWithoutSemangeStopsWithThePackageNamed(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux"]`
	runner.semanageMissing = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install")
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Expected {
		t.Fatalf("a missing policy tool is the operator's to fix, got %v", err)
	}
	for _, want := range []string{"semanage", "policycoreutils-python-utils"} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the message lacks %q: %s", want, failure.Message)
		}
	}
	// The stop is before the download, and it changes no labels.
	if len(runner.callsMatching("restorecon")) != 0 {
		t.Fatalf("without the rule nothing may relabel: %v", runner.calls)
	}
}

func TestLabelCachedFileSetDirectoryAlreadyDefinedIsIdempotent(t *testing.T) {
	// Both semanage behaviours for an add of a recorded rule: refused with
	// "already defined" up to 3.6, modified and successful from 3.7 on. The
	// second install walks nothing below the weights under either: it labels
	// only their top directory.
	for _, refusesExisting := range []bool{true, false} {
		t.Run(fmt.Sprintf("add refuses existing %v", refusesExisting), func(t *testing.T) {
			runner := newFakeRunner()
			runner.dockerSecurityOptions = `["name=selinux"]`
			runner.semanageAddRefusesExisting = refusesExisting
			install, layout, _, _ := newSELinuxInstaller(t, runner, true)
			ctx := context.Background()
			if err := install.LabelCachedFileSetDirectory(ctx, testWeightsDirectory(layout), false, "the install"); err != nil {
				t.Fatal(err)
			}
			if err := install.LabelCachedFileSetDirectory(ctx, testWeightsDirectory(layout), false, "the install"); err != nil {
				t.Fatalf("the second install must stand as the first did: %v", err)
			}
			if calls := runner.callsMatching("restorecon"); len(calls) != 2 || len(runner.callsMatching("restorecon -R")) != 1 {
				t.Fatalf("relabeling terabytes of weights that are already right is the hours an idempotent run may not spend: %v", calls)
			}
			if len(runner.callsMatching("semanage fcontext -a")) != 1 {
				t.Fatalf("a recorded rule is not added again: %v", runner.calls)
			}
		})
	}
}

func TestLabelCachedFileSetDirectoryRecordedRuleStillAppliesTheLabel(t *testing.T) {
	// The rule outlives a reset of the node's data: a directory made again by
	// the service keeps the label of its parent, not the rule's. Every install
	// applies the label: a small directory whole, the weights at their top.
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux"]`
	install, layout, root, _ := newSELinuxInstaller(t, runner, true)
	counters := filepath.Join(layout.DataDirectory, "dcgm-exporter")
	runner.fileContextRules = map[string]string{
		selinuxrules.Spec(testWeightsDirectory(layout)): "container_file_t",
		selinuxrules.Spec(counters):                     "container_file_t",
	}
	if err := install.LabelCachedFileSetDirectory(context.Background(), counters, true, "the install"); err != nil {
		t.Fatal(err)
	}
	if err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install"); err != nil {
		t.Fatal(err)
	}
	if len(runner.callsMatching("semanage fcontext -a")) != 0 || len(runner.callsMatching("semanage fcontext -m")) != 0 {
		t.Fatalf("a rule already recorded is not recorded again: %v", runner.calls)
	}
	calls := runner.callsMatching("restorecon")
	want := []string{"restorecon -R " + filepath.Join(root, counters), "restorecon " + filepath.Join(root, testWeightsDirectory(layout))}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("restorecon calls = %v, want %v", calls, want)
	}
}

func TestLabelCachedFileSetDirectoryRuleWithAnotherLabelIsChangedAndRelabelled(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux"]`
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	spec := selinuxrules.Spec(testWeightsDirectory(layout))
	runner.fileContextRules = map[string]string{spec: "var_lib_t"}
	if err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install"); err != nil {
		t.Fatal(err)
	}
	if got := runner.callsMatching("semanage fcontext -m -t container_file_t "); len(got) != 1 || got[0] != "semanage fcontext -m -t container_file_t "+spec {
		t.Fatalf("a rule with another label must be changed to the container label: %v", runner.calls)
	}
	if runner.fileContextRules[spec] != "container_file_t" || len(runner.callsMatching("restorecon -R")) != 1 {
		t.Fatalf("the changed rule must be applied: %v %v", runner.fileContextRules, runner.calls)
	}
}

func TestLabelCachedFileSetDirectoryUnlistableRulesAreADefectWithTheReason(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux"]`
	runner.semanageRefuses = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Expected {
		t.Fatalf("the tool present and unable to read its own policy store is nobody's operator action, got %v", err)
	}
	if !strings.Contains(failure.Message, "store cannot be accessed") {
		t.Fatalf("semanage's own reason must survive into the failure: %s", failure.Message)
	}
	if len(runner.callsMatching("restorecon")) != 0 {
		t.Fatalf("without the rule nothing may relabel: %v", runner.calls)
	}
}

func TestLabelCachedFileSetDirectorySemangeRefusalIsADefectWithItsReason(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux"]`
	runner.semanageWriteRefuses = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Expected {
		t.Fatalf("the tool present and failing on its policy store is nobody's operator action, got %v", err)
	}
	if !strings.Contains(failure.Message, "Read-only file system") {
		t.Fatalf("semanage's own reason must survive into the failure: %s", failure.Message)
	}
}

func TestLabelCachedFileSetDirectoryRestoreconFailureIsADefectWithItsReason(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux"]`
	runner.restoreconFails = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	err := install.LabelCachedFileSetDirectory(context.Background(), testWeightsDirectory(layout), false, "the install")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Expected {
		t.Fatalf("the rule recorded and the label unapplied is our defect, got %v", err)
	}
	if !strings.Contains(failure.Message, "Permission denied") {
		t.Fatalf("restorecon's own reason must survive into the failure: %s", failure.Message)
	}
}

func TestRemoveCachedFileSetFileContextRemovesTheRule(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _, said := newSELinuxInstaller(t, runner, true)
	runner.fileContextRules = map[string]string{selinuxrules.Spec(testWeightsDirectory(layout)): "container_file_t"}
	if err := install.RemoveCachedFileSetFileContext(context.Background(), []string{testWeightsDirectory(layout)}); err != nil {
		t.Fatal(err)
	}
	if len(runner.fileContextRules) != 0 {
		t.Fatalf("the rule outlived the uninstall: %v", runner.fileContextRules)
	}
	if !strings.Contains(said.String(), "Removed the container label rule") {
		t.Fatalf("the removal must be said: %s", said.String())
	}
}

// On an SELinux machine without the rule (a runtime that confines nothing
// got none, a moved directory never gets one) the removal asks, finds
// nothing and deletes nothing: a delete there is semanage's "ValueError:
// File context for <spec> is not defined", which must never stop the
// uninstall.
func TestRemoveCachedFileSetFileContextWithoutTheRuleIsDone(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _, said := newSELinuxInstaller(t, runner, true)
	if err := install.RemoveCachedFileSetFileContext(context.Background(), []string{testWeightsDirectory(layout), "/data/models"}); err != nil {
		t.Fatalf("a machine that never got the rule is where the uninstall succeeds: %v", err)
	}
	if got := runner.callsMatching("semanage fcontext -d"); len(got) != 0 {
		t.Fatalf("a rule that is not recorded was asked to be deleted: %v", runner.calls)
	}
	if strings.Contains(said.String(), "Removed") {
		t.Fatalf("nothing was removed, and nothing may be said to be: %s", said.String())
	}
	// The default directory named twice names one rule once.
	runner.fileContextRules = map[string]string{"/data/models(/.*)?": "container_file_t"}
	if err := install.RemoveCachedFileSetFileContext(context.Background(), []string{"/data/models", "/data/models", ""}); err != nil {
		t.Fatal(err)
	}
	if got := runner.callsMatching("semanage fcontext -d"); len(got) != 1 || got[0] != "semanage fcontext -d /data/models(/.*)?" {
		t.Fatalf("every directory offered is asked once and empties skipped: %v", runner.calls)
	}
	if len(runner.fileContextRules) != 0 {
		t.Fatalf("the rule outlived the removal: %v", runner.fileContextRules)
	}
}

func TestRemoveCachedFileSetFileContextWithoutSemangeIsSaidAndStands(t *testing.T) {
	runner := newFakeRunner()
	runner.semanageMissing = true
	install, layout, _, said := newSELinuxInstaller(t, runner, true)
	if err := install.RemoveCachedFileSetFileContext(context.Background(), []string{testWeightsDirectory(layout)}); err != nil {
		t.Fatalf("a machine without the tool cannot have a rule of ours to remove: %v", err)
	}
	if !strings.Contains(said.String(), "semanage is not installed") {
		t.Fatalf("the skipped removal must be said, not silent: %s", said.String())
	}
}

func TestRemoveCachedFileSetFileContextRefusalNamesTheManualCommand(t *testing.T) {
	runner := newFakeRunner()
	runner.semanageWriteRefuses = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	runner.fileContextRules = map[string]string{selinuxrules.Spec(testWeightsDirectory(layout)): "container_file_t"}
	err := install.RemoveCachedFileSetFileContext(context.Background(), []string{testWeightsDirectory(layout)})
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Expected {
		t.Fatalf("a refusal the operator can answer by hand is expected, got %v", err)
	}
	for _, want := range []string{"sudo semanage fcontext -d", "Read-only file system", "run the command again"} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the message lacks %q: %s", want, failure.Message)
		}
	}
}

func TestRemoveCachedFileSetFileContextUnlistableRulesNameTheManualCommands(t *testing.T) {
	runner := newFakeRunner()
	runner.semanageRefuses = true
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	err := install.RemoveCachedFileSetFileContext(context.Background(), []string{testWeightsDirectory(layout)})
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Expected {
		t.Fatalf("a refusal the operator can answer by hand is expected, got %v", err)
	}
	for _, want := range []string{"sudo semanage fcontext -l -C", "sudo semanage fcontext -d", "store cannot be accessed", "run the command again"} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the message lacks %q: %s", want, failure.Message)
		}
	}
}

func TestRemoveCachedFileSetFileContextWithoutSELinuxRunsNothing(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _, _ := newSELinuxInstaller(t, runner, false)
	if err := install.RemoveCachedFileSetFileContext(context.Background(), []string{testWeightsDirectory(layout)}); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("a machine without SELinux never had a rule: %v", runner.calls)
	}
}

// dockerOnlyPath is a machine's PATH with docker and without podman, so a
// test's engine never depends on the machine the tests run on.
func dockerOnlyPath(name string) (string, error) {
	if name == "docker" {
		return "/usr/bin/docker", nil
	}
	return "", exec.ErrNotFound
}

// The rule-only step records the persistent rule and touches nothing else:
// no directory is created (the rename at the node's next start must find
// none), and nothing is relabelled (the rename keeps the labels).
func TestEnsureCachedFileSetDirectoryRuleRecordsTheRuleAndTouchesNothing(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux"]`
	install, layout, rootDirectory, _ := newSELinuxInstaller(t, runner, true)
	directory := filepath.Join(layout.DataDirectory, "probe---set")
	if err := install.EnsureCachedFileSetDirectoryRule(context.Background(), directory); err != nil {
		t.Fatal(err)
	}
	if len(runner.callsMatching("semanage fcontext -a -t container_file_t "+selinuxrules.Spec(directory))) != 1 {
		t.Fatalf("the rule was not recorded: %v", runner.calls)
	}
	if len(runner.callsMatching("restorecon")) != 0 {
		t.Fatalf("the step relabelled something: %v", runner.calls)
	}
	if _, err := os.Stat(filepath.Join(rootDirectory, directory)); !os.IsNotExist(err) {
		t.Fatalf("the step created the directory, which would stop the rename at the node's next start: %v", err)
	}
}

// A rule recorded already is left as it is: nothing runs but the checks.
func TestEnsureCachedFileSetDirectoryRuleChangesNothingWhenTheRuleIsRecorded(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerSecurityOptions = `["name=selinux"]`
	install, layout, _, _ := newSELinuxInstaller(t, runner, true)
	directory := filepath.Join(layout.DataDirectory, "probe---set")
	runner.fileContextRules = map[string]string{selinuxrules.Spec(directory): "container_file_t"}
	if err := install.EnsureCachedFileSetDirectoryRule(context.Background(), directory); err != nil {
		t.Fatal(err)
	}
	if len(runner.callsMatching("semanage fcontext -a")) != 0 || len(runner.callsMatching("semanage fcontext -m")) != 0 {
		t.Fatalf("a rule recorded already was recorded again: %v", runner.calls)
	}
	if len(runner.callsMatching("restorecon")) != 0 {
		t.Fatalf("the step relabelled something: %v", runner.calls)
	}
}

// A machine without SELinux is asked nothing at all.
func TestEnsureCachedFileSetDirectoryRuleAsksNothingWithoutSELinux(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _, _ := newSELinuxInstaller(t, runner, false)
	if err := install.EnsureCachedFileSetDirectoryRule(context.Background(), filepath.Join(layout.DataDirectory, "probe---set")); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("a machine without SELinux was asked something: %v", runner.calls)
	}
}

// A rule an earlier release recorded for a directory with a "." in its path
// was recorded without escaping; the uninstall finds and removes it too.
func TestRemoveCachedFileSetFileContextRemovesTheUnescapedRuleOfAnEarlierRelease(t *testing.T) {
	runner := newFakeRunner()
	install, _, _, _ := newSELinuxInstaller(t, runner, true)
	directory := "/data/onprem.ai/model-weights"
	runner.fileContextRules = map[string]string{directory + "(/.*)?": "container_file_t"}
	if err := install.RemoveCachedFileSetFileContext(context.Background(), []string{directory}); err != nil {
		t.Fatal(err)
	}
	if len(runner.fileContextRules) != 0 {
		t.Fatalf("the earlier release's rule outlived the uninstall: %v", runner.fileContextRules)
	}
}
