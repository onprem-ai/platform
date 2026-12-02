package installer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
)

// newSayingTestInstaller is newTestInstaller that also hands back what the
// run said to the operator.
func newSayingTestInstaller(t *testing.T, runner *fakeRunner) (*Installer, Layout, string, *bytes.Buffer) {
	t.Helper()
	layout, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	said := &bytes.Buffer{}
	install, err := New(layout, Dependencies{
		Runner:   runner,
		Say:      func(format string, args ...any) { fmt.Fprintf(said, format+"\n", args...) },
		Sleep:    func(context.Context, time.Duration) error { return nil },
		FSRoot:   root,
		LookPath: dockerOnlyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	return install, layout, root, said
}

func TestTheNodeUnitReadsTheSystemJournalThroughItsGroup(t *testing.T) {
	runner := newFakeRunner()
	runner.linuxGroups[hostlog.JournalReadGroup] = true
	install, layout, root, said := newSayingTestInstaller(t, runner)
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	node, err := os.ReadFile(filepath.Join(root, layout.ServiceFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(node), "\nSupplementaryGroups=systemd-journal\n") {
		t.Fatalf("the node unit does not let the service account read the system journal:\n%s", node)
	}
	if strings.Contains(said.String(), "Warning") {
		t.Fatalf("the run warned on a machine that has the journal group:\n%s", said)
	}
}

// TestTheNodeUnitNamesNoMissingGroupAndTheRunSaysWhatItCosts: systemd
// refuses to start a unit whose SupplementaryGroups= names a group the
// machine lacks, so the line is left out, and the operator reads what the
// node then cannot read and how to fix it.
func TestTheNodeUnitNamesNoMissingGroupAndTheRunSaysWhatItCosts(t *testing.T) {
	install, layout, root, said := newSayingTestInstaller(t, newFakeRunner())
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	node, err := os.ReadFile(filepath.Join(root, layout.ServiceFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(node), "SupplementaryGroups=") {
		t.Fatalf("the node unit names a group this machine does not have, and would not start:\n%s", node)
	}
	for _, want := range []string{"this machine has no systemd-journal group", "sudo groupadd --system systemd-journal", "--if-installed reinstall"} {
		if !strings.Contains(said.String(), want) {
			t.Fatalf("the run's warning lacks %q:\n%s", want, said)
		}
	}
}

func TestTheJournalIsKeptOnDiskOnceAndTheSecondRunChangesNothing(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root, _ := newSayingTestInstaller(t, runner)
	if err := install.KeepJournalAcrossRestarts(context.Background()); err != nil {
		t.Fatal(err)
	}
	dropIn, err := os.ReadFile(filepath.Join(root, layout.JournaldDropInFile))
	if err != nil || !strings.Contains(string(dropIn), "[Journal]\nStorage=persistent\n") {
		t.Fatalf("the drop-in = %q (%v), want Storage=persistent in its [Journal] section", dropIn, err)
	}
	if !strings.HasPrefix(layout.JournaldDropInFile, journaldDropInDirectory+"/") {
		t.Fatalf("the drop-in %s is not in %s: the operator's journald.conf is never edited", layout.JournaldDropInFile, journaldDropInDirectory)
	}
	want := []string{
		"systemctl restart systemd-journald.service",
		"systemd-tmpfiles --create --prefix /var/log/journal",
		"journalctl --flush",
	}
	var calls []string
	for _, prefix := range []string{"systemctl", "systemd-tmpfiles", "journalctl"} {
		calls = append(calls, runner.callsMatching(prefix)...)
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("the steps = %v, want %v: journald reads the drop-in at its restart, the journal directory gets "+
			"systemd's own group and permissions, and the journal in memory moves to disk", calls, want)
	}
	if err := install.KeepJournalAcrossRestarts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if again := runner.callsMatching("systemctl"); len(again) != 1 {
		t.Fatalf("a second run restarted journald again: %v", again)
	}
}

// TestTheOperatorsJournalStorageIsKept: an administrator who chose where the
// journal is stored chose it; the run keeps it and says what it costs.
func TestTheOperatorsJournalStorageIsKept(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root, said := newSayingTestInstaller(t, runner)
	operatorDropIn := filepath.Join(root, journaldDropInDirectory, "90-site.conf")
	if err := os.MkdirAll(filepath.Dir(operatorDropIn), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(operatorDropIn, []byte("# site policy\n[Journal]\nStorage=volatile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := install.KeepJournalAcrossRestarts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, layout.JournaldDropInFile)); !os.IsNotExist(err) {
		t.Fatalf("the run wrote its drop-in over the administrator's Storage=volatile (%v)", err)
	}
	if calls := runner.callsMatching("systemctl"); len(calls) != 0 {
		t.Fatalf("the run restarted journald on a machine it changed nothing on: %v", calls)
	}
	for _, want := range []string{"Storage=volatile", filepath.Join(journaldDropInDirectory, "90-site.conf"), "cannot name its cause"} {
		if !strings.Contains(said.String(), want) {
			t.Fatalf("the run's warning lacks %q:\n%s", want, said)
		}
	}
}

func TestAJournaldStepThatFailsNamesTheStepAndItsReason(t *testing.T) {
	runner := newFakeRunner()
	runner.systemctlRefuses = true
	install, layout, _, _ := newSayingTestInstaller(t, runner)
	err := install.KeepJournalAcrossRestarts(context.Background())
	if err == nil {
		t.Fatal("a refused journald restart passed")
	}
	for _, want := range []string{layout.JournaldDropInFile, "systemctl restart systemd-journald.service", "does not exist"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the failure lacks %q: %v", want, err)
		}
	}
}

// TestTheInstallWarnsAboutPanicOnOutOfMemoryAndChangesNothing: the setting
// is reported with its cost, where it is set and the fix; the install
// neither refuses nor changes it.
func TestTheInstallWarnsAboutPanicOnOutOfMemoryAndChangesNothing(t *testing.T) {
	install, _, root, said := newSayingTestInstaller(t, newFakeRunner())
	sysctlFile := filepath.Join(root, "/etc/sysctl.d/60-onprem-ai.conf")
	for path, content := range map[string]string{
		filepath.Join(root, "/proc/sys/vm/panic_on_oom"): "1\n",
		sysctlFile: "vm.panic_on_oom = 1\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	install.WarnAboutMachineSettings()
	for _, want := range []string{
		"Warning: This machine restarts when it runs out of memory (vm.panic_on_oom = 1).",
		"Cause:   The kernel stops the whole machine",
		"Set in: /etc/sysctl.d/60-onprem-ai.conf (line 1): vm.panic_on_oom = 1",
		"Fix:     1. Change the line above to 'vm.panic_on_oom = 0'",
		"         2. sudo sysctl --system",
	} {
		if !strings.Contains(said.String(), want) {
			t.Fatalf("the warning lacks %q:\n%s", want, said)
		}
	}
	if content, err := os.ReadFile(sysctlFile); err != nil || string(content) != "vm.panic_on_oom = 1\n" {
		t.Fatalf("the install changed the administrator's setting: %q (%v)", content, err)
	}
}

// TestTheUninstallRemovesOurDropInAndLeavesTheMachinesJournal: the journal
// directory holds the whole machine's logs and is journald's.
func TestTheUninstallRemovesOurDropInAndLeavesTheMachinesJournal(t *testing.T) {
	install, layout, _ := newTestInstaller(t, "linux", newFakeRunner())
	paths := install.UninstallPaths(layout.DataDirectory, true)
	for _, want := range []string{layout.JournaldDropInFile, layout.CrashKernelLogUnitFile} {
		if !slices.Contains(paths, want) {
			t.Fatalf("the uninstall does not remove %s: %v", want, paths)
		}
	}
	for _, path := range paths {
		if strings.HasPrefix(path, persistentJournalDirectory) || path == journaldConfigFile || path == journaldDropInDirectory {
			t.Fatalf("the uninstall removes %s, which is not the installation's", path)
		}
	}
}
