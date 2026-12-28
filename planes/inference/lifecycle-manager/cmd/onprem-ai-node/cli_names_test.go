// The commands and flags the CLI names change brought: stop and start,
// remove-data's --keep-model-weights refusal, connect --dry-run, uninstall
// --json, the refusal of run's diagnostics address flags, and the refusal of every removed
// flag and command with its replacement (docs/architecture/installation.md).
package main

import (
	"encoding/json"
	"errors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
)

// TestStopStopsEverythingAndKeepsItStoppedAfterAReboot: the services are
// disabled and stopped, the model containers, the engines and the GPU health
// monitoring container are stopped, nothing is deleted, and the next step
// names start.
func TestStopStopsEverythingAndKeepsItStoppedAfterAReboot(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runStopCommandWith); code != 0 {
		t.Fatalf("stop: exit %d\n%s", code, fixture.stderr.String())
	}
	if !fixture.runner.has("systemctl disable --now " + fixture.layout.ServiceLabel) {
		t.Fatalf("stop did not disable and stop the service, so it would start again after a reboot: %v", fixture.runner.calls)
	}
	removed := strings.Join(fixture.docker.removed, "\n")
	for _, want := range []string{"container replica-container-1", "container dcgm-container"} {
		if !strings.Contains(removed, want) {
			t.Fatalf("stop did not stop %q:\n%s", want, removed)
		}
	}
	if strings.Contains(removed, "image ") {
		t.Fatalf("stop removed a model image:\n%s", removed)
	}
	if !fixture.exists(filepath.Join(fixture.layout.DataDirectory, modelweights.DirectoryName, "onprem-ai", "llama", "weights.bin")) ||
		!fixture.exists(filepath.Join(fixture.layout.DataDirectory, "inference-node.sqlite")) {
		t.Fatal("stop deleted the node's data or its model weights")
	}
	if len(fixture.fake.Leaves()) != 0 {
		t.Fatal("stop told the control plane the node is leaving")
	}
	if !strings.Contains(fixture.stdout.String(), "sudo onprem-ai-node start") {
		t.Fatalf("stop does not name the next step:\n%s", fixture.stdout.String())
	}
}

// runAsUser runs one command as a user who is not root.
func (f *membershipFixture) runAsUser(t *testing.T, run func(config.Settings, []string, uninstallSeams) int, args ...string) int {
	t.Helper()
	f.stdout.Reset()
	f.stderr.Reset()
	seams := f.seams()
	seams.isRoot = func() bool { return false }
	return run(f.settings(), args, seams)
}

// TestStopAndStartRefuseWithoutRoot: both name the command to type and
// change nothing.
func TestStopAndStartRefuseWithoutRoot(t *testing.T) {
	for name, run := range map[string]func(*testing.T, *membershipFixture) int{
		"stop":  func(t *testing.T, f *membershipFixture) int { return f.runAsUser(t, runStopCommandWith) },
		"start": func(t *testing.T, f *membershipFixture) int { return f.runAsUser(t, startCommand) },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newMembershipFixture(t)
			if code := run(t, fixture); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			if want := "must run as root"; !strings.Contains(fixture.stderr.String(), want) ||
				!strings.Contains(fixture.stderr.String(), "sudo onprem-ai-node "+name) {
				t.Fatalf("the refusal lacks the reason and the command:\n%s", fixture.stderr.String())
			}
			if len(fixture.runner.calls) != 0 || len(fixture.docker.removed) != 0 {
				t.Fatalf("a refused %s changed something: %v %v", name, fixture.runner.calls, fixture.docker.removed)
			}
		})
	}
}

// startCommand is start in the shape of the commands that take the settings.
func startCommand(_ config.Settings, args []string, seams uninstallSeams) int {
	return runStartCommandWith(args, seams)
}

// TestStartEnablesAndStartsTheServices: start undoes stop: the services are
// enabled and started again and the node answers its health check.
func TestStartEnablesAndStartsTheServices(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, startCommand); code != 0 {
		t.Fatalf("start: exit %d\n%s", code, fixture.stderr.String())
	}
	if !fixture.runner.has("systemctl enable --now " + fixture.layout.ServiceLabel) {
		t.Fatalf("start did not enable and start the service: %v", fixture.runner.calls)
	}
	if !strings.Contains(fixture.stdout.String(), "Started:") {
		t.Fatalf("start does not say the node runs:\n%s", fixture.stdout.String())
	}
}

// TestStopAndStartTakeNoArguments: an argument is a usage error.
func TestStopAndStartTakeNoArguments(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runStopCommandWith, "--now"); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if len(fixture.runner.calls) != 0 {
		t.Fatalf("a usage error changed something: %v", fixture.runner.calls)
	}
}

// TestRemoveDataRefusesToKeepWeightsInsideTheDataDirectory: the flag cannot
// be honored there, so it is refused with the reason before anything
// changes.
func TestRemoveDataRefusesToKeepWeightsInsideTheDataDirectory(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--keep-model-weights", "--yes"); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	errText := fixture.stderr.String()
	if !strings.Contains(errText, "--keep-model-weights cannot keep the model weights") ||
		!strings.Contains(errText, "inside the data directory") || !strings.Contains(errText, "Nothing was changed") {
		t.Fatalf("the refusal lacks its reason:\n%s", errText)
	}
	if fixture.runner.has("systemctl disable") || len(fixture.docker.removed) != 0 {
		t.Fatal("the refused remove-data changed something")
	}
}

// TestRemoveDataPlanSaysWhatStays: the plan says the software stays, the
// service stays stopped, and the control plane keeps listing the node.
func TestRemoveDataPlanSaysWhatStays(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--dry-run"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	out := fixture.stdout.String()
	for _, want := range []string{"the installed software", "The inference node service stays stopped",
		"the control plane keeps listing this inference node", "Dry run: nothing was changed."} {
		if !strings.Contains(out, want) {
			t.Fatalf("the plan lacks %q:\n%s", want, out)
		}
	}
}

// TestConnectDryRunChangesNothingAndKeepsTheJoinTokenFile: the dry run
// names what would happen; the join token file is not read, so it stays.
func TestConnectDryRunChangesNothingAndKeepsTheJoinTokenFile(t *testing.T) {
	fixture := newMembershipFixture(t)
	file := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(file, []byte("join_token=___probe___token\nca_sha256="+fixture.fake.Authority().Fingerprint()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := fixture.runCommand(t, runConnectCommandWith, "--dry-run", "--remove-data", "--join-token-file", file); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	out := fixture.stdout.String()
	for _, want := range []string{"This stops the inference node service.", "This removes:",
		"It checks that every control plane address (" + fixture.fake.Address() + ") presents the root certificate the command pins",
		"joins the control plane through the first address that passes", "Dry run: nothing was changed."} {
		if !strings.Contains(out, want) {
			t.Fatalf("the dry run lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("the dry run deleted the join token file: %v", err)
	}
	if fixture.runner.has("systemctl") || len(fixture.docker.removed) != 0 || len(fixture.fake.Leaves()) != 0 {
		t.Fatalf("the dry run changed something: %v %v", fixture.runner.calls, fixture.docker.removed)
	}
}

// TestTheRemovedMembershipFlagsAreRefused: --wipe, --ca-sha256 and
// --control-plane-address are refused with their replacement.
func TestTheRemovedMembershipFlagsAreRefused(t *testing.T) {
	for _, testCase := range []struct {
		run         func(*testing.T, *membershipFixture) int
		flag, want  string
		commandName string
	}{
		{func(t *testing.T, f *membershipFixture) int {
			return f.runCommand(t, runDisconnectCommandWith, "--wipe")
		},
			"--wipe", "use --remove-data", "disconnect"},
		{func(t *testing.T, f *membershipFixture) int {
			return f.runCommand(t, runConnectCommandWith, "--wipe", "--join-token", "x")
		}, "--wipe", "use --remove-data", "connect"},
		{func(t *testing.T, f *membershipFixture) int {
			return f.runCommand(t, runConnectCommandWith, "--ca-sha256", "ab", "--join-token", "x")
		}, "--ca-sha256", "use --control-plane-root-certificate-sha256 HEX", "connect"},
		{func(t *testing.T, f *membershipFixture) int {
			return f.runCommand(t, runConnectCommandWith, "--control-plane-address", "10.0.0.1")
		}, "--control-plane-address", "use --control-plane-addresses HOST[:PORT]", "connect"},
	} {
		t.Run(testCase.commandName+" "+testCase.flag, func(t *testing.T) {
			fixture := newMembershipFixture(t)
			if code := testCase.run(t, fixture); code != 2 {
				t.Fatalf("exit %d, want 2", code)
			}
			want := "onprem-ai-node " + testCase.commandName + " no longer takes " + testCase.flag + ": " + testCase.want
			if !strings.Contains(fixture.stderr.String(), want) {
				t.Fatalf("the refusal lacks %q:\n%s", want, fixture.stderr.String())
			}
			if len(fixture.runner.calls) != 0 {
				t.Fatalf("a refused flag changed something: %v", fixture.runner.calls)
			}
		})
	}
}

// TestTheRemovedCommandsAreRefusedWithTheirReplacement: reset, model-dir
// and error-reports show are not second spellings.
func TestTheRemovedCommandsAreRefusedWithTheirReplacement(t *testing.T) {
	for words, want := range map[string]string{
		"reset":              "onprem-ai-node reset is now onprem-ai-node remove-data",
		"model-dir get":      "onprem-ai-node model-dir is now onprem-ai-node cached-file-set-dir",
		"error-reports show": "onprem-ai-node error-reports export ID",
	} {
		if refusal := removedCommandRefusal(strings.Fields(words)); !strings.Contains(refusal, want) {
			t.Fatalf("the refusal of %q = %q, want it to contain %q", words, refusal, want)
		}
	}
	for _, words := range []string{"remove-data", "cached-file-set-dir get", "error-reports list", "stop"} {
		if refusal := removedCommandRefusal(strings.Fields(words)); refusal != "" {
			t.Fatalf("the current command %q was refused: %q", words, refusal)
		}
	}
}

// TestUpdateIsRefusedWithTheUpdatesPageAndTheRepairAndRunsNothing: an
// inference node is updated only by its control plane, so the program itself
// (a re-exec of this binary as main) refuses `update` and `update --rollback`
// with exit 2, names the Updates page and the uninstall-and-install repair,
// and runs nothing: no other program is started and no file is written.
func TestUpdateIsRefusedWithTheUpdatesPageAndTheRepairAndRunsNothing(t *testing.T) {
	for _, args := range [][]string{{"update"}, {"update", "--rollback"}, {"update", "--release", "3.2.0"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			bin := t.TempDir()
			marker := filepath.Join(t.TempDir(), "___probe___-ran")
			// Every program the command could start through PATH records that it ran.
			for _, name := range []string{"systemctl", "docker", "podman", "chown", "sudo"} {
				script := "#!/bin/sh\necho " + name + " >> " + marker + "\n"
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			workDir := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			command := exec.CommandContext(t.Context(), executable, args...)
			command.Dir = workDir
			command.Env = []string{runMainEnvironment + "=1", "PATH=" + bin, "HOME=" + workDir}
			var stdout, stderr strings.Builder
			command.Stdout, command.Stderr = &stdout, &stderr
			err = command.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
				t.Fatalf("onprem-ai-node %s: %v, want exit 2\nstderr:\n%s", strings.Join(args, " "), err, stderr.String())
			}
			for _, want := range []string{
				"onprem-ai-node update is removed: an inference node is updated only from its control plane (Updates page)",
				"sudo onprem-ai-node uninstall",
				"installed again with the command from Servers, Add Inference Node",
				"Nothing was changed.",
			} {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("the refusal lacks %q:\n%s", want, stderr.String())
				}
			}
			if stdout.Len() != 0 {
				t.Fatalf("a refused command printed to standard output:\n%s", stdout.String())
			}
			if ran, err := os.ReadFile(marker); err == nil {
				t.Fatalf("a refused command started programs:\n%s", ran)
			}
			if entries, err := os.ReadDir(workDir); err != nil || len(entries) != 0 {
				t.Fatalf("a refused command wrote into its working directory: %v %v", entries, err)
			}
		})
	}
}

// TestTheHelpNamesNoUpdateCommandOrAction: the help text never offers what
// is refused -- no `onprem-ai-node update` command and no
// `--if-installed update` action.
func TestTheHelpNamesNoUpdateCommandOrAction(t *testing.T) {
	_, programHelp := captureCLIOutput(t, func() { usage(os.Stderr) })
	for _, forbidden := range []string{"onprem-ai-node update", "'update'", "update|", "update, restart"} {
		if strings.Contains(programHelp, forbidden) {
			t.Fatalf("the usage text offers the removed %q:\n%s", forbidden, programHelp)
		}
	}
	if !strings.Contains(programHelp, "--if-installed restart|reinstall|reset") {
		t.Fatalf("the usage text does not name the --if-installed actions:\n%s", programHelp)
	}
	fixture := newJoinedInstallFixture(t, "3.2.0")
	if code := fixture.run(t, "-h"); code != 2 {
		t.Fatalf("install -h: exit %d, want 2", code)
	}
	installHelp := fixture.stderr.String()
	if strings.Contains(installHelp, "update (") || strings.Contains(installHelp, "update|") {
		t.Fatalf("install's help offers the removed update action:\n%s", installHelp)
	}
	if !strings.Contains(installHelp, "restart (restart the service, change nothing else)") {
		t.Fatalf("install's help does not name the restart action:\n%s", installHelp)
	}
}

// TestUninstallJSONPrintsOneDocumentAlone: with --json, standard output is
// one JSON document (the plan goes to standard error), and the dry run
// names the paths it would remove.
func TestUninstallJSONPrintsOneDocumentAlone(t *testing.T) {
	fixture := newUninstallFixture(t)
	if code := fixture.run(t, "--dry-run", "--json", "--remove-data"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	var result uninstallJSONResult
	if err := json.Unmarshal(fixture.stdout.Bytes(), &result); err != nil {
		t.Fatalf("standard output is not one JSON document: %v\n%s", err, fixture.stdout.String())
	}
	if !result.DryRun || !result.RemoveData || len(result.Paths) == 0 || result.ControlPlane != nil {
		t.Fatalf("the dry run's document = %+v", result)
	}
	if !result.ModelWeightsRemoved || result.InferenceNodeID == nil || *result.InferenceNodeID != fixture.nodeID {
		t.Fatalf("the document does not name the node and its weights: %+v", result)
	}
	if !strings.Contains(fixture.stderr.String(), "This removes:") {
		t.Fatalf("the plan is not on standard error:\n%s", fixture.stderr.String())
	}
}

// TestRunRefusesTheDiagnosticsAddressFlagsAndSaysNoAddressIsNeeded: the
// node serves its health and status endpoints on a Unix socket, so every
// flag that once named an address is refused with that fact, and nothing
// starts.
func TestRunRefusesTheDiagnosticsAddressFlagsAndSaysNoAddressIsNeeded(t *testing.T) {
	for _, arg := range []string{"--node-diagnostics-address", "--node-diagnostics-address=127.0.0.1:9317", "--host", "-port=9317"} {
		var stderr strings.Builder
		if !refuseRemovedFlags("run", []string{arg, "127.0.0.1:9317"}, runRemovedFlags, &stderr) {
			t.Fatalf("run %s was not refused", arg)
		}
		for _, want := range []string{"no longer takes", "no address is needed any more", "diagnostics.sock", "Nothing was changed"} {
			if !strings.Contains(stderr.String(), want) {
				t.Fatalf("the refusal of %s lacks %q: %s", arg, want, stderr.String())
			}
		}
	}
}
