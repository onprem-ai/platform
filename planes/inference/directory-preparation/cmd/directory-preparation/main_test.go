//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestRunRefusesAStartWithoutAPolicy: -policy has no default, so a caller that
// forgot it is told which policies exist and nothing is prepared.
func TestRunRefusesAStartWithoutAPolicy(t *testing.T) {
	root := t.TempDir()
	list := writeList(t, root, filepath.Join(root, "volume")+" 1000:1000 0700\n")
	var stdout, stderr bytes.Buffer
	code := run([]string{"-list", list, "-area", root}, &stdout, &stderr)
	if code != exitUsage {
		t.Fatalf("exit %d, want %d; stderr %q", code, exitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), "-policy is required and has no default: name control-plane (the list a release ships, at every start of the control plane) or inference-node") {
		t.Fatalf("stderr %q does not name the policy to give", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(root, "volume")); !os.IsNotExist(err) {
		t.Fatalf("a run without a policy prepared a directory: %v", err)
	}
}

// TestRunRefusesAPolicyThatDoesNotExist names the policy it was given and the
// one that exists.
func TestRunRefusesAPolicyThatDoesNotExist(t *testing.T) {
	root := t.TempDir()
	list := writeList(t, root, "")
	var stdout, stderr bytes.Buffer
	code := run([]string{"-policy", "inference", "-list", list, "-area", root}, &stdout, &stderr)
	if code != exitUsage {
		t.Fatalf("exit %d, want %d", code, exitUsage)
	}
	if !strings.Contains(stderr.String(), `the policy "inference" does not exist: the policies are control-plane`) {
		t.Fatalf("stderr %q", stderr.String())
	}
}

// TestCheckTellsADifferenceFromAFailureToCheck: 1 is "a directory differs",
// 2 is "could not check", so a caller never reads one as the other.
func TestCheckTellsADifferenceFromAFailureToCheck(t *testing.T) {
	root := t.TempDir()
	list := writeList(t, root, filepath.Join(root, "missing")+" 1000:1000 0700\n")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-policy", "control-plane", "-list", list, "-area", root, "-check"}, &stdout, &stderr); code != exitDiffers {
		t.Fatalf("a missing directory: exit %d, want %d; stderr %q", code, exitDiffers, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	unreadable := filepath.Join(root, "no-such-list")
	if code := run([]string{"-policy", "control-plane", "-list", unreadable, "-area", root, "-check"}, &stdout, &stderr); code != exitNotChecked {
		t.Fatalf("a list that cannot be read: exit %d, want %d", code, exitNotChecked)
	}
	if !strings.Contains(stderr.String(), "could not read the list "+unreadable) {
		t.Fatalf("stderr %q does not name the list", stderr.String())
	}
}

func writeList(t *testing.T, directory, content string) string {
	t.Helper()
	path := filepath.Join(directory, "directory-preparation.list")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// recordingSELinux stands in for the machine's SELinux: enabled, every path
// starts without a type, and each type set is recorded.
type recordingSELinux struct{ types map[string]string }

func (r *recordingSELinux) Enabled() bool                    { return true }
func (r *recordingSELinux) Type(path string) (string, error) { return r.types[path], nil }
func (r *recordingSELinux) SetType(path, labelType string) error {
	r.types[path] = labelType
	return nil
}

func currentAccount(t *testing.T) string {
	t.Helper()
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if account.Uid == "0" {
		t.Skip("the inference-node policy refuses root as the owner; run the tests as another account")
	}
	return account.Username
}

// testReaderGroup stands in for the reader group: a group the test account may
// hand its files to without root (one of its supplementary groups, or its
// own), reported as created on its first use, as on a machine updated from a
// release before the group.
type testReaderGroup struct {
	t     *testing.T
	calls int
}

func (g *testReaderGroup) ensure(context.Context) (int, bool, error) {
	g.calls++
	groups, err := os.Getgroups()
	if err != nil {
		g.t.Fatal(err)
	}
	for _, group := range groups {
		if group != os.Getgid() {
			return group, g.calls == 1, nil
		}
	}
	return os.Getgid(), g.calls == 1, nil
}

// TestContainerDirectoriesAreMadeTheOwnersWithTheContainerLabel: before the
// inference node starts, the reader group exists, and each directory its
// containers read exists, is the service account's and the reader group's
// with mode 2750, and carries container_file_t, so a file the node writes
// into it later carries the group and may be read by a container. What the
// node wrote there for itself alone is shared with the group. A second run
// changes nothing.
func TestContainerDirectoriesAreMadeTheOwnersWithTheContainerLabel(t *testing.T) {
	area := t.TempDir()
	directories := []string{filepath.Join(area, "cached-file-sets"), filepath.Join(area, "deployment-plans"), filepath.Join(area, "dcgm-exporter")}
	if err := os.Mkdir(directories[2], 0o755); err != nil { // the node made it, with its own mode
		t.Fatal(err)
	}
	// An earlier release wrote a benchmark file set for the service account alone.
	set := filepath.Join(directories[0], "onprem-ai", "onprem-ai--coding-prompts--v1")
	if err := os.MkdirAll(set, 0o700); err != nil {
		t.Fatal(err)
	}
	sums := filepath.Join(set, "SHA256SUMS")
	if err := os.WriteFile(sums, []byte("___probe___"), 0o600); err != nil {
		t.Fatal(err)
	}
	readerGroup := &testReaderGroup{t: t}
	group, _, _ := (&testReaderGroup{t: t}).ensure(context.Background())
	selinux := &recordingSELinux{types: map[string]string{}}
	var stdout, stderr bytes.Buffer
	if code := runInferenceNodeContainerDirectories(area, currentAccount(t), directories, selinux, readerGroup.ensure, &stdout, &stderr); code != exitPrepared {
		t.Fatalf("exit %d; stderr %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "created the group onprem-ai-readers") {
		t.Fatalf("the output does not say the group was created:\n%s", stdout.String())
	}
	for _, directory := range directories {
		var status syscall.Stat_t
		if err := syscall.Lstat(directory, &status); err != nil || status.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			t.Fatalf("%s was not prepared: %v", directory, err)
		}
		if status.Mode&0o7777 != 0o2750 || int(status.Gid) != group {
			t.Fatalf("%s has mode %04o and group %d, want 2750 and %d", directory, status.Mode&0o7777, status.Gid, group)
		}
		if selinux.types[directory] != "container_file_t" {
			t.Fatalf("%s has the type %q, want container_file_t", directory, selinux.types[directory])
		}
	}
	for path, want := range map[string]uint32{set: 0o2750, sums: 0o640} {
		var status syscall.Stat_t
		if err := syscall.Lstat(path, &status); err != nil {
			t.Fatal(err)
		}
		if status.Mode&0o7777 != want || int(status.Gid) != group {
			t.Fatalf("%s has mode %04o and group %d, want %04o and %d", path, status.Mode&0o7777, status.Gid, want, group)
		}
	}
	stdout.Reset()
	if code := runInferenceNodeContainerDirectories(area, currentAccount(t), directories, selinux, readerGroup.ensure, &stdout, &stderr); code != exitPrepared {
		t.Fatalf("second run: exit %d; stderr %q", code, stderr.String())
	}
	if strings.Count(stdout.String(), "already prepared") != len(directories) || strings.Contains(stdout.String(), "created the group") {
		t.Fatalf("a second run changed something:\n%s", stdout.String())
	}
}

// TestAReaderGroupThatCannotBeCreatedStopsTheRun: without the group nothing is
// shared, and the run says why.
func TestAReaderGroupThatCannotBeCreatedStopsTheRun(t *testing.T) {
	area := t.TempDir()
	directory := filepath.Join(area, "cached-file-sets")
	failing := func(context.Context) (int, bool, error) {
		return 0, false, errors.New("could not create the group onprem-ai-readers: groupadd: ___probe___ cannot lock /etc/group")
	}
	var stdout, stderr bytes.Buffer
	code := runInferenceNodeContainerDirectories(area, currentAccount(t), []string{directory}, &recordingSELinux{types: map[string]string{}}, failing, &stdout, &stderr)
	if code != exitFailed || !strings.Contains(stderr.String(), "___probe___ cannot lock /etc/group") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("a directory was prepared without the group: %v", err)
	}
}

// TestContainerDirectoriesOutsideTheAreaAreRefused: the paths come from the
// unit, and still none may leave the data directory, also through "..";
// nothing is created when one is refused.
func TestContainerDirectoriesOutsideTheAreaAreRefused(t *testing.T) {
	root := t.TempDir()
	area := filepath.Join(root, "data")
	if err := os.Mkdir(area, 0o750); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(area, "dcgm-exporter")
	for _, outside := range []string{area + "/../escaped", filepath.Join(root, "escaped"), "relative"} {
		var stdout, stderr bytes.Buffer
		readerGroup := &testReaderGroup{t: t}
		code := runInferenceNodeContainerDirectories(area, currentAccount(t), []string{inside, outside},
			&recordingSELinux{types: map[string]string{}}, readerGroup.ensure, &stdout, &stderr)
		if code != exitFailed || !strings.Contains(stderr.String(), "refused, and nothing was changed") {
			t.Fatalf("%q: exit %d, stderr %q", outside, code, stderr.String())
		}
		if readerGroup.calls != 0 {
			t.Fatalf("%q: a refused run created the reader group", outside)
		}
		for _, path := range []string{inside, filepath.Join(root, "escaped")} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%q: %s was created: %v", outside, path, err)
			}
		}
	}
}

// TestContainerDirectoriesAreNotARequest: the two forms of the inference-node
// policy do not mix.
func TestContainerDirectoriesAreNotARequest(t *testing.T) {
	root := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := run([]string{"-policy", "inference-node", "-area", root, "-owner", "nobody",
		"-container-directory", filepath.Join(root, "a"), "-request", filepath.Join(root, "request.json")}, &stdout, &stderr)
	if code != exitUsage {
		t.Fatalf("exit %d, want %d", code, exitUsage)
	}
	if _, err := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Fatalf("a usage mistake prepared a directory: %v", err)
	}
}
