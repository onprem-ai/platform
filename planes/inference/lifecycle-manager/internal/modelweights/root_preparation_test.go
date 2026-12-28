package modelweights

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	directorypreparation "github.com/onprem-ai/platform/planes/inference/directory-preparation"
)

// fakeMachine plays directory-preparation: on the waiting side's first sleep it
// reads the request and writes the answer the test chose. The answer lands at
// the moment the waiter first waits, so no test waits on time.
type fakeMachine struct {
	t       *testing.T
	request directorypreparation.CachedFileSetDirectoryRequest
	answer  func(request directorypreparation.CachedFileSetDirectoryRequest) directorypreparation.CachedFileSetDirectoryResult
	sleeps  int
	clock   time.Time
}

func newRequestedPreparation(t *testing.T, machine *fakeMachine) RequestedRootPreparation {
	t.Helper()
	root := t.TempDir()
	program := filepath.Join(root, "libexec", "directory-preparation")
	watcher := filepath.Join(root, "systemd", "onprem-ai-directory-preparation.path")
	enabled := filepath.Join(root, "systemd", "multi-user.target.wants", "onprem-ai-directory-preparation.path")
	for _, path := range []string{program, watcher, enabled} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("___probe___"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	machine.t = t
	machine.clock = time.Unix(1_800_000_000, 0)
	preparation := RequestedRootPreparation{
		RequestFile:        filepath.Join(root, "data", "directory-preparation-request", "request.json"),
		ResultFile:         filepath.Join(root, "run", "directory-preparation-result.json"),
		PathUnitFile:       watcher,
		EnabledWatcherLink: enabled,
		Program:            program,
		ServiceName:        "onprem-ai-directory-preparation",
		NewRequestID:       func() string { return "___probe___-request" },
		Now:                func() time.Time { return machine.clock },
	}
	if err := os.MkdirAll(filepath.Dir(preparation.ResultFile), 0o755); err != nil {
		t.Fatal(err)
	}
	preparation.Sleep = func(_ context.Context, d time.Duration) error {
		machine.sleeps++
		machine.clock = machine.clock.Add(d)
		if machine.sleeps == 1 && machine.answer != nil {
			body, err := os.ReadFile(preparation.RequestFile)
			if err != nil {
				t.Fatalf("the machine found no request: %v", err)
			}
			if err := json.Unmarshal(body, &machine.request); err != nil {
				t.Fatalf("the request is not readable: %v", err)
			}
			answer, err := json.Marshal(machine.answer(machine.request))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(preparation.ResultFile, answer, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	return preparation
}

func answering(outcome, message string) func(directorypreparation.CachedFileSetDirectoryRequest) directorypreparation.CachedFileSetDirectoryResult {
	return func(request directorypreparation.CachedFileSetDirectoryRequest) directorypreparation.CachedFileSetDirectoryResult {
		return directorypreparation.CachedFileSetDirectoryResult{
			RequestID: request.RequestID, CachedFileSetDirectory: request.CachedFileSetDirectory,
			Outcome: outcome, Message: message,
		}
	}
}

func TestTheRequestNamesThePathAndNothingElse(t *testing.T) {
	machine := &fakeMachine{answer: answering(directorypreparation.OutcomePrepared, "Created /data/models for onprem-ai (0755).")}
	preparation := newRequestedPreparation(t, machine)
	if err := preparation.Prepare(context.Background(), "/data/models"); err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	want := directorypreparation.CachedFileSetDirectoryRequest{RequestID: "___probe___-request", CachedFileSetDirectory: "/data/models"}
	if machine.request != want {
		t.Fatalf("request = %+v, want %+v", machine.request, want)
	}
	body, err := os.ReadFile(preparation.RequestFile)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	for name := range fields {
		if name != "request_id" && name != "cached_file_set_directory" {
			t.Fatalf("the request carries %q; it names a path and nothing else", name)
		}
	}
}

func TestARefusalCarriesRootsMessageOnceAndIsExpected(t *testing.T) {
	message := "Could not prepare /home/alice/models as the model weights directory.\nCause: /home/alice/models belongs to the account alice (user id 1001)\nFix:\n  1. Empty the directory on the inference node, or choose a path that does not exist yet."
	machine := &fakeMachine{answer: answering(directorypreparation.OutcomeRefused, message)}
	err := newRequestedPreparation(t, machine).Prepare(context.Background(), "/home/alice/models")
	var refusal *ChangeDirectoryError
	if !errors.As(err, &refusal) || refusal.Code != ChangeDirectoryNotWritable || !refusal.Expected() {
		t.Fatalf("got %v, want an expected not-writable refusal", err)
	}
	if refusal.Message != message || strings.Count(refusal.Message, "Fix:") != 1 {
		t.Fatalf("the message is not root's, once:\n%s", refusal.Message)
	}
}

func TestAFailureIsADefectWithRootsReason(t *testing.T) {
	machine := &fakeMachine{answer: answering(directorypreparation.OutcomeFailed,
		"Could not prepare /data/models as the model weights directory.\nCause: could not record the SELinux label rule for /data/models: policy store locked\nFix:\n  1. This is a defect, not a setting. Send the error report to support.")}
	err := newRequestedPreparation(t, machine).Prepare(context.Background(), "/data/models")
	var refusal *ChangeDirectoryError
	if !errors.As(err, &refusal) || refusal.Expected() || !strings.Contains(refusal.Message, "policy store locked") {
		t.Fatalf("got %v, want a defect that carries root's reason", err)
	}
}

func TestAnEarlierRunsAnswerIsWaitedPastAndNoAnswerNamesTheJournal(t *testing.T) {
	machine := &fakeMachine{}
	preparation := newRequestedPreparation(t, machine)
	earlier, err := json.Marshal(directorypreparation.CachedFileSetDirectoryResult{RequestID: "___probe___-earlier", Outcome: directorypreparation.OutcomePrepared})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(preparation.ResultFile, earlier, 0o600); err != nil {
		t.Fatal(err)
	}
	err = preparation.Prepare(context.Background(), "/data/models")
	var refusal *ChangeDirectoryError
	if !errors.As(err, &refusal) || !refusal.Expected() ||
		!strings.Contains(refusal.Message, "got no answer within 2 minutes") ||
		!strings.Contains(refusal.Message, "sudo journalctl -u onprem-ai-directory-preparation") {
		t.Fatalf("got %v", err)
	}
	if machine.sleeps < 2 {
		t.Fatalf("the earlier run's answer was taken as this request's after %d waits", machine.sleeps)
	}
}

func TestARequestTheMachineMissedIsWrittenOnceMore(t *testing.T) {
	// systemd does not see a file that changes while it reloads its units.
	machine := &fakeMachine{answer: answering(directorypreparation.OutcomePrepared, "")}
	preparation := newRequestedPreparation(t, machine)
	answerNextRequest := preparation.Sleep
	preparation.Sleep = func(ctx context.Context, d time.Duration) error {
		if machine.clock.Unix() == 1_800_000_000 {
			if err := os.Remove(preparation.RequestFile); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(preparation.RequestFile); err == nil {
			return answerNextRequest(ctx, d)
		}
		machine.clock = machine.clock.Add(d)
		return nil
	}
	if err := preparation.Prepare(context.Background(), "/data/models"); err != nil {
		t.Fatalf("the second request was answered, got %v", err)
	}
	if waited := machine.clock.Unix() - 1_800_000_000; waited > 15 {
		t.Fatalf("the second request came after %d seconds, want about 10", waited)
	}
}

func TestAMachineWithoutTheProgramOrItsWatcherIsNotAvailable(t *testing.T) {
	preparation := newRequestedPreparation(t, &fakeMachine{})
	if missing := preparation.Available(); missing != "" {
		t.Fatalf("Available() = %q on a machine with both", missing)
	}
	// A watcher whose file is there but that was never enabled answers no
	// request: the node of a 5.5 machine whose update wrote the file.
	if err := os.Remove(preparation.EnabledWatcherLink); err != nil {
		t.Fatal(err)
	}
	if missing := preparation.Available(); missing != preparation.EnabledWatcherLink {
		t.Fatalf("Available() = %q, want the watcher that is not enabled named", missing)
	}
	if err := os.Remove(preparation.PathUnitFile); err != nil {
		t.Fatal(err)
	}
	if missing := preparation.Available(); missing != preparation.PathUnitFile {
		t.Fatalf("Available() = %q, want the missing watcher named", missing)
	}
}

// recordingPreparer creates the directory the way root would, and records
// what it was asked.
type recordingPreparer struct {
	directory string
	err       error
}

func (*recordingPreparer) Available() string { return "" }

func (r *recordingPreparer) Prepare(_ context.Context, directory string) error {
	r.directory = directory
	if r.err != nil {
		return r.err
	}
	return os.MkdirAll(directory, 0o755)
}

func TestTheChangeAsksRootFirst(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	preparer := &recordingPreparer{}
	reconciler.SetRootPreparer(preparer, "___probe___-account")
	target := filepath.Join(t.TempDir(), "parent-root-owns", "new")
	result, err := reconciler.ChangeDirectory(context.Background(), store, target)
	if err != nil {
		t.Fatalf("ChangeDirectory() = %v", err)
	}
	if preparer.directory != target {
		t.Fatalf("root was asked for %q, want %q", preparer.directory, target)
	}
	if result.CachedFileSetDirectory != target {
		t.Fatalf("result = %+v", result)
	}
}

func TestARootRefusalChangesNothing(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	reconciler.SetRootPreparer(&recordingPreparer{err: &ChangeDirectoryError{Code: ChangeDirectoryNotWritable, Message: "___probe___ refusal"}}, "onprem-ai")
	_, err := reconciler.ChangeDirectory(context.Background(), store, filepath.Join(t.TempDir(), "new"))
	refusal := requireChangeCode(t, err, ChangeDirectoryNotWritable)
	if refusal.Message != "___probe___ refusal" {
		t.Fatalf("message = %q, want root's", refusal.Message)
	}
	assertUnchanged(t, reconciler, store, root)
}

func TestTheManualMessageNamesTheLabelStepOnlyWithSELinux(t *testing.T) {
	cause := errors.New("mkdir /data/models: permission denied")
	without := manualPreparationMessage("/data/onprem.ai/models", "onprem-ai", cause, false)
	with := manualPreparationMessage("/data/onprem.ai/models", "onprem-ai", cause, true)
	for _, message := range []string{without, with} {
		for _, want := range []string{
			"Cause: the inference node's account onprem-ai cannot create or write /data/onprem.ai/models (mkdir /data/models: permission denied)",
			"1. On the inference node, run: sudo mkdir -p '/data/onprem.ai/models'",
			"2. On the inference node, run: sudo chown onprem-ai:onprem-ai '/data/onprem.ai/models'",
		} {
			if !strings.Contains(message, want) {
				t.Fatalf("the message lacks %q:\n%s", want, message)
			}
		}
		if strings.Count(message, "Change the directory again") != 1 {
			t.Fatalf("the next step is not named exactly once:\n%s", message)
		}
	}
	if strings.Contains(without, "semanage") {
		t.Fatalf("a machine without SELinux is told to label:\n%s", without)
	}
	if !strings.Contains(with, `sudo semanage fcontext -a -t container_file_t '/data/onprem\.ai/models(/.*)?'`) ||
		!strings.Contains(with, "4. On the inference node, run: sudo restorecon '/data/onprem.ai/models'") {
		t.Fatalf("a machine with SELinux is not told the label steps:\n%s", with)
	}
}

func TestTheManualCommandsQuoteThePathAndInventNoAccount(t *testing.T) {
	message := manualPreparationMessage("/mnt/my models/it's", "", errors.New("permission denied"), false)
	if !strings.Contains(message, `sudo mkdir -p '/mnt/my models/it'\''s'`) {
		t.Fatalf("the path is not one quoted argument:\n%s", message)
	}
	if strings.Contains(message, "chown onprem-ai") || !strings.Contains(message, "the account the inference node service runs as") {
		t.Fatalf("an account no one named reached the commands:\n%s", message)
	}
	if strings.Count(message, "Change the directory again") != 1 {
		t.Fatalf("the next step is not named once:\n%s", message)
	}
}

func TestRootIsAskedWithoutTheReconcilersLock(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	locked := make(chan bool, 1)
	reconciler.SetRootPreparer(&lockProbe{reconciler: reconciler, locked: locked}, "onprem-ai")
	if _, err := reconciler.ChangeDirectory(context.Background(), store, filepath.Join(t.TempDir(), "new")); err != nil {
		t.Fatalf("ChangeDirectory() = %v", err)
	}
	if <-locked {
		t.Fatal("root was asked while the reconciler's lock was held")
	}
}

// lockProbe answers whether the reconciler's lock was free while root was asked.
type lockProbe struct {
	reconciler *Reconciler
	locked     chan bool
}

func (*lockProbe) Available() string { return "" }

func (p *lockProbe) Prepare(_ context.Context, directory string) error {
	free := p.reconciler.mu.TryLock()
	if free {
		p.reconciler.mu.Unlock()
	}
	p.locked <- !free
	return os.MkdirAll(directory, 0o755)
}
