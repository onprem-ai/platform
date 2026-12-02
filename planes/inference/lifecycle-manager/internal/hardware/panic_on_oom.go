// vm.panic_on_oom: the machine setting that decides what happens when the
// machine runs out of memory. At 0 (the kernel's default) the kernel's
// out-of-memory killer stops one process, the replica that held the memory
// fails with its own error report, and the machine keeps running. At 1 or 2
// the kernel panics the whole machine instead; with kernel.panic set it
// reboots, the inference node starts the same replicas again from its
// desired state, and a model that does not fit in RAM reboots the machine in
// a loop (#357: 809 reboots).
//
// The inference node reports the setting and does not change it: the
// machine's administrator may have chosen a panic on purpose (a kdump crash
// record of every out-of-memory event), and a setting of the machine's
// kernel is the administrator's
// (docs/architecture/inference-node-operations-requirements.md, O6).

package hardware

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

// panicOnOutOfMemoryKey is the setting's sysctl name.
const panicOnOutOfMemoryKey = "vm.panic_on_oom"

// sysctlDirectories are where sysctl configuration files live, in the order
// systemd-sysctl and `sysctl --system` read them; /etc/sysctl.conf is read
// after them.
var sysctlDirectories = []string{
	"/etc/sysctl.d", "/run/sysctl.d", "/usr/local/lib/sysctl.d", "/usr/lib/sysctl.d", "/lib/sysctl.d",
}

// PanicOnOutOfMemory is the machine's vm.panic_on_oom: the running kernel's
// value, and every sysctl configuration line that sets it.
type PanicOnOutOfMemory struct {
	// Value is the running kernel's value, as /proc/sys/vm/panic_on_oom
	// states it ("0", "1" or "2").
	Value string
	// SetIn names each configuration line that sets the setting, as
	// "<file> (line <n>): <line>", in the order the files are read.
	SetIn []string
}

// ReadPanicOnOutOfMemory reads the setting under root ("/" on a machine; a
// test's own directory otherwise). /proc/sys is kernel memory and the sysctl
// files are small local files: the reads run inline. A file that exists and
// cannot be read is an error naming it, never read as "not set there".
func ReadPanicOnOutOfMemory(root string) (PanicOnOutOfMemory, error) {
	path := filepath.Join(root, "/proc/sys/vm/panic_on_oom")
	value, err := os.ReadFile(path) //nolint:gosec // a fixed /proc path under the given root
	if err != nil {
		return PanicOnOutOfMemory{}, fmt.Errorf("could not read %s: %w", path, err)
	}
	setting := PanicOnOutOfMemory{Value: strings.TrimSpace(string(value)), SetIn: []string{}}
	files, err := sysctlFiles(root)
	if err != nil {
		return setting, err
	}
	for _, file := range files {
		lines, err := sysctlLinesSetting(filepath.Join(root, file), panicOnOutOfMemoryKey)
		if err != nil {
			return setting, fmt.Errorf("could not read %s: %w", file, err)
		}
		for _, line := range lines {
			setting.SetIn = append(setting.SetIn, fmt.Sprintf("%s (line %d): %s", file, line.number, line.text))
		}
	}
	return setting, nil
}

// sysctlFiles are the configuration files systemd-sysctl reads, by name: a
// file in an earlier directory hides one of the same name in a later one,
// the files are read in name order, and /etc/sysctl.conf last.
func sysctlFiles(root string) ([]string, error) {
	byName := map[string]string{}
	for _, directory := range sysctlDirectories {
		entries, err := os.ReadDir(filepath.Join(root, directory))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("could not list %s: %w", directory, err)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".conf") {
				continue
			}
			if _, hidden := byName[entry.Name()]; !hidden {
				byName[entry.Name()] = filepath.Join(directory, entry.Name())
			}
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	slices.Sort(names)
	files := make([]string, 0, len(names)+1)
	for _, name := range names {
		files = append(files, byName[name])
	}
	if _, err := os.Stat(filepath.Join(root, "/etc/sysctl.conf")); err == nil {
		files = append(files, "/etc/sysctl.conf")
	}
	return files, nil
}

type sysctlLine struct {
	number int
	text   string
}

// sysctlLinesSetting is every line of one file that sets key: "key = value",
// in either spelling of the key (dots or slashes), with sysctl's "-" prefix
// (ignore a failure) allowed.
func sysctlLinesSetting(path, key string) ([]sysctlLine, error) {
	file, err := os.Open(path) //nolint:gosec // a sysctl configuration file found under the fixed sysctl directories
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	slashed := strings.ReplaceAll(key, ".", "/")
	var found []sysctlLine
	scanner := bufio.NewScanner(file)
	number := 0
	for scanner.Scan() {
		number++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		name, _, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		name = strings.TrimPrefix(strings.TrimSpace(name), "-")
		if name == key || name == slashed {
			found = append(found, sysctlLine{number: number, text: line})
		}
	}
	return found, scanner.Err()
}

// Warning is what the setting costs and how to set it to 0, as an operator
// message, or nil when the kernel stops one process on an out-of-memory event
// (the value 0).
func (p PanicOnOutOfMemory) Warning() *operatormessage.Message {
	if p.Value == "0" {
		return nil
	}
	warning := &operatormessage.Message{
		What: fmt.Sprintf("This machine restarts when it runs out of memory (vm.panic_on_oom = %s).", p.Value),
		Cause: []string{
			"The kernel stops the whole machine instead of one process when the memory runs out.",
			"A model that does not fit in RAM then restarts the machine at every start, in a loop,",
			"instead of failing one replica with its own error report.",
		},
	}
	if len(p.SetIn) == 0 {
		warning.Cause = append(warning.Cause,
			"Set in: no sysctl file sets it; it was set at run time (sysctl -w) or on the kernel command line.")
		warning.Fix = []string{
			"Write 'vm.panic_on_oom = 0' into /etc/sysctl.d/90-panic-on-oom.conf",
			"sudo sysctl --system",
		}
		return warning
	}
	for _, line := range p.SetIn {
		warning.Cause = append(warning.Cause, "Set in: "+line)
	}
	warning.Fix = []string{
		"Change the line above to 'vm.panic_on_oom = 0' in every file it names",
		"sudo sysctl --system",
	}
	return warning
}
