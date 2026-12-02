// The operator-facing `onprem-ai-node error-reports` commands and the wrapper every
// CLI command runs under. The hidden `collect` subcommand never reaches
// here: main() routes it to the collector child before any command parsing.
//
// The commands are read-only by design: an `error-reports` command observes
// a node that may already have failed, so it never runs the schema script
// or the identity upsert — doing so could mint a fresh inference node id on
// a database that does not exist merely because an operator asked to look
// at it. A database or table that is not there means no error report was
// ever written here, which is exactly what an empty listing says.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// errorReportsLocalStateNote is printed to standard error by `list`: the
// operator learns what this command does and does not start.
const errorReportsLocalStateNote = "Listing the error reports this inference node wrote. " +
	"Error reports also reach the control plane automatically; their packages stay here " +
	"until an operator retrieves one. This command reads local state and starts nothing."

// missingErrorReportsTable is the database's message when the table has
// never been created — an inference node whose database has no
// error_reports table has never written one.
const missingErrorReportsTable = "no such table: error_reports"

// errorReportsUsage is the usage and help text of `onprem-ai-node error-reports`.
const errorReportsUsage = `Usage:
  onprem-ai-node error-reports list [--limit N]
  onprem-ai-node error-reports export ERROR_REPORT_ID [DESTINATION]

  The error reports this inference node wrote. They also reach the control plane
  automatically (Error reports in its pages); their packages stay on this machine
  until an operator retrieves one. 'list' prints them as JSON, newest first, with
  where each package is. Neither command contacts the control plane.

  'export' writes one report's package as a zip file into DESTINATION (a new file
  name, or a directory; the current directory when left out) and prints where. It
  never replaces an existing file. Send that file to support, or attach it to an
  issue.
`

// runErrorReportsCommand dispatches `onprem-ai-node error-reports …`.
// Every command runs under runCLICommand: a failure that escapes a command
// becomes one error report, and the exit code and the message an operator
// sees are unchanged apart from the id added to them.
func runErrorReportsCommand(settings config.Settings, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, errorReportsUsage)
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		_, _ = fmt.Fprint(os.Stdout, errorReportsUsage)
		return 0
	case "list":
		flags := flag.NewFlagSet("onprem-ai-node error-reports list", flag.ContinueOnError)
		flags.Usage = func() { _, _ = fmt.Fprint(flags.Output(), errorReportsUsage) }
		limit := flags.Int("limit", 50, "list at most N error reports, newest first")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() > 0 {
			if err == nil {
				fmt.Fprint(os.Stderr, errorReportsUsage)
			}
			return 2
		}
		return runCLICommand("onprem-ai-node error-reports list", func() (int, error) {
			return errorReportsList(settings, *limit)
		})
	case "export":
		flags := flag.NewFlagSet("onprem-ai-node error-reports export", flag.ContinueOnError)
		flags.Usage = func() { _, _ = fmt.Fprint(flags.Output(), errorReportsUsage) }
		if err := flags.Parse(args[1:]); err != nil {
			return 2
		}
		if flags.NArg() < 1 || flags.NArg() > 2 {
			fmt.Fprint(os.Stderr, errorReportsUsage)
			return 2
		}
		destination := "."
		if flags.NArg() == 2 {
			destination = flags.Arg(1)
		}
		return runCLICommand("onprem-ai-node error-reports export", func() (int, error) {
			return errorReportsExport(settings, flags.Arg(0), destination)
		})
	default:
		fmt.Fprint(os.Stderr, errorReportsUsage)
		return 2
	}
}

// runCLICommand runs one CLI command, recording an error report when it
// fails unexpectedly. The exit code and the message an operator sees are
// unchanged; the id is added so a failure on a node that cannot reach the
// control plane can still be handed to someone.
//
// Fresh rings for the command's own lifetime, the log ring installed over
// the process's stderr sink — the wrapped sink reaches both standard error
// and the package. The writer is built only once the command has already
// failed: a successful command creates no state, and `onprem-ai-node version`
// must not touch a database to print a string. The teardown drains the
// writer bounded, clears only a writer this command installed, and
// uninstalls the ring.
func runCLICommand(operation string, work func() (int, error)) int {
	return runCLICommandReportingTo(operation, work, loadCLISettings)
}

// runCLICommandReportingTo is runCLICommand with the settings the error
// report is written under: a command that removes the node's data
// directory (the uninstall) points its report somewhere that still exists
// instead of re-creating what it removed.
func runCLICommandReportingTo(operation string, work func() (int, error), reportSettings func() (config.Settings, error)) int {
	rings := errorreports.NewRings()
	sink := slog.NewTextHandler(os.Stderr, nil)
	slog.SetDefault(slog.New(rings.Log.WrapHandler(sink)))

	errorReportID := ""
	var commandWriter *errorreports.Writer
	var commandStore *state.Store
	failure := error(nil)
	exitCode := 0
	func() {
		// The outer guard: a defect that panics inside a command is
		// captured — the report is written, the operator sees the reason,
		// and the command exits 1.
		defer func() {
			if recovered := recover(); recovered != nil {
				failure = fmt.Errorf("%v", recovered)
				exitCode = 1
			}
		}()
		exitCode, failure = work()
	}()
	if failure != nil {
		// The writer is built only now that the command has failed, and
		// only when no writer is already installed: somebody else's writer
		// is neither replaced nor, later, cleared.
		if errorreports.ErrorReportWriter() == nil {
			writer, store, buildError := buildCLIErrorReportWriter(rings, reportSettings)
			if buildError != nil {
				fmt.Fprintf(os.Stderr,
					"Could not build an error report writer for this command (%T): %v; "+
						"the command's own failure is unaffected\n",
					buildError, buildError)
			} else {
				errorreports.SetErrorReportWriter(writer, false)
				commandWriter, commandStore = writer, store
			}
		}
		errorReportID = errorreports.RecordUnexpectedException(
			context.Background(), failure, errorreports.Site{
				Domain:    errorreports.DomainInferenceNodes,
				Operation: operation,
			})
	}
	if commandWriter != nil {
		// The report is written behind the caller's back and this process is
		// about to exit: without this wait the package would be half-written
		// when the process ends. The drain is bounded by the same shutdown
		// timeout the node's own shutdown uses, and clearing the writer and
		// restoring the sink run whatever it did — a drain that gives up
		// must not cost either.
		commandWriter.Drain(context.Background(), errorreports.ShutdownDrainTimeout)
		errorreports.SetErrorReportWriter(nil, false)
	}
	if commandStore != nil {
		_ = commandStore.Close()
	}
	slog.SetDefault(slog.New(sink))
	if failure != nil {
		message := errorreports.UnexpectedExceptionMessage(failure)
		if errorReportID != "" {
			message += fmt.Sprintf(" (error report %s)", errorReportID)
		}
		fmt.Fprintln(os.Stderr, message)
		return 1
	}
	return exitCode
}

// buildCLIErrorReportWriter builds the writer a failed command records
// through: the same writer the node builds, over this
// command's own store. Initialize runs here, deliberately — building it
// opens (and would create) this node's database, which is exactly why it
// happens only once a command has already failed. The package goes where
// the control plane last said to (the persisted desired state), so a
// report written by a command on a node that cannot reach the control
// plane at all lands beside the ones the node itself wrote.
func buildCLIErrorReportWriter(
	rings *errorreports.Rings,
	reportSettings func() (config.Settings, error),
) (*errorreports.Writer, *state.Store, error) {
	settings, err := reportSettings()
	if err != nil {
		return nil, nil, fmt.Errorf("could not load the configuration: %w", err)
	}
	// A command that runs as root writes its report as the account that owns
	// the data directory, never as root: the data directory is the service
	// account's tree (docs/architecture/inference-node-file-layout.md, L1).
	// The command has already failed and only the report is left to write,
	// so the process gives up root for good here.
	if err := dropToDataDirectoryOwner(settings.InferenceNodeDataDirectory); err != nil {
		return nil, nil, err
	}
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		return nil, nil, err
	}
	inferenceNodeID, err := store.Initialize(
		context.Background(), settings.ConfiguredInferenceNodeID, settings.BootstrapControlPlaneAddresses)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	outbox := nodeevents.New(store, inferenceNodeID, nil)
	launcher := errorreports.NewLauncher(errorreports.LauncherDependencies{
		DataDirectory: settings.InferenceNodeDataDirectory,
		DatabasePath:  settings.InferenceNodeDatabasePath,
		Store:         store,
		Outbox:        outbox,
		Log:           nil,
	})
	// A CLI command has no desired state in force; the settings follow the
	// persisted desired state instead — the last place the control plane
	// said where packages go — and the revision the report carries is 0.
	settingsSource := func(ctx context.Context) (errorreports.ResolvedSettings, error) {
		desiredState, loadErr := store.LoadDesiredState(ctx)
		if loadErr != nil {
			return errorreports.ResolvedSettings{}, loadErr
		}
		return errorreports.ResolveErrorReportSettings(
			desiredState, settings.InferenceNodeDataDirectory), nil
	}
	writer := errorreports.BuildErrorReportWriter(errorreports.WriterDependencies{
		Store:                 store,
		Settings:              settingsSource,
		Outbox:                outbox,
		Rings:                 rings,
		InferenceNodeID:       inferenceNodeID,
		InferenceNodeRelease:  settings.Version,
		Collector:             launcher.Launch,
		ObservedStateRevision: func() uint64 { return 0 },
		Log:                   nil,
	})
	return writer, store, nil
}

// errorReportDatabaseExists reports whether this node has a local database
// at all, without opening one: opening a database that does not exist
// creates an empty file, and merely asking what happened on a node would
// leave one behind.
func errorReportDatabaseExists(databasePath string) bool {
	information, err := os.Stat(databasePath)
	return err == nil && !information.IsDir()
}

// openErrorReportsStore opens the node's database for an error-reports
// command, read-only: never Initialize. No database, or a
// database whose error_reports table was never created, reads as "no error
// report was ever written here".
func openErrorReportsStore(settings config.Settings) (*state.Store, bool, error) {
	if !errorReportDatabaseExists(settings.InferenceNodeDatabasePath) {
		return nil, false, nil
	}
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		if strings.Contains(err.Error(), missingErrorReportsTable) {
			_ = store.Close()
			return nil, false, nil
		}
		return nil, false, err
	}
	return store, true, nil
}

// listErrorReportsForCLI returns every error report row on this inference
// node, newest first.
func listErrorReportsForCLI(
	settings config.Settings, limit int,
) ([]errorreports.LocalRecord, error) {
	store, exists, err := openErrorReportsStore(settings)
	if err != nil || !exists {
		if err != nil {
			return nil, err
		}
		return nil, nil
	}
	defer func() { _ = store.Close() }()
	rows, err := store.ListErrorReports(context.Background(), limit)
	if err != nil {
		if strings.Contains(err.Error(), missingErrorReportsTable) {
			return nil, nil
		}
		return nil, err
	}
	return rows, nil
}

// getErrorReportForCLI returns one error report row by id, or nil —
// read-only, see openErrorReportsStore.
func getErrorReportForCLI(
	settings config.Settings, errorReportID string,
) (*errorreports.LocalRecord, error) {
	store, exists, err := openErrorReportsStore(settings)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	defer func() { _ = store.Close() }()
	row, err := store.GetErrorReport(context.Background(), errorReportID)
	if err != nil && strings.Contains(err.Error(), missingErrorReportsTable) {
		return nil, nil
	}
	return row, err
}

// cliErrorReportRow is the JSON an operator reads about one error report:
// every free-text value redacted again at this boundary
// even though the row was already redacted when it was written — the last
// place before the text leaves the process as something an operator may
// paste into a support ticket.
type cliErrorReportRow struct {
	ErrorReportID      string            `json:"error_report_id"`
	OccurredAt         string            `json:"occurred_at"`
	LastOccurredAt     string            `json:"last_occurred_at"`
	OccurrenceCount    int               `json:"occurrence_count"`
	Domain             string            `json:"domain"`
	Operation          string            `json:"operation"`
	Error              cliErrorReportErr `json:"error"`
	ExceptionClassName string            `json:"exception_class_name"`
	SourceFile         string            `json:"source_file"`
	SourceFunction     string            `json:"source_function"`
	SourceLine         int               `json:"source_line"`
	InvolvedObjectIDs  map[string]string `json:"involved_object_ids"`
	PackageState       string            `json:"package_state"`
	PackageStateReason string            `json:"package_state_reason"`
	PackagePath        string            `json:"package_path"`
	PackageSizeBytes   int64             `json:"package_size_bytes"`
}

type cliErrorReportErr struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Retryable bool              `json:"retryable"`
	Context   map[string]string `json:"context"`
}

func cliErrorReportRowOf(row errorreports.LocalRecord) cliErrorReportRow {
	report := row.Report
	return cliErrorReportRow{
		ErrorReportID:   report.ErrorReportID,
		OccurredAt:      timestampISOFormat(report.OccurredAt),
		LastOccurredAt:  timestampISOFormat(row.LastOccurredAt()),
		OccurrenceCount: row.OccurrenceCount(),
		Domain:          report.Domain,
		Operation:       report.Operation,
		Error: cliErrorReportErr{
			Code:      report.Error.Code,
			Message:   redaction.RedactSensitiveText(report.Error.Message, redaction.DefaultTextLimit),
			Retryable: report.Error.Retryable,
			Context:   redaction.RedactSensitiveMapping(report.Error.Context),
		},
		ExceptionClassName: report.ExceptionClassName,
		SourceFile:         report.SourceFile,
		SourceFunction:     report.SourceFunction,
		SourceLine:         report.SourceLine,
		InvolvedObjectIDs:  redaction.RedactSensitiveMapping(report.InvolvedObjectIDs),
		PackageState:       string(row.PackageState()),
		PackageStateReason: redaction.RedactSensitiveText(row.PackageStateReason(), redaction.DefaultTextLimit),
		PackagePath:        packageDirectoryOnThisNode(&row),
		PackageSizeBytes:   report.PackageSizeBytes,
	}
}

// timestampISOFormat renders the timestamp spelling the rings and the
// start marker use. The errorreports package has its own private spelling,
// and the CLI's JSON is its own boundary.
func timestampISOFormat(value time.Time) string {
	if value.Nanosecond() == 0 {
		return value.Format("2006-01-02T15:04:05-07:00")
	}
	return value.Format("2006-01-02T15:04:05.000000-07:00")
}

// printJSON prints one value as indented JSON without HTML escaping.
func printJSON(value any) error {
	return printJSONTo(os.Stdout, value)
}

// printJSONTo is printJSON over any writer — the doctor command prints its
// operator-message outcome above the JSON through the same encoder, and the
// formatting tests render against a buffer instead of the process's stdout.
func printJSONTo(output io.Writer, value any) error {
	encoder := json.NewEncoder(output)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

// errorReportsList prints every error report on this inference node,
// newest first.
func errorReportsList(settings config.Settings, limit int) (int, error) {
	rows, err := listErrorReportsForCLI(settings, limit)
	if err != nil {
		return 1, err
	}
	fmt.Fprintln(os.Stderr, errorReportsLocalStateNote)
	listed := make([]cliErrorReportRow, 0, len(rows))
	for _, row := range rows {
		listed = append(listed, cliErrorReportRowOf(row))
	}
	if err := printJSON(map[string]any{"error_reports": listed}); err != nil {
		return 1, err
	}
	return 0, nil
}

// errorReportsExport writes one error report package to a zip an operator
// can send to support: into DESTINATION when it names a new file, or as
// error-report-ID.zip inside it when it is a directory. An existing file is
// never replaced.
func errorReportsExport(
	settings config.Settings, errorReportID, destinationPath string,
) (int, error) {
	row, err := getErrorReportForCLI(settings, errorReportID)
	if err != nil {
		return 1, err
	}
	if row == nil {
		fmt.Fprintf(os.Stderr,
			"Error: no error report %s was written on this inference node. "+
				"Run onprem-ai-node error-reports list to see the ones that were.\n", errorReportID)
		return 1, nil
	}
	packageDirectory := packageDirectoryOnThisNode(row)
	//nolint:gosec // the directory is this node's own recorded package path, read back from its local state store and absolute-only by packageDirectoryOnThisNode; never operator input
	if information, statErr := os.Stat(packageDirectory); packageDirectory == "" ||
		statErr != nil || !information.IsDir() {
		reason := redaction.RedactSensitiveText(row.PackageStateReason(), redaction.DefaultTextLimit)
		if reason == "" {
			reason = "the directory is gone"
		}
		fmt.Fprintf(os.Stderr,
			"Error: the error report package of %s is not on this inference node (%s): %s\n",
			errorReportID, row.PackageState(), reason)
		return 1, nil
	}
	destination := exportDestination(destinationPath, errorReportID)
	if err := errorreports.ZipPackageAsNewFile(packageDirectory, destination); err != nil {
		if destinationRefused(err, destination) {
			// The destination is the operator's choice: a file that exists,
			// a directory this account cannot write. Their next step fixes it.
			fmt.Fprintf(os.Stderr, "Error: could not write error report %s to %s: %v. Name another file or a directory this "+
				"inference node's service account can write, for example /tmp.\n", errorReportID, destination, err)
			return 1, nil
		}
		return 1, err
	}
	if absolute, absErr := filepath.Abs(destination); absErr == nil {
		destination = absolute
	}
	information, err := os.Stat(destination) //nolint:gosec // destination is the operator's chosen export path on their own CLI; stat-ing it is part of the operation
	if err != nil {
		return 1, err
	}
	fmt.Printf("Wrote error report %s to %s (%d bytes). Send this file to support.\n", errorReportID, destination, information.Size())
	return 0, nil
}

// exportDestination is the zip file an export writes: inside the directory
// DESTINATION names, else DESTINATION itself.
func exportDestination(destinationPath, errorReportID string) string {
	if information, err := os.Stat(destinationPath); err == nil && information.IsDir() {
		return filepath.Join(destinationPath, "error-report-"+errorReportID+".zip")
	}
	return destinationPath
}

// destinationRefused says whether a failed export failed at the destination
// the operator named (it exists, or it cannot be created there), not at the
// package it reads.
func destinationRefused(err error, destination string) bool {
	if errors.Is(err, fs.ErrExist) {
		return true
	}
	var pathError *fs.PathError
	if !errors.As(err, &pathError) {
		return false
	}
	return pathError.Path == destination || isWithin(destination, pathError.Path)
}

// packageDirectoryOnThisNode is the row's package directory, or "" when
// there is no package on this node: an empty path is the
// working directory and a relative path is not a package this node wrote —
// the row's state and reason already say why there is none — and neither
// may be listed as package contents or zipped as a package.
func packageDirectoryOnThisNode(row *errorreports.LocalRecord) string {
	if row.PackagePath == "" {
		return ""
	}
	if !filepath.IsAbs(row.PackagePath) {
		return ""
	}
	return row.PackagePath
}
