// Package platform holds operating-system facts about the host. Every
// operating-system-specific detail outside a hardware provider belongs here.
package platform

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/google/uuid"
)

const linuxBootIDPath = "/proc/sys/kernel/random/boot_id"

// readFile is the file-read seam, injectable for tests.
var readFile = os.ReadFile

// HostOperatingSystem names the operating system this inference node runs on.
type HostOperatingSystem string

// The operating-system names HostOS reports.
const (
	OperatingSystemLinux   HostOperatingSystem = "linux"
	OperatingSystemMacOS   HostOperatingSystem = "macos"
	operatingSystemWindows HostOperatingSystem = "windows"
	operatingSystemUnknown HostOperatingSystem = "unknown"
)

// HostOS reports the operating system this process runs on.
func HostOS() HostOperatingSystem {
	switch runtime.GOOS {
	case "linux":
		return OperatingSystemLinux
	case "darwin":
		return OperatingSystemMacOS
	case "windows":
		return operatingSystemWindows
	default:
		return operatingSystemUnknown
	}
}

// BootID identifies the current boot of this host, with a warning when no
// stable source exists. The control plane compares this value across reconnects
// to tell a host reboot apart from a lifecycle-manager restart, so it must stay
// stable for the life of the boot and change when the host reboots.
//
// The macOS sysctl source arrives with the macOS hardware work; the
// Windows source arrives with the Windows platform work. Until then those
// branches return an unstable per-process identity and say so — as does any
// host without an implemented source.
func BootID() (id string, warning string) {
	return bootIDForOS(HostOS())
}

func bootIDForOS(operatingSystem HostOperatingSystem) (id string, warning string) {
	switch operatingSystem {
	case OperatingSystemLinux:
		content, err := readFile(linuxBootIDPath)
		if err != nil {
			return unstableBootID(fmt.Sprintf("could not read %s: %v", linuxBootIDPath, err))
		}
		return strings.TrimSpace(string(content)), ""
	case OperatingSystemMacOS:
		return unstableBootID("macos has no boot-identity source implemented in the Go implementation yet")
	case operatingSystemWindows:
		return unstableBootID("windows has no boot-identity source implemented in the Go implementation yet")
	default:
		return unstableBootID("unknown operating system has no boot-identity source implemented")
	}
}

// unstableBootIDPrefix starts every per-process boot identity, so a stored
// boot id can be told apart from one read from a real boot-identity source.
const unstableBootIDPrefix = "unstable-"

// IsStableBootID says whether a boot id, read now or stored earlier, came
// from a real boot-identity source. Two stable ids that differ mean the host
// rebooted between them; an unstable one changes with every process and
// says nothing about a reboot.
func IsStableBootID(id string) bool {
	return id != "" && !strings.HasPrefix(id, unstableBootIDPrefix)
}

func unstableBootID(reason string) (string, string) {
	return unstableBootIDPrefix + uuid.NewString(), fmt.Sprintf(
		"Using an unstable per-process boot identity: %s. The control plane cannot "+
			"distinguish a host reboot from a lifecycle-manager restart on this host.",
		reason,
	)
}
