// Package containerstats reads one container's resource use from the kernel:
// its cgroup v2 files and its network namespace's interface counters. Nothing
// here asks the container runtime: the kernel's counters are what the runtime
// itself would report (`docker stats` reads the same files), they cost a file
// read, and they need no privilege beyond reading /proc and /sys/fs/cgroup.
//
// Every value is a cumulative counter or a current gauge exactly as the kernel
// states it; rates are the metrics store's to compute. A file the kernel does
// not offer (a controller not enabled, cgroup v1) leaves its field nil: absent,
// never zero.
package containerstats

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Sample is one container's counters at one moment.
type Sample struct {
	// CPU time used, and the time it was throttled by its CPU limit.
	CPUUsageSeconds     *float64
	CPUThrottledSeconds *float64
	// Memory the container needs now -- memory.current less the page cache and
	// slab the kernel reclaims before it kills anything (see memoryNeeded) -- and
	// its limit; nil limit means none is set.
	MemoryUsedBytes  *uint64
	MemoryLimitBytes *uint64
	// How often the container hit its memory limit, and how often the kernel
	// killed one of its processes for running out of memory.
	MemoryLimitHits *uint64
	OOMKills        *uint64
	// Network bytes and errors over every interface but loopback.
	NetworkReceiveBytes   *uint64
	NetworkTransmitBytes  *uint64
	NetworkReceiveErrors  *uint64
	NetworkTransmitErrors *uint64
	NetworkReceiveDrops   *uint64
	NetworkTransmitDrops  *uint64
	// Bytes read from and written to block devices.
	DiskReadBytes    *uint64
	DiskWrittenBytes *uint64
	// Processes and threads it runs now.
	Tasks *uint64
}

// reader reads samples; its roots are seams for tests.
type reader struct {
	procRoot   string
	cgroupRoot string
}

// Read samples the container whose init process is pid, from the real /proc
// and /sys/fs/cgroup. An error means the process is gone or its cgroup
// cannot be named; a single counter file the kernel does not offer is not an
// error, it is a nil field.
func Read(pid int) (Sample, error) {
	return reader{procRoot: "/proc", cgroupRoot: "/sys/fs/cgroup"}.read(pid)
}

func (r reader) read(pid int) (Sample, error) {
	if pid <= 0 {
		return Sample{}, fmt.Errorf("the container runs no process to read its resource use from")
	}
	cgroupPath, err := r.cgroupPath(pid)
	if err != nil {
		return Sample{}, err
	}
	var sample Sample
	if stat, err := readKeyValues(filepath.Join(cgroupPath, "cpu.stat")); err == nil {
		sample.CPUUsageSeconds = microsecondsToSeconds(stat, "usage_usec")
		sample.CPUThrottledSeconds = microsecondsToSeconds(stat, "throttled_usec")
	}
	sample.MemoryUsedBytes = memoryNeeded(cgroupPath)
	sample.MemoryLimitBytes = readUint(filepath.Join(cgroupPath, "memory.max"))
	if events, err := readKeyValues(filepath.Join(cgroupPath, "memory.events")); err == nil {
		sample.MemoryLimitHits = uintValue(events, "max")
		sample.OOMKills = uintValue(events, "oom_kill")
	}
	if read, written, ok := readIOStat(filepath.Join(cgroupPath, "io.stat")); ok {
		sample.DiskReadBytes, sample.DiskWrittenBytes = &read, &written
	}
	sample.Tasks = readUint(filepath.Join(cgroupPath, "pids.current"))
	r.readNetwork(pid, &sample)
	return sample, nil
}

// cgroupPath is the container's cgroup v2 directory, from the process's own
// /proc/<pid>/cgroup line "0::<path>".
func (r reader) cgroupPath(pid int) (string, error) {
	path := filepath.Join(r.procRoot, strconv.Itoa(pid), "cgroup")
	content, err := os.ReadFile(path) //nolint:gosec // a /proc path built from an integer pid
	if err != nil {
		return "", fmt.Errorf("could not read the container's control group from %s: %w", path, err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		if relative, ok := strings.CutPrefix(line, "0::"); ok {
			return filepath.Join(r.cgroupRoot, relative), nil
		}
	}
	return "", fmt.Errorf("the container's process %d is not in a cgroup v2 control group (%s names none); its resource use cannot be read on this machine", pid, path)
}

func (r reader) readNetwork(pid int, sample *Sample) {
	path := filepath.Join(r.procRoot, strconv.Itoa(pid), "net", "dev")
	content, err := os.ReadFile(path) //nolint:gosec // a /proc path built from an integer pid
	if err != nil {
		return
	}
	var rxBytes, txBytes, rxErrors, txErrors, rxDrops, txDrops uint64
	found := false
	for _, line := range strings.Split(string(content), "\n") {
		name, counters, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "lo" {
			continue
		}
		fields := strings.Fields(counters)
		if len(fields) < 12 {
			continue
		}
		values := make([]uint64, 12)
		parsed := true
		for index := range values {
			value, err := strconv.ParseUint(fields[index], 10, 64)
			if err != nil {
				parsed = false
				break
			}
			values[index] = value
		}
		if !parsed {
			continue
		}
		// Receive: bytes packets errs drop ...; transmit starts at field 8.
		rxBytes += values[0]
		rxErrors += values[2]
		rxDrops += values[3]
		txBytes += values[8]
		txErrors += values[10]
		txDrops += values[11]
		found = true
	}
	if found {
		sample.NetworkReceiveBytes, sample.NetworkTransmitBytes = &rxBytes, &txBytes
		sample.NetworkReceiveErrors, sample.NetworkTransmitErrors = &rxErrors, &txErrors
		sample.NetworkReceiveDrops, sample.NetworkTransmitDrops = &rxDrops, &txDrops
	}
}

// memoryNeeded is the memory the container needs now: memory.current less what
// the kernel reclaims before it would kill a process -- the page cache (memory.stat
// file, without shmem, which only swap could move) and reclaimable kernel slab.
// What is left is the processes' own memory and what the kernel holds for them,
// the part a limit can run out of.
//
// We do not use the working set (memory.current less inactive_file, what
// `docker stats` and cAdvisor show): the kernel files every page read twice as
// active and only re-sorts its lists under pressure, so a model engine's weights,
// read at load, sit in active_file and the working set stays near the limit while
// the container needs a third of it (kernel mm/workingset.c; kubernetes#43916).
// Without memory.stat, or with more reclaimable memory than the total (the two
// files are read a moment apart), the total is the answer: never less than
// nothing, never invented.
func memoryNeeded(cgroupPath string) *uint64 {
	current := readUint(filepath.Join(cgroupPath, "memory.current"))
	if current == nil {
		return nil
	}
	stat, err := readKeyValues(filepath.Join(cgroupPath, "memory.stat"))
	if err != nil {
		return current
	}
	file, shmem, slabReclaimable := uintValue(stat, "file"), uintValue(stat, "shmem"), uintValue(stat, "slab_reclaimable")
	if file == nil {
		return current
	}
	reclaimable := *file
	if shmem != nil && *shmem <= reclaimable {
		reclaimable -= *shmem
	}
	if slabReclaimable != nil {
		reclaimable += *slabReclaimable
	}
	if reclaimable > *current {
		return current
	}
	needed := *current - reclaimable
	return &needed
}

func readKeyValues(path string) (map[string]string, error) {
	content, err := os.ReadFile(path) //nolint:gosec // a cgroup file under the container's own cgroup directory
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), " ")
		if ok {
			values[key] = strings.TrimSpace(value)
		}
	}
	return values, nil
}

// readUint reads a one-number cgroup file; "max" (no limit) and an absent
// file are nil.
func readUint(path string) *uint64 {
	content, err := os.ReadFile(path) //nolint:gosec // a cgroup file under the container's own cgroup directory
	if err != nil {
		return nil
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(content)), 10, 64)
	if err != nil {
		return nil
	}
	return &value
}

func uintValue(values map[string]string, key string) *uint64 {
	raw, ok := values[key]
	if !ok {
		return nil
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return nil
	}
	return &value
}

func microsecondsToSeconds(values map[string]string, key string) *float64 {
	micro := uintValue(values, key)
	if micro == nil {
		return nil
	}
	seconds := float64(*micro) / 1e6
	return &seconds
}

// readIOStat sums rbytes and wbytes over every device line of io.stat.
func readIOStat(path string) (read, written uint64, ok bool) {
	content, err := os.ReadFile(path) //nolint:gosec // a cgroup file under the container's own cgroup directory
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(content), "\n") {
		for _, field := range strings.Fields(line) {
			key, raw, found := strings.Cut(field, "=")
			if !found {
				continue
			}
			value, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				continue
			}
			switch key {
			case "rbytes":
				read += value
			case "wbytes":
				written += value
			}
		}
	}
	return read, written, true
}
