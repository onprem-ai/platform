package installer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeRootFiles lays down a program in root's program directory and a unit
// in the unit directory, as an earlier install left them.
func writeRootFiles(t *testing.T, root string, layout Layout, programs, units []string) {
	t.Helper()
	for _, program := range programs {
		path := filepath.Join(root, layout.RootProgram(program))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("___probe___ program"), 0o755); err != nil { //nolint:gosec // a test fixture standing for a root program
			t.Fatal(err)
		}
	}
	for _, unit := range units {
		path := filepath.Join(root, filepath.Dir(layout.ServiceFile), unit)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("[Unit]\n"), 0o644); err != nil { //nolint:gosec // a test fixture standing for a unit file
			t.Fatal(err)
		}
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// TestARenamedRootProgramLosesItsEarlierProgramAndUnit: a release that names
// a program under a new name leaves the new one and removes the earlier
// program and its unit, after stopping it, and keeps everything both sets name.
func TestARenamedRootProgramLosesItsEarlierProgramAndUnit(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	// A program name has no underscores, so the probe names are spelled with
	// dashes; no real program is called probe-old-guard.
	previous := RootSet{Programs: []string{"probe-old-guard", "update-root-programs"},
		Units: []string{"onprem-ai-probe-old-guard.service", "onprem-ai-root-programs.path"}}
	current := RootSet{Programs: []string{"probe-new-guard", "update-root-programs"},
		Units: []string{"onprem-ai-probe-new-guard.service", "onprem-ai-root-programs.path"}}
	writeRootFiles(t, root, layout, append(previous.Programs, "probe-new-guard"),
		append(previous.Units, "onprem-ai-probe-new-guard.service"))

	if err := install.RemoveDroppedRootPrograms(context.Background(), previous, current); err != nil {
		t.Fatal(err)
	}
	unitDirectory := filepath.Join(root, filepath.Dir(layout.ServiceFile))
	if exists(filepath.Join(root, layout.RootProgram("probe-old-guard"))) ||
		exists(filepath.Join(unitDirectory, "onprem-ai-probe-old-guard.service")) {
		t.Fatal("the earlier program or its unit is still on the machine")
	}
	for _, kept := range []string{
		filepath.Join(root, layout.RootProgram("probe-new-guard")),
		filepath.Join(root, layout.RootProgram("update-root-programs")),
		filepath.Join(unitDirectory, "onprem-ai-probe-new-guard.service"),
		filepath.Join(unitDirectory, "onprem-ai-root-programs.path"),
	} {
		if !exists(kept) {
			t.Fatalf("%s was removed, though the release still names it", kept)
		}
	}
	calls := runner.callsMatching("systemctl")
	if !slices.Equal(calls, []string{"systemctl disable --now onprem-ai-probe-old-guard.service", "systemctl daemon-reload"}) {
		t.Fatalf("the service manager calls = %v, want the earlier unit stopped, then the definitions read again", calls)
	}

	// A second run finds nothing left to remove and asks nothing of the
	// service manager: an interrupted run converges when it runs again.
	again := newFakeRunner()
	install2, err := New(layout, Dependencies{Runner: again, FSRoot: root, Say: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	if err := install2.RemoveDroppedRootPrograms(context.Background(), previous, current); err != nil {
		t.Fatal(err)
	}
	if calls := again.callsMatching("systemctl"); len(calls) != 0 {
		t.Fatalf("a second run asked the service manager %v, want nothing", calls)
	}
}

// TestTheRootUpdaterAndTheNodesOwnUnitAreNeverRemoved: whatever a record
// names, a run never removes the program running it or the inference node's
// own unit.
func TestTheRootUpdaterAndTheNodesOwnUnitAreNeverRemoved(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	ownUnit := filepath.Base(layout.ServiceFile)
	previous := RootSet{Programs: []string{"update-root-programs"}, Units: []string{ownUnit}}
	writeRootFiles(t, root, layout, previous.Programs, previous.Units)
	if err := install.RemoveDroppedRootPrograms(context.Background(), previous, RootSet{}); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(root, layout.RootProgram("update-root-programs"))) ||
		!exists(filepath.Join(root, layout.ServiceFile)) {
		t.Fatal("the root updater or the inference node's own unit was removed")
	}
}

// TestASetWithAPathOrAForeignUnitIsRefused: names reach a removal and a
// rename, so a set with anything but plain program names and this platform's
// units refuses the release, naming what is wrong.
func TestASetWithAPathOrAForeignUnitIsRefused(t *testing.T) {
	for name, set := range map[string]RootSet{
		"a path":             {Programs: []string{"../../usr/bin/sudo"}},
		"a hidden name":      {Programs: []string{".hidden"}},
		"an absolute path":   {Programs: []string{"/bin/sh"}},
		"a foreign unit":     {Programs: []string{"update-root-programs"}, Units: []string{"sshd.service"}},
		"a unit with a path": {Programs: []string{"update-root-programs"}, Units: []string{"onprem-ai-x/../../sshd.service"}},
		"a timer unit":       {Programs: []string{"update-root-programs"}, Units: []string{"onprem-ai-x.timer"}},
		"no program":         {},
		"a program twice":    {Programs: []string{"update-root-programs", "update-root-programs"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateRootSet(set)
			if err == nil || !strings.Contains(err.Error(), "the release") {
				t.Fatalf("ValidateRootSet(%+v) = %v, want a refusal naming the release", set, err)
			}
		})
	}
}

// TestTheCurrentSetIsWhatThisReleaseRenders: the set the build writes into the
// release names every root unit the installer renders, so the set has one
// definition.
func TestTheCurrentSetIsWhatThisReleaseRenders(t *testing.T) {
	install, layout, _ := newTestInstaller(t, "linux", newFakeRunner())
	set := install.CurrentRootSet([]string{"update-root-programs", "container-admission-control"})
	if err := ValidateRootSet(set); err != nil {
		t.Fatal(err)
	}
	for _, unit := range []string{layout.AdmissionControlUnitFile, layout.IdentityUnitFile, layout.RootProgramsPathUnitFile,
		layout.RootProgramsUnitFile, layout.RootProgramsPreviousUnitFile} {
		if !slices.Contains(set.Units, filepath.Base(unit)) {
			t.Fatalf("the set %v does not name %s", set.Units, filepath.Base(unit))
		}
	}
	if !slices.Equal(set.Programs, []string{"container-admission-control", "update-root-programs"}) {
		t.Fatalf("programs = %v, want them sorted", set.Programs)
	}
}
