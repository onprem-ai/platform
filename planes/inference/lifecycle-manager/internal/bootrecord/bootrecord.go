// Package bootrecord is the evidence a dying startup leaves behind: the
// node's process writes a plain append log to its data directory from its
// first instruction -- process start, configuration loaded, store opened,
// one line per migration step with its result -- before the reporting
// machinery, the management stream, or anything else exists. The file is
// the instrument for the failures no in-process reporting can carry (a
// startup that dies mid-boot), and the surviving version reads it after a
// rollback to report why the rolled-back release failed: a record whose
// lines carry an error names it, a record whose startup completed but the
// release never became healthy says exactly that, and an absent record is
// the finding that the release never reached its first line.
package bootrecord

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The record's names in the node's data directory. Every process start
// moves the current record aside as the previous attempt's record and
// begins a fresh one: the surviving version's own boot therefore preserves
// the failed release's evidence instead of erasing it, and the pending-
// switch watch reads the previous record -- the process that started
// before this one, which in a rollback is exactly the release that failed.
const (
	FileName         = "boot-record.log"
	PreviousFileName = "boot-record.previous.log"
)

// Recorder appends one boot attempt's steps to the record. Every method is
// deliberately infallible to its caller: a record that cannot be written
// never blocks a startup -- the step's own error handling stays where it
// was, and the record is evidence, never machinery.
type Recorder struct {
	path string
}

// Begin moves the current record aside as the previous attempt's and
// writes this attempt's process-start line, stamped with the process's
// declared version -- the stamp is how the surviving reader tells the
// failed release's record from a record the failed release never wrote. A
// recorder with an unwritable path still answers every call; it simply
// records nothing.
func Begin(dataDirectory, processVersion string) *Recorder {
	current := filepath.Join(dataDirectory, FileName)
	_ = os.Rename(current, filepath.Join(dataDirectory, PreviousFileName))
	_ = os.WriteFile(current, []byte(line("process-start/"+processVersion, "")), 0o600)
	return &Recorder{path: current}
}

// StepOK records one startup step that succeeded.
func (r *Recorder) StepOK(step string) {
	if r == nil {
		return
	}
	r.append(line(step, ""))
}

// StepError records one startup step that failed, with its complete reason.
func (r *Recorder) StepError(step string, err error) {
	if r == nil {
		return
	}
	reason := ""
	if err != nil {
		reason = err.Error()
	}
	r.append(line(step, reason))
}

// append adds one line; the record accumulates its steps, it never
// truncates past Begin's attempt boundary.
func (r *Recorder) append(entry string) {
	file, err := os.OpenFile(r.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = file.Close() }()
	_, _ = file.WriteString(entry)
}

// Verdict is one boot record's verdict, as the surviving reader states it.
type Verdict string

const (
	// VerdictNeverStarted is no record existing -- the release never
	// reached its first line (an exec or linker-level failure).
	VerdictNeverStarted Verdict = "never-started"
	// VerdictStartupFailed is a record carrying at least one failed step,
	// the last one's reason the verdict's detail.
	VerdictStartupFailed Verdict = "startup-failed"
	// VerdictStartedNeverHealthy is a startup that completed every recorded
	// step while the release still never became healthy.
	VerdictStartedNeverHealthy Verdict = "started-never-healthy"
)

// Finding is the surviving reader's read of one boot record.
type Finding struct {
	Verdict Verdict
	// ProcessVersion is the version the record's first line stamped -- the
	// release that wrote it.
	ProcessVersion string
	// Detail is the last failed step's reason on VerdictStartupFailed, the
	// last completed step's name otherwise, and empty when no record
	// exists.
	Detail string
}

// ReadPrevious reports the attempt that started before this process -- in
// a rollback, the release that failed, its record preserved by the
// survivor's own Begin. Absent is never-started, and the caller matches
// ProcessVersion against the release it expected. A record that cannot be
// read is reported as never-started -- the honest reading of an unreadable
// or absent file, never an error the caller must handle.
func ReadPrevious(dataDirectory string) Finding {
	return readFile(filepath.Join(dataDirectory, PreviousFileName)) //nolint:gosec // the path is the node's own data directory, this package's record
}

func readFile(path string) Finding {
	raw, err := os.ReadFile(path) //nolint:gosec // the path is the node's own data directory, this package's record
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return Finding{Verdict: VerdictNeverStarted}
	}
	finding := Finding{Verdict: VerdictStartedNeverHealthy}
	failed := false
	for _, entry := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.SplitN(entry, " ", 3)
		if len(fields) < 3 {
			// A torn line (power loss mid-write) or a stray fragment
			// carries no step result; skipping it is the honest read.
			// Indexing past a two-field line once panicked this reader on
			// the rollback path, taking the process down with it.
			continue
		}
		step, result := fields[1], fields[2]
		if version, ok := strings.CutPrefix(step, "process-start/"); ok {
			finding.ProcessVersion = version
			continue
		}
		failedStep := strings.TrimPrefix(result, "error ")
		if result == "ok" {
			// A passing step only names the startup's progress while no
			// failure has been seen; after a failure, the failing step's
			// reason stays the finding's detail.
			if !failed {
				finding.Detail = step
			}
			continue
		}
		failed = true
		finding.Verdict = VerdictStartupFailed
		finding.Detail = failedStep
	}
	return finding
}

func line(step, reason string) string {
	stamp := time.Now().UTC().Format(time.RFC3339)
	if reason == "" {
		return fmt.Sprintf("%s %s ok\n", stamp, step)
	}
	// A step's reason is one line, whatever it contains: a reason with an
	// embedded newline would otherwise become the next entry, and a
	// two-field continuation line once panicked the reader. The newline
	// is escaped, never dropped: the reason's text survives whole, spelled
	// as the two characters it printed as.
	reason = strings.ReplaceAll(reason, "\n", "\\n")
	reason = strings.ReplaceAll(reason, "\r", "\\r")
	return fmt.Sprintf("%s %s error %s\n", stamp, step, reason)
}
