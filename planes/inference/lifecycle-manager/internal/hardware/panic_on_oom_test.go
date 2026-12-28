package hardware

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeMachineFile writes one file of a fabricated machine under root.
func writeMachineFile(t *testing.T, root, path, content string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestThePanicSettingNamesEveryLineThatSetsIt checks the source of the setting: the
// setting is on, and the file that set it is named with its line.
func TestThePanicSettingNamesEveryLineThatSetsIt(t *testing.T) {
	root := t.TempDir()
	writeMachineFile(t, root, "/proc/sys/vm/panic_on_oom", "1\n")
	writeMachineFile(t, root, "/etc/sysctl.d/60-onprem-ai.conf", "# kdump on every out of memory\nvm.panic_on_oom = 1\nkernel.panic = 10\n")
	writeMachineFile(t, root, "/usr/lib/sysctl.d/50-default.conf", "-vm/panic_on_oom=0\n")
	// A vendor file hidden by an /etc file of the same name is not read.
	writeMachineFile(t, root, "/usr/lib/sysctl.d/60-onprem-ai.conf", "vm.panic_on_oom = 2\n")

	setting, err := ReadPanicOnOutOfMemory(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/usr/lib/sysctl.d/50-default.conf (line 1): -vm/panic_on_oom=0",
		"/etc/sysctl.d/60-onprem-ai.conf (line 2): vm.panic_on_oom = 1",
	}
	if setting.Value != "1" || !slices.Equal(setting.SetIn, want) {
		t.Fatalf("setting = %+v, want the value 1 and %v", setting, want)
	}
	warning := setting.Warning()
	if warning == nil {
		t.Fatal("no warning for vm.panic_on_oom = 1")
	}
	text := warning.What + "\n" + strings.Join(warning.Cause, "\n") + "\n" + strings.Join(warning.Fix, "\n")
	for _, wanted := range []string{
		"restarts when it runs out of memory (vm.panic_on_oom = 1)",
		"restarts the machine at every start, in a loop",
		"instead of failing one replica",
		"Set in: /etc/sysctl.d/60-onprem-ai.conf (line 2): vm.panic_on_oom = 1",
		"'vm.panic_on_oom = 0'",
		"sudo sysctl --system",
	} {
		if !strings.Contains(text, wanted) {
			t.Fatalf("the warning lacks %q:\n%s", wanted, text)
		}
	}
}

func TestASettingNoFileSetsNamesTheFileToWrite(t *testing.T) {
	root := t.TempDir()
	writeMachineFile(t, root, "/proc/sys/vm/panic_on_oom", "2\n")
	setting, err := ReadPanicOnOutOfMemory(root)
	if err != nil {
		t.Fatal(err)
	}
	warning := setting.Warning()
	if warning == nil || !strings.Contains(strings.Join(warning.Cause, " "), "no sysctl file sets it") ||
		!strings.Contains(warning.Fix[0], "/etc/sysctl.d/90-panic-on-oom.conf") {
		t.Fatalf("warning = %+v", warning)
	}
}

func TestTheKernelsDefaultIsNoWarning(t *testing.T) {
	root := t.TempDir()
	writeMachineFile(t, root, "/proc/sys/vm/panic_on_oom", "0\n")
	setting, err := ReadPanicOnOutOfMemory(root)
	if err != nil || setting.Warning() != nil {
		t.Fatalf("setting = %+v, %v; want no warning at 0", setting, err)
	}
}

func TestAnUnreadableSettingIsAnErrorNamingIt(t *testing.T) {
	_, err := ReadPanicOnOutOfMemory(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "/proc/sys/vm/panic_on_oom") {
		t.Fatalf("err = %v, want the path that could not be read", err)
	}
}
