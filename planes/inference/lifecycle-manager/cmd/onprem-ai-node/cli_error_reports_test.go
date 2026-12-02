// The `onprem-ai-node error-reports` command tests: list newest-first with the
// package path, the unknown id, export's zip into a file or a directory and
// never over an existing file, the evicted package said so,
// a row without a package path never listing or zipping the working
// directory, no database created on a node that never wrote one, and the
// command wrapper's teardown — the ring uninstalled and only a writer the
// command itself installed cleared, whatever the command did.
//
// The commands run in-process against the real store and the real package
// directories, the way main() runs them; the hidden collect subcommand has
// its own file (collector_child_test.go).
package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// captureCLIOutput runs one command's work with the process's standard
// output and error captured.
func captureCLIOutput(t *testing.T, work func()) (stdout, stderr string) {
	t.Helper()
	originalStdout, originalStderr := os.Stdout, os.Stderr
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("opening the stdout pipe: %v", err)
	}
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("opening the stderr pipe: %v", err)
	}
	os.Stdout, os.Stderr = stdoutWrite, stderrWrite
	defer func() { os.Stdout, os.Stderr = originalStdout, originalStderr }()

	work()

	_ = stdoutWrite.Close()
	_ = stderrWrite.Close()
	stdoutBytes, _ := io.ReadAll(stdoutRead)
	stderrBytes, _ := io.ReadAll(stderrRead)
	_ = stdoutRead.Close()
	_ = stderrRead.Close()
	return string(stdoutBytes), string(stderrBytes)
}

// runCLIErrorReportsCommand runs one `onprem-ai-node error-reports` command the way
// main() dispatches it, under the command wrapper's own ring install, and
// hands back its exit code with everything it printed. The process's
// default logger is saved and restored around it: the wrapper installs the
// ring over a sink it owns and restores that sink, which in production is
// the last thing a CLI process does.
func runCLIErrorReportsCommand(
	t *testing.T, settings config.Settings, args []string,
) (exitCode int, stdout, stderr string) {
	t.Helper()
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)
	var code int
	stdout, stderr = captureCLIOutput(t, func() {
		code = runErrorReportsCommand(settings, args)
	})
	return code, stdout, stderr
}

// cliListRow is one row of `list`'s JSON output.
type cliListRow struct {
	ErrorReportID string `json:"error_report_id"`
	Domain        string `json:"domain"`
	Operation     string `json:"operation"`
	Error         struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	OccurrenceCount    int    `json:"occurrence_count"`
	PackageState       string `json:"package_state"`
	PackagePath        string `json:"package_path"`
	PackageStateReason string `json:"package_state_reason"`
}

// listOne runs `list` and returns the one row with the id.
func listOne(t *testing.T, settings config.Settings, errorReportID string) cliListRow {
	t.Helper()
	code, stdout, stderr := runCLIErrorReportsCommand(t, settings, []string{"list"})
	if code != 0 {
		t.Fatalf("the list command exited %d, want 0 (stderr: %s)", code, stderr)
	}
	var printed struct {
		ErrorReports []cliListRow `json:"error_reports"`
	}
	if err := json.Unmarshal([]byte(stdout), &printed); err != nil {
		t.Fatalf("the list command's output is not JSON: %v (output: %s)", err, stdout)
	}
	for _, row := range printed.ErrorReports {
		if row.ErrorReportID == errorReportID {
			return row
		}
	}
	t.Fatalf("the listing %s does not hold %s", stdout, errorReportID)
	return cliListRow{}
}

// writeCLIErrorReportRow writes one CLI fixture row: the reconciler's own
// failure detail verbatim, an AVAILABLE package on disk.
func writeCLIErrorReportRow(t *testing.T, store *state.Store, settings config.Settings) string {
	t.Helper()
	errorReportID := errorreports.NewErrorReportID()
	packageDirectory := writePackageOnDisk(t, settings, errorReportID)
	occurredAt := time.Now().UTC()
	report := errorreports.Report{
		ErrorReportID:     errorReportID,
		OccurredAt:        occurredAt,
		InferenceNodeID:   "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",
		Domain:            errorreports.DomainInferenceServices,
		Operation:         "reconcile inference service replica",
		Error:             errorreports.ErrorDetail{Code: "container-exited", Message: "Container vllm exited with code 1", Retryable: true},
		OccurrenceCount:   1,
		LastOccurredAt:    occurredAt,
		PackageState:      errorreports.PackageStateAvailable,
		InvolvedObjectIDs: map[string]string{"inference_service_replica_id": "r-1"},
	}
	if err := store.InsertErrorReport(context.Background(), report,
		"cli-fixture-"+errorReportID, packageDirectory); err != nil {
		t.Fatalf("inserting the CLI fixture's row: %v", err)
	}
	return errorReportID
}

// openCLIStore opens and initializes the node's database for a CLI fixture.
func openCLIStore(t *testing.T, settings config.Settings) *state.Store {
	t.Helper()
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		t.Fatalf("opening the node's database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:1"}); err != nil {
		t.Fatalf("initializing the node's database: %v", err)
	}
	return store
}

// TestListPrintsTheErrorReportsNewestFirst pins the listing: newest first,
// each row carries the fields an operator reads, and the local-state note
// tells the operator what this command does and does not start.
func TestListPrintsTheErrorReportsNewestFirst(t *testing.T) {
	settings := wiringTestSettings(t)
	store := openCLIStore(t, settings)
	writeCLIErrorReportRow(t, store, settings)
	// UUIDv7 sorts by mint time, so the second id minted now is the newer
	// row, and the listing's first row must be it.
	newer := writeCLIErrorReportRow(t, store, settings)

	code, stdout, stderr := runCLIErrorReportsCommand(t, settings, []string{"list"})
	if code != 0 {
		t.Fatalf("the list command exited %d, want 0 (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stderr, errorReportsLocalStateNote) {
		t.Fatalf("the list command's stderr = %q, want the local-state note", stderr)
	}
	var printed struct {
		ErrorReports []cliListRow `json:"error_reports"`
	}
	if err := json.Unmarshal([]byte(stdout), &printed); err != nil {
		t.Fatalf("the list command's output is not JSON: %v (output: %s)", err, stdout)
	}
	if len(printed.ErrorReports) != 2 {
		t.Fatalf("the listing holds %d rows, want the two written", len(printed.ErrorReports))
	}
	if printed.ErrorReports[0].ErrorReportID != newer {
		t.Fatalf("the listing's first row = %s, want the newest %s",
			printed.ErrorReports[0].ErrorReportID, newer)
	}
	row := printed.ErrorReports[0]
	if row.Domain != errorreports.DomainInferenceServices ||
		row.Operation != "reconcile inference service replica" ||
		row.Error.Code != "container-exited" ||
		row.OccurrenceCount != 1 ||
		row.PackageState != "AVAILABLE" {
		t.Fatalf("the listed row = %+v, want the written row's own fields", row)
	}
}

func TestListNamesEachPackagePath(t *testing.T) {
	settings := wiringTestSettings(t)
	store := openCLIStore(t, settings)
	errorReportID := writeCLIErrorReportRow(t, store, settings)

	row := listOne(t, settings, errorReportID)
	wantPath := filepath.Join(settings.InferenceNodeDataDirectory, "error-reports", errorReportID)
	if row.PackagePath != wantPath {
		t.Fatalf("the listed package path = %q, want %q", row.PackagePath, wantPath)
	}
	if row.Error.Message != "Container vllm exited with code 1" {
		t.Fatalf("the listed error message = %q, want the row's own", row.Error.Message)
	}
}

// TestExportSaysSoWhenTheErrorReportIsUnknown pins the unknown-report
// answer: the operator is told which report was asked for and where to see
// the ones that exist.
func TestExportSaysSoWhenTheErrorReportIsUnknown(t *testing.T) {
	settings := wiringTestSettings(t)
	openCLIStore(t, settings)
	unknown := "0192f0d0-0000-7000-8000-00000000ffff"

	code, _, stderr := runCLIErrorReportsCommand(t, settings, []string{"export", unknown, t.TempDir()})
	if code != 1 {
		t.Fatalf("the export command exited %d, want 1", code)
	}
	if !strings.Contains(stderr, unknown) || !strings.Contains(stderr, "error-reports list") {
		t.Fatalf("the export command's stderr = %q, want it to name the unknown id and the list command", stderr)
	}
}

// TestExportIntoADirectoryNamesTheFileAndNeverReplacesOne pins the
// DESTINATION shape: a directory receives error-report-ID.zip, the line
// names the file, and a second export to the same place is refused with the
// file untouched.
func TestExportIntoADirectoryNamesTheFileAndNeverReplacesOne(t *testing.T) {
	settings := wiringTestSettings(t)
	store := openCLIStore(t, settings)
	errorReportID := writeCLIErrorReportRow(t, store, settings)
	directory := t.TempDir()

	code, stdout, stderr := runCLIErrorReportsCommand(t, settings, []string{"export", errorReportID, directory})
	if code != 0 {
		t.Fatalf("the export command exited %d, want 0 (stderr: %s)", code, stderr)
	}
	written := filepath.Join(directory, "error-report-"+errorReportID+".zip")
	if !strings.Contains(stdout, written) {
		t.Fatalf("the export command's output = %q, want it to name %s", stdout, written)
	}
	before, err := os.ReadFile(written)
	if err != nil {
		t.Fatalf("reading the export: %v", err)
	}
	code, _, stderr = runCLIErrorReportsCommand(t, settings, []string{"export", errorReportID, written})
	if code != 1 || !strings.Contains(stderr, "already exists and is not replaced") {
		t.Fatalf("an export over an existing file exited %d with %q, want the refusal", code, stderr)
	}
	after, err := os.ReadFile(written)
	if err != nil || string(after) != string(before) {
		t.Fatalf("the refused export changed the existing file (err %v)", err)
	}
}

// TestExportWritesAZipOfThePackage pins the export: the destination holds
// the package's own files.
func TestExportWritesAZipOfThePackage(t *testing.T) {
	settings := wiringTestSettings(t)
	store := openCLIStore(t, settings)
	errorReportID := writeCLIErrorReportRow(t, store, settings)
	destination := filepath.Join(t.TempDir(), "out", "error-report.zip")

	code, _, stderr := runCLIErrorReportsCommand(t, settings,
		[]string{"export", errorReportID, destination})
	if code != 0 {
		t.Fatalf("the export command exited %d, want 0 (stderr: %s)", code, stderr)
	}
	archive, err := zip.OpenReader(destination)
	if err != nil {
		t.Fatalf("opening the export: %v", err)
	}
	defer func() { _ = archive.Close() }() // nothing actionable remains at test teardown
	names := map[string]bool{}
	contents := map[string]string{}
	for _, file := range archive.File {
		names[file.Name] = true
		readCloser, readErr := file.Open()
		if readErr != nil {
			t.Fatalf("reading %s from the export: %v", file.Name, readErr)
		}
		bytes, _ := io.ReadAll(readCloser)
		_ = readCloser.Close()
		contents[file.Name] = string(bytes)
	}
	if !names["manifest.json"] || !names["stack_trace.txt"] {
		t.Fatalf("the export's files = %v, want the package's own", names)
	}
	onDisk, err := os.ReadFile(filepath.Join(
		settings.InferenceNodeDataDirectory, "error-reports", errorReportID, "manifest.json"))
	if err != nil {
		t.Fatalf("reading the package's manifest: %v", err)
	}
	if contents["manifest.json"] != string(onDisk) {
		t.Fatalf("the exported manifest = %q, want the package's own %q",
			contents["manifest.json"], onDisk)
	}
}

// TestExportSaysSoWhenThePackageWasEvicted pins the eviction answer: an
// evicted package is gone, and the operator is told why rather than handed
// an empty zip.
func TestExportSaysSoWhenThePackageWasEvicted(t *testing.T) {
	settings := wiringTestSettings(t)
	store := openCLIStore(t, settings)
	errorReportID := writeCLIErrorReportRow(t, store, settings)
	if err := os.RemoveAll(filepath.Join(
		settings.InferenceNodeDataDirectory, "error-reports", errorReportID)); err != nil {
		t.Fatalf("removing the evicted package: %v", err)
	}
	if _, err := store.UpdateErrorReportPackage(context.Background(), errorReportID,
		errorreports.PackageStateEvicted, "deleted to stay under the cap", 0, nil); err != nil {
		t.Fatalf("marking the report evicted: %v", err)
	}

	destination := filepath.Join(t.TempDir(), "x.zip")
	code, _, stderr := runCLIErrorReportsCommand(t, settings,
		[]string{"export", errorReportID, destination})
	if code != 1 {
		t.Fatalf("the export command exited %d, want 1", code)
	}
	if !strings.Contains(stderr, "deleted to stay under the cap") {
		t.Fatalf("the export command's stderr = %q, want the eviction's reason", stderr)
	}
	if !strings.Contains(stderr, "EVICTED") {
		t.Fatalf("the export command's stderr = %q, want the row's state named", stderr)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("the evicted export wrote %s, want nothing", destination)
	}
}

// TestListReportsNoPackageForARowWithoutAPackagePath pins the empty path:
// Path("") is the working directory, and the listing must not name it as a
// package.
func TestListReportsNoPackageForARowWithoutAPackagePath(t *testing.T) {
	settings := wiringTestSettings(t)
	store := openCLIStore(t, settings)
	errorReportID := errorreports.NewErrorReportID()
	insertErrorReportRow(t, store, errorReportID, "", errorreports.PackageStatePending)
	if _, err := store.UpdateErrorReportPackage(context.Background(), errorReportID,
		errorreports.PackageStatePartial, "this inference node could not resolve a package directory",
		0, nil); err != nil {
		t.Fatalf("recording the unresolved package: %v", err)
	}

	row := listOne(t, settings, errorReportID)
	if row.PackagePath != "" {
		t.Fatalf("the listed package = %q, want no package", row.PackagePath)
	}
	if row.PackageState != "PARTIAL" {
		t.Fatalf("the listed package state = %q, want PARTIAL", row.PackageState)
	}
	if !strings.Contains(row.PackageStateReason, "could not resolve a package directory") {
		t.Fatalf("the listed package reason = %q, want the row's own", row.PackageStateReason)
	}
}

// TestExportRefusesARowWithoutAPackagePath pins the refusal: nothing is
// zipped, the working directory is never read as a package, and the
// refusal names the state and the reason.
func TestExportRefusesARowWithoutAPackagePath(t *testing.T) {
	settings := wiringTestSettings(t)
	store := openCLIStore(t, settings)
	errorReportID := errorreports.NewErrorReportID()
	insertErrorReportRow(t, store, errorReportID, "", errorreports.PackageStatePending)
	if _, err := store.UpdateErrorReportPackage(context.Background(), errorReportID,
		errorreports.PackageStatePartial, "this inference node could not resolve a package directory",
		0, nil); err != nil {
		t.Fatalf("recording the unresolved package: %v", err)
	}

	destination := filepath.Join(t.TempDir(), "export.zip")
	code, _, stderr := runCLIErrorReportsCommand(t, settings,
		[]string{"export", errorReportID, destination})
	if code != 1 {
		t.Fatalf("the export command exited %d, want 1", code)
	}
	if !strings.Contains(stderr, "PARTIAL") ||
		!strings.Contains(stderr, "could not resolve a package directory") {
		t.Fatalf("the export command's stderr = %q, want the state and the reason", stderr)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("the refused export wrote %s, want nothing", destination)
	}
}

// TestListCreatesNoDatabaseOnANodeThatNeverWroteOne pins the read-only
// rule: an error-reports command observes a node; it never brings a
// database into being just because an operator looked.
func TestListCreatesNoDatabaseOnANodeThatNeverWroteOne(t *testing.T) {
	settings := wiringTestSettings(t)
	settings.InferenceNodeDatabasePath = filepath.Join(
		settings.InferenceNodeDataDirectory, "never-written", "inference-node.sqlite")

	code, stdout, _ := runCLIErrorReportsCommand(t, settings, []string{"list"})
	if code != 0 {
		t.Fatalf("the list command exited %d, want 0", code)
	}
	if !strings.Contains(stdout, `"error_reports": []`) {
		t.Fatalf("the list command's output = %q, want an empty listing", stdout)
	}
	if _, err := os.Stat(settings.InferenceNodeDatabasePath); !os.IsNotExist(err) {
		t.Fatalf("the list command created %s, want no database", settings.InferenceNodeDatabasePath)
	}
	if _, err := os.Stat(filepath.Dir(settings.InferenceNodeDatabasePath)); !os.IsNotExist(err) {
		t.Fatalf("the list command created %s, want no directory",
			filepath.Dir(settings.InferenceNodeDatabasePath))
	}
}

func TestExportCreatesNoDatabaseOnANodeThatNeverWroteOne(t *testing.T) {
	settings := wiringTestSettings(t)
	settings.InferenceNodeDatabasePath = filepath.Join(
		settings.InferenceNodeDataDirectory, "never-written", "inference-node.sqlite")

	code, _, stderr := runCLIErrorReportsCommand(t, settings,
		[]string{"export", "0192f0d0-0000-7000-8000-00000000ffff", t.TempDir()})
	if code != 1 {
		t.Fatalf("the export command exited %d, want 1", code)
	}
	if !strings.Contains(stderr, "no error report") {
		t.Fatalf("the export command's stderr = %q, want the unknown-report refusal", stderr)
	}
	if _, err := os.Stat(settings.InferenceNodeDatabasePath); !os.IsNotExist(err) {
		t.Fatalf("the export command created %s, want no database", settings.InferenceNodeDatabasePath)
	}
}

// TestTheErrorReportsHelpTextSpeaksToAnOperator pins the wording rule:
// operator-facing strings say "inference node", never the engineering
// terms.
func TestTheErrorReportsHelpTextSpeaksToAnOperator(t *testing.T) {
	_, stderr := captureCLIOutput(t, func() { usage(os.Stderr) })
	lowered := strings.ToLower(stderr)
	for _, forbidden := range []string{"lifecycle manager", "lifecycle-manager", "management stream"} {
		if strings.Contains(lowered, forbidden) {
			t.Fatalf("the usage text contains the engineering term %q:\n%s", forbidden, stderr)
		}
	}
	for _, wanted := range []string{
		"error-reports list", "error-reports export",
	} {
		if !strings.Contains(stderr, wanted) {
			t.Fatalf("the usage text is missing %q:\n%s", wanted, stderr)
		}
	}
}

// TestAFailedCommandStillUninstallsItsRingAndClearsItsWriter pins the
// teardown: it is the last thing a failed command does and it runs whatever
// happened — a defect inside the command is captured as one report, the
// ring comes off, and only a writer the command itself installed is
// cleared.
func TestAFailedCommandStillUninstallsItsRingAndClearsItsWriter(t *testing.T) {
	settings := wiringTestSettings(t)
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)

	var code int
	var stderr string
	_, stderr = captureCLIOutput(t, func() {
		code = runCLICommandReportingTo("onprem-ai wiring test command", func() (int, error) {
			panic("the command failed hard")
		}, func() (config.Settings, error) { return settings, nil })
	})
	if code != 1 {
		t.Fatalf("the panicked command exited %d, want 1", code)
	}
	if !strings.Contains(stderr, "the command failed hard") {
		t.Fatalf("the command's stderr = %q, want the failure's own words", stderr)
	}
	if !strings.Contains(stderr, "(error report ") {
		t.Fatalf("the command's stderr = %q, want the error report id added to it", stderr)
	}
	if errorreports.ErrorReportWriter() != nil {
		t.Fatal("the command's writer is still installed after it ended")
	}
	if _, isText := slog.Default().Handler().(*slog.TextHandler); !isText {
		t.Fatalf("the default logger after the command = %T, want the plain sink back (the ring uninstalled)",
			slog.Default().Handler())
	}
	// The panic became one report on this node's own database.
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		t.Fatalf("opening the command's database: %v", err)
	}
	defer func() { _ = store.Close() }() // nothing actionable remains at test teardown
	rows, err := store.ListErrorReports(context.Background(), 10)
	if err != nil {
		t.Fatalf("listing the command's reports: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the command wrote %d reports, want the one for its panic", len(rows))
	}
	if rows[0].Report.Operation != "onprem-ai wiring test command" {
		t.Fatalf("the report's operation = %q, want the command's own", rows[0].Report.Operation)
	}
}

// TestAWriterInstalledBeforeTheCommandRanIsLeftInstalled pins the
// no-displacement rule the command wrapper implements: a writer somebody
// else installed is neither replaced nor cleared.
func TestAWriterInstalledBeforeTheCommandRanIsLeftInstalled(t *testing.T) {
	settings := wiringTestSettings(t)
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)
	installed := buildTestWriter(t)
	errorreports.SetErrorReportWriter(installed, false)
	defer errorreports.SetErrorReportWriter(nil, false)

	var code int
	captureCLIOutput(t, func() {
		code = runCLICommandReportingTo("onprem-ai wiring test command", func() (int, error) {
			panic("the command failed with somebody else's writer installed")
		}, func() (config.Settings, error) { return settings, nil })
	})
	if code != 1 {
		t.Fatalf("the panicked command exited %d, want 1", code)
	}
	if errorreports.ErrorReportWriter() != installed {
		t.Fatal("the command displaced or cleared a writer it did not install")
	}
}

// buildTestWriter builds a real writer over its own temporary store, for a
// test that needs one installed process-wide; its collector launcher is a
// no-op, so a report recorded through it starts no child process.
func buildTestWriter(t *testing.T) *errorreports.Writer {
	t.Helper()
	settings := wiringTestSettings(t)
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		t.Fatalf("opening the test writer's store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	inferenceNodeID, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:1"})
	if err != nil {
		t.Fatalf("initializing the test writer's store: %v", err)
	}
	outbox := nodeevents.New(store, inferenceNodeID, nil)
	return errorreports.BuildErrorReportWriter(errorreports.WriterDependencies{
		Store: store,
		Settings: func(context.Context) (errorreports.ResolvedSettings, error) {
			return errorreports.ResolveErrorReportSettings(nil, settings.InferenceNodeDataDirectory), nil
		},
		Outbox:                outbox,
		Rings:                 errorreports.NewRings(),
		InferenceNodeID:       inferenceNodeID,
		Collector:             func(context.Context, string) error { return nil },
		ObservedStateRevision: func() uint64 { return 0 },
		Log:                   nil,
	})
}
