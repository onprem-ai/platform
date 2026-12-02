// Tests for the host facts the collector records: the Linux sources answer,
// and everything else is nil with the reason logged rather than a number
// invented.
package platform

import (
	"errors"
	"testing"
)

// withHostFactsReadFile swaps the package's file-read seam for one test and
// restores it after, the same seam bootid_test.go uses.
func withHostFactsReadFile(t *testing.T, read func(string) ([]byte, error)) {
	t.Helper()
	previous := readFile
	readFile = read
	t.Cleanup(func() { readFile = previous })
}

func TestHostUptimeSecondsReadsProcUptime(t *testing.T) {
	if HostOS() != OperatingSystemLinux {
		t.Skip("the uptime source is Linux's /proc/uptime")
	}
	withHostFactsReadFile(t, func(path string) ([]byte, error) {
		if path != linuxUptimePath {
			t.Errorf("read %q, want %q", path, linuxUptimePath)
		}
		return []byte("12345.67 23456.78\n"), nil
	})
	uptime := HostUptimeSeconds()
	if uptime == nil {
		t.Fatal("HostUptimeSeconds() = nil, want 12345.67")
	}
	if *uptime != 12345.67 {
		t.Fatalf("uptime = %v, want 12345.67", *uptime)
	}
}

func TestHostUptimeSecondsIsNilWhenTheReadFails(t *testing.T) {
	if HostOS() != OperatingSystemLinux {
		t.Skip("the uptime source is Linux's /proc/uptime")
	}
	withHostFactsReadFile(t, func(string) ([]byte, error) {
		return nil, errors.New("permission denied")
	})
	if uptime := HostUptimeSeconds(); uptime != nil {
		t.Fatalf("HostUptimeSeconds() = %v, want nil with the reason logged", *uptime)
	}
}

func TestHostUptimeSecondsIsNilForAnUptimeThatIsNotANumber(t *testing.T) {
	if HostOS() != OperatingSystemLinux {
		t.Skip("the uptime source is Linux's /proc/uptime")
	}
	withHostFactsReadFile(t, func(string) ([]byte, error) {
		return []byte("not-a-number 2\n"), nil
	})
	if uptime := HostUptimeSeconds(); uptime != nil {
		t.Fatalf("HostUptimeSeconds() = %v, want nil with the reason logged", *uptime)
	}
}

func TestHostUptimeSecondsIsNilWithNoUptimeField(t *testing.T) {
	if HostOS() != OperatingSystemLinux {
		t.Skip("the uptime source is Linux's /proc/uptime")
	}
	withHostFactsReadFile(t, func(string) ([]byte, error) {
		return []byte("\n"), nil
	})
	if uptime := HostUptimeSeconds(); uptime != nil {
		t.Fatalf("HostUptimeSeconds() = %v, want nil with the reason logged", *uptime)
	}
}

func TestEnvironmentTypeDetectsContainerMarkers(t *testing.T) {
	if HostOS() != OperatingSystemLinux {
		t.Skip("the environment source is Linux's /proc/1/cgroup")
	}
	for _, marker := range containerCgroupMarkers {
		withHostFactsReadFile(t, func(path string) ([]byte, error) {
			if path != linuxInitCgroupPath {
				t.Errorf("read %q, want %q", path, linuxInitCgroupPath)
			}
			return []byte("0::/" + marker + "-1234.scope\n"), nil
		})
		if environment := EnvironmentType(); environment == nil || *environment != "container" {
			t.Fatalf("EnvironmentType() for marker %q = %v, want container", marker, environment)
		}
	}
}

func TestEnvironmentTypeReportsPhysicalWithoutAMarker(t *testing.T) {
	if HostOS() != OperatingSystemLinux {
		t.Skip("the environment source is Linux's /proc/1/cgroup")
	}
	withHostFactsReadFile(t, func(string) ([]byte, error) {
		return []byte("0::/init.scope\n"), nil
	})
	if environment := EnvironmentType(); environment == nil || *environment != "physical" {
		t.Fatalf("EnvironmentType() = %v, want physical", environment)
	}
}

func TestEnvironmentTypeIsNilWhenTheReadFails(t *testing.T) {
	if HostOS() != OperatingSystemLinux {
		t.Skip("the environment source is Linux's /proc/1/cgroup")
	}
	withHostFactsReadFile(t, func(string) ([]byte, error) {
		return nil, errors.New("no such file")
	})
	if environment := EnvironmentType(); environment != nil {
		t.Fatalf("EnvironmentType() = %v, want nil with the reason logged", *environment)
	}
}
