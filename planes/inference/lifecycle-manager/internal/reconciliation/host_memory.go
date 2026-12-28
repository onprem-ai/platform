// The host_memory_at_failure evidence: the machine's RAM and swap read at the
// failure, and the host RAM each replica of this inference node held then. An
// engine the kernel killed for lack of memory has already released its own
// memory when the failure is evidenced; the other replicas' figures and the
// machine's state still show the pressure that killed it.

package reconciliation

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containerstats"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// hostMemoryReads are the kernel reads the host memory evidence takes. Each
// is a /proc or /sys/fs/cgroup read (kernel memory, it cannot block), so
// they run inline. Tests replace them with a fabricated kernel.
var hostMemoryReads = struct {
	machine         func() (hardware.MachineMemory, error)
	memoryPressure  func() (float64, error)
	processTree     func(rootProcessID int) []int
	processMemory   func(processID int) (processResidentMemory, error)
	containerMemory func(processID int) (containerstats.Sample, error)
}{
	machine:        hardware.ReadMachineMemory,
	memoryPressure: func() (float64, error) { return readMemoryPressure("/proc/pressure/memory") },
	processTree:    func(rootProcessID int) []int { return containers.HostProcessTree(rootProcessID, nil) },
	processMemory: func(processID int) (processResidentMemory, error) {
		return readProcessResidentMemory("/proc", processID)
	},
	containerMemory: containerstats.Read,
}

// machineMemoryReading is one read of the machine's RAM and swap, and of its
// memory pressure, or why each failed.
type machineMemoryReading struct {
	memory hardware.MachineMemory
	err    error
	// pressure is the kernel's memory pressure (PSI) "some avg60": the share
	// of the last minute, in percent, in which at least one task waited for
	// memory. It stays high for a while after a killer freed memory, so it
	// still shows the shortage when the failure is noticed a minute later.
	pressure    float64
	pressureErr error
}

func readMachineMemoryNow() machineMemoryReading {
	memory, err := hostMemoryReads.machine()
	pressure, pressureErr := hostMemoryReads.memoryPressure()
	return machineMemoryReading{memory: memory, err: err, pressure: pressure, pressureErr: pressureErr}
}

// readMemoryPressure reads the "some avg60" figure of the kernel's memory
// pressure file (/proc/pressure/memory, Linux 4.20 and newer with PSI on).
func readMemoryPressure(path string) (float64, error) {
	content, err := os.ReadFile(path) //nolint:gosec // the kernel's fixed pressure file
	if err != nil {
		return 0, fmt.Errorf("could not read %s: %w", path, err)
	}
	for line := range strings.SplitSeq(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "some" {
			continue
		}
		for _, field := range fields[1:] {
			if value, found := strings.CutPrefix(field, "avg60="); found {
				pressure, parseErr := strconv.ParseFloat(value, 64)
				if parseErr != nil {
					return 0, fmt.Errorf("%s names an unreadable avg60 %q: %w", path, value, parseErr)
				}
				return pressure, nil
			}
		}
	}
	return 0, fmt.Errorf("%s names no \"some ... avg60=\" line", path)
}

// processResidentMemory is one process's resident set as /proc/<pid>/status
// states it: the whole (VmRSS) and its anonymous, file-backed and shared
// parts.
type processResidentMemory struct {
	residentBytes  uint64
	anonymousBytes uint64
	fileBytes      uint64
	sharedBytes    uint64
}

// readProcessResidentMemory reads one process's resident set. A process
// that has exited answers an error wrapping fs.ErrNotExist.
func readProcessResidentMemory(procRoot string, processID int) (processResidentMemory, error) {
	path := filepath.Join(procRoot, strconv.Itoa(processID), "status")
	content, err := os.ReadFile(path) //nolint:gosec // a /proc path built from a configured root and a numeric pid
	if err != nil {
		return processResidentMemory{}, fmt.Errorf("could not read %s: %w", path, err)
	}
	values := map[string]uint64{}
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for scanner.Scan() {
		name, rest, found := strings.Cut(scanner.Text(), ":")
		if !found {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			continue
		}
		if value, parseErr := strconv.ParseUint(fields[0], 10, 64); parseErr == nil {
			values[name] = value * 1024
		}
	}
	resident, present := values["VmRSS"]
	if !present {
		return processResidentMemory{}, fmt.Errorf("%s names no VmRSS line", path)
	}
	return processResidentMemory{
		residentBytes:  resident,
		anonymousBytes: values["RssAnon"],
		fileBytes:      values["RssFile"],
		sharedBytes:    values["RssShmem"],
	}, nil
}

// replicaHostProcesses is what the reconciler knows of one replica's host
// processes: the roots to walk now (its containers' own processes, a
// direct-process engine) and the full trees the last observation joined on.
type replicaHostProcesses struct {
	replicaID string
	phase     string
	failed    bool
	// containerRoots is container name -> the container's own process.
	containerRoots map[string]int
	engineRoot     int
	observed       map[int]bool
}

// replicaHostProcessesLocked snapshots every tracked replica's host
// processes, sorted by replica id. Callers hold r.mu.
func (r *ReplicaReconciler) replicaHostProcessesLocked(failedReplicaID string) []replicaHostProcesses {
	result := make([]replicaHostProcesses, 0, len(r.trackedReplicas))
	for replicaID, tracked := range r.trackedReplicas {
		entry := replicaHostProcesses{
			replicaID:      replicaID,
			phase:          tracked.phase,
			failed:         replicaID == failedReplicaID,
			containerRoots: map[string]int{},
			observed:       map[int]bool{},
		}
		for name, processID := range tracked.containerProcessIDs {
			if processID > 0 {
				entry.containerRoots[name] = processID
			}
		}
		if tracked.directProcess != nil {
			entry.engineRoot = tracked.directProcess.EnginePID()
		}
		for processID := range tracked.gpuAttributionProcessIDs {
			entry.observed[processID] = true
		}
		result = append(result, entry)
	}
	slices.SortFunc(result, func(a, b replicaHostProcesses) int { return strings.Compare(a.replicaID, b.replicaID) })
	return result
}

// hostMemoryEvidence is the host_memory_at_failure evidence: one line for the
// machine, then one line per replica of this inference node, by full id.
func hostMemoryEvidence(machine machineMemoryReading, replicas []replicaHostProcesses) string {
	lines := []string{"machine: " + machineMemoryText(machine)}
	for _, replica := range replicas {
		lines = append(lines, replicaHostMemoryLine(replica))
	}
	return strings.Join(lines, "\n")
}

// machineMemoryText is the machine's RAM and swap, or why they could not be
// read.
func machineMemoryText(machine machineMemoryReading) string {
	if machine.err != nil {
		return "RAM and swap could not be read: " + machine.err.Error()
	}
	memory := machine.memory
	text := fmt.Sprintf("%s of %s GiB available", gibibytes(memory.AvailableBytes), gibibytes(memory.TotalBytes))
	if memory.SwapTotalBytes == 0 {
		text += ", no swap configured"
	} else {
		text += fmt.Sprintf(", swap %s of %s GiB free", gibibytes(memory.SwapFreeBytes), gibibytes(memory.SwapTotalBytes))
	}
	if machine.pressureErr == nil && machine.pressure >= 1 {
		text += fmt.Sprintf(", tasks waited for memory %.0f%% of the last minute", machine.pressure)
	}
	return text
}

// replicaHostMemoryLine is one replica's host RAM.
//
// The measure is the resident set (VmRSS) summed over the replica's whole
// host process tree, not the container's cgroup figure: memory a GPU driver
// maps into the engine's processes (pinned host buffers, file and shared
// mappings the driver hands out) is resident in those processes but is not
// always charged to the container's cgroup, and an engine once held about
// 27 GiB of host RAM its cgroup did not show while the machine ran out. The
// cgroup's figure follows on the same line, so a gap between the two is
// visible. A page shared between processes counts once per process that
// maps it, so the sum can exceed what the processes hold together.
func replicaHostMemoryLine(replica replicaHostProcesses) string {
	label := fmt.Sprintf("replica %s (%s)", replica.replicaID, replica.phase)
	if replica.failed {
		label = fmt.Sprintf("replica %s (%s, the failed replica)", replica.replicaID, replica.phase)
	}
	processIDs := map[int]bool{}
	roots := make([]int, 0, len(replica.containerRoots)+1)
	for _, processID := range replica.containerRoots {
		roots = append(roots, processID)
	}
	if replica.engineRoot > 0 {
		roots = append(roots, replica.engineRoot)
	}
	for _, root := range roots {
		for _, processID := range hostMemoryReads.processTree(root) {
			processIDs[processID] = true
		}
	}
	for processID := range replica.observed {
		if processID > 0 {
			processIDs[processID] = true
		}
	}
	if len(processIDs) == 0 {
		return label + ": no running process was observed"
	}
	var total processResidentMemory
	read, exited := 0, 0
	var failures []string
	for _, processID := range slices.Sorted(maps.Keys(processIDs)) {
		memory, err := hostMemoryReads.processMemory(processID)
		switch {
		case err == nil:
			read++
			total.residentBytes += memory.residentBytes
			total.anonymousBytes += memory.anonymousBytes
			total.fileBytes += memory.fileBytes
			total.sharedBytes += memory.sharedBytes
		case errors.Is(err, fs.ErrNotExist):
			exited++
		default:
			failures = append(failures, err.Error())
		}
	}
	if read == 0 && len(failures) == 0 {
		return fmt.Sprintf("%s: its %d processes have exited", label, exited)
	}
	text := label + ": "
	if read > 0 {
		text += fmt.Sprintf("resident %s GiB (anonymous %s, file %s, shared %s) in %d processes",
			gibibytes(total.residentBytes), gibibytes(total.anonymousBytes),
			gibibytes(total.fileBytes), gibibytes(total.sharedBytes), read)
		if exited > 0 {
			text += fmt.Sprintf(", %d more exited", exited)
		}
	} else {
		text += "resident memory not read"
	}
	if len(failures) > 0 {
		text += fmt.Sprintf("; %d processes could not be read: %s", len(failures), failures[0])
	}
	for _, name := range slices.Sorted(maps.Keys(replica.containerRoots)) {
		sample, err := hostMemoryReads.containerMemory(replica.containerRoots[name])
		switch {
		case err != nil:
			text += fmt.Sprintf("; container %s memory (cgroup) could not be read: %s", name, err.Error())
		case sample.MemoryUsedBytes == nil:
			text += fmt.Sprintf("; container %s memory (cgroup) not reported by the kernel", name)
		default:
			text += fmt.Sprintf("; container %s memory (cgroup) %s GiB", name, gibibytes(*sample.MemoryUsedBytes))
		}
	}
	return text
}

// containerMemoryLimit is the memory limit the replica's container runs
// with, from the deployment plan the node created it from (the executor
// sets Docker's HostConfig.Memory from exactly this value, and sets none
// when it is zero). known is false when the failure names no container the
// plan holds.
func containerMemoryLimit(spec *ReplicaSpec, containerName string) (limitBytes uint64, known bool) {
	if spec == nil || spec.Containers == nil {
		return 0, false
	}
	specs := spec.Containers.Containers
	if containerName == "" {
		if len(specs) != 1 {
			return 0, false
		}
		containerName = specs[0].Name
	}
	for _, container := range specs {
		if container.Name != containerName {
			continue
		}
		if container.Resources == nil {
			return 0, true
		}
		return container.Resources.MemoryLimitBytes, true
	}
	return 0, false
}
