// kernel.io_uring_disabled: the machine setting that decides which processes
// may create an io_uring instance. At 0 every process may. At 1 only a
// privileged process may, or one in the group kernel.io_uring_group names. At
// 2 none may. Some distributions ship it at 2.
//
// A replica whose deploy profile ships a seccomp filter that allows io_uring
// runs unprivileged like every replica, so its engine gets "Operation not
// permitted" from the kernel when the setting refuses it, whatever seccomp
// profile the container has. The inference node reads the setting and says
// so before it starts such a replica; it does not change it, because a
// setting of the machine's kernel is the administrator's
// (docs/architecture/inference-node-operations-requirements.md, O6).

package hardware

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ioUringDisabledKey is the setting's sysctl name.
const ioUringDisabledKey = "kernel.io_uring_disabled"

// IOUringSetting is the machine's io_uring setting, as the running kernel
// states it.
type IOUringSetting struct {
	// Disabled is /proc/sys/kernel/io_uring_disabled: "0", "1" or "2". A
	// kernel without the setting (before Linux 6.6) refuses no process, and
	// reads as "0".
	Disabled string
	// Group is /proc/sys/kernel/io_uring_group: the id of the one group that
	// may still create io_uring instances at 1, "-1" when there is none.
	Group string
}

// ReadIOUringSetting reads the setting under root ("/" on a machine; a test's
// own directory otherwise). /proc/sys is kernel memory: the reads run inline.
func ReadIOUringSetting(root string) (IOUringSetting, error) {
	disabled, err := readKernelSetting(root, "io_uring_disabled", "0")
	if err != nil {
		return IOUringSetting{}, err
	}
	group, err := readKernelSetting(root, "io_uring_group", "-1")
	if err != nil {
		return IOUringSetting{}, err
	}
	return IOUringSetting{Disabled: disabled, Group: group}, nil
}

// readKernelSetting is one file of /proc/sys/kernel, or absent when the
// running kernel has no such setting.
func readKernelSetting(root, name, absent string) (string, error) {
	path := filepath.Join(root, "/proc/sys/kernel", name)
	value, err := os.ReadFile(path) //nolint:gosec // a fixed /proc path under the given root
	if errors.Is(err, fs.ErrNotExist) {
		return absent, nil
	}
	if err != nil {
		return "", fmt.Errorf("could not read %s: %w", path, err)
	}
	return strings.TrimSpace(string(value)), nil
}

// RefusesReplicas says whether the kernel refuses io_uring to a replica's
// containers for certain: at 2, and at 1 with no group allowed. At 1 with a
// group the machine's administrator has arranged something this node cannot
// see into, so the replica is started and the kernel decides.
func (s IOUringSetting) RefusesReplicas() bool {
	return s.Disabled == "2" || (s.Disabled == "1" && s.Group == "-1")
}

// Refusal is why a replica that needs io_uring cannot start on this machine
// and what its administrator does about it, in the operator's words.
func (s IOUringSetting) Refusal() string {
	return fmt.Sprintf(
		"This machine's kernel refuses io_uring to containers (%[1]s = %[2]s), and the deploy profile's engine needs it "+
			"(the seccomp filter its security_opt names allows the io_uring system calls).\n"+
			"What to do: on this machine, as its administrator, write '%[1]s = 0' into /etc/sysctl.d/90-io-uring.conf "+
			"and run 'sudo sysctl --system', then retry the replica. The inference node does not change a kernel setting itself. "+
			"At 0 every process on the machine may use io_uring, which some distributions switch off to keep the kernel's "+
			"attack surface small.",
		ioUringDisabledKey, s.Disabled)
}
