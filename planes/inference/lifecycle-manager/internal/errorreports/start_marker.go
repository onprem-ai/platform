// Detecting a start that follows a death: trigger 3 of the three
// (docs/architecture/error-reports.md, "Triggers on the inference node"). The inference node writes a start marker when it starts and removes
// it on a clean shutdown; a marker still present at the next start means the
// previous process died without running its shutdown — a hard crash in a
// driver binding, a kill, a power loss. That is worth an error report of its
// own (error-reports.md, "Triggers on the inference node"), with code unclean-shutdown, domain
// inference-nodes and no exception class, because no exception was ever
// raised.
//
// The marker carries the dead process's pid, which is what lets the
// collector read that process's own journal lines afterwards without anyone
// configuring a service unit name.

package errorreports

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/platform"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// currentBootID is this boot's id; a seam so a test names the boot.
var currentBootID = platform.BootID

// startMarkerFileName is the marker's name in the node's data directory.
const startMarkerFileName = "inference-node.running"

// unreadableStartMarkerTextLimitBytes caps the raw text kept for an
// unreadable marker: a start marker is a few short fields, so this is a
// generous cap on the evidence of what the dead process wrote, not a
// realistic size for a marker that parses.
const unreadableStartMarkerTextLimitBytes = 4096

// StartMarker is what a cleanly-started process writes and a cleanly-stopped
// one removes: enough to name the process that died and read its journal.
type StartMarker struct {
	PID       int       `json:"pid"`
	BootID    string    `json:"boot_id"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
}

// UnreadableStartMarker is a start marker file that existed but could not be
// parsed as a StartMarker. It carries no invented pid, boot id or version: a
// report built from one of these says the marker was unreadable and gives
// the exact parse error, rather than fabricating zeros that would read as
// real data about a process that may never have existed.
type UnreadableStartMarker struct {
	// RawText is the bytes that would not parse, redacted and capped at read
	// time — the only evidence of what the dead process wrote.
	RawText string
	// ParseError is the complete reason the marker could not be read or
	// parsed, with the error's own words.
	ParseError string
}

// StartMarkerReading is what ReadStartMarker returns: no marker at all (a
// nil reading — the previous process shut down cleanly), a parsed
// *StartMarker, or an *UnreadableStartMarker.
type StartMarkerReading interface {
	isStartMarkerReading()
}

func (*StartMarker) isStartMarkerReading()           {}
func (*UnreadableStartMarker) isStartMarkerReading() {}

// WriteStartMarker writes this process's marker into the node's data
// directory. A failure is returned to the caller, which logs it with the
// consequence: a marker that could not be written means the next start
// cannot tell a death from a clean stop.
func WriteStartMarker(dataDirectory string, pid int, bootID, version string) error {
	marker := StartMarker{
		PID:       pid,
		BootID:    bootID,
		Version:   version,
		StartedAt: time.Now().UTC(),
	}
	encoded, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf(
			"could not render the start marker of inference node process %d: %w", pid, err,
		)
	}
	if err := os.MkdirAll(dataDirectory, 0o755); err != nil { //nolint:gosec // 0755 keeps the node's data directory operator-visible
		return fmt.Errorf(
			"could not create the data directory %s for the start marker: %w",
			dataDirectory, err,
		)
	}
	path := filepath.Join(dataDirectory, startMarkerFileName)
	if err := os.WriteFile(path, encoded, 0o644); err != nil { //nolint:gosec // 0644 keeps the start marker operator-readable
		return fmt.Errorf("could not write the start marker at %s: %w", path, err)
	}
	return nil
}

// ReadStartMarker reads the marker, if there is one. The read and the parse
// are both inside the guard: a marker this service
// account may not read is still a death to report, and letting the error out
// of here would make an unreadable file the reason the inference node
// refuses to start. No pid, boot id or version is ever invented for an
// unreadable one.
func ReadStartMarker(dataDirectory string) StartMarkerReading {
	path := filepath.Join(dataDirectory, startMarkerFileName)
	// A missing file and anything that is not a regular file both read as
	// "no marker"; a marker that exists but cannot be read is the unreadable
	// case below.
	information, err := os.Stat(path)
	if err != nil || information.IsDir() {
		return nil
	}
	rawText, err := os.ReadFile(path) //nolint:gosec // path is the node's data-directory start marker, not operator input
	if err != nil {
		return unreadableStartMarker("", err, path)
	}
	marker, err := parseStartMarker(rawText)
	if err != nil {
		return unreadableStartMarker(string(rawText), err, path)
	}
	return marker
}

// parseStartMarker parses the marker's bytes: wrong-typed fields refused,
// missing fields refused, trailing data refused: a marker that parses
// names a real process, so a half-written one must not be guessed into one.
// A field this version does not know is ignored: the marker stays in the data
// directory when an update switches the release or goes back, so the process
// that reads it can be of another release than the one that wrote it
// (docs/architecture/updates.md, "What more than one release reads is read
// tolerantly").
func parseStartMarker(rawText []byte) (*StartMarker, error) {
	decoder := json.NewDecoder(bytes.NewReader(rawText))
	var fields struct {
		PID       *int       `json:"pid"`
		BootID    *string    `json:"boot_id"`
		Version   *string    `json:"version"`
		StartedAt *time.Time `json:"started_at"`
	}
	if err := decoder.Decode(&fields); err != nil {
		return nil, err
	}
	if decoder.More() {
		return nil, fmt.Errorf("unexpected data after the start marker JSON object")
	}
	switch {
	case fields.PID == nil:
		return nil, fmt.Errorf("the start marker carries no pid")
	case fields.BootID == nil:
		return nil, fmt.Errorf("the start marker carries no boot_id")
	case fields.Version == nil:
		return nil, fmt.Errorf("the start marker carries no version")
	case fields.StartedAt == nil:
		return nil, fmt.Errorf("the start marker carries no started_at")
	}
	return &StartMarker{
		PID:       *fields.PID,
		BootID:    *fields.BootID,
		Version:   *fields.Version,
		StartedAt: *fields.StartedAt,
	}, nil
}

// UnreadableStartMarker builds the unreadable reading and says so in the
// log, with the complete reason and the path, before the caller decides
// anything.
func unreadableStartMarker(rawText string, err error, path string) *UnreadableStartMarker {
	parseError := fmt.Sprintf("%s: %v", ExceptionClassName(err), err)
	slog.Error(fmt.Sprintf(
		"The start marker at %s could not be read (%s); treating it as an unclean "+
			"shutdown with no other details",
		path, parseError,
	))
	return &UnreadableStartMarker{
		RawText:    redaction.RedactSensitiveText(rawText, unreadableStartMarkerTextLimitBytes),
		ParseError: parseError,
	}
}

// RemoveStartMarker removes the marker an orderly shutdown leaves behind. A
// marker that is already gone is not an error; any other failure is returned
// to the caller, which logs it with the exact consequence: its next start
// will report an unclean shutdown that did not happen.
func RemoveStartMarker(dataDirectory string) error {
	path := filepath.Join(dataDirectory, startMarkerFileName)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("could not remove the start marker at %s: %w", path, err)
	}
	return nil
}

// UncleanShutdownOutcome is what the start learned from the previous
// process's death: the error report it wrote or counted on (empty when the
// previous process shut down cleanly, or when no report could be written),
// and the replicas this start does not start again after repeated machine
// restarts (machine_restart_streak.go).
type UncleanShutdownOutcome struct {
	ErrorReportID       string
	MachineRestartStops []MachineRestartStop
}

// ReportUncleanShutdownIfMarked records the previous process's death when it
// died without running its shutdown: one death of a machine restart streak,
// which opens the streak's error report or counts on it. replicasStarting are
// the replicas that were starting when that process ended, read from the
// node's own replica rows before anything else changes them; nil when none
// was.
//
// The marker is removed before anything is reported, so the marker being
// replaced is never mistaken for the one being reported. A removal failure
// is logged with its consequence — the next start will report this death a
// second time, which the control plane's idempotent ingest absorbs — and the
// death is still reported.
//
// With no writer installed, the complete reason is logged and nothing is
// recorded: an unclean shutdown must never be the reason the node refuses to
// start, and it must also never pass silently.
func ReportUncleanShutdownIfMarked(
	dataDirectory string, replicasStarting []ReplicaAtMachineRestart,
) UncleanShutdownOutcome {
	marker := ReadStartMarker(dataDirectory)
	if marker == nil {
		return UncleanShutdownOutcome{}
	}
	if err := RemoveStartMarker(dataDirectory); err != nil {
		slog.Error(fmt.Sprintf(
			"Could not remove the start marker of the previous inference node process "+
				"(%v), so this inference node's next start will report the same unclean "+
				"shutdown again; the error report for the death itself is unaffected",
			err,
		))
	}
	// The kernel's account of the boot that ended, read before anything is
	// recorded: it decides the report's code.
	var previousBoot previousBootFinding
	bootID, _ := currentBootID()
	if parsed, ok := marker.(*StartMarker); ok {
		previousBoot = examinePreviousBoot(parsed, bootID)
	}
	writer := ErrorReportWriter()
	if writer == nil {
		logUnrecordedDeath(marker, previousBoot)
		return UncleanShutdownOutcome{}
	}
	switch read := marker.(type) {
	case *UnreadableStartMarker:
		// No boot and no process are known for the death, so it continues
		// no streak and stops no replica.
		return UncleanShutdownOutcome{ErrorReportID: recordUnreadableMarkerDeath(writer, read)}
	case *StartMarker:
		request, newest, cause := deathReportRequest(writer, read, previousBoot)
		death := deathOf(read, writer.clock(), bootID, currentProcessID(),
			machineRestartedSince(read.BootID, bootID), cause, replicasStarting)
		errorReportID, stops := recordMachineRestartDeath(writer, read, death, request, newest)
		return UncleanShutdownOutcome{ErrorReportID: errorReportID, MachineRestartStops: stops}
	default:
		// ReadStartMarker returns one of the two readings above; a third
		// kind would be a defect in this package, and it is said so rather
		// than silently treated as a clean start.
		slog.Error(fmt.Sprintf(
			"Reading the start marker in %s returned a reading of an unknown kind %T, "+
				"so no unclean-shutdown error report was written",
			dataDirectory, marker,
		))
		return UncleanShutdownOutcome{}
	}
}

// currentProcessID is this process's id; a seam so a test names the process
// that records a death, which the next death's marker names.
var currentProcessID = os.Getpid

// machineRestartedSince says whether the machine restarted between the boot
// that ended and this one: both ids come from a boot-identity source and
// differ.
func machineRestartedSince(endedBootID, bootID string) bool {
	return platform.IsStableBootID(endedBootID) && platform.IsStableBootID(bootID) && endedBootID != bootID
}

// logUnrecordedDeath says in the log what could not be recorded for want of
// a writer.
func logUnrecordedDeath(marker StartMarkerReading, previousBoot previousBootFinding) {
	if previousBoot.OutOfMemory != nil {
		slog.Error(fmt.Sprintf(
			"The machine restarted after it ran out of memory (%s, read from %s), but "+
				"no error report could be written because the writer is not installed yet",
			previousBoot.OutOfMemory.PanicLine, previousBoot.Source,
		))
		return
	}
	switch read := marker.(type) {
	case *UnreadableStartMarker:
		slog.Error(fmt.Sprintf(
			"This inference node did not shut down cleanly, and its start marker "+
				"could not be read (%s), but no error report could be written "+
				"because the writer is not installed yet",
			read.ParseError,
		))
	case *StartMarker:
		slog.Error(fmt.Sprintf(
			"This inference node did not shut down cleanly (previous process %d, "+
				"started %s), but no error report could be written because the "+
				"writer is not installed yet",
			read.PID, timestampISOFormat(read.StartedAt),
		))
	}
}

// recordUnreadableMarkerDeath writes the report of a death whose marker could
// not be read.
func recordUnreadableMarkerDeath(writer *Writer, read *UnreadableStartMarker) string {
	// This report runs once, at startup, before anything else depends on the
	// writer, so it runs on a background context of its own: no request or
	// shutdown is entitled to cancel the record of a death that already
	// happened.
	ctx := context.Background()
	errorReportID := writer.RecordErrorReport(ctx, recordRequest{
		Domain:    DomainInferenceNodes,
		Operation: machineRestartStreakOperation,
		Error: ErrorDetail{
			Code: CodeUncleanShutdown,
			Message: "The inference node stopped without shutting down cleanly.\n" +
				"Cause: the previous run left an unreadable start marker behind, so no " +
				"process id or version is known for the process that died.\n" +
				"Fix: 1. Send this error report to support.",
			Retryable: false,
			Context: map[string]string{
				"start_marker_error": read.ParseError,
				// The bytes that would not parse are the only evidence of what
				// the dead process wrote; already redacted and capped when the
				// marker was read.
				"start_marker_text": read.RawText,
			},
		},
		InvolvedObjectIDs: map[string]string{},
	})
	// RecordErrorReport mints the id and schedules the seed's file writes,
	// row insert and collector launch in the background; waiting here for
	// that seed to finish is cheap and means the row already exists for
	// whatever reads it next — notably the collector child this same seed
	// just launched.
	writer.Drain(ctx, 0)
	return errorReportID
}

// deathReportRequest is the report one death would write on its own: an
// out-of-memory restart when the kernel log of the boot that ended names
// one, an unclean shutdown otherwise. It returns the request, its message in
// keyword lines (a streak builds on it) and the death's cause in a few
// words for the streak's list.
func deathReportRequest(
	writer *Writer, marker *StartMarker, previousBoot previousBootFinding,
) (recordRequest, operatormessage.Message, string) {
	errorContext := previousProcessContext(marker)
	if previousBoot.Source != "" {
		// The collector reads the kernel log again from here for the
		// package's previous_boot_kernel_log.txt.
		errorContext["kernel_log_source"] = previousBoot.Source
	}
	// The dead process's own lines are read here, once, whatever the cause:
	// the package holds exactly the lines this read returned (the seed's
	// log_tail.txt), or the context says why there are none, and the
	// unclean-shutdown message says which. Context values are redacted at
	// the boundary they leave the node by (errorReportToProtobuf), like
	// every other context value.
	previousLog, logReadErr := readPreviousProcessLog(marker.PID, writer.clock())
	if logReadErr != nil {
		errorContext[knownerrors.PreviousProcessLogReadError] = logReadErr.Error()
	}
	if found := previousBoot.OutOfMemory; found != nil {
		errorContext[knownerrors.PreviousBootKernelLines] = found.KernelLines
		if found.HostMemory != "" {
			errorContext[knownerrors.HostMemoryAtFailure] = found.HostMemory
		}
		setting, settingErr := readPanicOnOutOfMemory()
		errorContext[knownerrors.PanicOnOutOfMemory] = panicOnOutOfMemoryEvidence(setting, settingErr)
		message := outOfMemoryRestartOperatorMessage(found, setting, settingErr)
		return recordRequest{
			Domain:    DomainInferenceNodes,
			Operation: machineRestartStreakOperation,
			Error: ErrorDetail{
				Code: CodeInferenceNodeRestartedOutOfMemory, Message: message.String(),
				Retryable: false, Context: errorContext,
			},
			PreviousProcessLog: previousLog,
		}, message, "out of memory: " + found.PanicLine
	}
	if previousBoot.Note != "" {
		// Why the kernel's lines of the boot that ended do not name the
		// cause: not read, with the complete reason, or read and naming no
		// out-of-memory panic. Never silently left out.
		errorContext[knownerrors.PreviousBootKernelLines] = previousBoot.Note
	}
	message := uncleanShutdownOperatorMessage(marker, logReadErr)
	return recordRequest{
		Domain:    DomainInferenceNodes,
		Operation: machineRestartStreakOperation,
		Error: ErrorDetail{
			Code: CodeUncleanShutdown, Message: message.String(),
			Retryable: false, Context: errorContext,
		},
		PreviousProcessLog: previousLog,
	}, message, "stopped without running its shutdown"
}

// uncleanShutdownReasonMaxCharacters bounds the read failure the message
// quotes, so the message stays within its 1000 characters; the complete
// reason is in the report's context.
const uncleanShutdownReasonMaxCharacters = 420

// readPreviousProcessLog reads the dead process's own log lines of the
// capture window before now from the journal, redacted and bounded like a
// container log, ready for the seed's log_tail.txt.
func readPreviousProcessLog(previousProcessID int, now time.Time) (*previousProcessLog, error) {
	rawLog, err := readJournalForProcess(previousProcessID, now.Add(-CaptureWindowSeconds*time.Second), now)
	if err != nil {
		return nil, err
	}
	return &previousProcessLog{
		text:        redaction.RedactSensitiveText(rawLog, containers.ContainerLogLimitBytes),
		description: previousProcessLogDescription(previousProcessID),
	}, nil
}

// uncleanShutdownMessage is the operator message of an unclean shutdown.
func uncleanShutdownMessage(marker *StartMarker, logReadErr error) string {
	return uncleanShutdownOperatorMessage(marker, logReadErr).String()
}

// uncleanShutdownOperatorMessage is the operator message of an unclean
// shutdown in its keyword lines: what happened, the dead process as the
// cause, whether its own log lines are in the package (and why not), and the
// next step. It promises the lines only when the read that put them there
// succeeded.
func uncleanShutdownOperatorMessage(marker *StartMarker, logReadErr error) operatormessage.Message {
	message := operatormessage.Message{
		What: "The inference node stopped without shutting down cleanly.",
		Cause: []string{fmt.Sprintf("its process started at %s (process id %d, version %s) left its start marker "+
			"behind, so it stopped without running its shutdown.",
			timestampISOFormat(marker.StartedAt), marker.PID, marker.Version)},
		Fix: []string{"Send this error report to support."},
	}
	if logReadErr == nil {
		return message.WithDetail("Log lines",
			"its own log lines from before it stopped are in this error report package (log_tail.txt).")
	}
	message = message.WithDetail("Log lines", "its own log lines could not be read: "+
		redaction.RedactSensitiveText(logReadErr.Error(), uncleanShutdownReasonMaxCharacters))
	var denied *hostlog.JournalAccessDeniedError
	if errors.As(logReadErr, &denied) {
		message = message.WithFix(denied.Fix()...)
	}
	return message
}

// readPanicOnOutOfMemory reads the machine's vm.panic_on_oom now; a seam so
// a test names the machine's setting.
var readPanicOnOutOfMemory = func() (hardware.PanicOnOutOfMemory, error) {
	return hardware.ReadPanicOnOutOfMemory("/")
}

// outOfMemoryRestartMessage is the operator message of an out-of-memory
// restart.
func outOfMemoryRestartMessage(found *outOfMemoryPanic, setting hardware.PanicOnOutOfMemory, settingErr error) string {
	return outOfMemoryRestartOperatorMessage(found, setting, settingErr).String()
}

// outOfMemoryRestartOperatorMessage is the operator message of an
// out-of-memory restart in its keyword lines: what happened, the kernel's
// panic line as the cause, the largest process when the kernel listed one,
// and the fix. The machine's vm.panic_on_oom, read now, decides the fix:
// while it is set, every model that does not fit in RAM restarts the machine
// again, so setting it to 0 is the first step; the node never changes it
// itself (O6). The kernel's lines are in the report's context.
func outOfMemoryRestartOperatorMessage(
	found *outOfMemoryPanic, setting hardware.PanicOnOutOfMemory, settingErr error,
) operatormessage.Message {
	message := operatormessage.Message{
		What:  "The machine restarted after it ran out of memory.",
		Cause: []string{found.PanicLine},
	}.WithDetail("Largest process in memory", found.LargestProcess)
	switch warning := setting.Warning(); {
	case settingErr != nil:
		message = message.WithFix("Check vm.panic_on_oom on this machine (sysctl vm.panic_on_oom); at 0 the kernel stops " +
			"one process instead of the machine")
	case warning != nil:
		where := "no sysctl file; set at run time"
		if len(setting.SetIn) > 0 {
			where = setting.SetIn[0]
		}
		message = message.WithDetail("Setting", fmt.Sprintf("vm.panic_on_oom = %s, set in %s", setting.Value,
			redaction.RedactSensitiveText(where, 200)))
		message = message.WithFix(warning.Fix...)
	}
	return message.WithFix("Deploy fewer replicas on this machine, or a model that fits in its RAM")
}

// panicOnOutOfMemoryEvidence is the context entry: the value and every
// line that sets it, or why it could not be read.
func panicOnOutOfMemoryEvidence(setting hardware.PanicOnOutOfMemory, err error) string {
	if err != nil {
		return "could not be read: " + err.Error()
	}
	if len(setting.SetIn) == 0 {
		return setting.Value + "; no sysctl configuration file sets it"
	}
	return setting.Value + "; set in " + strings.Join(setting.SetIn, "; ")
}
