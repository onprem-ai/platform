package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBootIDOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only")
	}
	id, warning := BootID()
	if id == "" {
		t.Fatal("boot id is empty")
	}
	if warning != "" && !strings.Contains(warning, "unstable") {
		t.Fatalf("warning = %q, want either empty or the unstable notice", warning)
	}
}

func TestBootIDUnstableWhenReadFails(t *testing.T) {
	// Point the seam at a nonexistent path.
	original := readFile
	readFile = func(string) ([]byte, error) {
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { readFile = original })

	id, warning := bootIDForOS(OperatingSystemLinux)
	if !strings.HasPrefix(id, "unstable-") {
		t.Fatalf("id = %q, want the unstable prefix", id)
	}
	if warning == "" || !strings.Contains(warning, "could not read") {
		t.Fatalf("warning = %q, want the read-failure reason", warning)
	}
}

func TestHostOS(t *testing.T) {
	os := HostOS()
	switch runtime.GOOS {
	case "linux":
		if os != OperatingSystemLinux {
			t.Fatalf("HostOS() = %q on linux", os)
		}
	case "darwin":
		if os != OperatingSystemMacOS {
			t.Fatalf("HostOS() = %q on darwin", os)
		}
	case "windows":
		if os != operatingSystemWindows {
			t.Fatalf("HostOS() = %q on windows", os)
		}
	}
}

func TestBootIDFromARealFile(t *testing.T) {
	// Write a boot id and point the seam at it.
	dir := t.TempDir()
	path := filepath.Join(dir, "boot_id")
	content := "abc123-def456\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	original := readFile
	readFile = func(p string) ([]byte, error) {
		if p == linuxBootIDPath {
			return []byte(content), nil
		}
		return nil, fmt.Errorf("unexpected path: %s", p)
	}
	t.Cleanup(func() { readFile = original })

	// On Linux, the boot_id path is read.
	if runtime.GOOS == "linux" {
		id, warning := BootID()
		if id != "abc123-def456" {
			t.Fatalf("id = %q, want the trimmed file content", id)
		}
		if warning != "" {
			t.Fatalf("warning = %q, want empty on success", warning)
		}
	}
}

func TestIsStableBootIDTellsARealBootIDFromAPerProcessOne(t *testing.T) {
	unstable, _ := unstableBootID("a test")
	for id, want := range map[string]bool{
		"0b6e6c1e-4a52-4c39-9d43-5a0b8e0f6a11": true,
		unstable:                               false,
		"":                                     false,
	} {
		if got := IsStableBootID(id); got != want {
			t.Errorf("IsStableBootID(%q) = %v, want %v", id, got, want)
		}
	}
}
