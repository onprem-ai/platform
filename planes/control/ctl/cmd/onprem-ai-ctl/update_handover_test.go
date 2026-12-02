package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestMain marks every command this package's tests run as the handed-over
// update program: an update carries itself out, and no test replaces its own
// process. TestTheUpdateIsHandedOverToTheTargetReleasesProgram clears it.
func TestMain(m *testing.M) {
	if err := os.Setenv(updateHandedOverVariable, "1"); err != nil {
		panic(err)
	}
	// No test ever replaces its own process.
	execProgram = func(path string, _, _ []string) error {
		panic("a test started " + path + " in place of itself")
	}
	os.Exit(m.Run())
}

func TestTheUpdateIsHandedOverToTheTargetReleasesProgram(t *testing.T) {
	t.Setenv(updateHandedOverVariable, "")
	server := distributionServingReleases(t, "4.5.1", "4.5.0", "4.5.1")
	environment, docker, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	docker.Reset()
	var started struct {
		path        string
		arguments   []string
		environment []string
	}
	handedOver := errors.New("___probe___ handed over")
	previous := execProgram
	execProgram = func(path string, arguments, environment []string) error {
		started.path, started.arguments, started.environment = path, arguments, environment
		return handedOver
	}
	t.Cleanup(func() { execProgram = previous })

	code := run([]string{"update"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code == 0 || !strings.Contains(stderr.String(), "could not start the program of 4.5.1") {
		t.Fatalf("exit %d, want the failed start of the handed-over program: %s", code, stderr.String())
	}
	if len(docker.Calls) != 0 {
		t.Errorf("the program that handed the update over ran %v itself", docker.Calls)
	}
	want := filepath.Join(root, "/var/lib/onprem-ai/control-plane/state/updates/onprem-ai-ctl-4.5.1")
	if started.path != want {
		t.Errorf("started %q, want the target release's program %q", started.path, want)
	}
	if len(started.arguments) < 2 || started.arguments[1] != "update" || slices.Contains(started.arguments, "--release") {
		t.Errorf("arguments %v are not a plain update: the handed-over program asks the release server itself", started.arguments)
	}
	if !slices.Contains(started.environment, updateHandedOverVariable+"=1") {
		t.Error("the handed-over program would hand the update over again")
	}
	if info, err := os.Stat(want); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the program file: %v %v", info, err)
	}
}

func TestTheUpdateJobProgramRefusesToRunOutsideItsContainer(t *testing.T) {
	previous := insideUpdateJobContainer
	insideUpdateJobContainer = func() bool { return false }
	t.Cleanup(func() { insideUpdateJobContainer = previous })
	server := distributionServing(t, "4.5.1")
	environment, docker, _ := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer

	code := run([]string{"update-job"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 2 || len(docker.Calls) != 0 {
		t.Fatalf("exit %d, docker ran %v; want the refusal 2 and nothing run", code, docker.Calls)
	}
	if !strings.Contains(stderr.String(), "runs only there") || !strings.Contains(stderr.String(), "onprem-ai-ctl update") {
		t.Fatalf("the refusal does not name the way to update: %s", stderr.String())
	}
}

func TestUpdateDryRunNamesTheNextStepAndChangesNothing(t *testing.T) {
	server := distributionServingReleases(t, "4.5.1", "4.5.0", "4.5.1")
	environment, docker, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	docker.Reset()
	record := filepath.Join(root, "/var/lib/onprem-ai/control-plane/state/installed-release/release.json")
	before, err := os.ReadFile(record)
	if err != nil || len(before) == 0 {
		t.Fatalf("the installed release record %s: %v", record, err)
	}

	stdout.Reset()
	if code := run([]string{"update", "--dry-run", "--json"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != `{"installed_release":"4.5.0","newest_release":"4.5.1","next_release":"4.5.1","reason":null}` {
		t.Fatalf("the dry run printed %s", got)
	}
	stdout.Reset()
	if code := run([]string{"update", "--dry-run"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "the next update is 4.5.1") {
		t.Fatalf("exit %d, the sentence: %s", code, stdout.String())
	}
	after, _ := os.ReadFile(record)
	if len(docker.Calls) != 0 || string(before) != string(after) {
		t.Fatalf("the dry run changed something: docker %v, the release record %q", docker.Calls, after)
	}
	if code := run([]string{"update", "--json"}, environment, strings.NewReader(""), &stdout, &stderr); code != 2 || len(docker.Calls) != 0 {
		t.Fatalf("--json without --dry-run: exit %d, docker %v; want the refusal and nothing run", code, docker.Calls)
	}
}
