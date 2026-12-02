package rootprograms

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
)

// TestA4xUpdateMovesTheMachineToTheRenamedProgram: a 4.x root updater installs
// only the names compiled into it, so it puts the 5.0 container admission
// control on the machine under its earlier file name and then asks the 5.0
// version to write the units. That step installs the program under its new
// name, starts its service, removes the earlier program and unit, and records
// the 5.0 set, so the next update installs by the release's own set.
func TestA4xUpdateMovesTheMachineToTheRenamedProgram(t *testing.T) {
	trial := newTestRoot(t)
	trial.writeRecord("4.7.0")
	trial.writeFile(trial.layout.RootProgram("docker-admission-control"), "___probe___ 5.0 admission control", 0o755)
	trial.writeFile(trial.layout.RootProgram("update-root-programs"), "___probe___ root updater", 0o755)
	earlierUnit := "/etc/systemd/system/onprem-ai-docker-admission-control.service"
	trial.writeFile(earlierUnit, "[Unit]\n", 0o644)
	trial.runner.droppedUnits = []string{"onprem-ai-docker-admission-control.service"}

	if err := WriteUnits(trial.deps); err != nil {
		t.Fatalf("WriteUnits() = %v", err)
	}

	renamed, err := os.ReadFile(trial.path(trial.layout.RootProgram("container-admission-control")))
	if err != nil || string(renamed) != "___probe___ 5.0 admission control" {
		t.Fatalf("the program under its new name = %q (%v), want the bytes the 4.x version installed", renamed, err)
	}
	for _, gone := range []string{trial.layout.RootProgram("docker-admission-control"), earlierUnit} {
		if _, err := os.Lstat(trial.path(gone)); !os.IsNotExist(err) {
			t.Fatalf("%s is still on the machine (%v)", gone, err)
		}
	}
	if _, err := os.Lstat(trial.path(trial.layout.AdmissionControlUnitFile)); err != nil {
		t.Fatalf("the new unit is not written: %v", err)
	}
	var started, stopped bool
	for _, command := range trial.runner.commands {
		line := strings.Join(command, " ")
		if line == "systemctl restart onprem-ai-container-admission-control.service" {
			started = true
		}
		if line == "systemctl disable --now onprem-ai-docker-admission-control.service" {
			if !started {
				t.Fatal("the earlier service stopped before the new one started")
			}
			stopped = true
		}
	}
	if !started || !stopped {
		t.Fatalf("commands = %v, want the new service restarted and the earlier one stopped", trial.runner.commands)
	}
	var written struct {
		Release   string             `json:"release"`
		Installed *installer.RootSet `json:"installed"`
	}
	if err := json.Unmarshal([]byte(trial.recordBody()), &written); err != nil {
		t.Fatal(err)
	}
	if written.Release != "4.7.0" || written.Installed == nil ||
		strings.Join(written.Installed.Programs, ",") != "container-admission-control,directory-preparation,update-root-programs" {
		t.Fatalf("record = %s, want the 5.0 set beside the release it was installed from", trial.recordBody())
	}

	// The version that ran the update reloads and restarts afterwards, and a
	// second run of this step changes nothing.
	// The first run enabled the crash kernel log unit, which leaves the node's
	// unit wanting it.
	trial.writeFile(filepath.Join(filepath.Dir(trial.layout.CrashKernelLogUnitFile),
		filepath.Base(trial.layout.ServiceFile)+".wants", filepath.Base(trial.layout.CrashKernelLogUnitFile)), "", 0o644)
	commandsBefore := len(trial.runner.commands)
	if err := WriteUnits(trial.deps); err != nil {
		t.Fatalf("a second WriteUnits() = %v", err)
	}
	for _, command := range trial.runner.commands[commandsBefore:] {
		if command[0] == "systemctl" {
			t.Fatalf("a second run asked the service manager %v, want nothing", command)
		}
	}
}
