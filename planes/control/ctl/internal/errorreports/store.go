// Package errorreports writes, keeps, hands over and submits the error reports
// of onprem-ai-ctl: of its own defects, and of every refusal a person sees.
//
// A report is a package directory with the same shape every plane writes: a
// manifest.json (the contract's ErrorReport fields, lowerCamelCase, as the
// protobuf JSON mapping spells them) and the files it lists, and beside it the
// same package as one zip file, the file the message names for support. It is
// kept on the machine that ran the command, in the person's own state
// directory, and,
// when the person is signed in to a control plane, handed to it
// (POST /api/v1/error-reports/submit) so support finds it under Error reports
// like every other report. The local copy stays either way: a person with no
// sign-in, or no connection, hands it over with `error-reports export`.
//
// The writer is this program's own, not the inference node's: the node's
// collects GPUs, containers and its database, none of which exist here. The
// package format is shared, the logic is not.
package errorreports

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Plane is the contract's name for reports this program writes
// (ErrorReportPlane.ERROR_REPORT_PLANE_CLI_CTL).
const Plane = "ERROR_REPORT_PLANE_CLI_CTL"

// UnexpectedExceptionCode is the code every defect carries, on every plane.
const UnexpectedExceptionCode = "unexpected-exception"

// MessageLimit is how much of an error's text is stored and sent; the complete
// stack trace stays in the package.
const MessageLimit = 5000

// coalescingWindow is how long a repeat of the same failure counts into the
// earlier report instead of opening a new one, as on every other plane.
const coalescingWindow = 60 * time.Second

// stackTraceFile is the package file holding the complete stack trace.
const stackTraceFile = "stack-trace.txt"

// manifestFile is the package's index, written by the plane that holds it.
const manifestFile = "manifest.json"

// submissionFile records, beside the package and never inside it, which
// control plane the report was handed to.
const submissionFile = "submitted.json"

// ErrorDetail is the contract's ErrorDetail.
type ErrorDetail struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Retryable bool              `json:"retryable"`
	Context   map[string]string `json:"context"`
}

// PackageFile is the contract's ErrorReportPackageFile.
type PackageFile struct {
	Path        string `json:"path"`
	ByteSize    int64  `json:"byteSize,string"`
	Description string `json:"description"`
}

// Report is the manifest of one package: the contract's ErrorReport fields
// this program fills, in the names its JSON mapping uses.
type Report struct {
	ErrorReportID      string            `json:"errorReportId"`
	OccurredAt         time.Time         `json:"occurredAt"`
	LastOccurredAt     time.Time         `json:"lastOccurredAt"`
	OccurrenceCount    int               `json:"occurrenceCount"`
	Plane              string            `json:"plane"`
	Domain             string            `json:"domain"`
	Operation          string            `json:"operation"`
	Error              ErrorDetail       `json:"error"`
	ExceptionClassName string            `json:"exceptionClassName"`
	SourceFile         string            `json:"sourceFile"`
	SourceFunction     string            `json:"sourceFunction"`
	SourceLine         int               `json:"sourceLine"`
	InvolvedObjectIDs  map[string]string `json:"involvedObjectIds"`
	PackageFiles       []PackageFile     `json:"packageFiles"`
}

// Failure is one failure as the command line met it: a defect, or a refusal
// the operator resolves.
type Failure struct {
	Domain    string
	Operation string
	// Code is a refusal's own code (semanage-missing); empty for a defect,
	// whose report carries UnexpectedExceptionCode.
	Code               string
	Message            string
	ExceptionClassName string
	SourceFile         string
	SourceFunction     string
	SourceLine         int
	StackTrace         string
	// Context are further facts of the failure the report's error keeps
	// beside the program and the operating system: the machine it happened
	// on (the build, the engines, the SELinux mode).
	Context map[string]string
	// Files are further texts the report's package keeps beside the stack
	// trace: what the machine itself said when the failure happened (the
	// services' logs of a start that did not become healthy).
	Files []File
}

// File is one further text of a report's package.
type File struct {
	// Name is the file's name in the package: letters, digits, '.', '-', '_'.
	Name string
	// Description says what the file holds, in words an operator reads.
	Description string
	Text        string
}

// FileLimit is how much of one further file is kept: the end of a longer
// text, because a log's last lines say why it stopped. MaximumFiles is how
// many further files one report keeps; the first ones are kept.
// KeptLogPackages is how many reports keep their further files: older reports
// keep their manifest, message and stack trace, and say which files were
// removed, so a failure that repeats for days does not fill the disk.
const (
	FileLimit       = 200 << 10
	MaximumFiles    = 40
	KeptLogPackages = 5
)

// leftOutFile lists, in a package, every further file the package does not
// hold, each with the reason.
const leftOutFile = "files-left-out.txt"

// CleanupError is a report that was kept, whose store could not remove the
// further files of older reports.
type CleanupError struct{ Err error }

func (e *CleanupError) Error() string {
	return "the error report was kept, but the log files of older error reports could not be removed: " + e.Err.Error()
}

func (e *CleanupError) Unwrap() error { return e.Err }

// fileNamePattern is what a further file of a package may be named.
var fileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Submission records which control plane holds the report.
type Submission struct {
	ControlPlaneURL string    `json:"control_plane_url"`
	SubmittedAt     time.Time `json:"submitted_at"`
}

// Kept is a report as it is kept here: its manifest and, when it was handed
// over, to which control plane.
type Kept struct {
	Report     Report
	Submission *Submission
}

// Store is the directory the reports are kept in, one directory per report.
type Store struct {
	Directory string
}

// DefaultDirectory is where the person's reports are kept: their own state
// directory, never a shared one, because the program runs as that person.
func DefaultDirectory(goos string, getenv func(string) string, home string) string {
	switch goos {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "onprem-ai", "error-reports")
	case "windows":
		if local := getenv("LOCALAPPDATA"); local != "" {
			return filepath.Join(local, "onprem-ai", "error-reports")
		}
		return filepath.Join(home, "AppData", "Local", "onprem-ai", "error-reports")
	default:
		if state := getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
			return filepath.Join(state, "onprem-ai", "error-reports")
		}
		return filepath.Join(home, ".local", "state", "onprem-ai", "error-reports")
	}
}

// DefaultStore is the store at DefaultDirectory for this machine.
func DefaultStore() (Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Store{}, fmt.Errorf("could not find your home directory to keep the error report in: %w", err)
	}
	return Store{Directory: DefaultDirectory(runtime.GOOS, os.Getenv, home)}, nil
}

// Record writes the failure's report, or counts it into the report of the same
// failure from the last minute, and answers the report as stored. A failure
// that carries further files always opens a report of its own: its files say
// what happened this time. Then only the newest KeptLogPackages reports keep
// their further files; a *CleanupError says the report was kept, but older
// files could not be removed.
func (s Store) Record(failure Failure, now time.Time) (Report, error) {
	now = now.UTC()
	if len(failure.Files) == 0 {
		earlier, found, err := s.recentSameFailure(failure, now)
		if err != nil {
			return Report{}, err
		}
		if found {
			earlier.OccurrenceCount++
			earlier.LastOccurredAt = now
			if err := s.savePackage(earlier); err != nil {
				return Report{}, err
			}
			return earlier, nil
		}
	}
	errorReportID, err := uuid.NewV7()
	if err != nil {
		return Report{}, fmt.Errorf("could not make an error report id: %w", err)
	}
	stackTrace := RedactText(failure.StackTrace, 1<<20)
	report := Report{
		ErrorReportID:   errorReportID.String(),
		OccurredAt:      now,
		LastOccurredAt:  now,
		OccurrenceCount: 1,
		Plane:           Plane,
		Domain:          failure.Domain,
		Operation:       failure.Operation,
		Error: ErrorDetail{
			Code:    ReportCode(failure),
			Message: RedactText(failure.Message, MessageLimit),
			Context: errorContext(failure.Context),
		},
		ExceptionClassName: failure.ExceptionClassName,
		SourceFile:         failure.SourceFile,
		SourceFunction:     failure.SourceFunction,
		SourceLine:         failure.SourceLine,
		InvolvedObjectIDs:  map[string]string{},
		PackageFiles: []PackageFile{{
			Path:        stackTraceFile,
			ByteSize:    int64(len(stackTrace)),
			Description: "Where in onprem-ai-ctl the defect happened: the complete stack trace.",
		}},
	}
	packageDirectory := s.packageDirectory(report.ErrorReportID)
	if err := os.MkdirAll(packageDirectory, 0o700); err != nil {
		return Report{}, fmt.Errorf("could not create the error report directory %s: %w", packageDirectory, err)
	}
	if err := writeFileAtomically(filepath.Join(packageDirectory, stackTraceFile), []byte(stackTrace)); err != nil {
		return Report{}, err
	}
	var leftOut []string
	for _, file := range failure.Files {
		switch {
		case !fileNamePattern.MatchString(file.Name) || file.Name == stackTraceFile || file.Name == manifestFile || file.Name == leftOutFile:
			leftOut = append(leftOut, fmt.Sprintf("%q: the name is not one a package file may have (letters, digits, '.', '-', '_', at most 128 characters, not a name the package uses itself)", Crop(file.Name, 200)))
			continue
		case len(report.PackageFiles) > MaximumFiles:
			leftOut = append(leftOut, fmt.Sprintf("%s: a report keeps at most %d further files", file.Name, MaximumFiles))
			continue
		}
		text := CropStart(RedactText(file.Text, math.MaxInt), FileLimit)
		if err := writeFileAtomically(filepath.Join(packageDirectory, file.Name), []byte(text)); err != nil {
			return Report{}, err
		}
		report.PackageFiles = append(report.PackageFiles, PackageFile{
			Path: file.Name, ByteSize: int64(len(text)), Description: Crop(file.Description, 500),
		})
	}
	if err := s.noteLeftOut(&report, leftOut); err != nil {
		return Report{}, err
	}
	if err := s.savePackage(report); err != nil {
		return Report{}, err
	}
	if hasFurtherFiles(report) {
		if err := s.removeOlderFurtherFiles(); err != nil {
			return report, &CleanupError{Err: err}
		}
	}
	return report, nil
}

// errorContext is the report's error context: the program and the operating
// system, then the failure's own facts.
func errorContext(facts map[string]string) map[string]string {
	context := map[string]string{
		"program":          "onprem-ai-ctl",
		"operating_system": runtime.GOOS + "-" + runtime.GOARCH,
	}
	for key, value := range facts {
		context[key] = value
	}
	return context
}

// ReportCode is the code a failure's report carries: a refusal's own code,
// UnexpectedExceptionCode for a defect.
func ReportCode(failure Failure) string {
	if failure.Code != "" {
		return failure.Code
	}
	return UnexpectedExceptionCode
}

// hasFurtherFiles says whether the package holds a file beyond its stack trace
// and its list of left-out files.
func hasFurtherFiles(report Report) bool {
	return slices.ContainsFunc(report.PackageFiles, func(file PackageFile) bool {
		return file.Path != stackTraceFile && file.Path != leftOutFile
	})
}

// removeOlderFurtherFiles removes the further files of every report but the
// newest KeptLogPackages that hold some, and lists each one in that report's
// files-left-out.txt.
func (s Store) removeOlderFurtherFiles() error {
	kept, err := s.List()
	if err != nil {
		return err
	}
	var problems []error
	holding := 0
	for _, one := range kept {
		report := one.Report
		if !hasFurtherFiles(report) {
			continue
		}
		if holding++; holding <= KeptLogPackages {
			continue
		}
		var remaining []PackageFile
		var removed []string
		for _, file := range report.PackageFiles {
			if file.Path == stackTraceFile || file.Path == leftOutFile {
				remaining = append(remaining, file)
				continue
			}
			if err := os.Remove(filepath.Join(s.packageDirectory(report.ErrorReportID), file.Path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				problems = append(problems, fmt.Errorf("error report %s: %w", report.ErrorReportID, err))
				remaining = append(remaining, file)
				continue
			}
			removed = append(removed, fmt.Sprintf("%s: removed, because only the newest %d error reports keep their log files", file.Path, KeptLogPackages))
		}
		report.PackageFiles = remaining
		if err := s.noteLeftOut(&report, removed); err != nil {
			problems = append(problems, err)
			continue
		}
		if err := s.savePackage(report); err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

// noteLeftOut adds lines to the package's files-left-out.txt, and lists the
// file in the manifest.
func (s Store) noteLeftOut(report *Report, lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	path := filepath.Join(s.packageDirectory(report.ErrorReportID), leftOutFile)
	earlier, err := os.ReadFile(path) //nolint:gosec // a file of this store, named by a checked report id
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("could not read %s of error report %s: %w", leftOutFile, report.ErrorReportID, err)
	}
	content := append(earlier, []byte(strings.Join(lines, "\n")+"\n")...)
	if err := writeFileAtomically(path, content); err != nil {
		return err
	}
	report.PackageFiles = slices.DeleteFunc(report.PackageFiles, func(file PackageFile) bool { return file.Path == leftOutFile })
	report.PackageFiles = append(report.PackageFiles, PackageFile{
		Path: leftOutFile, ByteSize: int64(len(content)),
		Description: "The files this package does not hold, each with the reason: left out by a limit, or removed later so that the error reports do not fill the disk.",
	})
	return nil
}

// FileText is one file of the report's package, as kept: path is a path its
// manifest lists.
func (s Store) FileText(report Report, path string) (string, error) {
	if !slices.ContainsFunc(report.PackageFiles, func(file PackageFile) bool { return file.Path == path }) {
		return "", fmt.Errorf("error report %s has no file %s", report.ErrorReportID, path)
	}
	content, err := os.ReadFile(filepath.Join(s.packageDirectory(report.ErrorReportID), path)) //nolint:gosec // a file of this store, named by the report's own manifest
	if err != nil {
		return "", fmt.Errorf("could not read %s of error report %s: %w", path, report.ErrorReportID, err)
	}
	return string(content), nil
}

// StackTrace is the report's stack trace file, as kept.
func (s Store) StackTrace(errorReportID string) (string, error) {
	content, err := os.ReadFile(filepath.Join(s.packageDirectory(errorReportID), stackTraceFile)) //nolint:gosec // a file of this store, named by a checked report id
	if err != nil {
		return "", fmt.Errorf("could not read the stack trace of error report %s: %w", errorReportID, err)
	}
	return string(content), nil
}

// MarkSubmitted records that controlPlaneURL holds the report.
func (s Store) MarkSubmitted(errorReportID, controlPlaneURL string, now time.Time) error {
	content, err := json.MarshalIndent(Submission{ControlPlaneURL: controlPlaneURL, SubmittedAt: now.UTC()}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomically(filepath.Join(s.Directory, errorReportID, submissionFile), append(content, '\n'))
}

// List answers every report kept here, newest first. No directory means no
// report was ever written here.
func (s Store) List() ([]Kept, error) {
	entries, err := os.ReadDir(s.Directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the error report directory %s: %w", s.Directory, err)
	}
	var kept []Kept
	for _, entry := range entries {
		if !entry.IsDir() || uuid.Validate(entry.Name()) != nil {
			continue
		}
		one, err := s.Get(entry.Name())
		if err != nil {
			return nil, err
		}
		kept = append(kept, one)
	}
	slices.SortFunc(kept, func(a, b Kept) int { return b.Report.LastOccurredAt.Compare(a.Report.LastOccurredAt) })
	return kept, nil
}

// ErrNoSuchReport answers an id no report here carries.
var ErrNoSuchReport = errors.New("no such error report")

// Get answers one kept report.
func (s Store) Get(errorReportID string) (Kept, error) {
	if uuid.Validate(errorReportID) != nil {
		return Kept{}, fmt.Errorf("%q is not an error report id (a UUID such as 0199e1a2-7c3d-7e4f-8a1b-2c3d4e5f6a7b): %w", errorReportID, ErrNoSuchReport)
	}
	content, err := os.ReadFile(filepath.Join(s.packageDirectory(errorReportID), manifestFile)) //nolint:gosec // a file of this store, named by a checked report id
	if errors.Is(err, fs.ErrNotExist) {
		return Kept{}, fmt.Errorf("error report %s was not written on this machine by this account (%s): %w", errorReportID, s.Directory, ErrNoSuchReport)
	}
	if err != nil {
		return Kept{}, fmt.Errorf("could not read error report %s: %w", errorReportID, err)
	}
	var report Report
	if err := json.Unmarshal(content, &report); err != nil {
		return Kept{}, fmt.Errorf("the error report %s in %s cannot be read: %w", errorReportID, s.Directory, err)
	}
	kept := Kept{Report: report}
	submitted, err := os.ReadFile(filepath.Join(s.Directory, errorReportID, submissionFile)) //nolint:gosec // a file of this store, named by a checked report id
	switch {
	case err == nil:
		var submission Submission
		if json.Unmarshal(submitted, &submission) == nil {
			kept.Submission = &submission
		}
	case !errors.Is(err, fs.ErrNotExist):
		return Kept{}, fmt.Errorf("could not read where error report %s was sent: %w", errorReportID, err)
	}
	return kept, nil
}

// Export writes the report's package as one zip file at destination: a path,
// or a directory the file is named into. It answers the file written.
func (s Store) Export(errorReportID, destination string) (string, error) {
	if _, err := s.Get(errorReportID); err != nil {
		return "", err
	}
	if information, err := os.Stat(destination); err == nil && information.IsDir() {
		destination = filepath.Join(destination, "error-report-"+errorReportID+".zip")
	}
	if err := zipDirectory(s.packageDirectory(errorReportID), destination); err != nil {
		return "", fmt.Errorf("could not write error report %s to %s: %w", errorReportID, destination, err)
	}
	return destination, nil
}

func (s Store) packageDirectory(errorReportID string) string {
	return filepath.Join(s.Directory, errorReportID, "package")
}

// savePackage writes the report's manifest, then its archive: every change of
// a package goes through here, so the archive the person sends always holds
// the package as it is.
func (s Store) savePackage(report Report) error {
	content, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("could not render the manifest of error report %s: %w", report.ErrorReportID, err)
	}
	if err := writeFileAtomically(filepath.Join(s.packageDirectory(report.ErrorReportID), manifestFile), append(content, '\n')); err != nil {
		return err
	}
	archive := s.ArchivePath(report.ErrorReportID)
	temporary := archive + ".tmp"
	if err := os.Remove(temporary); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("could not write %s: %w", archive, err)
	}
	if err := zipDirectory(s.packageDirectory(report.ErrorReportID), temporary); err != nil {
		return fmt.Errorf("could not write %s: %w", archive, err)
	}
	if err := os.Rename(temporary, archive); err != nil {
		return fmt.Errorf("could not write %s: %w", archive, errors.Join(err, os.Remove(temporary)))
	}
	return nil
}

// ArchivePath is the report's package as one zip file, the file a person
// sends to support: in the store's own directory, beside the reports, so the
// path a message names is short; rewritten with the package.
func (s Store) ArchivePath(errorReportID string) string {
	return filepath.Join(s.Directory, "error-report-"+errorReportID+".zip")
}

// recentSameFailure finds the report of the same failure (same operation,
// exception and source location) whose last occurrence is within the
// coalescing window.
func (s Store) recentSameFailure(failure Failure, now time.Time) (Report, bool, error) {
	kept, err := s.List()
	if err != nil {
		return Report{}, false, err
	}
	for _, one := range kept {
		report := one.Report
		if now.Sub(report.LastOccurredAt) > coalescingWindow {
			break
		}
		if report.Operation == failure.Operation && report.ExceptionClassName == failure.ExceptionClassName &&
			report.SourceFile == failure.SourceFile && report.SourceLine == failure.SourceLine {
			return report, true, nil
		}
	}
	return Report{}, false, nil
}

func writeFileAtomically(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("could not create %s: %w", filepath.Dir(path), err)
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, content, 0o600); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := os.Rename(temporary, path); err != nil {
		removeErr := os.Remove(temporary)
		return fmt.Errorf("could not write %s: %w", path, errors.Join(err, removeErr))
	}
	return nil
}

// zipDirectory writes every regular file under directory into one zip at
// destination, sorted, with names relative to directory.
func zipDirectory(directory, destination string) (err error) {
	var paths []string
	if walkErr := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() && !strings.HasSuffix(path, ".tmp") {
			paths = append(paths, path)
		}
		return nil
	}); walkErr != nil {
		return walkErr
	}
	slices.Sort(paths)
	// Never replaces a file: an export into a busy directory must not destroy
	// whatever already has that name.
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the destination the person named for the export
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already exists and is not replaced; name another file or directory", destination)
	}
	if err != nil {
		return err
	}
	archive := zip.NewWriter(file)
	defer func() {
		err = errors.Join(err, archive.Close(), file.Close())
	}()
	for _, path := range paths {
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		entry, err := archive.Create(filepath.ToSlash(relative))
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path) //nolint:gosec // a file of the package walked above
		if err != nil {
			return err
		}
		if _, err := entry.Write(content); err != nil {
			return err
		}
	}
	return nil
}
