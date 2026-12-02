// The kernel's own account of a boot that ended. When the previous inference
// node process died and the machine rebooted, the most likely cause on a GPU
// machine is a kernel panic on out of memory (vm.panic_on_oom = 1 with
// kernel.panic = N reboots the machine N seconds later). Nothing in the
// process that died could record that: the kernel stopped it mid-instruction.
// The kernel's lines survive in the journal of the previous boot, when
// journald keeps one (the install keeps it on disk and lets the service
// account read it), and in the kdump file kdump writes after the panic, which
// is root's alone: a root unit copies its end for the node before every start
// (internal/installer/crash_kernel_log.go).
//
// This file reads those lines and finds the out-of-memory panic in them, so
// the start that follows reports the cause instead of a bare unclean
// shutdown.

package errorreports

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/platform"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

const (
	// previousBootKernelLinesMaxCharacters bounds the kernel lines a report's
	// context carries: the oom-killer line, the task table's header and its
	// largest rows, the swap lines and the panic. The complete kernel log is
	// in the error report package.
	previousBootKernelLinesMaxCharacters = 4000
	// kernelLineMaxCharacters bounds one kernel line in the context.
	kernelLineMaxCharacters = 600
	// largestProcessesKept is how many task table rows, largest resident
	// memory first, the context keeps.
	largestProcessesKept = 5
	// previousBootKernelLogFileName is the package file with the previous
	// boot's kernel log, as far as it could be read.
	previousBootKernelLogFileName = "previous_boot_kernel_log.txt"
)

// crashKernelLogFile and crashKernelLogResultFile are the crash kernel log
// unit's copy of the newest kdump file and its answer; variables so a test
// points them at its own directory.
var (
	crashKernelLogFile       = config.SystemCrashKernelLogFilePath("linux")
	crashKernelLogResultFile = config.SystemCrashKernelLogResultFilePath("linux")
)

// previousBootKernelLog is the kernel log of the boot that ended, and where
// it was read from, in operator words.
type previousBootKernelLog struct {
	Text   string
	Source string
}

// readPreviousBootKernelLog reads the kernel log of the boot that ended: the
// journal of that boot first, the newest kdump dmesg file second. The error
// carries the complete reason of every source tried. A package-level seam so
// a test replaces both readers.
var readPreviousBootKernelLog = readPreviousBootKernelLogFromHost

func readPreviousBootKernelLogFromHost(
	previousBootID string, previousStartedAt time.Time,
) (previousBootKernelLog, error) {
	if runtime.GOOS != "linux" {
		return previousBootKernelLog{}, fmt.Errorf(
			"the kernel log of a previous boot is read on Linux only, and this host runs %s",
			runtime.GOOS,
		)
	}
	journalLog, journalErr := readPreviousBootKernelLogFromJournal(previousBootID)
	if journalErr == nil {
		return journalLog, nil
	}
	crashLog, crashErr := readNewestCrashKernelLog(previousStartedAt)
	if crashErr == nil {
		return crashLog, nil
	}
	return previousBootKernelLog{}, fmt.Errorf(
		"the kernel log of the boot that ended could not be read. The journal: %v. "+
			"The kdump files: %v",
		journalErr, crashErr,
	)
}

// journalBootIDPattern is the shape journalctl accepts as a boot id: 32 hex
// digits, the form /proc/sys/kernel/random/boot_id has once its dashes are
// removed.
var journalBootIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// readPreviousBootKernelLogFromJournal reads the kernel lines of the boot
// named by its id, never `-b -1`: the boot before this one in the journal
// may be an older boot when the journal has a gap, and its panic would be
// reported as this one's.
func readPreviousBootKernelLogFromJournal(previousBootID string) (previousBootKernelLog, error) {
	journalBootID := strings.ToLower(strings.ReplaceAll(previousBootID, "-", ""))
	if !journalBootIDPattern.MatchString(journalBootID) {
		return previousBootKernelLog{}, fmt.Errorf(
			"the previous boot id %q is not a boot id journalctl can select",
			redaction.RedactSensitiveText(previousBootID, 100),
		)
	}
	ctx, cancel := context.WithTimeout(context.Background(), journalReadTimeout)
	defer cancel()
	read, err := readJournal(ctx, hostlog.JournalQuery{
		Selection: []string{hostlog.KernelSelection, "--boot=" + journalBootID}, MaxLines: journalLogLineCap,
	})
	if err != nil {
		return previousBootKernelLog{}, fmt.Errorf("the kernel lines of boot %s were not read: %w", previousBootID, err)
	}
	if len(read.Lines) == 0 {
		return previousBootKernelLog{}, fmt.Errorf(
			"the journal holds no kernel line of boot %s, the boot that ended", previousBootID,
		)
	}
	return previousBootKernelLog{
		Text:   strings.Join(read.Lines, "\n"),
		Source: "the journal of boot " + previousBootID,
	}, nil
}

// readJournal is the system journal reader; a seam a test replaces with the
// journal of the machine it describes.
var readJournal = hostlog.ReadJournal

// readNewestCrashKernelLog reads the copy of the newest kdump dmesg file the
// crash kernel log unit hands over (the file itself is root's, mode 0600),
// when that file was written after the previous process started: an older
// file belongs to an earlier crash, and its panic is not this restart's
// cause. The copy carries the kdump file's modification time. The unit's
// answer, written last, says which file it copied or that there was none; a
// missing answer is a unit that did not complete since the machine started,
// and the error says where its own log is.
func readNewestCrashKernelLog(previousStartedAt time.Time) (previousBootKernelLog, error) {
	answer, err := os.ReadFile(crashKernelLogResultFile) //nolint:gosec // the crash kernel log unit's fixed answer file in root's runtime directory, never operator input
	if errors.Is(err, fs.ErrNotExist) {
		return previousBootKernelLog{}, fmt.Errorf(
			"the kdump file was not handed to this inference node: %s does not exist, so %s did not "+
				"complete since this machine started (it runs before every start of the inference node, "+
				"from the release that brought it; its own log: sudo journalctl -u %s)",
			crashKernelLogResultFile, config.CrashKernelLogUnit, config.CrashKernelLogUnit,
		)
	}
	if err != nil {
		return previousBootKernelLog{}, fmt.Errorf(
			"could not read %s, the answer of %s: %w", crashKernelLogResultFile, config.CrashKernelLogUnit, err,
		)
	}
	result := strings.TrimSpace(string(answer))
	if result == "none" {
		return previousBootKernelLog{}, fmt.Errorf(
			"no kdump file matches %s (kdump is not set up, or wrote nothing for this restart)",
			filepath.Join(config.KdumpCrashDirectory, "*", "vmcore-dmesg.txt"),
		)
	}
	sourcePath, copied := strings.CutPrefix(result, "copied ")
	if !copied || sourcePath == "" {
		return previousBootKernelLog{}, fmt.Errorf(
			"%s holds %q, which names no copied kdump file", crashKernelLogResultFile,
			redaction.RedactSensitiveText(result, kernelLineMaxCharacters),
		)
	}
	information, err := os.Stat(crashKernelLogFile)
	if err != nil {
		return previousBootKernelLog{}, fmt.Errorf(
			"could not read the copy %s of the kdump file %s: %w", crashKernelLogFile, sourcePath, err,
		)
	}
	if information.ModTime().Before(previousStartedAt) {
		return previousBootKernelLog{}, fmt.Errorf(
			"the newest kdump file %s was written at %s, before the previous inference "+
				"node process started at %s, so it belongs to an earlier crash",
			sourcePath, timestampISOFormat(information.ModTime().UTC()),
			timestampISOFormat(previousStartedAt.UTC()),
		)
	}
	text, err := readFileTail(crashKernelLogFile, config.CrashKernelLogTailBytes)
	if err != nil {
		return previousBootKernelLog{}, fmt.Errorf(
			"could not read the copy %s of the kdump file %s: %w", crashKernelLogFile, sourcePath, err,
		)
	}
	return previousBootKernelLog{Text: text, Source: "the kdump file " + sourcePath}, nil
}

// readFileTail reads at most limit bytes from the end of a file, dropping
// the partial first line a cut leaves, and keeps its newest
// journalLogLineCap lines.
func readFileTail(path string, limit int64) (string, error) {
	file, err := os.Open(path) //nolint:gosec // path is a kdump file under the fixed crash directory, never operator input
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	information, err := file.Stat()
	if err != nil {
		return "", err
	}
	offset := max(information.Size()-limit, 0)
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	content, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return "", err
	}
	text := string(content)
	if offset > 0 {
		if newline := strings.IndexByte(text, '\n'); newline >= 0 {
			text = text[newline+1:]
		}
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > journalLogLineCap {
		lines = lines[len(lines)-journalLogLineCap:]
	}
	return strings.Join(lines, "\n"), nil
}

// outOfMemoryPanic is what the kernel log says about an out-of-memory panic.
type outOfMemoryPanic struct {
	// PanicLine is the kernel's panic message, from "Kernel panic".
	PanicLine string
	// LargestProcess names the task table's row with the most resident
	// memory, as "name (pid N)"; empty when the log kept no task table.
	LargestProcess string
	// KernelLines is the evidence: the oom-killer line, the task table's
	// header and largest rows, the kill and swap lines and the panic,
	// redacted and cropped with the newest kept.
	KernelLines string
	// HostMemory is the kernel's RAM and swap lines of the dump, in its own
	// words; empty when the log kept none.
	HostMemory string
}

var (
	kernelPanicPattern     = regexp.MustCompile(`(?m)Kernel panic - not syncing:.*$`)
	oomKillerPattern       = regexp.MustCompile(`invoked oom-killer`)
	killedProcessPattern   = regexp.MustCompile(`Out of memory( \(oom_kill_allocating_task\))?: Kill(ed)? process`)
	taskTableHeaderPattern = regexp.MustCompile(`\[\s*pid\s*\]((?:\s+\S+)+)\s*$`)
	taskTableRowPattern    = regexp.MustCompile(`\[\s*(\d+)\]((?:\s+-?\d+)+)\s+(\S.*?)\s*$`)
	swapLinePattern        = regexp.MustCompile(`(Free|Total) swap\s*=`)
	pagesRAMPattern        = regexp.MustCompile(`\d+ pages RAM`)
	// kernelLinePrefixPattern is what comes before a kernel line's message:
	// the kdump file's "[  97.638700] ", or the journal reader's
	// "2026-11-29T10:02:30.000000Z kernel: ".
	kernelLinePrefixPattern = regexp.MustCompile(`^\s*(?:\[\s*[0-9.]+\]\s*|\S+ kernel: )`)
)

// findOutOfMemoryPanic finds the boot's out-of-memory panic: the last
// "Kernel panic - not syncing" line, when it names out of memory or an
// oom-killer line comes before it. False when the log holds no such panic:
// a boot that ended in a power loss, a reboot or another panic is never
// reported as out of memory.
func findOutOfMemoryPanic(kernelLog string) (outOfMemoryPanic, bool) {
	lines := strings.Split(strings.ReplaceAll(kernelLog, "\r\n", "\n"), "\n")
	panicIndex := -1
	for index := len(lines) - 1; index >= 0; index-- {
		if kernelPanicPattern.MatchString(lines[index]) {
			panicIndex = index
			break
		}
	}
	if panicIndex < 0 {
		return outOfMemoryPanic{}, false
	}
	panicMessage := kernelPanicPattern.FindString(lines[panicIndex])
	killerIndex := -1
	for index := panicIndex - 1; index >= 0; index-- {
		if oomKillerPattern.MatchString(lines[index]) {
			killerIndex = index
			break
		}
	}
	if killerIndex < 0 && !strings.Contains(panicMessage, "Out of memory") {
		return outOfMemoryPanic{}, false
	}
	// The dump between the oom-killer line (or the start of the kept log,
	// when the crop lost it) and the panic.
	dumpStart := max(killerIndex, 0)
	dump := lines[dumpStart:panicIndex]
	evidence := []string{}
	if killerIndex >= 0 {
		evidence = append(evidence, lines[killerIndex])
	}
	tableLines, largestProcess := largestTaskTableRows(dump)
	evidence = append(evidence, tableLines...)
	// The last line of each kind: without the oom-killer line the dump is
	// the whole kept log, and an earlier dump's lines are not this one's.
	lastMemoryLineIndex := map[string]int{}
	killedLine := ""
	for index, line := range dump {
		switch {
		case swapLinePattern.MatchString(line):
			lastMemoryLineIndex[swapLinePattern.FindStringSubmatch(line)[1]] = index
		case pagesRAMPattern.MatchString(line):
			lastMemoryLineIndex["RAM"] = index
		case killedProcessPattern.MatchString(line):
			killedLine = line
		}
	}
	memoryLineIndexes := make([]int, 0, len(lastMemoryLineIndex))
	for _, index := range lastMemoryLineIndex {
		memoryLineIndexes = append(memoryLineIndexes, index)
	}
	sort.Ints(memoryLineIndexes)
	memoryLines := make([]string, 0, len(memoryLineIndexes))
	for _, index := range memoryLineIndexes {
		memoryLines = append(memoryLines, dump[index])
	}
	evidence = append(evidence, memoryLines...)
	if killedLine != "" {
		evidence = append(evidence, killedLine)
	}
	evidence = append(evidence, lines[panicIndex])
	hostMemory := make([]string, 0, len(memoryLines))
	for _, line := range memoryLines {
		hostMemory = append(hostMemory, kernelMessage(line))
	}
	return outOfMemoryPanic{
		PanicLine:      redaction.RedactSensitiveText(panicMessage, kernelLineMaxCharacters),
		LargestProcess: redaction.RedactSensitiveText(largestProcess, kernelLineMaxCharacters),
		KernelLines:    kernelLinesEvidence(evidence),
		HostMemory: redaction.RedactSensitiveText(
			strings.Join(hostMemory, "; "), kernelLineMaxCharacters,
		),
	}, true
}

// largestTaskTableRows returns the last task table in the dump: its header
// and its largestProcessesKept rows with the most resident memory, largest
// first, with a line saying how many rows were left out; and the largest
// row's process as "name (pid N)". Nothing when the dump has no table or its
// header has no rss column.
func largestTaskTableRows(dump []string) ([]string, string) {
	headerIndex := -1
	for index := len(dump) - 1; index >= 0; index-- {
		if taskTableHeaderPattern.MatchString(dump[index]) {
			headerIndex = index
			break
		}
	}
	if headerIndex < 0 {
		return nil, ""
	}
	columns := strings.Fields(taskTableHeaderPattern.FindStringSubmatch(dump[headerIndex])[1])
	rssColumn := -1
	for index, column := range columns {
		if column == "rss" {
			rssColumn = index
			break
		}
	}
	if rssColumn < 0 {
		return nil, ""
	}
	type taskRow struct {
		line string
		pid  string
		name string
		rss  int64
	}
	rows := []taskRow{}
	for _, line := range dump[headerIndex+1:] {
		match := taskTableRowPattern.FindStringSubmatch(line)
		if match == nil {
			// The table ends at the first line that is not one of its rows.
			break
		}
		numbers := strings.Fields(match[2])
		if rssColumn >= len(numbers) {
			continue
		}
		rss, err := strconv.ParseInt(numbers[rssColumn], 10, 64)
		if err != nil {
			continue
		}
		rows = append(rows, taskRow{line: line, pid: match[1], name: match[3], rss: rss})
	}
	if len(rows) == 0 {
		return nil, ""
	}
	sort.SliceStable(rows, func(left, right int) bool { return rows[left].rss > rows[right].rss })
	kept := rows[:min(largestProcessesKept, len(rows))]
	lines := []string{dump[headerIndex]}
	for _, row := range kept {
		lines = append(lines, row.line)
	}
	if left := len(rows) - len(kept); left > 0 {
		lines = append(lines, fmt.Sprintf(
			"... %d smaller processes of the table are in the error report package", left,
		))
	}
	return lines, fmt.Sprintf("%s (pid %s)", rows[0].name, rows[0].pid)
}

// kernelMessage is a kernel line without its timestamp and journal tag.
func kernelMessage(line string) string {
	return strings.TrimSpace(kernelLinePrefixPattern.ReplaceAllString(line, ""))
}

// kernelLinesEvidence is the evidence lines, each redacted and bounded, and
// all of them bounded together as a log tail: the panic is the last line
// and the cause, so a crop drops from the front and says how many lines it
// left out.
func kernelLinesEvidence(lines []string) string {
	bounded := make([]string, 0, len(lines))
	for _, line := range lines {
		bounded = append(bounded, redaction.RedactSensitiveText(
			strings.TrimRight(line, " \t"), kernelLineMaxCharacters,
		))
	}
	return LogTail(bounded, previousBootKernelLinesMaxCharacters)
}

// previousBootFinding is what the start learned about the boot that ended.
type previousBootFinding struct {
	// OutOfMemory is set when the kernel log names an out-of-memory panic.
	OutOfMemory *outOfMemoryPanic
	// Source is where the kernel log was read from; empty when it was not.
	Source string
	// Note is what an unclean-shutdown report says about the kernel log
	// when it names no out-of-memory panic: that the machine did not
	// restart is no note at all (empty), anything else is said, never
	// silently left out.
	Note string
}

// examinePreviousBoot reads the kernel log of the boot that ended, when the
// machine rebooted after the previous process started. currentBootID is this
// boot's id.
func examinePreviousBoot(marker *StartMarker, currentBootID string) previousBootFinding {
	switch {
	case !platform.IsStableBootID(currentBootID):
		return previousBootFinding{Note: fmt.Sprintf(
			"not read: whether the machine restarted is not known, because this "+
				"boot's id %q comes from no boot-identity source", currentBootID,
		)}
	case !platform.IsStableBootID(marker.BootID):
		return previousBootFinding{Note: fmt.Sprintf(
			"not read: whether the machine restarted is not known, because the previous "+
				"process's boot id %q comes from no boot-identity source", marker.BootID,
		)}
	case marker.BootID == currentBootID:
		// The process died, the machine did not restart: the boot that
		// would hold a panic has not ended.
		return previousBootFinding{}
	}
	kernelLog, err := readPreviousBootKernelLog(marker.BootID, marker.StartedAt)
	if err != nil {
		return previousBootFinding{Note: redaction.RedactSensitiveText(
			"not read: the machine restarted after the previous process started, and "+
				err.Error(),
			previousBootKernelLinesMaxCharacters,
		)}
	}
	if found, ok := findOutOfMemoryPanic(kernelLog.Text); ok {
		return previousBootFinding{OutOfMemory: &found, Source: kernelLog.Source}
	}
	note := "the machine restarted after the previous process started; " +
		kernelLog.Source + " names no out-of-memory panic"
	if panics := kernelPanicPattern.FindAllString(kernelLog.Text, -1); len(panics) > 0 {
		note += "; the boot ended with: " + strings.TrimSpace(panics[len(panics)-1])
	}
	return previousBootFinding{
		Source: kernelLog.Source,
		Note:   redaction.RedactSensitiveText(note, previousBootKernelLinesMaxCharacters),
	}
}
