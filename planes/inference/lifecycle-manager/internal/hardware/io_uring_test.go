package hardware

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeKernelSettings(t *testing.T, settings map[string]string) string {
	t.Helper()
	root := t.TempDir()
	directory := filepath.Join(root, "proc", "sys", "kernel")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, value := range settings {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestTheKernelRefusesIOUringToReplicasOnlyWhenItIsCertain(t *testing.T) {
	for name, testCase := range map[string]struct {
		settings map[string]string
		refuses  bool
	}{
		"every process may":                         {map[string]string{"io_uring_disabled": "0", "io_uring_group": "-1"}, false},
		"no process may":                            {map[string]string{"io_uring_disabled": "2", "io_uring_group": "-1"}, true},
		"only privileged processes may":             {map[string]string{"io_uring_disabled": "1", "io_uring_group": "-1"}, true},
		"a group the administrator chose may":       {map[string]string{"io_uring_disabled": "1", "io_uring_group": "989"}, false},
		"a kernel without the setting refuses none": {map[string]string{}, false},
	} {
		setting, err := ReadIOUringSetting(writeKernelSettings(t, testCase.settings))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if setting.RefusesReplicas() != testCase.refuses {
			t.Errorf("%s: RefusesReplicas() = %v, want %v (read %+v)", name, setting.RefusesReplicas(), testCase.refuses, setting)
		}
	}
}

func TestTheRefusalNamesTheSettingItsValueAndTheFix(t *testing.T) {
	setting, err := ReadIOUringSetting(writeKernelSettings(t, map[string]string{"io_uring_disabled": "2"}))
	if err != nil {
		t.Fatal(err)
	}
	refusal := setting.Refusal()
	for _, want := range []string{"kernel.io_uring_disabled = 2", "kernel.io_uring_disabled = 0", "sysctl --system", "security_opt"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("the refusal does not say %q:\n%s", want, refusal)
		}
	}
}
