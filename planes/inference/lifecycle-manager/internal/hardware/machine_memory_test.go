package hardware

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeMeminfo(t *testing.T, content string) string {
	t.Helper()
	procRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(procRoot, "meminfo"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return procRoot
}

// The machine's RAM and swap are the kernel's own lines, in bytes.
func TestReadMachineMemoryFromAFabricatedProc(t *testing.T) {
	procRoot := writeMeminfo(t, "MemTotal:       64592896 kB\nMemFree:          102400 kB\n"+
		"MemAvailable:     419430 kB\nSwapTotal:      10485760 kB\nSwapFree:              0 kB\nHugePages_Total:       0\n")
	memory, err := readMachineMemory(procRoot)
	if err != nil {
		t.Fatal(err)
	}
	want := MachineMemory{
		AvailableBytes: 419430 * 1024, TotalBytes: 64592896 * 1024,
		SwapFreeBytes: 0, SwapTotalBytes: 10485760 * 1024,
	}
	if memory != want {
		t.Fatalf("memory = %+v, want %+v", memory, want)
	}
}

// A kernel without MemAvailable answers an error naming the line, never an
// estimate in its place; a missing file names its path.
func TestReadMachineMemoryNamesWhatIsMissing(t *testing.T) {
	procRoot := writeMeminfo(t, "MemTotal: 1024 kB\nMemFree: 512 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n")
	if _, err := readMachineMemory(procRoot); err == nil || !strings.Contains(err.Error(), "names no MemAvailable line") {
		t.Fatalf("err = %v, want the missing MemAvailable named", err)
	}
	if _, err := readMachineMemory(t.TempDir()); err == nil || !strings.Contains(err.Error(), "meminfo") {
		t.Fatalf("err = %v, want the unreadable file named", err)
	}
}
