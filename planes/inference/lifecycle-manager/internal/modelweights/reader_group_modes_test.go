//go:build linux

package modelweights

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// otherGroup is a group the test account may hand its files to without root,
// standing in for the reader group: one of its supplementary groups, so the
// test sees the group handed down; its own when it has no other.
func otherGroup(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range groups {
		if group != os.Getgid() {
			return group
		}
	}
	return os.Getgid()
}

// TestWhatThePullWritesCarriesTheReaderGroup: below a cached file set
// directory that directory-preparation made setgid with the reader group, the
// staging directory, its subdirectories and its files carry the group and are
// group-readable, and the node's own mode setting keeps the setgid bit, so a
// set downloaded after the preparation is readable by the containers too.
func TestWhatThePullWritesCarriesTheReaderGroup(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cached-file-sets")
	if err := os.Mkdir(root, 0o750); err != nil {
		t.Fatal(err)
	}
	group := otherGroup(t)
	if err := os.Chown(root, -1, group); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	staging, err := prepareStaging(filepath.Join(root, "onprem-ai--coding-prompts--v1"), "job-1")
	if err != nil {
		t.Fatal(err)
	}
	file, err := secureParent(staging, "prompts/part-1.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeBytes(file, []byte("___probe___")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]uint32{staging: 0o2750, filepath.Dir(file): 0o2750, file: 0o640} {
		var status syscall.Stat_t
		if err := syscall.Lstat(path, &status); err != nil {
			t.Fatal(err)
		}
		if status.Mode&0o7777 != want || int(status.Gid) != group {
			t.Errorf("%s: mode %04o group %d; want %04o and group %d", path, status.Mode&0o7777, status.Gid, want, group)
		}
	}
}

// TestRestrictDirectoryKeepsTheSetgidBit: a directory the umask left wider is
// brought to 0750 with its setgid bit kept, and one that is right already is
// not touched (a chmod by an account outside the directory's group would
// clear the bit).
func TestRestrictDirectoryKeepsTheSetgidBit(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "staging")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o770|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if err := restrictDirectory(directory); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&(os.ModePerm|os.ModeSetgid) != 0o750|os.ModeSetgid {
		t.Fatalf("mode %v, want 0750 with setgid", info.Mode())
	}
}
