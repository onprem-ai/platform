package bootrecord

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAMultiLineReasonIsOneRecordNeverAReaderPanic pins the defect this
// change fixes: a step reason containing a newline split into entries the
// reader parsed as its own, and the two-field continuation line panicked
// the reader on the rollback path (a guard checked for fewer than two
// fields, then indexed the third). The reason is now escaped onto one
// line, its text preserved whole, and a torn line is skipped, never
// indexed past.
func TestAMultiLineReasonIsOneRecordNeverAReaderPanic(t *testing.T) {
	dataDir := t.TempDir()
	recorder := Begin(dataDir, "3.2.0")
	recorder.StepOK("configuration-loaded")
	recorder.StepError("store-opened", errors.New("connection refused\nand then some more"))

	// The next start moves this attempt's record aside as the previous one.
	Begin(dataDir, "3.2.0")

	finding := ReadPrevious(dataDir)
	if finding.Verdict != VerdictStartupFailed {
		t.Fatalf("the verdict = %q, want startup-failed", finding.Verdict)
	}
	if !strings.Contains(finding.Detail, `connection refused\nand then some more`) {
		t.Fatalf("the detail = %q, want the reason's whole text in its escaped spelling", finding.Detail)
	}
}

// TestATornTwoFieldLineIsSkippedNotAReaderPanic writes the reader's other
// panic shape directly: power loss mid-write leaves a line with fewer than
// three fields, and the reader must skip it and answer, never die.
func TestATornTwoFieldLineIsSkippedNotAReaderPanic(t *testing.T) {
	dataDir := t.TempDir()
	torn := "2026-09-22T10:00:00Z process-start\nconnection refused\n"
	if err := os.WriteFile(filepath.Join(dataDir, PreviousFileName), []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	finding := ReadPrevious(dataDir)
	if finding.Verdict != VerdictStartedNeverHealthy {
		t.Fatalf("the verdict = %q, want started-never-healthy: no entry carried a step result", finding.Verdict)
	}
}

func TestTheRecordAccumulatesStepsAndTheReaderVerdictsThem(t *testing.T) {
	dataDir := t.TempDir()

	// An absent previous record: the release never reached its first line.
	if finding := ReadPrevious(dataDir); finding.Verdict != VerdictNeverStarted {
		t.Fatalf("an absent record's verdict = %q, want never-started", finding.Verdict)
	}

	// One attempt: start, a passing step, a failing step, a passing step.
	recorder := Begin(dataDir, "3.1.0-rc.4")
	recorder.StepOK("configuration-loaded")
	recorder.StepError("store-open", errors.New("disk I/O error at /var/lib/onprem-ai"))
	recorder.StepOK("management-stream")
	// The survivor reads this attempt as its previous record.
	_ = Begin(dataDir, "3.1.0-rc.4-survivor")
	// The steps accumulated in the attempt's record, which the survivor's
	// Begin preserved as the previous record.
	raw, err := os.ReadFile(filepath.Join(dataDir, PreviousFileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"process-start", "configuration-loaded ok", "store-open error", "management-stream ok"} {
		if !contains(string(raw), want) {
			t.Fatalf("the record = %q, want it to contain %q", string(raw), want)
		}
	}
	// The reader's verdict: the last failing step's reason.
	finding := ReadPrevious(dataDir)
	if finding.Verdict != VerdictStartupFailed || finding.Detail != "disk I/O error at /var/lib/onprem-ai" {
		t.Fatalf("the finding = %+v, want startup-failed with the step's reason", finding)
	}
	if finding.ProcessVersion != "3.1.0-rc.4" {
		t.Fatalf("the stamped version = %q, want 3.1.0-rc.4", finding.ProcessVersion)
	}
}

func TestACompletedStartupThatNeverBecameHealthySaysExactlyThat(t *testing.T) {
	dataDir := t.TempDir()
	recorder := Begin(dataDir, "3.1.0-rc.4")
	recorder.StepOK("configuration-loaded")
	recorder.StepOK("store-open")
	// The survivor reads this completed-but-unhealthy attempt as its
	// previous record.
	_ = Begin(dataDir, "3.1.0-rc.4-survivor")
	finding := ReadPrevious(dataDir)
	if finding.Verdict != VerdictStartedNeverHealthy {
		t.Fatalf("the verdict = %q, want started-never-healthy", finding.Verdict)
	}
	if finding.Detail != "store-open" {
		t.Fatalf("the detail = %q, want the last completed step's name", finding.Detail)
	}
}

func TestBeginPreservesThePreviousAttemptForTheSurvivingReader(t *testing.T) {
	dataDir := t.TempDir()
	// The failed release's attempt: it stamped its version and failed.
	failed := Begin(dataDir, "3.1.0-rc.5")
	failed.StepError("store-open", errors.New("the failed release's reason"))
	// The surviving version boots: its Begin moves the failed release's
	// record aside instead of erasing it, and stamps its own version.
	survivor := Begin(dataDir, "3.1.0-rc.4")
	survivor.StepOK("configuration-loaded")

	previous := ReadPrevious(dataDir)
	if previous.Verdict != VerdictStartupFailed || previous.Detail != "the failed release's reason" {
		t.Fatalf("the previous finding = %+v, want the failed release's", previous)
	}
	if previous.ProcessVersion != "3.1.0-rc.5" {
		t.Fatalf("the previous record's version = %q, want the failed release's", previous.ProcessVersion)
	}
}

func TestAnUnwritablePathRecordsNothingAndReadsAsNeverStarted(t *testing.T) {
	// A data directory that does not exist: Begin and the steps stay
	// silent, and the surviving reader honestly reports never-started --
	// the record never blocks a startup.
	recorder := Begin(filepath.Join(t.TempDir(), "absent", "nested"), "3.1.0")
	recorder.StepOK("configuration-loaded")
	if finding := ReadPrevious(filepath.Join(t.TempDir(), "absent", "nested")); finding.Verdict != VerdictNeverStarted {
		t.Fatalf("the verdict = %q, want never-started", finding.Verdict)
	}
}

func contains(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
