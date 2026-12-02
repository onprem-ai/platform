// A defect in a command (a panic: nothing the person did and nothing they can
// change) becomes one error report, kept here and handed to the control plane
// the person is signed in to; `error-reports list` and `export` hand over the
// kept ones. Every failure the person can fix (a refused key, an unreachable
// control plane, a missing directory) is printed with its reason and its next
// step, and is not a defect.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

const errorReportsUsage = `Usage (this program's own error reports, not the control plane's):
  onprem-ai-ctl error-reports list
  onprem-ai-ctl error-reports export ERROR_REPORT_ID [DESTINATION]

  The error reports onprem-ai-ctl wrote on this machine, as the user running it,
  about defects in onprem-ai-ctl itself. The control plane's own reports are
  under Error reports in its pages, and onprem-ai-ctl api reads them
  (/api/v1/error-reports/list). A report holds the error and its stack trace, with
  keys, passwords and signed addresses removed. Each was also sent to the control
  plane you were signed in to, when it could be; 'list' says which were. Neither
  command contacts a control plane.

  'export' writes one report as a zip file into DESTINATION (a new file name, or a
  directory; the current directory when left out) and prints where. It never
  replaces an existing file. Send that file to support, or attach it to an issue.

  Reports are kept in ~/.local/state/onprem-ai/error-reports/
  ($XDG_STATE_HOME/onprem-ai/error-reports/ when XDG_STATE_HOME is set; on macOS
  ~/Library/Application Support/onprem-ai/error-reports/).

  On the control plane's machine, run as root, 'list' also shows the reports of
  the unit that keeps the control plane running (onprem-ai-control-plane.service),
  kept in the install directory's state/error-reports/, and 'export' finds them
  by their id too.
`

// runReportingDefects runs one command and turns a defect in it into an error
// report the person can hand over. The command's own exit code and output are
// unchanged when it does not fail that way.
func runReportingDefects(operation string, environment controlPlaneEnvironmentValues, stderr io.Writer, command func() int) (exitCode int) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		failure := defectFrom(operation, recovered, debug.Stack())
		_, _ = fmt.Fprintf(stderr, "\nError: onprem-ai-ctl failed because of a defect in it, not because of anything you did (%s).\n",
			errorreports.RedactText(failure.Message, 500))
		_, _ = fmt.Fprintln(stderr, recordAndSubmit(environment, failure).line)
		exitCode = 1
	}()
	return command()
}

// defectFrom describes a recovered panic: its message, its type and the
// innermost frame of this program's own code.
func defectFrom(operation string, recovered any, stack []byte) errorreports.Failure {
	failure := errorreports.Failure{
		Domain:     "onprem-ai-ctl",
		Operation:  operation,
		Message:    fmt.Sprint(recovered),
		StackTrace: string(stack),
	}
	if err, ok := recovered.(error); ok {
		failure.ExceptionClassName = fmt.Sprintf("%T", err)
	} else {
		failure.ExceptionClassName = fmt.Sprintf("%T", recovered)
	}
	callers := make([]uintptr, 32)
	frames := runtime.CallersFrames(callers[:runtime.Callers(3, callers)])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "planes/control/ctl") && !strings.Contains(frame.Function, "runReportingDefects") {
			failure.SourceFile = sourcePath(frame.File)
			failure.SourceFunction = frame.Function
			failure.SourceLine = frame.Line
			break
		}
		if !more {
			break
		}
	}
	return failure
}

// sourcePath is a frame's file relative to the repository, never a path of the
// machine the program was built on.
func sourcePath(file string) string {
	if index := strings.Index(file, "planes/control/ctl/"); index >= 0 {
		return file[index:]
	}
	return filepath.Base(file)
}

// reportAnswer is what became of the error report a failure's answer keeps:
// the report's id (empty when none could be written), the lines that say
// where the report is and how to send it -- the lines under a message's
// Report line, for the failures whose message carries its report in the
// project's layout -- and the one line the commands that print the report
// after the message, as they always did, print.
type reportAnswer struct {
	id string
	// underReport are the lines under a message's Report line: where the
	// report was kept or sent, and the command that writes it into a file
	// for support.
	underReport []string
	// line is the report's own line, for the messages that do not carry
	// their report in their layout.
	line string
}

// reportBlock is a message's Report lines: the id, then where the report is
// and how to send it; nil when no report was written.
func (a reportAnswer) reportBlock() []string {
	if a.id == "" {
		return nil
	}
	return append([]string{a.id}, a.underReport...)
}

// recordAndSubmit keeps the report, hands it to the signed-in control plane,
// and answers what became of it, so the surface that shows the failure can
// name the report: its id and the lines under it in the message's layout, or
// the line after the message (empty id when no report could be written).
func recordAndSubmit(environment controlPlaneEnvironmentValues, failure errorreports.Failure) reportAnswer {
	store, err := environment.errorReports()
	if err != nil {
		return reportAnswer{line: fmt.Sprintf("No error report could be written: %v. Send support the lines above.", err)}
	}
	report, err := store.Record(failure, time.Now())
	var cleanup *errorreports.CleanupError
	if err != nil && !errors.As(err, &cleanup) {
		return reportAnswer{line: fmt.Sprintf("No error report could be written in %s: %v. Send support the lines above.", store.Directory, err)}
	}
	export := "onprem-ai-ctl error-reports export " + report.ErrorReportID
	submitted, reason := submitReport(environment, store, report)
	var answer reportAnswer
	if submitted != "" {
		answer = reportAnswer{
			id: report.ErrorReportID,
			underReport: []string{
				fmt.Sprintf("sent to the control plane at %s (Error reports) and kept here", submitted),
				fmt.Sprintf("'%s' writes it into a file for support.", export),
			},
			line: fmt.Sprintf("Error report %s was sent to the control plane at %s (Error reports) and kept here; "+
				"'%s' writes it into a file for support.", report.ErrorReportID, submitted, export),
		}
		if reason != "" {
			answer.underReport = append(answer.underReport, reason)
			answer.line += " " + reason
		}
	} else {
		answer = reportAnswer{
			id: report.ErrorReportID,
			underReport: []string{
				fmt.Sprintf("kept on this machine (%s)", reason),
				fmt.Sprintf("Send it to support: '%s' writes it into a file.", export),
			},
			line: fmt.Sprintf("Error report %s was kept on this machine (%s). Send it to support: '%s' writes it into a file.",
				report.ErrorReportID, reason, export),
		}
	}
	if cleanup != nil {
		answer.underReport = append(answer.underReport, cleanup.Error())
		answer.line += " " + cleanup.Error() + "."
	}
	return answer
}

// submitReport hands the report to the signed-in control plane. It answers the
// control plane's address when that worked, with a note when some of its files
// stayed only here, else why it was not sent.
func submitReport(environment controlPlaneEnvironmentValues, store errorreports.Store, report errorreports.Report) (string, string) {
	credentials, err := loadControlPlaneCredentials(environment.credentialsPath)
	if err != nil {
		return "", "not sent to a control plane: this machine is not signed in to one"
	}
	client, err := controlPlaneHTTPClient(credentials, environment.transport)
	if err != nil {
		return "", "not sent to the control plane: " + err.Error()
	}
	stackTrace, err := store.StackTrace(report.ErrorReportID)
	if err != nil {
		return "", "not sent to the control plane: " + err.Error()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var further []errorreports.File
	for _, file := range report.PackageFiles[1:] {
		text, err := store.FileText(report, file.Path)
		if err != nil {
			return "", "not sent to the control plane: " + err.Error()
		}
		further = append(further, errorreports.File{Name: file.Path, Description: file.Description, Text: text})
	}
	notSent, err := errorreports.Submit(ctx, client, credentials.ControlPlaneURL, credentials.APIKey, report, stackTrace, further)
	if err != nil {
		return "", "not sent: " + err.Error()
	}
	if err := store.MarkSubmitted(report.ErrorReportID, credentials.ControlPlaneURL, time.Now()); err != nil {
		return "", fmt.Sprintf("sent to %s, but recording that failed: %v", credentials.ControlPlaneURL, err)
	}
	if len(notSent) > 0 {
		return credentials.ControlPlaneURL, fmt.Sprintf("%d of its files did not fit into the control plane's copy and are only in the copy here (%s).",
			len(notSent), strings.Join(notSent, ", "))
	}
	return credentials.ControlPlaneURL, ""
}

// runErrorReportsCommand runs `onprem-ai-ctl error-reports …`.
func runErrorReportsCommand(args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, errorReportsUsage)
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		_, _ = fmt.Fprint(stdout, errorReportsUsage)
		return 0
	case "list":
		if len(args) != 1 {
			_, _ = fmt.Fprint(stderr, errorReportsUsage)
			return 2
		}
		return runReportingDefects("onprem-ai-ctl error-reports list", environment, stderr, func() int {
			return commandResult(listErrorReports(environment, stdout), stderr)
		})
	case "export":
		flags := flag.NewFlagSet("onprem-ai-ctl error-reports export", flag.ContinueOnError)
		flags.SetOutput(stderr)
		flags.Usage = func() { _, _ = fmt.Fprint(stderr, errorReportsUsage) }
		if err := flags.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if flags.NArg() < 1 || flags.NArg() > 2 {
			_, _ = fmt.Fprint(stderr, errorReportsUsage)
			return 2
		}
		destination := "."
		if flags.NArg() == 2 {
			destination = flags.Arg(1)
		}
		return runReportingDefects("onprem-ai-ctl error-reports export", environment, stderr, func() int {
			return commandResult(exportErrorReport(environment, flags.Arg(0), destination, stdout), stderr)
		})
	default:
		_, _ = fmt.Fprint(stderr, errorReportsUsage)
		return 2
	}
}

func listErrorReports(environment controlPlaneEnvironmentValues, stdout io.Writer) error {
	store, err := environment.errorReports()
	if err != nil {
		return err
	}
	if err := listStore(store, "No error report was written on this machine for this account (%s).\n", stdout); err != nil {
		return err
	}
	if keeper, ok := keeperStore(environment); ok {
		_, _ = fmt.Fprintf(stdout, "\nThe reports of %s, which keeps the control plane running (%s):\n", controlplane.KeeperUnitName, keeper.Directory)
		return listStore(keeper, "None.\n", stdout)
	}
	return nil
}

// keeperStore is the keeper's report store when this machine has one and the
// person may read it (root).
func keeperStore(environment controlPlaneEnvironmentValues) (errorreports.Store, bool) {
	if environment.machine.layout.Directory == "" || environment.machine.isRoot == nil || !environment.machine.isRoot() {
		return errorreports.Store{}, false
	}
	store := keeperErrorReports(environment)
	if _, err := os.Stat(store.Directory); err != nil {
		return errorreports.Store{}, false
	}
	return store, true
}

func listStore(store errorreports.Store, none string, stdout io.Writer) error {
	kept, err := store.List()
	if err != nil {
		return err
	}
	if len(kept) == 0 {
		_, _ = io.WriteString(stdout, strings.ReplaceAll(none, "%s", store.Directory))
		return nil
	}
	for _, one := range kept {
		report := one.Report
		sent := "kept here only"
		if one.Submission != nil {
			sent = "sent to " + one.Submission.ControlPlaneURL
		}
		times := ""
		if report.OccurrenceCount > 1 {
			times = fmt.Sprintf(", %d times", report.OccurrenceCount)
		}
		_, _ = fmt.Fprintf(stdout, "%s  %s  %s%s, %s\n    %s\n", report.ErrorReportID,
			report.LastOccurredAt.Local().Format("2006-01-02 15:04"), report.Operation, times, sent,
			errorreports.Crop(report.Error.Message, 200))
	}
	return nil
}

func exportErrorReport(environment controlPlaneEnvironmentValues, errorReportID, destination string, stdout io.Writer) error {
	store, err := environment.errorReports()
	if err != nil {
		return err
	}
	written, err := store.Export(errorReportID, destination)
	if keeper, ok := keeperStore(environment); ok && errors.Is(err, errorreports.ErrNoSuchReport) {
		written, err = keeper.Export(errorReportID, destination)
	}
	if errors.Is(err, errorreports.ErrNoSuchReport) {
		return fmt.Errorf("%w; 'onprem-ai-ctl error-reports list' shows the ones kept here", err)
	}
	if err != nil {
		return err
	}
	if absolute, absErr := filepath.Abs(written); absErr == nil {
		written = absolute
	}
	information, err := os.Stat(written)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Wrote error report %s to %s (%d bytes). Send this file to support.\n", errorReportID, written, information.Size())
	return nil
}
