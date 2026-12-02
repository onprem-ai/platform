// The out-of-memory killer's own account of a replica the kernel killed for
// lack of RAM. Docker says only that the container was OOM killed; the
// kernel's log says which process it killed, from which control group, and
// with what memory, and an out-of-memory daemon (earlyoom, systemd-oomd)
// logs what it killed before the kernel had to. The lines that name the
// failed replica's processes (by process id) or its containers (by container
// id, the kernel's memory cgroup path and systemd-oomd's unit name carry it)
// go into the error report's context, redacted like every context value.
//
// The journal is read by the node's one journal reader (internal/hostlog),
// as the node's service account; this file only picks the replica's lines
// from what it answers. A refused, failed or empty read is said with its
// reason, never left out.

package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
)

const (
	// outOfMemoryKillJournalLines bounds each journal read, newest kept.
	outOfMemoryKillJournalLines = 5000
	// outOfMemoryKillLinesMaxCharacters bounds the matched lines together;
	// the newest are kept, because the kill is the last thing that happened.
	outOfMemoryKillLinesMaxCharacters = 3000
	// outOfMemoryKillLineMaxCharacters bounds one line.
	outOfMemoryKillLineMaxCharacters = 600
	// outOfMemoryKillReadTimeout bounds the journal reads together: they run
	// while the replica's failure is reported.
	outOfMemoryKillReadTimeout = 10 * time.Second
)

// The journal reads; seams a test replaces with the journal of the machine
// it describes.
var (
	readJournal                 = hostlog.ReadJournal
	installedOutOfMemoryDaemons = hostlog.InstalledOutOfMemoryDaemons
)

var (
	// outOfMemoryKernelLinePattern is a kernel line of the out-of-memory
	// killer: the invocation, the kill, the reaper, the cgroup's summary.
	outOfMemoryKernelLinePattern = regexp.MustCompile(`(?i)oom|out of memory|killed process|reaped process`)
	// processIDInLinePattern finds the process ids a line names: "Killed
	// process 123", "pid=123", "PID: 123", earlyoom's "to process 123".
	processIDInLinePattern = regexp.MustCompile(`(?i)\b(?:process|pid)[ =:]+(\d+)`)
)

// replicaProcessesAndContainers is what names the failed replica in a log
// line: its processes' ids, and its containers' ids.
type replicaProcessesAndContainers struct {
	processIDs   []int
	containerIDs []string
}

// failedReplicaProcessesLocked is the failed replica's process ids (its
// containers' own processes, a direct-process engine, the processes the
// last observation joined) and container ids. Callers hold r.mu.
func failedReplicaProcessesLocked(tracked *trackedReplica) replicaProcessesAndContainers {
	processIDs := map[int]bool{}
	for _, processID := range tracked.containerProcessIDs {
		if processID > 0 {
			processIDs[processID] = true
		}
	}
	if tracked.directProcess != nil && tracked.directProcess.EnginePID() > 0 {
		processIDs[tracked.directProcess.EnginePID()] = true
	}
	for processID := range tracked.gpuAttributionProcessIDs {
		if processID > 0 {
			processIDs[processID] = true
		}
	}
	var containerIDs []string
	if tracked.runtime != nil {
		for _, container := range tracked.runtime.Containers {
			if container.ContainerID != "" {
				containerIDs = append(containerIDs, container.ContainerID)
			}
		}
	}
	slices.Sort(containerIDs)
	return replicaProcessesAndContainers{processIDs: slices.Sorted(maps.Keys(processIDs)), containerIDs: containerIDs}
}

// outOfMemoryKillLines is the knownerrors.OutOfMemoryKillLines evidence: for the
// kernel's log and the out-of-memory daemons' log of the capture window, the
// lines that name the replica, or why there are none.
func outOfMemoryKillLines(ctx context.Context, replica replicaProcessesAndContainers, now time.Time) string {
	if len(replica.processIDs) == 0 && len(replica.containerIDs) == 0 {
		return "not read: no process id and no container of this replica was observed, so no journal line can be matched to it"
	}
	ctx, cancel := context.WithTimeout(ctx, outOfMemoryKillReadTimeout)
	defer cancel()
	window := hostlog.JournalQuery{
		Since: now.Add(-errorreports.CaptureWindowSeconds * time.Second), Until: now, MaxLines: outOfMemoryKillJournalLines,
	}
	kernel := window
	kernel.Selection = []string{hostlog.KernelSelection}
	kernelLines, kernelErr := readJournal(ctx, kernel)
	sections := []string{outOfMemoryKillSection("kernel log", kernelLines, kernelErr, true, replica)}

	const daemonLog = "out-of-memory daemon log"
	units, err := installedOutOfMemoryDaemons(ctx)
	switch {
	case err != nil:
		sections = append(sections, outOfMemoryKillSection(daemonLog, hostlog.JournalLines{}, err, false, replica))
	case len(units) == 0:
		sections = append(sections, daemonLog+": not read: no out-of-memory daemon (earlyoom, systemd-oomd) is installed on this machine")
	default:
		daemons := window
		for _, unit := range units {
			daemons.Selection = append(daemons.Selection, "--unit="+unit)
		}
		daemonLines, daemonErr := readJournal(ctx, daemons)
		sections = append(sections, outOfMemoryKillSection(
			daemonLog+" ("+strings.Join(units, ", ")+")", daemonLines, daemonErr, false, replica))
	}
	return strings.Join(sections, "\n")
}

// outOfMemoryKillSection is one log's part of the evidence. kernelOnly keeps
// a kernel line only when it is the out-of-memory killer's: the kernel log
// names process ids in other lines too (audit records), which say nothing
// about the kill.
func outOfMemoryKillSection(
	source string, read hostlog.JournalLines, readErr error, kernelOnly bool, replica replicaProcessesAndContainers,
) string {
	if denied := (*hostlog.JournalAccessDeniedError)(nil); errors.As(readErr, &denied) {
		return fmt.Sprintf("%s: could not be read: %v. To let the inference node read it: %s",
			source, readErr, strings.Join(denied.Fix(), "; then "))
	}
	if readErr != nil {
		return fmt.Sprintf("%s: could not be read: %v", source, readErr)
	}
	matched := []string{}
	for _, line := range read.Lines {
		if kernelOnly && !outOfMemoryKernelLinePattern.MatchString(line) {
			continue
		}
		if lineNamesReplica(line, replica) {
			matched = append(matched, cutToCharacters(strings.TrimRight(line, " \t"), outOfMemoryKillLineMaxCharacters))
		}
	}
	if len(matched) == 0 {
		return fmt.Sprintf("%s: no line names this replica's processes (%s)", source, replicaNames(replica))
	}
	kept := errorreports.NewestLines(matched, outOfMemoryKillLinesMaxCharacters)
	header := fmt.Sprintf("%s: %d lines name this replica's processes", source, len(matched))
	if len(kept) < len(matched) {
		header += fmt.Sprintf(", the newest %d shown", len(kept))
	}
	return header + "\n" + strings.Join(kept, "\n")
}

// lineNamesReplica says whether a log line names one of the replica's
// process ids or container ids.
func lineNamesReplica(line string, replica replicaProcessesAndContainers) bool {
	for _, containerID := range replica.containerIDs {
		if strings.Contains(line, containerID) {
			return true
		}
	}
	for _, match := range processIDInLinePattern.FindAllStringSubmatch(line, -1) {
		processID, err := strconv.Atoi(match[1])
		if err == nil && slices.Contains(replica.processIDs, processID) {
			return true
		}
	}
	return false
}

// replicaNames is the process and container ids a line was matched against.
func replicaNames(replica replicaProcessesAndContainers) string {
	processIDs := make([]string, 0, len(replica.processIDs))
	for _, processID := range replica.processIDs {
		processIDs = append(processIDs, strconv.Itoa(processID))
	}
	parts := []string{}
	if len(processIDs) > 0 {
		parts = append(parts, "process ids "+strings.Join(processIDs, ", "))
	}
	if len(replica.containerIDs) > 0 {
		short := make([]string, 0, len(replica.containerIDs))
		for _, containerID := range replica.containerIDs {
			short = append(short, cutToCharacters(containerID, 12))
		}
		parts = append(parts, "containers "+strings.Join(short, ", "))
	}
	return strings.Join(parts, "; ")
}
