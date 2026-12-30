package main

// Scenario tests: the one-line installer run on a machine that already runs
// an installed inference node. Each scenario is the whole `onprem-ai-node install`
// command, end to end, in a temporary root: a fake distribution service
// publishing a release, a scripted systemctl, a node whose health the test
// sets, and an operator who answers (or has no terminal to answer on).

import (
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// installedNodeScenario is a machine where version `installed` was installed
// by an earlier run and runs healthy, and the distribution service now
// offers `offered`.
func installedNodeScenario(t *testing.T, installed, offered string) *installFixture {
	t.Helper()
	fixture := newJoinedInstallFixture(t, installed)
	fixture.node.set(true, true)
	if code := fixture.run(t); code != 0 {
		t.Fatalf("the first install failed with exit %d\n%s", code, fixture.stderr.String())
	}
	if installed != offered {
		// The distribution service publishes a newer release; the installed
		// version's directory stays where the first install put it.
		next := newJoinedInstallFixture(t, offered)
		fixture.distribution.Close()
		fixture.distribution = next.distribution
		fixture.release = offered
		fixture.manifestSHA = next.manifestSHA
		fixture.node = next.node
		fixture.node.set(true, true)
	}
	fixture.runner.serviceActive = true
	fixture.stdout.Reset()
	fixture.stderr.Reset()
	fixture.runner.calls = nil
	fixture.runner.kickstarts = 0
	return fixture
}

func (f *installFixture) activeVersion(t *testing.T) string {
	t.Helper()
	link, err := os.Readlink(filepath.Join(f.root, f.layout.CurrentLink()))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Base(link)
}

func (f *installFixture) assertNothingChanged(t *testing.T, version string) {
	t.Helper()
	if got := f.activeVersion(t); got != version {
		t.Fatalf("the active version is %s, want %s unchanged", got, version)
	}
	for _, step := range []string{"systemctl restart", "systemctl disable", "systemctl daemon-reload", "chown"} {
		if f.runner.has(step) {
			t.Fatalf("nothing should have changed, but %q ran: %v", step, f.runner.calls)
		}
	}
	if strings.Contains(f.stdout.String(), "Installing version") {
		t.Fatalf("nothing should have been installed:\n%s", f.stdout.String())
	}
}

func TestScenarioAnInstalledNodeOffersRestartReinstallAndResetButNeverAnUpdate(t *testing.T) {
	// The installer offers a newer release than the installed one; it still
	// never offers to update: an inference node is updated only by its
	// control plane.
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	fixture.terminal = true
	fixture.answers = "4\n" // quit

	if code := fixture.run(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	out := fixture.stdout.String()
	for _, want := range []string{
		"An inference node is already installed on this machine: version 3.1.0, running and healthy.",
		"This installer offers 3.2.0. It never updates an installed node: its control plane does, from the Updates page.",
		"1) Restart the inference node service",
		"2) Reinstall 3.2.0 over the installed version, and keep this inference node's data",
		"3) Reset: remove everything this inference node holds",
		"4) Quit, and change nothing",
		"Nothing was changed.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Update to") || strings.Contains(out, "5)") {
		t.Fatalf("an installed node was offered an update:\n%s", out)
	}
	fixture.assertNothingChanged(t, "3.1.0")
}

// TestScenarioTheExistingNodeDescriptionComparesNoReleases: whether the
// offered release is newer, the same or older than the installed one, the
// description names the offered release and the Updates page, and never
// says which one is newer.
func TestScenarioTheExistingNodeDescriptionComparesNoReleases(t *testing.T) {
	for _, testCase := range []struct{ installed, offered string }{
		{"3.1.0", "3.2.0"}, // the installer offers a newer release
		{"3.2.0", "3.2.0"}, // the same release
		{"3.2.0", "3.1.0"}, // an older release
	} {
		t.Run(testCase.installed+" offered "+testCase.offered, func(t *testing.T) {
			fixture := installedNodeScenario(t, testCase.installed, testCase.offered)
			fixture.terminal = true
			fixture.answers = "quit\n"
			if code := fixture.run(t); code != 0 {
				t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
			}
			out := fixture.stdout.String()
			want := "This installer offers " + testCase.offered + ". It never updates an installed node: its control plane does, from the Updates page."
			if !strings.Contains(out, want) {
				t.Fatalf("the output lacks %q:\n%s", want, out)
			}
			// Earlier diagnostics can include unrelated words and paths such as /var/folders.
			_, description, found := strings.Cut(out, "An inference node is already installed")
			if !found {
				t.Fatalf("missing the installed node description:\n%s", out)
			}
			lowered := strings.ToLower(description)
			for _, comparison := range []string{"newer", "older", "up to date", "update to"} {
				if strings.Contains(lowered, comparison) {
					t.Fatalf("the description compares releases (%q):\n%s", comparison, out)
				}
			}
			fixture.assertNothingChanged(t, testCase.installed)
		})
	}
}

// TestScenarioChoosingReinstallInstallsTheOfferedReleaseAndKeepsTheOldOne:
// a reinstall is the install path itself, so the installed version stays
// kept for the install's automatic rollback.
func TestScenarioChoosingReinstallInstallsTheOfferedReleaseAndKeepsTheOldOne(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	fixture.terminal = true
	fixture.answers = "2\n"

	if code := fixture.run(t); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	if got := fixture.activeVersion(t); got != "3.2.0" {
		t.Fatalf("the active version is %s, want 3.2.0", got)
	}
	if _, err := os.Stat(filepath.Join(fixture.root, fixture.layout.InstallRoot, "3.1.0")); err != nil {
		t.Fatalf("the previous version was not kept for rollback: %v", err)
	}
	out := fixture.stdout.String()
	for _, want := range []string{"Installing 3.2.0 again over the installed inference node 3.1.0; its data stays", "Installing version 3.2.0", "SUCCESS"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Updating from") {
		t.Fatalf("a reinstall called itself an update:\n%s", out)
	}
}

func TestScenarioChoosingRestartRestartsTheServiceAndInstallsNothing(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	fixture.terminal = true
	fixture.answers = "restart\n" // the choice's name works as well as its number

	if code := fixture.run(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !fixture.runner.has("systemctl restart onprem-ai-inference-node.service") {
		t.Fatalf("the service was not restarted: %v", fixture.runner.calls)
	}
	if got := fixture.activeVersion(t); got != "3.1.0" {
		t.Fatalf("a restart changed the version to %s", got)
	}
	out := fixture.stdout.String()
	if !strings.Contains(out, "Restarted; the inference node is running and healthy.") || strings.Contains(out, "Installing version") {
		t.Fatalf("the restart output is wrong:\n%s", out)
	}
}

func TestScenarioARestartThatNeverBecomesHealthySaysWhereToLook(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.1.0")
	fixture.node.set(false, false)
	if code := fixture.run(t, "--if-installed", "restart"); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	errText := fixture.stderr.String()
	if !strings.Contains(errText, "did not become healthy in time after the restart") || !strings.Contains(errText, fixture.layout.EnvFile) {
		t.Fatalf("the failure does not say where to look:\n%s", errText)
	}
}

func TestScenarioChoosingResetWipesTheNodeAndInstallsItAgainAsTheSameNode(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	weights := filepath.Join(fixture.root, fixture.layout.DataDirectory, modelweights.DirectoryName, "onprem-ai", "llama", "weights.bin")
	if err := os.MkdirAll(filepath.Dir(weights), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(weights, []byte("weights"), 0o600); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(fixture.root, fixture.layout.DataDirectory)
	fixture.terminal = true
	// The menu choice, then the reset's own confirmation: the machine's name.
	fixture.answers = "3\n___probe___-gpu-host\n"

	if code := fixture.run(t); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	if _, err := os.Stat(weights); !os.IsNotExist(err) {
		t.Fatalf("the reset kept the model weights (%v)", err)
	}
	if joined, err := hasNodeCertificate(identity); err != nil || !joined {
		t.Fatalf("the reset removed the node's identity, so it would not come back as the same node (joined %v, %v)", joined, err)
	}
	out := fixture.stdout.String()
	for _, want := range []string{"Type the name of this machine (___probe___-gpu-host) to remove the data", "Installing 3.2.0 again over the reset inference node", "Installing version 3.2.0", "SUCCESS"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the output lacks %q:\n%s", want, out)
		}
	}
	if got := fixture.activeVersion(t); got != "3.2.0" {
		t.Fatalf("the active version is %s after the reset and install, want 3.2.0", got)
	}
}

func TestScenarioAResetWhoseConfirmationDoesNotMatchChangesNothing(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	fixture.terminal = true
	fixture.answers = "3\nsome-other-machine\n"

	if code := fixture.run(t); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	if !strings.Contains(fixture.stderr.String(), "the name did not match, so nothing was changed") {
		t.Fatalf("the refusal is wrong:\n%s", fixture.stderr.String())
	}
	fixture.assertNothingChanged(t, "3.1.0")
}

func TestScenarioWithoutATerminalNothingChangesAndTheFlagIsNamed(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	fixture.terminal = false

	if code := fixture.run(t); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	errText := fixture.stderr.String()
	if !strings.Contains(errText, "nothing was changed") || !strings.Contains(errText, "--if-installed restart|reinstall|reset") {
		t.Fatalf("the refusal does not name the flag:\n%s", errText)
	}
	fixture.assertNothingChanged(t, "3.1.0")
}

func TestScenarioTheActionFlagAnswersWithoutATerminal(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	if code := fixture.run(t, "--if-installed", "reinstall"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if got := fixture.activeVersion(t); got != "3.2.0" {
		t.Fatalf("--if-installed reinstall left %s active", got)
	}
	if strings.Contains(fixture.stdout.String(), "What do you want to do?") {
		t.Fatalf("the flag did not answer the question:\n%s", fixture.stdout.String())
	}
}

// TestScenarioIfInstalledUpdateIsRefusedAndNamesTheUpdatesPage: the removed
// action is a usage error (exit 2) that names where updates live and the
// action that installs again, and it changes nothing -- also when the
// installer offers a newer release.
func TestScenarioIfInstalledUpdateIsRefusedAndNamesTheUpdatesPage(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	if code := fixture.run(t, "--if-installed", "update"); code != 2 {
		t.Fatalf("exit %d, want 2\n%s", code, fixture.stderr.String())
	}
	want := "--if-installed update is removed: an inference node is updated only from its control plane (Updates page). " +
		"To install it again, use --if-installed reinstall. Nothing was changed."
	if !strings.Contains(fixture.stderr.String(), want) {
		t.Fatalf("the refusal lacks %q:\n%s", want, fixture.stderr.String())
	}
	fixture.assertNothingChanged(t, "3.1.0")
	if fixture.runner.kickstarts != 0 || len(fixture.runner.calls) != 0 {
		t.Fatalf("a refused action ran something: %v", fixture.runner.calls)
	}
}

func TestScenarioAnUnknownActionIsAUsageError(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	if code := fixture.run(t, "--if-installed", "upgrade"); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if want := `--if-installed "upgrade" is not one of restart, reinstall, reset.`; !strings.Contains(fixture.stderr.String(), want) {
		t.Fatalf("the usage error lacks %q:\n%s", want, fixture.stderr.String())
	}
	fixture.assertNothingChanged(t, "3.1.0")
}

func TestScenarioAnUnhealthyInstalledNodeIsSaidAndStillOffered(t *testing.T) {
	fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
	fixture.node.set(false, false)
	fixture.terminal = true
	fixture.answers = "4\n" // quit
	if code := fixture.run(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "version 3.1.0, installed, but not answering its health check") {
		t.Fatalf("the unhealthy node is not said:\n%s", fixture.stdout.String())
	}
}

func TestScenarioAFirstInstallIsNotAsked(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	fixture.terminal = true
	if code := fixture.run(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if strings.Contains(fixture.stdout.String(), "What do you want to do?") {
		t.Fatalf("a first install asked a question:\n%s", fixture.stdout.String())
	}
}

func TestScenarioIfInstalledReinstallReinstallsWithoutAsking(t *testing.T) {
	fixture := installedNodeScenario(t, "3.2.0", "3.2.0")
	if code := fixture.run(t, "--if-installed", "reinstall"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	out := fixture.stdout.String()
	if !strings.Contains(out, "Installing 3.2.0 again over the installed inference node 3.2.0") ||
		!strings.Contains(out, "Installing version 3.2.0") || strings.Contains(out, "What do you want to do?") {
		t.Fatalf("--if-installed reinstall did not reinstall without asking:\n%s", out)
	}
}

// TestScenarioTheRemovedInstallFlagsAreRefusedWithTheirReplacement pins rule
// 3 of the CLI names: an old flag is never a second spelling; it is refused,
// the refusal names its replacement, and nothing changes.
func TestScenarioTheRemovedInstallFlagsAreRefusedWithTheirReplacement(t *testing.T) {
	for flag, replacement := range map[string]string{
		"--takeover":              "use --if-installed reinstall",
		"--action":                "use --if-installed restart|reinstall|reset",
		"--version":               "this program installs only its own release; name the release in the one-line installer's address: curl -fsSL https://get.onprem.ai/node/vX.Y.Z | sh",
		"-v":                      "this program installs only its own release; name the release in the one-line installer's address: curl -fsSL https://get.onprem.ai/node/vX.Y.Z | sh",
		"--manifest-sha256":       "use --release-manifest-sha256 DIGEST",
		"--base-url":              "use --software-release-url URL",
		"--control-plane-address": "use --control-plane-addresses HOST[:PORT]",
		"-cp":                     "use --control-plane-addresses HOST[:PORT]",
		"--ca-sha256":             "use --control-plane-root-certificate-sha256 HEX",
	} {
		t.Run(flag, func(t *testing.T) {
			fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
			if code := fixture.run(t, flag, "x"); code != 2 {
				t.Fatalf("exit %d, want 2", code)
			}
			if want := "no longer takes " + flag + ": " + replacement; !strings.Contains(fixture.stderr.String(), want) {
				t.Fatalf("the refusal lacks %q:\n%s", want, fixture.stderr.String())
			}
			fixture.assertNothingChanged(t, "3.1.0")
		})
	}
}
