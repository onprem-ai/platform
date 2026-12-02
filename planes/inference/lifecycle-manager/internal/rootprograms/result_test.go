package rootprograms

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWriteResultStagesTheAnswerBesideItAndHandsItToTheServiceGroup(t *testing.T) {
	trial := newTestRoot(t)
	answer := result{
		RequestID:   probeRequestID,
		Release:     mustRelease(t, "3.2.0"),
		Outcome:     outcomeRefused,
		Message:     "the request names a field no request has",
		CompletedAt: testClock(),
	}
	if err := writeResult(trial.deps, answer); err != nil {
		t.Fatalf("writeResult() error = %v", err)
	}

	written, body := trial.readWrittenResult()
	for _, field := range []string{`"request_id"`, `"release"`, `"outcome"`, `"message"`, `"completed_at"`} {
		if !strings.Contains(body, field) {
			t.Fatalf("the answer file does not carry the name the inference node reads it by (%s):\n%s", field, body)
		}
	}
	if written.RequestID != probeRequestID || written.Outcome != outcomeRefused || written.Message != answer.Message {
		t.Fatalf("the answer came back different: %+v", written)
	}
	if written.Release.Exact() != "3.2.0" {
		t.Fatalf("release = %q, want 3.2.0", written.Release.Exact())
	}
	if !written.CompletedAt.Equal(testClock()) {
		t.Fatalf("completed_at = %s, want the moment the answer was written (%s)", written.CompletedAt, testClock())
	}

	if mode := trial.resultFileMode(); mode != 0o640 {
		t.Fatalf("the answer's mode = %o, want 0640 (root's, readable by the service account's group)", mode)
	}
	if len(trial.groupAsk) != 1 || trial.groupAsk[0] != trial.layout.ServiceGroup {
		t.Fatalf("the answer was handed to the groups %v, want the service account's group %q alone",
			trial.groupAsk, trial.layout.ServiceGroup)
	}
	if len(trial.chowns) != 1 {
		t.Fatalf("ownership was asked for %d times, want once", len(trial.chowns))
	}
	handed := trial.chowns[0]
	if handed.uid != 0 || handed.gid != serviceGroupIDUnderTest {
		t.Fatalf("the answer was handed to uid %d gid %d, want root (0) and the service group's id %d",
			handed.uid, handed.gid, serviceGroupIDUnderTest)
	}
	if handed.resultAlreadyThere {
		t.Fatal("the answer was handed its owner after it was already at its final path; " +
			"ownership goes on the staged file, before the rename, so the answer is never briefly wrong at its real name")
	}
	if filepath.Dir(handed.path) != filepath.Dir(trial.path(trial.layout.RootProgramsResultFile)) {
		t.Fatalf("the staged answer %s is not beside its destination; a file moved in from another tree keeps that tree's ownership and label",
			handed.path)
	}

	if entries := trial.runtimeDirectoryEntries(); len(entries) != 1 || entries[0] != filepath.Base(trial.layout.RootProgramsResultFile) {
		t.Fatalf("the runtime directory holds %v, want only the answer (no staging file left behind)", entries)
	}
}

func TestWriteResultReplacesThePreviousAnswerWhole(t *testing.T) {
	trial := newTestRoot(t)
	first := result{RequestID: "___probe___request-1", Outcome: outcomeRefused, Message: "the first answer", CompletedAt: testClock()}
	second := result{RequestID: "___probe___request-2", Outcome: outcomeRefused, Message: "the second answer", CompletedAt: testClock().Add(time.Minute)}
	if err := writeResult(trial.deps, first); err != nil {
		t.Fatalf("the first write: %v", err)
	}
	if err := writeResult(trial.deps, second); err != nil {
		t.Fatalf("the second write: %v", err)
	}
	written, _ := trial.readWrittenResult()
	if written.RequestID != "___probe___request-2" || written.Message != "the second answer" {
		t.Fatalf("the previous answer is still there: %+v", written)
	}
	if entries := trial.runtimeDirectoryEntries(); len(entries) != 1 {
		t.Fatalf("the runtime directory holds %v, want only the answer", entries)
	}
}

func TestWriteResultRefusesAnAnswerThatLostItsOwnClock(t *testing.T) {
	trial := newTestRoot(t)
	err := writeResult(trial.deps, result{RequestID: probeRequestID, Outcome: outcomeRefused, Message: "an answer with no completion time"})
	if err == nil {
		t.Fatal("an answer without a completion time was written")
	}
	if !strings.Contains(err.Error(), "no completion time") {
		t.Fatalf("err = %v, want it to name the missing completion time as the reason", err)
	}
	if entries := trial.runtimeDirectoryEntries(); len(entries) != 0 {
		t.Fatalf("the runtime directory holds %v, want nothing written", entries)
	}
}

func TestWriteResultNamesTheRuntimeDirectoryItDidNotCreate(t *testing.T) {
	trial := newTestRoot(t)
	if err := os.RemoveAll(filepath.Join(trial.root, trial.layout.RuntimeDirectory)); err != nil {
		t.Fatal(err)
	}
	err := writeResult(trial.deps, result{RequestID: probeRequestID, Outcome: outcomeRefused, CompletedAt: testClock()})
	if err == nil {
		t.Fatal("the answer was written where the directory is gone")
	}
	for _, want := range []string{trial.layout.RuntimeDirectory, trial.layout.TmpfilesFile, "systemd-tmpfiles"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to name %q: the directory is the tmpfiles rule's to create, "+
				"so the reason has to point at the rule an operator applies", err, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(trial.root, trial.layout.RuntimeDirectory)); statErr == nil {
		t.Fatal("the writer created the runtime directory itself; its owner and mode belong to the tmpfiles rule, not to a copy of that decision here")
	}
}

func TestWriteResultKeepsTheNamesTheInferenceNodeReads(t *testing.T) {
	// The answer is read by the inference node's own updater, which was written
	// against the design's field names. A tag renamed on a whim is a silent
	// breakdown of one component talking to the other, so the wire names are
	// asserted on the bytes, not only through the decoded struct.
	trial := newTestRoot(t)
	answer := result{
		RequestID:   probeRequestID,
		Release:     mustRelease(t, "3.2.0-rc.4"),
		Outcome:     outcomeRefused,
		Message:     "a reason",
		CompletedAt: time.Date(2026, time.October, 7, 12, 0, 0, 0, time.UTC),
	}
	if err := writeResult(trial.deps, answer); err != nil {
		t.Fatalf("writeResult() error = %v", err)
	}
	_, body := trial.readWrittenResult()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		t.Fatalf("the answer is not a JSON object: %v\n%s", err, body)
	}
	if len(fields) != 5 {
		t.Fatalf("the answer holds the fields %v, want the five the design names", keysOf(fields))
	}
	for _, want := range []string{"request_id", "release", "outcome", "message", "completed_at"} {
		if _, found := fields[want]; !found {
			t.Fatalf("the answer has no %q; it has %v", want, keysOf(fields))
		}
	}
	if got := string(fields["release"]); got != `"3.2.0-rc.4"` {
		t.Fatalf("release is spelled %s, want the exact release the request named", got)
	}
}

// keysOf lists a decoded object's field names, sorted, for a failure message.
func keysOf(fields map[string]json.RawMessage) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
