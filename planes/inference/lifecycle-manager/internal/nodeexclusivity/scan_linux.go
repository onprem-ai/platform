//go:build linux

// Package nodeexclusivity detects on Linux through the procfs, the one
// place that answers "which process is this, whose is it, and when did it
// start" without asking the process anything. Every fact the refusal
// messages name is read from here (cmdline for the match, status for the
// uid, cgroup for the systemd unit, stat for the start time), and the root
// is the injected ProcRoot, so tests point the scan at a fixture tree of
// fake pid entries instead of the machine's real processes.
package nodeexclusivity

import (
	"cmp"
	"fmt"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// inferenceNodeBinaryName is the literal name this binary answers to on a
// command line, whatever the running executable is called: an installed
// node runs through the current symlink as `onprem-ai-node`, and a start must
// recognize a holder that the symlink spells differently from the resolved
// executable.
const inferenceNodeBinaryName = "onprem-ai-node"

// clockTicksPerSecond is Linux's fixed CLK_TCK: glibc's _SC_CLK_TCK and the
// ELF auxiliary vector's AT_CLKTCK are both 100 on every mainstream Linux
// architecture, which is what /proc's starttime ticks divide by.
const clockTicksPerSecond = 100.0

// scanNodeProcesses finds every running inference-node process on this
// machine other than this one, over the procfs at procRoot. A process whose
// files cannot be read (it exited mid-scan, or hidepid hides it) is not a
// detection and not an error: the port probe still refuses over any port
// such a process holds, so an invisible holder is never silently accepted.
var scanNodeProcesses = scanNodeProcessesOverProcfs

// defaultSignalProcess is the kernel's own answer for the signal seam.
var defaultSignalProcess = syscall.Kill

// scanNodeProcessesOverProcfs reads the process tree and returns the
// running `onprem-ai-node run` processes of this binary, this process excluded,
// lowest pid first. The only error is the tree itself being unreadable —
// every per-pid read failure means that process left or hides, which is a
// non-detection, not a failed scan.
func scanNodeProcessesOverProcfs(procRoot string, selfProcessID int) (scanResult, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return scanResult{}, fmt.Errorf("could not list the process tree at %s: %w", procRoot, err)
	}
	ownNames := ownExecutableNames()
	var processes []nodeProcess
	for _, entry := range entries {
		// Only the numeric directories are processes; the fixed files
		// (stat, uptime, …) and the non-numeric directories (acpi, sys, …)
		// are the tree's own furniture.
		if !entry.IsDir() {
			continue
		}
		processID, err := strconv.Atoi(entry.Name())
		if err != nil || processID <= 0 {
			continue
		}
		// This process's own `onprem-ai-node run` is the one start this check guards,
		// and it is always excluded — a start never refuses over itself.
		if processID == selfProcessID {
			continue
		}
		argv, ok := readProcArgv(procRoot, processID)
		if !ok || !isInferenceNodeArgv(argv, ownNames) {
			continue
		}
		// A zombie has exited and is waiting to be reaped: it holds no
		// ports and stops nothing, so refusing a start over one would be a
		// false refusal. Its cmdline is empty on a real kernel (the address
		// space is gone); the state check covers a fixture and the rare
		// kernel that keeps the entry readable.
		statText, _ := readProcFile(procRoot, processID, "stat")
		if stateCharacterOfStatText(statText) == "Z" {
			continue
		}
		processes = append(processes, readNodeProcessFacts(procRoot, processID, statText))
	}
	slices.SortFunc(processes, func(left, right nodeProcess) int {
		return cmp.Compare(left.ProcessID, right.ProcessID)
	})
	return scanResult{Supported: true, Processes: processes}, nil
}

// ownExecutableNames are the two names this binary answers to as argv[0]:
// the running executable's own basename (a build tree's test binary, a
// renamed copy) and the literal installation name. Matching either keeps a
// start honest through the current symlink while never matching vmagent,
// the engines, or a shell — none of them carries either name.
func ownExecutableNames() []string {
	names := []string{inferenceNodeBinaryName}
	executable, err := os.Executable()
	if err == nil {
		if base := filepath.Base(executable); base != "" && base != "." && !slices.Contains(names, base) {
			names = append(names, base)
		}
	}
	return names
}

// isInferenceNodeArgv decides whether one command line is this binary
// running the node service: argv[0]'s basename is one of this binary's
// names, and the first argument after it is exactly `run` — this command's
// own structure. vmagent, the engines, shells, and this binary's other
// subcommands (doctor, error-reports, update, the hidden collector) each
// differ in one of the two and never match.
func isInferenceNodeArgv(argv []string, ownNames []string) bool {
	if len(argv) < 2 {
		return false
	}
	if !slices.Contains(ownNames, filepath.Base(argv[0])) {
		return false
	}
	return argv[1] == "run"
}

// readProcArgv reads one process's command line as its argument vector —
// the NUL-separated argv the kernel preserved. False means there is nothing
// to match: the process exited, or a kernel thread with no command line at
// all.
func readProcArgv(procRoot string, processID int) ([]string, bool) {
	content, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(processID), "cmdline")) //nolint:gosec // a procfs path built from the injected root, a numeric pid, and the fixed file name "cmdline"; nothing operator-supplied reaches it
	if err != nil {
		return nil, false
	}
	argv := strings.Split(strings.TrimRight(string(content), "\x00"), "\x00")
	if len(argv) == 1 && argv[0] == "" {
		return nil, false
	}
	return argv, true
}

// readNodeProcessFacts reads everything the refusal messages name about one
// detected process, over the stat text the scan already read. A fact that
// cannot be read degrades to its honest unknown in the message, never to a
// guess: the user an uid names, the systemd unit a cgroup carries, and the
// start time the stat fields hold.
func readNodeProcessFacts(procRoot string, processID int, statText string) nodeProcess {
	statusText, _ := readProcFile(procRoot, processID, "status")
	cgroupText, _ := readProcFile(procRoot, processID, "cgroup")
	uid := effectiveUID(statusText)
	return nodeProcess{
		ProcessID:   processID,
		UserName:    userNameText(uid),
		SystemdUnit: systemdUnitFromCgroup(cgroupText),
		StartedAt:   startedAtFromTicks(procRoot, startTicksFromStat(statText)),
	}
}

// effectiveUID reads the effective uid — the second of the four Uid fields —
// because that is the one the kernel compares when deciding whether this
// process may be signalled; nil when the line is missing or malformed.
func effectiveUID(statusText string) *int {
	for _, line := range strings.Split(statusText, "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(line)
		// "Uid:" then real, effective, saved set, filesystem.
		if len(fields) >= 3 && allDigits(fields[2]) {
			if value, err := strconv.Atoi(fields[2]); err == nil {
				return &value
			}
		}
		return nil
	}
	return nil
}

// userNameText renders the user an uid names: the passwd entry's name when
// one exists, the uid itself when it does not (normal in a container, and
// still an identity an operator can act on), and an honest unknown when the
// uid could not be read at all.
func userNameText(uid *int) string {
	if uid == nil {
		return "an unknown user"
	}
	entry, err := user.LookupId(strconv.Itoa(*uid))
	if err != nil || entry.Username == "" {
		return fmt.Sprintf("uid %d", *uid)
	}
	return entry.Username
}

// systemdUnitFromCgroup carries the systemd unit that owns the process when
// one does: a cgroup path whose final segment ends in .service. Only the
// final segment counts — a development process sits inside its login
// session scope or the user manager's user@1000.service slice, and matching
// a .service name anywhere in the path would call every development process
// a systemd service.
func systemdUnitFromCgroup(cgroupText string) string {
	for _, line := range strings.Split(cgroupText, "\n") {
		// Both cgroup forms put the path last: "0::/path" (v2) and
		// "id:controllers:/path" (v1).
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		path := parts[len(parts)-1]
		segments := strings.Split(path, "/")
		last := segments[len(segments)-1]
		if strings.HasSuffix(last, ".service") {
			return last
		}
	}
	return ""
}

// startTicksFromStat reads field 22 of /proc/<pid>/stat, the process's
// start time in clock ticks since boot. The comm field may contain spaces
// and parentheses, so the fields after it are located relative to the last
// ")" in the line rather than counted from the start: field 3 (state) is
// index 0 there, which puts field 22 at index 19.
func startTicksFromStat(statText string) *int {
	closing := strings.LastIndex(statText, ")")
	if closing == -1 {
		return nil
	}
	fields := strings.Fields(statText[closing+1:])
	if len(fields) <= 19 {
		return nil
	}
	value, err := strconv.Atoi(fields[19])
	if err != nil {
		return nil
	}
	return &value
}

// startedAtFromTicks turns the start ticks into a wall-clock time, on the
// same root the ticks were read from so a test fixture yields a start time
// instead of silently losing one: boot time from the tree's own stat, plus
// ticks over the fixed clock rate.
func startedAtFromTicks(procRoot string, startTicks *int) *time.Time {
	if startTicks == nil {
		return nil
	}
	statText, ok := readProcText(filepath.Join(procRoot, "stat"))
	if !ok {
		return nil
	}
	bootSeconds, ok := bootSecondsFromProcStat(statText)
	if !ok {
		return nil
	}
	seconds := float64(bootSeconds) + float64(*startTicks)/clockTicksPerSecond
	whole, fraction := math.Modf(seconds)
	startedAt := time.Unix(int64(whole), int64(fraction*1e9)).UTC()
	return &startedAt
}

// bootSecondsFromProcStat reads btime — seconds since the epoch this machine
// booted — from the tree's own /proc/stat.
func bootSecondsFromProcStat(statText string) (int, bool) {
	for _, line := range strings.Split(statText, "\n") {
		if !strings.HasPrefix(line, "btime ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 1 && allDigits(fields[1]) {
			if value, err := strconv.Atoi(fields[1]); err == nil {
				return value, true
			}
		}
		return 0, false
	}
	return 0, false
}

// portHolderFinderCommand names the command that shows which process holds
// one port on this operating system: ss is Linux's own socket inspector.
func portHolderFinderCommand(port int) string {
	return fmt.Sprintf("ss -tlnp sport = :%d", port)
}

// readProcFile reads one fixed file under one pid directory of the procfs
// root; false when it is not there.
func readProcFile(procRoot string, processID int, name string) (string, bool) {
	return readProcText(filepath.Join(procRoot, strconv.Itoa(processID), name))
}

// readProcText reads one file of the procfs tree; false when it is not
// there.
func readProcText(path string) (string, bool) {
	content, err := os.ReadFile(path) //nolint:gosec // a procfs path built from the injected root, a numeric pid, and a fixed file name; nothing operator-supplied reaches it
	if err != nil {
		return "", false
	}
	return string(content), true
}

// allDigits says whether one field is a plain non-negative integer, the
// way /proc readers validate before parsing.
func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}
