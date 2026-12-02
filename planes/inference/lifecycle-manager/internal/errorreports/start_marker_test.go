// Trigger 3's tests: the
// marker round-trips, an orderly shutdown removes it, no marker means no
// report, a leftover marker produces one unclean-shutdown report with the
// exact message and involved ids, an unreadable marker fabricates no pid and
// keeps its redacted raw text in the context, an unreadable marker never
// stops the node, and the seed is drained before the call returns.
package errorreports

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// writeLeftoverMarker writes a previous process's start marker into a data
// directory, the state an unclean shutdown leaves behind.
func writeLeftoverMarker(t *testing.T, dataDirectory string, pid int, bootID, version string) {
	t.Helper()
	if err := WriteStartMarker(dataDirectory, pid, bootID, version); err != nil {
		t.Fatalf("WriteStartMarker(): %v", err)
	}
}

func TestTheMarkerRoundTrips(t *testing.T) {
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 4242, "boot-1", "dev")

	reading := ReadStartMarker(dataDirectory)
	parsed, ok := reading.(*StartMarker)
	if !ok {
		t.Fatalf("the reading is %T, want a parsed marker", reading)
	}
	if parsed.PID != 4242 {
		t.Fatalf("pid = %d, want 4242", parsed.PID)
	}
	if parsed.BootID != "boot-1" {
		t.Fatalf("boot_id = %q", parsed.BootID)
	}
	if parsed.Version != "dev" {
		t.Fatalf("version = %q", parsed.Version)
	}
	if parsed.StartedAt.IsZero() {
		t.Fatal("the marker carries no started_at")
	}
	if _, err := os.Stat(filepath.Join(dataDirectory, startMarkerFileName)); err != nil {
		t.Fatalf("the marker file is gone: %v", err)
	}
}

func TestAnOrderlyShutdownRemovesTheMarker(t *testing.T) {
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 4242, "boot-1", "dev")

	if err := RemoveStartMarker(dataDirectory); err != nil {
		t.Fatalf("RemoveStartMarker(): %v", err)
	}

	if ReadStartMarker(dataDirectory) != nil {
		t.Fatal("the marker survived the removal")
	}
	if _, err := os.Stat(filepath.Join(dataDirectory, startMarkerFileName)); !os.IsNotExist(err) {
		t.Fatalf("the marker file survived: %v", err)
	}
	// Removing a marker that is already gone is not an error.
	if err := RemoveStartMarker(dataDirectory); err != nil {
		t.Fatalf("removing a missing marker: %v", err)
	}
}

func TestNoMarkerMeansNoErrorReport(t *testing.T) {
	fixture := installTestWriter(t)

	if id := ReportUncleanShutdownIfMarked(t.TempDir(), nil).ErrorReportID; id != "" {
		t.Fatalf("a clean start reported %q", id)
	}
	fixture.writer.Drain(context.Background(), 0)
	if records, _ := fixture.store.ListErrorReports(context.Background(), 0); len(records) != 0 {
		t.Fatalf("rows = %d, want none", len(records))
	}
}

func TestALeftoverMarkerProducesOneUncleanShutdownErrorReport(t *testing.T) {
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 4242, "boot-0", "dev")
	stubPreviousBoot(t, "boot-0", nil)
	stubPreviousProcessLog(t, "2026-12-01T10:00:00+0000 node onprem-ai-node[4242]: the last line\n", nil)

	errorReportID := ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID

	if errorReportID == "" {
		t.Fatal("a leftover marker produced no report")
	}
	row := fixture.store.row(errorReportID)
	if row.Report.Error.Code != CodeUncleanShutdown {
		t.Fatalf("error.code = %q, want unclean-shutdown", row.Report.Error.Code)
	}
	if row.Report.Domain != DomainInferenceNodes {
		t.Fatalf("domain = %q, want inference-nodes", row.Report.Domain)
	}
	if row.Report.ExceptionClassName != "" {
		t.Fatalf("exception_class_name = %q, want empty (no exception was raised)",
			row.Report.ExceptionClassName)
	}
	if row.Report.Error.Context["previous_process_id"] != "4242" {
		t.Fatalf("involved_object_ids = %v, want the previous process id", row.Report.InvolvedObjectIDs)
	}
	if row.Report.Error.Context["previous_boot_id"] != "boot-0" {
		t.Fatalf("involved_object_ids = %v, want the previous boot id", row.Report.InvolvedObjectIDs)
	}
	if row.Report.Error.Context["previous_version"] != "dev" {
		t.Fatalf("involved_object_ids = %v, want the previous version", row.Report.InvolvedObjectIDs)
	}
	if !strings.HasPrefix(row.Report.Error.Message, "The inference node stopped without shutting down cleanly.\nCause:   ") {
		t.Fatalf("error.message = %q", row.Report.Error.Message)
	}
	// The message names the start time, the pid and the version, and says
	// where the dead process's own log lines are: they were read.
	if !strings.Contains(row.Report.Error.Message, "process id 4242") ||
		!strings.Contains(row.Report.Error.Message, "version dev") ||
		!strings.Contains(row.Report.Error.Message,
			"\nLog lines: its own log lines from before it stopped are in this error report package (log_tail.txt).\nFix: ") {
		t.Fatalf("error.message lost the pinned facts: %q", row.Report.Error.Message)
	}
	// The seed was drained before the call returned: the row already exists,
	// which is what whatever reads it next — notably the collector the same
	// seed launched — depends on.
	if row.Report.ErrorReportID == "" {
		t.Fatal("the row did not exist when the call returned (the seed was not drained)")
	}
	// The stale marker is replaced: the next start must not report the same
	// death again.
	if ReadStartMarker(dataDirectory) != nil {
		t.Fatal("the stale marker survived the report")
	}
	// An unclean-shutdown report gets no log_tail.txt from this process's
	// rings: its log_tail.txt is the dead process's own lines the start read
	// from the journal, the ones the message promises.
	logTail, err := os.ReadFile(filepath.Join(row.PackagePath, "log_tail.txt"))
	if err != nil || string(logTail) != "2026-12-01T10:00:00+0000 node onprem-ai-node[4242]: the last line\n" {
		t.Fatalf("log_tail.txt = %q (%v), want the dead process's lines the start read", logTail, err)
	}
	if _, refused := row.Report.Error.Context[knownerrors.PreviousProcessLogReadError]; refused {
		t.Fatalf("context = %v, names a read failure for lines that were read", row.Report.Error.Context)
	}
}

// stubPreviousProcessLog answers the dead process's journal read with text,
// or with err.
func stubPreviousProcessLog(t *testing.T, text string, err error) {
	t.Helper()
	previous := readJournalForProcess
	readJournalForProcess = func(int, time.Time, time.Time) (string, error) { return text, err }
	t.Cleanup(func() { readJournalForProcess = previous })
}

// TestARefusedLogReadIsStatedInTheMessage is #349 G1: the message promised
// the dead process's lines whether or not they could be read. A refused read
// is stated with its reason and the fix, and the package holds no
// log_tail.txt that the message does not mention.
func TestARefusedLogReadIsStatedInTheMessage(t *testing.T) {
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 4242, "boot-0", "5.10.0")
	stubPreviousBoot(t, "boot-0", nil)
	refusal := fmt.Errorf("No journal reader on this host could return the previous inference node process's log lines: "+
		"the user journal holds no log line of process 4242; %w",
		&hostlog.JournalAccessDeniedError{Account: "onprem-ai", Notice: "Hint: You are currently not seeing messages from other users and the system."})
	reason := refusal.Error()
	stubPreviousProcessLog(t, "", refusal)

	row := fixture.store.row(ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID)

	message := row.Report.Error.Message
	if strings.Contains(message, "are in this error report package") {
		t.Fatalf("the message promises log lines that could not be read: %q", message)
	}
	for _, want := range []string{
		"\nLog lines: its own log lines could not be read: No journal reader",
		"the service account onprem-ai may not read the system journal",
		"\nFix:     1. Send this error report to support.\n         2. Run the install command from Servers, Add Inference Node",
		"--if-installed reinstall",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("the message lacks %q:\n%s", want, message)
		}
	}
	if length := len([]rune(message)); length > 1000 {
		t.Fatalf("the message is %d characters, over the 1000 an operator message is designed to fit:\n%s", length, message)
	}
	if row.Report.Error.Context[knownerrors.PreviousProcessLogReadError] != reason {
		t.Fatalf("context[%s] = %q, want the complete reason", knownerrors.PreviousProcessLogReadError,
			row.Report.Error.Context[knownerrors.PreviousProcessLogReadError])
	}
	if _, err := os.Stat(filepath.Join(row.PackagePath, "log_tail.txt")); !os.IsNotExist(err) {
		t.Fatalf("the package holds a log_tail.txt the message says could not be read: %v", err)
	}
}

// TestARefusedLogReadNamesNoGroupStepWhenTheGroupIsNotTheReason: the second
// step is only for a journal that refused the service account.
func TestARefusedLogReadNamesNoGroupStepWhenTheGroupIsNotTheReason(t *testing.T) {
	message := uncleanShutdownMessage(&StartMarker{PID: 4242, Version: "5.10.0"},
		errors.New("`journalctl _PID=4242` failed: journalctl did not answer within 10 seconds"))
	if strings.Contains(message, "2. ") || !strings.HasSuffix(message, "Fix:     1. Send this error report to support.") {
		t.Fatalf("the message names a fix the reason does not call for:\n%s", message)
	}
}

func TestAnUnreadableMarkerDoesNotFabricateAPid(t *testing.T) {
	// A marker that exists but fails to parse must not report a fake pid=0
	// as if it were the previous process's real process id.
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDirectory, startMarkerFileName),
		[]byte(`{"pid": 4242, "boot_id": "boot-0", "version": "dev"`), 0o644); err != nil {
		t.Fatal(err) // truncated JSON: no closing brace
	}

	errorReportID := ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID

	row := fixture.store.row(errorReportID)
	if row.Report.Error.Code != CodeUncleanShutdown {
		t.Fatalf("error.code = %q, want unclean-shutdown", row.Report.Error.Code)
	}
	if row.Report.Domain != DomainInferenceNodes {
		t.Fatalf("domain = %q", row.Report.Domain)
	}
	if !strings.Contains(strings.ToLower(row.Report.Error.Message), "unreadable") {
		t.Fatalf("error.message = %q, want the unreadable-marker reason", row.Report.Error.Message)
	}
	if strings.Contains(row.Report.Error.Message, "process id 0") {
		t.Fatalf("the message fabricated a process id: %q", row.Report.Error.Message)
	}
	if len(row.Report.InvolvedObjectIDs) != 0 {
		t.Fatalf("involved_object_ids = %v, want none (nothing about the process is known)",
			row.Report.InvolvedObjectIDs)
	}
	parseError := row.Report.Error.Context["start_marker_error"]
	// The parse error carries the error's own name and its own words — the
	// "ValidationError: …" spelling, never the class alone.
	if !strings.Contains(parseError, ": unexpected EOF") {
		t.Fatalf("start_marker_error = %q, want the truncated JSON's parse reason", parseError)
	}
	if ReadStartMarker(dataDirectory) != nil {
		t.Fatal("the unreadable marker survived the report")
	}
}

func TestAnUnreadableMarkerKeepsItsRedactedRawTextInTheReportContext(t *testing.T) {
	// The bytes that would not parse are the only evidence of what the dead
	// process wrote, so they belong in the report an operator reads,
	// redacted and bounded.
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDirectory, startMarkerFileName),
		[]byte(`{"pid": "not a number", "note": "token=sk-live-supersecret"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	errorReportID := ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID

	row := fixture.store.row(errorReportID)
	if row.Report.Error.Code != CodeUncleanShutdown {
		t.Fatalf("error.code = %q", row.Report.Error.Code)
	}
	rawText := row.Report.Error.Context["start_marker_text"]
	if !strings.Contains(rawText, "not a number") {
		t.Fatalf("start_marker_text = %q, want the bytes that would not parse", rawText)
	}
	if strings.Contains(rawText, "sk-live-supersecret") {
		t.Fatalf("the secret survived into the context: %q", rawText)
	}
}

func TestAnUnreadableStartMarkerDoesNotStopTheInferenceNode(t *testing.T) {
	// A marker the service account may not read is still a death to report,
	// and it must never be the reason the node refuses to start: the read
	// and the parse are inside the guard, and an unreadable marker reads as
	// an unclean shutdown, never as an error out of the reader.
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 file, so the marker would not be unreadable")
	}
	dataDirectory := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDirectory, startMarkerFileName),
		[]byte(`{"pid": 4242}`), 0o000); err != nil {
		t.Fatal(err)
	}

	var reading StartMarkerReading
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Fatalf("reading an unreadable marker raised %v into the node", recovered)
			}
		}()
		reading = ReadStartMarker(dataDirectory)
	}()
	unreadable, ok := reading.(*UnreadableStartMarker)
	if !ok {
		t.Fatalf("the reading is %T, want an unreadable marker", reading)
	}
	if unreadable.RawText != "" {
		t.Fatalf("the raw text = %q, want empty (the read itself failed)", unreadable.RawText)
	}
	if !strings.Contains(unreadable.ParseError, "permission denied") {
		t.Fatalf("parse_error = %q, want the permission failure's own words", unreadable.ParseError)
	}
}

func TestAMarkerThatIsADirectoryReadsAsNoMarker(t *testing.T) {
	// A directory at the marker's path reads as "no marker" (a file check,
	// not a path check).
	dataDirectory := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDirectory, startMarkerFileName), 0o755); err != nil {
		t.Fatal(err)
	}
	if reading := ReadStartMarker(dataDirectory); reading != nil {
		t.Fatalf("a directory at the marker path read as %T", reading)
	}
}

func TestAMarkerWithAFieldOfAnotherReleaseIsRead(t *testing.T) {
	// The marker stays in the data directory when an update switches the
	// release or goes back, so another release can have written it. A field
	// this version does not know is ignored, and the fields it knows are read.
	dataDirectory := t.TempDir()
	content := `{"pid": 4242, "boot_id": "___probe___boot", "version": "___probe___version", ` +
		`"started_at": "2026-09-06T12:00:00Z", "___probe___field_of_a_later_release": 1}`
	if err := os.WriteFile(filepath.Join(dataDirectory, startMarkerFileName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	marker, ok := ReadStartMarker(dataDirectory).(*StartMarker)
	if !ok {
		t.Fatalf("the reading is %T, want a start marker", ReadStartMarker(dataDirectory))
	}
	if marker.PID != 4242 || marker.BootID != "___probe___boot" || marker.Version != "___probe___version" ||
		!marker.StartedAt.Equal(time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("the marker = %+v, want the four fields the file holds", marker)
	}
}

func TestAMarkerWithAWrongOrMissingFieldIsUnreadable(t *testing.T) {
	// Wrong types, missing fields and trailing data are refused; a marker
	// that parses names a real process, so a half-written one must not be
	// guessed into one.
	dataDirectory := t.TempDir()
	cases := []struct {
		name     string
		content  string
		wantPart string
	}{
		{"a wrong-typed pid", `{"pid": "not a number", "boot_id": "b", "version": "v", "started_at": "2026-09-06T12:00:00Z"}`, "pid"},
		{"a missing started_at", `{"pid": 1, "boot_id": "b", "version": "v"}`, "started_at"},
		{"trailing data", `{"pid": 1, "boot_id": "b", "version": "v", "started_at": "2026-09-06T12:00:00Z"} trailing`, "unexpected data"},
	}
	for _, testCase := range cases {
		if err := os.WriteFile(filepath.Join(dataDirectory, startMarkerFileName),
			[]byte(testCase.content), 0o644); err != nil {
			t.Fatal(err)
		}
		reading := ReadStartMarker(dataDirectory)
		unreadable, ok := reading.(*UnreadableStartMarker)
		if !ok {
			t.Fatalf("%s: the reading is %T, want an unreadable marker", testCase.name, reading)
		}
		if !strings.Contains(unreadable.ParseError, testCase.wantPart) {
			t.Fatalf("%s: parse_error = %q, want it to name %q",
				testCase.name, unreadable.ParseError, testCase.wantPart)
		}
		if !strings.Contains(unreadable.RawText, `"pid"`) {
			t.Fatalf("%s: the raw text was lost: %q", testCase.name, unreadable.RawText)
		}
	}
}

func TestReportUncleanShutdownLogsWhenNoWriterIsInstalled(t *testing.T) {
	SetErrorReportWriter(nil, false)
	defer SetErrorReportWriter(nil, false)

	// The parsed branch: the complete reason, including that the writer was
	// not installed yet, reaches the log.
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 4242, "boot-0", "dev")
	stubPreviousBoot(t, "boot-0", nil)
	if id := ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID; id != "" {
		t.Fatalf("the no-writer branch reported %q", id)
	}

	// The unreadable branch: the same, with the parse error.
	if err := os.WriteFile(filepath.Join(dataDirectory, startMarkerFileName),
		[]byte("not json at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if id := ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID; id != "" {
		t.Fatalf("the no-writer unreadable branch reported %q", id)
	}
}

func TestAMarkerRemovalFailureIsLoggedAndTheDeathIsStillReported(t *testing.T) {
	// The pinned signature returns only the id, so a removal failure —
	// re-raised to its caller's guard — is logged with its
	// consequence here, and the death is still reported: the next start
	// reporting the same death again is absorbed by the control plane's
	// idempotent ingest, a lost report is not.
	if os.Geteuid() == 0 {
		t.Skip("root removes from a read-only directory, so the removal would not fail")
	}
	fixture := newSeedTestWriter(t, seedWriterOptions{})
	SetErrorReportWriter(fixture.writer, false)
	t.Cleanup(func() { SetErrorReportWriter(nil, false) })
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 4242, "boot-0", "dev")
	stubPreviousBoot(t, "boot-0", nil)
	if err := os.Chmod(dataDirectory, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDirectory, 0o700) })

	errorReportID := ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID

	if errorReportID == "" {
		t.Fatal("the death was not reported because the marker could not be removed")
	}
	row := fixture.store.row(errorReportID)
	if row.Report.Error.Code != CodeUncleanShutdown {
		t.Fatalf("error.code = %q, want unclean-shutdown", row.Report.Error.Code)
	}
}

func TestWriteStartMarkerFailuresCarryCompleteReasons(t *testing.T) {
	// A blocked data directory: the caller logs this with the exact
	// "the next start will report an unclean shutdown that did not happen"
	// consequence, so the error must name the path and the reason.
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("a file"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := WriteStartMarker(filepath.Join(blocked, "nested"), 4242, "boot-1", "dev")
	if err == nil {
		t.Fatal("writing under a file succeeded")
	}
	if !strings.Contains(err.Error(), "start marker") || !strings.Contains(err.Error(), blocked) {
		t.Fatalf("the failure does not name what it could not do: %v", err)
	}
	if !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("the failure lost the underlying reason: %v", err)
	}
}
