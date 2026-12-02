package rootprograms

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
)

func TestRunAnswersARequestItRefusesWhereTheUpdateIsWaiting(t *testing.T) {
	trial := newTestRoot(t)
	trial.writeRequest(fmt.Sprintf(`{"request_id":%q,"release":"3.2.0","component":"inference-node"}`, probeRequestID))

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want a refusal answered rather than a run with no answer", err)
	}

	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeRefused {
		t.Fatalf("outcome = %q, want %q", written.Outcome, outcomeRefused)
	}
	if written.RequestID != probeRequestID {
		t.Fatalf("the answer does not name the request it answers: %q", written.RequestID)
	}
	if written.Release.Exact() != "3.2.0" {
		t.Fatalf("the answer lost the release the request named: %q", written.Release.Exact())
	}
	for _, want := range []string{"component", "request_id"} {
		if !strings.Contains(written.Message, want) {
			t.Fatalf("the reason an operator reads (%q) does not say which field made the request unusable (%q)", written.Message, want)
		}
	}
	if !written.CompletedAt.Equal(testClock()) {
		t.Fatalf("completed_at = %s, want the moment the answer was written", written.CompletedAt)
	}
	if mode := trial.resultFileMode(); mode != 0o640 {
		t.Fatalf("the answer's mode = %o, want 0640", mode)
	}
	// The run's own log carries the same answer, so a person reading the journal
	// does not have to open the file to know what was decided.
	if len(trial.said) != 1 || !strings.Contains(trial.said[0], "refused") || !strings.Contains(trial.said[0], "3.2.0") {
		t.Fatalf("the run said %v, want the refusal and the release it was about", trial.said)
	}
}

func TestRunRefusesAnUnreadableRequestWithoutAnsweringEmptyStrings(t *testing.T) {
	// The rule against invented values reaches the answer file: a request refused
	// before it could name itself is answered with only what the run truly knows.
	// An empty "request_id" or "release" would be a placeholder drawn where the
	// real state is that the request named none, and the inference node could not
	// tell that answer apart from one about a real request whose name was empty.
	trial := newTestRoot(t)
	trial.writeRequest("")

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want the unreadable request answered with a refusal", err)
	}
	_, body := trial.readWrittenResult()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		t.Fatalf("the answer is not a JSON object: %v\n%s", err, body)
	}
	for _, absent := range []string{"request_id", "release"} {
		if _, found := fields[absent]; found {
			t.Fatalf("the answer carries %q where nothing was ever read;\n%s", absent, body)
		}
	}
	for _, present := range []string{"outcome", "message", "completed_at"} {
		if _, found := fields[present]; !found {
			t.Fatalf("the answer has no %q; it has %v\n%s", present, keysOf(fields), body)
		}
	}
	if got := string(fields["outcome"]); got != `"refused"` {
		t.Fatalf("outcome is %s, want %q: a refusal is still an answer\n%s", got, "refused", body)
	}
}

func TestRunStopsWithoutAnsweringWhenNothingAsked(t *testing.T) {
	trial := newTestRoot(t)

	err := Run(t.Context(), trial.deps)
	if err == nil {
		t.Fatal("Run() answered a request nobody wrote")
	}
	if !strings.Contains(err.Error(), trial.layout.RootProgramsRequestFile) {
		t.Fatalf("err = %v, want it to name the path where the request belongs", err)
	}
	if _, statErr := os.Stat(trial.path(trial.layout.RootProgramsResultFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("an answer was written to an update that never asked for one (%v)", statErr)
	}
}

func TestRunAnswersARequestItCouldNotCarryOutWithTheCompleteReason(t *testing.T) {
	// A machine whose configuration file is not there at all cannot say where its
	// releases come from, so this install stops at the first step. What the inference
	// node is owed is the whole reason, in the file it is waiting on: an answer of
	// installed would be a fact about bytes that never moved, and no answer at all
	// would be read as a run that died rather than one that knew.
	trial := newTestRoot(t)
	trial.writeRequest(fmt.Sprintf(`{"request_id":%q,"release":"3.2.0"}`, probeRequestID))
	modeBefore := trial.requestFileMode()

	if err := Run(t.Context(), trial.deps); err != nil {
		t.Fatalf("Run() error = %v, want a failed install answered rather than a run with no answer", err)
	}
	written, _ := trial.readWrittenResult()
	if written.Outcome != outcomeFailed {
		t.Fatalf("outcome = %q, want %q: this install installed nothing, whatever else the answer says",
			written.Outcome, outcomeFailed)
	}
	// The release the request named is answered in its own field, which is where the
	// inference node reads it; the message is the reason, and has no room of its own
	// for it.
	if written.Release.Exact() != "3.2.0" {
		t.Fatalf("the answer lost the release the request named: %q", written.Release.Exact())
	}
	for _, want := range []string{trial.layout.EnvFile, "DISTRIBUTION_BASE_URL"} {
		if !strings.Contains(written.Message, want) {
			t.Fatalf("the reason (%q) lost %q, which is what the operator needs to fix on this machine",
				written.Message, want)
		}
	}
	if trial.recordIsThere() {
		t.Fatalf("the run recorded a release it did not install:\n%s", trial.recordBody())
	}
	if _, err := os.Lstat(trial.path(trial.layout.LibexecDirectory)); !os.IsNotExist(err) {
		t.Fatalf("root's program directory appeared for an install that never fetched anything (%v)", err)
	}
	if modeAfter := trial.requestFileMode(); modeAfter != modeBefore {
		t.Fatalf("the request file's mode changed from %o to %o; a request is read, never rewritten by root", modeBefore, modeAfter)
	}
}

func TestRunHasNoRequestToAnswerWhereNoProgramRunsAsRoot(t *testing.T) {
	macOS, err := installer.LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{macOS.RootProgramsRequestFile, macOS.RootProgramsResultFile, macOS.RootProgramsRecordFile,
		macOS.RootProgramsPathUnitFile, macOS.RootProgramsUnitFile, macOS.RootProgramsPreviousUnitFile} {
		if path != "" {
			t.Fatalf("the macOS layout names %q; a system with no program that runs as root has no root program path or unit either", path)
		}
	}
	err = Run(t.Context(), Dependencies{Layout: macOS, GroupID: func(name string) (int, error) { return 0, nil }, Chown: func(string, int, int) error { return nil }})
	if err == nil {
		t.Fatal("Run() claimed to have updated root-run programs on a system that runs none")
	}
	if !strings.Contains(err.Error(), macOS.OS) {
		t.Fatalf("err = %v, want it to name the operating system it has nothing to do on", err)
	}
}
