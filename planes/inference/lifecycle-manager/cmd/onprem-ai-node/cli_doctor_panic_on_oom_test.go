package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePanicOnOutOfMemory(t *testing.T, root, value string) {
	t.Helper()
	path := filepath.Join(root, "proc", "sys", "vm", "panic_on_oom")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDoctorWarnsAboutPanicOnOutOfMemoryWithoutDegradingTheVerdict: the
// doctor names the setting, its cost and the fix; the node works, so the
// verdict does not change for it.
func TestDoctorWarnsAboutPanicOnOutOfMemoryWithoutDegradingTheVerdict(t *testing.T) {
	root := t.TempDir()
	writePanicOnOutOfMemory(t, root, "1")
	row := doctorPanicOnOutOfMemoryOf(root)
	if row.Value != "1" || row.Finding == nil {
		t.Fatalf("row = %+v, want the value and a warning", row)
	}
	text := strings.Join(doctorPanicOnOutOfMemoryLines(row), "\n")
	for _, want := range []string{
		"Out of memory: This machine restarts when it runs out of memory (vm.panic_on_oom = 1).",
		"Cause:   The kernel stops the whole machine",
		"Fix:     1. Write 'vm.panic_on_oom = 0' into /etc/sysctl.d/90-panic-on-oom.conf",
		"2. sudo sysctl --system",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("the doctor's lines lack %q:\n%s", want, text)
		}
	}
	report := doctorReport{Status: doctorStatusOK, PanicOnOutOfMemory: &row}
	lines := doctorOutcomeLines(report, "")
	if !strings.HasPrefix(lines[len(lines)-1], "This inference node is working as configured") {
		t.Fatalf("the verdict changed for a warning: %v", lines)
	}
}

func TestDoctorSaysTheKernelsDefaultAndAnUnreadableSetting(t *testing.T) {
	root := t.TempDir()
	writePanicOnOutOfMemory(t, root, "0")
	if lines := doctorPanicOnOutOfMemoryLines(doctorPanicOnOutOfMemoryOf(root)); len(lines) != 1 ||
		lines[0] != "Out of memory: the kernel stops one process, not the machine (vm.panic_on_oom = 0)." {
		t.Fatalf("lines at 0 = %v", lines)
	}
	unread := doctorPanicOnOutOfMemoryOf(t.TempDir())
	if unread.Finding == nil || !strings.Contains(unread.Finding.Cause[0], "panic_on_oom") {
		t.Fatalf("an unreadable setting = %+v, want the reason", unread)
	}
}
