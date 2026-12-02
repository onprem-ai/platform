// Host facts the error report collector records: how long this host has been
// up, and how it is virtualized.
//
// Both answers are optional with the reason said out loud: the caller — the
// collector's state_snapshot.json and host.json — records nil and a note that
// names the operating system's missing source rather than inventing a number
// or a virtualization kind.

package platform

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

const (
	linuxUptimePath     = "/proc/uptime"
	linuxInitCgroupPath = "/proc/1/cgroup"
)

// containerCgroupMarkers are the cgroup v1/v2 spellings that say PID 1 lives
// inside a container runtime.
var containerCgroupMarkers = []string{"docker", "containerd", "kubepods", "podman"}

// HostUptimeSeconds reports how long this host has been up, or nil where it
// cannot be read. It is what separates "the lifecycle manager restarted" from
// "the host rebooted under it", which is the first question a replica that
// keeps dying raises. /proc/uptime is kernel memory: the read cannot block.
//
// macOS and Windows have their own sources (`kern.boottime`, GetTickCount64);
// those branches arrive with their hardware providers, and until then the
// answer is nil and the caller says so rather than inventing a number.
func HostUptimeSeconds() *float64 {
	if HostOS() != OperatingSystemLinux {
		return nil
	}
	content, err := readFile(linuxUptimePath)
	if err != nil {
		slog.Warn(fmt.Sprintf(
			"Could not read this host's uptime: path=%s error=%T: %v",
			linuxUptimePath, err, err,
		))
		return nil
	}
	fields := strings.Fields(string(content))
	if len(fields) == 0 {
		slog.Warn(fmt.Sprintf(
			"Could not read this host's uptime: path=%s error=%s: the file carried no uptime field",
			linuxUptimePath, "no field",
		))
		return nil
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		slog.Warn(fmt.Sprintf(
			"Could not read this host's uptime: path=%s error=%T: %v",
			linuxUptimePath, err, err,
		))
		return nil
	}
	return &seconds
}

// EnvironmentType reports how this host is virtualized, or nil when it cannot
// be determined. Linux answers from PID 1's cgroup file: a container runtime
// leaves its own marker there, and no marker means a physical host.
func EnvironmentType() *domain.EnvironmentType {
	if HostOS() != OperatingSystemLinux {
		return nil
	}
	content, err := readFile(linuxInitCgroupPath)
	if err != nil {
		slog.Warn(fmt.Sprintf(
			"Could not determine the environment type: path=%s error=%T: %v",
			linuxInitCgroupPath, err, err,
		))
		return nil
	}
	initCgroups := string(content)
	for _, marker := range containerCgroupMarkers {
		if strings.Contains(initCgroups, marker) {
			environment := domain.EnvironmentTypeContainer
			return &environment
		}
	}
	environment := domain.EnvironmentTypePhysical
	return &environment
}
