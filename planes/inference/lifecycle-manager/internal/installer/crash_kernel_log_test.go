package installer

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
)

func TestTheCrashKernelLogUnitRunsBeforeEveryStartOfTheNode(t *testing.T) {
	install, layout, _ := newTestInstaller(t, "linux", newFakeRunner())
	unit, ok := install.rootUnits()[layout.CrashKernelLogUnitFile]
	if !ok {
		t.Fatalf("the root units lack %s", layout.CrashKernelLogUnitFile)
	}
	node := filepath.Base(layout.ServiceFile)
	for _, want := range []string{"Before=" + node + "\n", "WantedBy=" + node + "\n", "Type=oneshot\n", "User=root\n", "ExecStart=/bin/sh -c '"} {
		if !strings.Contains(unit, want) {
			t.Fatalf("the unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "Requires=") || strings.Contains(unit, "RequiredBy=") {
		t.Fatalf("a failure of the unit must not keep the node from starting:\n%s", unit)
	}
	if !slices.Contains(install.CurrentRootSet([]string{"update-root-programs"}).Units, filepath.Base(layout.CrashKernelLogUnitFile)) {
		t.Fatal("the release's root set does not name the unit, so an update would never write it")
	}
	if err := ValidateRootSet(install.CurrentRootSet([]string{"update-root-programs"})); err != nil {
		t.Fatal(err)
	}
}

// TestTheCrashKernelLogPathsAreTheOnesTheNodeReads: the unit writes where the
// node reads, the runtime directory root owns and the service group reads.
func TestTheCrashKernelLogPathsAreTheOnesTheNodeReads(t *testing.T) {
	layout, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	if layout.CrashKernelLogFile() != config.SystemCrashKernelLogFilePath("linux") ||
		layout.CrashKernelLogResultFile() != config.SystemCrashKernelLogResultFilePath("linux") {
		t.Fatalf("the unit writes %s and %s, the node reads %s and %s", layout.CrashKernelLogFile(), layout.CrashKernelLogResultFile(),
			config.SystemCrashKernelLogFilePath("linux"), config.SystemCrashKernelLogResultFilePath("linux"))
	}
	if filepath.Dir(layout.CrashKernelLogFile()) != layout.RuntimeDirectory {
		t.Fatalf("the copy %s is not in root's runtime directory %s (L1)", layout.CrashKernelLogFile(), layout.RuntimeDirectory)
	}
}

// TestTheUnitsScriptIsTheScriptEscapedForSystemd: systemd expands $ and %
// itself, so the unit doubles them; undoing that gives the script back.
func TestTheUnitsScriptIsTheScriptEscapedForSystemd(t *testing.T) {
	install, layout, _ := newTestInstaller(t, "linux", newFakeRunner())
	unit := install.rootUnits()[layout.CrashKernelLogUnitFile]
	start := strings.Index(unit, "ExecStart=/bin/sh -c '")
	if start < 0 {
		t.Fatalf("no ExecStart line:\n%s", unit)
	}
	line := unit[start+len("ExecStart=/bin/sh -c '"):]
	line, _, _ = strings.Cut(line, "\n")
	escaped := strings.TrimSuffix(line, "'")
	if strings.Contains(escaped, "'") {
		t.Fatalf("the script holds a single quote, which ends systemd's quoting early: %s", escaped)
	}
	unescaped := strings.NewReplacer("$$", "$", "%%", "%").Replace(escaped)
	want := crashKernelLogScript(config.KdumpCrashDirectory, layout.CrashKernelLogFile(), layout.CrashKernelLogResultFile(), layout.ServiceGroup)
	if unescaped != want {
		t.Fatalf("the unit's script, unescaped =\n%s\nwant\n%s", unescaped, want)
	}
}

// runCrashKernelLogScript runs the unit's script with sh over a test
// machine's crash and runtime directories, as this test's own group.
func runCrashKernelLogScript(t *testing.T, crashDirectory, runtimeDirectory string) (string, error) {
	t.Helper()
	group, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Fatal(err)
	}
	script := crashKernelLogScript(crashDirectory, filepath.Join(runtimeDirectory, "crash-kernel-log.txt"),
		filepath.Join(runtimeDirectory, "crash-kernel-log-result.txt"), group.Name)
	output, err := exec.CommandContext(context.Background(), "/bin/sh", "-c", script).CombinedOutput()
	return string(output), err
}

func TestTheScriptAnswersNoneWhenKdumpWroteNothing(t *testing.T) {
	crashDirectory, runtimeDirectory := t.TempDir(), t.TempDir()
	stale := filepath.Join(runtimeDirectory, "crash-kernel-log.txt")
	if err := os.WriteFile(stale, []byte("an earlier boot's copy"), 0o640); err != nil {
		t.Fatal(err)
	}
	if output, err := runCrashKernelLogScript(t, crashDirectory, runtimeDirectory); err != nil {
		t.Fatalf("the script failed: %v\n%s", err, output)
	}
	result, err := os.ReadFile(filepath.Join(runtimeDirectory, "crash-kernel-log-result.txt"))
	if err != nil || string(result) != "none\n" {
		t.Fatalf("the answer = %q (%v), want none", result, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("an earlier copy is left behind with no kdump file to stand for (%v)", err)
	}
}

func TestTheScriptCopiesTheNewestKdumpFileWithItsTimeForTheGroup(t *testing.T) {
	crashDirectory, runtimeDirectory := t.TempDir(), t.TempDir()
	older := filepath.Join(crashDirectory, "127.0.0.1-2026-11-17-21:40:00", "vmcore-dmesg.txt")
	newer := filepath.Join(crashDirectory, "127.0.0.1-2026-11-17-21:45:36", "vmcore-dmesg.txt")
	for _, path := range []string{older, newer} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(older, []byte("[ 1.0] an older panic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newest := strings.Repeat("x", config.CrashKernelLogTailBytes) + "\n[ 97.651010] Kernel panic - not syncing: Out of memory\n"
	if err := os.WriteFile(newer, []byte(newest), 0o600); err != nil {
		t.Fatal(err)
	}
	olderTime := time.Date(2026, 11, 17, 21, 40, 0, 0, time.UTC)
	newerTime := time.Date(2026, 11, 17, 21, 45, 36, 0, time.UTC)
	if err := os.Chtimes(older, olderTime, olderTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, newerTime, newerTime); err != nil {
		t.Fatal(err)
	}
	if output, err := runCrashKernelLogScript(t, crashDirectory, runtimeDirectory); err != nil {
		t.Fatalf("the script failed: %v\n%s", err, output)
	}
	result, err := os.ReadFile(filepath.Join(runtimeDirectory, "crash-kernel-log-result.txt"))
	if err != nil || string(result) != "copied "+newer+"\n" {
		t.Fatalf("the answer = %q (%v), want the newest kdump file named", result, err)
	}
	copyPath := filepath.Join(runtimeDirectory, "crash-kernel-log.txt")
	copied, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(copied) != config.CrashKernelLogTailBytes || !strings.HasSuffix(string(copied), "Kernel panic - not syncing: Out of memory\n") {
		t.Fatalf("the copy holds %d bytes ending %q, want the last %d bytes of the newest file", len(copied),
			string(copied[max(len(copied)-60, 0):]), config.CrashKernelLogTailBytes)
	}
	information, err := os.Stat(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !information.ModTime().Equal(newerTime) {
		t.Fatalf("the copy's time = %s, want the kdump file's %s: the node judges by it whether the panic is its restart's",
			information.ModTime(), newerTime)
	}
	if information.Mode().Perm() != 0o640 {
		t.Fatalf("the copy's mode = %o, want 0640: readable by the service group, by nobody else", information.Mode().Perm())
	}
}

func TestStartServiceEnablesTheCrashKernelLogUnitBeforeTheNode(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _ := newTestInstaller(t, "linux", runner)
	if err := install.StartService(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := runner.callsMatching("systemctl enable")
	crashLog := slices.Index(calls, "systemctl enable --now "+filepath.Base(layout.CrashKernelLogUnitFile))
	node := slices.Index(calls, "systemctl enable --now "+layout.ServiceLabel)
	if crashLog < 0 || node < 0 || crashLog > node {
		t.Fatalf("the enables = %v, want the crash kernel log unit enabled before the node starts", calls)
	}
}
