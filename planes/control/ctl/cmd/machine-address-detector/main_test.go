package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
)

// testDetector writes into a scratch directory and detects what *answer holds.
func testDetector(t *testing.T, answer *controlplane.DetectedMachineAddresses, log *bytes.Buffer) *detector {
	t.Helper()
	return &detector{
		outputFile: filepath.Join(t.TempDir(), "machine-addresses.json"),
		detect:     func() (controlplane.DetectedMachineAddresses, error) { return *answer, nil },
		logger:     slog.New(slog.NewTextHandler(log, nil)),
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestTheFileHoldsTheLANAddressAndEveryMachineAddressInTheDocumentedShape(t *testing.T) {
	answer := controlplane.DetectedMachineAddresses{
		LANAddress: "192.168.0.245", MachineAddresses: []string{"192.168.0.245", "172.17.0.1", "cp-1"},
	}
	var log bytes.Buffer
	d := testDetector(t, &answer, &log)

	if !d.cycle() {
		t.Fatalf("the first detection wrote nothing: %s", log.String())
	}

	want := `{"lan_address":"192.168.0.245","machine_addresses":["192.168.0.245","172.17.0.1","cp-1"]}` + "\n"
	if got := readFile(t, d.outputFile); got != want {
		t.Fatalf("the file holds\n%s\nwant\n%s", got, want)
	}
	info, err := os.Stat(d.outputFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("the file's mode is %o, want 0644", info.Mode().Perm())
	}
	if err := checkHealth(d.outputFile); err != nil {
		t.Fatalf("the health check refuses the file it wrote: %v", err)
	}
}

func TestAMachineWithoutALANAddressWritesNullNeverAnInventedValue(t *testing.T) {
	answer := controlplane.DetectedMachineAddresses{MachineAddresses: []string{"172.17.0.1", "cp-1"}}
	d := testDetector(t, &answer, &bytes.Buffer{})

	d.cycle()

	if got := readFile(t, d.outputFile); got != `{"lan_address":null,"machine_addresses":["172.17.0.1","cp-1"]}`+"\n" {
		t.Fatalf("the file holds %s", got)
	}
}

// TestTheFileNamesThePlainHTTPPortOnlyWhileItIsOpen: a release that does not know
// the field refuses a file that has it, so it is absent while plain HTTP is off.
func TestTheFileNamesThePlainHTTPPortOnlyWhileItIsOpen(t *testing.T) {
	answer := controlplane.DetectedMachineAddresses{LANAddress: "10.0.4.10", MachineAddresses: []string{"10.0.4.10"}}
	d := testDetector(t, &answer, &bytes.Buffer{})
	for value, want := range map[string]string{"": "", "8080": `,"api_http_port":8080`} {
		port, err := parseAPIHTTPPort(value)
		if err != nil {
			t.Fatal(err)
		}
		d.apiHTTPPort = port
		d.cycle()
		if got := readFile(t, d.outputFile); got != `{"lan_address":"10.0.4.10","machine_addresses":["10.0.4.10"]`+want+"}\n" {
			t.Errorf("API_HTTP_PORT=%q: the file holds %s", value, got)
		}
		if err := checkHealth(d.outputFile); err != nil {
			t.Error(err)
		}
	}
	for _, value := range []string{"http", "0", "65536"} {
		if _, err := parseAPIHTTPPort(value); err == nil || !strings.Contains(err.Error(), "API_HTTP_PORT="+value) {
			t.Errorf("API_HTTP_PORT=%s: %v", value, err)
		}
	}
}

func TestTheFileIsWrittenOnlyWhenItsContentChanges(t *testing.T) {
	answer := controlplane.DetectedMachineAddresses{LANAddress: "10.0.4.10", MachineAddresses: []string{"10.0.4.10", "cp-1"}}
	d := testDetector(t, &answer, &bytes.Buffer{})
	if !d.cycle() {
		t.Fatal("the first detection wrote nothing")
	}
	before, err := os.Stat(d.outputFile)
	if err != nil {
		t.Fatal(err)
	}

	if d.cycle() {
		t.Fatal("the same addresses were written again")
	}
	after, err := os.Stat(d.outputFile)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("the file was replaced although its content did not change")
	}

	answer = controlplane.DetectedMachineAddresses{LANAddress: "10.0.4.11", MachineAddresses: []string{"10.0.4.11", "cp-1"}}
	if !d.cycle() {
		t.Fatal("changed addresses were not written")
	}
	if got := readFile(t, d.outputFile); !strings.Contains(got, `"lan_address":"10.0.4.11"`) {
		t.Fatalf("the file holds %s", got)
	}
}

func TestTheWriteReplacesTheFileByRenameAndLeavesNoTemporaryFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "machine-addresses.json")
	if err := os.WriteFile(path, []byte("the previous content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := writeAtomically(path, []byte("the new content\n")); err != nil {
		t.Fatal(err)
	}

	current, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// A rename puts a new inode at the path; a write in place keeps the old
	// one, and a reader could see it half written.
	if os.SameFile(previous, current) {
		t.Fatal("the file was written in place, not replaced by a rename")
	}
	if readFile(t, path) != "the new content\n" || current.Mode().Perm() != 0o644 {
		t.Fatalf("the file holds %q with mode %o", readFile(t, path), current.Mode().Perm())
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("the directory holds %v, want the file alone", entries)
	}
}

func TestAWriteFailureIsLoggedWithItsReasonAndRetriedAtTheNextDetection(t *testing.T) {
	answer := controlplane.DetectedMachineAddresses{LANAddress: "10.0.4.10", MachineAddresses: []string{"10.0.4.10"}}
	var log bytes.Buffer
	d := testDetector(t, &answer, &log)
	missing := filepath.Join(filepath.Dir(d.outputFile), "not-yet")
	d.outputFile = filepath.Join(missing, "machine-addresses.json")

	if d.cycle() {
		t.Fatal("a write into a missing directory reported success")
	}
	if !strings.Contains(log.String(), "could not write this machine's addresses") || !strings.Contains(log.String(), "not-yet") ||
		!strings.Contains(log.String(), "no such file or directory") {
		t.Fatalf("the log does not carry the complete reason: %s", log.String())
	}

	if err := os.Mkdir(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	if !d.cycle() {
		t.Fatalf("the next detection did not write: %s", log.String())
	}
}

func TestAFailedDetectionKeepsThePreviousFile(t *testing.T) {
	answer := controlplane.DetectedMachineAddresses{LANAddress: "10.0.4.10", MachineAddresses: []string{"10.0.4.10", "cp-1"}}
	var log bytes.Buffer
	d := testDetector(t, &answer, &log)
	d.cycle()
	written := readFile(t, d.outputFile)

	d.detect = func() (controlplane.DetectedMachineAddresses, error) {
		return controlplane.DetectedMachineAddresses{MachineAddresses: []string{"cp-1"}}, errors.New("route ip+net: netlinkrib: permission denied")
	}
	if d.cycle() {
		t.Fatal("a failed detection wrote the file")
	}
	if readFile(t, d.outputFile) != written || !strings.Contains(log.String(), "netlinkrib: permission denied") {
		t.Fatalf("the file changed, or the reason is lost: %s", log.String())
	}
}

func TestTheLoopDetectsAtStartAndEveryIntervalUntilItsContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mutex sync.Mutex
		answer := controlplane.DetectedMachineAddresses{LANAddress: "10.0.4.10", MachineAddresses: []string{"10.0.4.10"}}
		calls := 0
		d := testDetector(t, &answer, &bytes.Buffer{})
		d.detect = func() (controlplane.DetectedMachineAddresses, error) {
			mutex.Lock()
			defer mutex.Unlock()
			calls++
			return answer, nil
		}
		detections := func() int {
			mutex.Lock()
			defer mutex.Unlock()
			return calls
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.loop(ctx, 30*time.Second)
		}()
		t.Cleanup(func() { cancel(); <-done })

		synctest.Wait()
		if detections() != 1 || !strings.Contains(readFile(t, d.outputFile), "10.0.4.10") {
			t.Fatalf("at start: %d detections", detections())
		}
		mutex.Lock()
		answer = controlplane.DetectedMachineAddresses{LANAddress: "10.0.4.11", MachineAddresses: []string{"10.0.4.11"}}
		mutex.Unlock()
		time.Sleep(30 * time.Second) // virtual time inside the bubble: one interval, exactly
		synctest.Wait()
		if detections() != 2 || !strings.Contains(readFile(t, d.outputFile), "10.0.4.11") {
			t.Fatalf("after one interval: %d detections, file %s", detections(), readFile(t, d.outputFile))
		}
		cancel()
		<-done
	})
}

func TestTheHealthCheckNamesWhyItFails(t *testing.T) {
	directory := t.TempDir()
	missing := filepath.Join(directory, "machine-addresses.json")
	var stderr bytes.Buffer
	if code := run([]string{"-health", "-output-file", missing}, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "not written yet") || !strings.Contains(stderr.String(), missing) {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	broken := filepath.Join(directory, "broken.json")
	if err := os.WriteFile(broken, []byte(`{"lan_address": "10.0.4.10"`), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := run([]string{"-health", "-output-file", broken}, &stderr); code != 1 || !strings.Contains(stderr.String(), "as JSON") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	good := filepath.Join(directory, "good.json")
	if err := os.WriteFile(good, []byte(`{"lan_address":null,"machine_addresses":["cp-1"]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"-health", "-output-file", good}, io.Discard); code != 0 {
		t.Fatalf("a good file is unhealthy: exit %d", code)
	}
}

// The file is in a volume that stays through an update, so the health check
// can read a file another release wrote: a field this version does not know
// is ignored, and the file is healthy.
func TestTheHealthCheckIgnoresAFieldOfAnotherRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "machine-addresses.json")
	content := `{"lan_address":null,"machine_addresses":["cp-1"],"___probe___field_of_a_later_release":true}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := run([]string{"-health", "-output-file", path}, &stderr); code != 0 {
		t.Fatalf("a file with an unknown field is unhealthy: exit %d: %s", code, stderr.String())
	}
}
