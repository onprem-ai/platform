//go:build !windows

package directoryaccess

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// fakeMachine replaces the machine reads for one test.
func fakeMachine(t *testing.T, node account, owner fileOwner, selinux string) {
	t.Helper()
	saved := []any{currentAccount, ownerOf, mountPointOf, freeBytesAt, selinuxModeRead, lookupUserName, lookupGroupName}
	t.Cleanup(func() {
		currentAccount = saved[0].(func() account)
		ownerOf = saved[1].(func(string) (fileOwner, bool))
		mountPointOf = saved[2].(func(string) string)
		freeBytesAt = saved[3].(func(string) (uint64, bool))
		selinuxModeRead = saved[4].(func() (string, bool))
		lookupUserName = saved[5].(func(uint32) string)
		lookupGroupName = saved[6].(func(uint32) string)
	})
	currentAccount = func() account { return node }
	ownerOf = func(string) (fileOwner, bool) { return owner, true }
	mountPointOf = func(string) string { return "/srv" }
	freeBytesAt = func(string) (uint64, bool) { return 1_500_000, true }
	selinuxModeRead = func() (string, bool) { return selinux, selinux != "" }
	names := map[uint32]string{0: "root", 991: "onprem-ai"}
	lookupUserName = func(id uint32) string { return names[id] }
	lookupGroupName = func(id uint32) string { return names[id] }
}

var serviceAccount = account{UID: 991, GID: 991, User: "onprem-ai", Group: "onprem-ai", Supported: true}

func permissionDenied(path string) error {
	return &fs.PathError{Op: "open", Path: path, Err: syscall.EACCES}
}

func TestAWrongOwnerNamesTheOwnerTheModeAndTheChownFix(t *testing.T) {
	fakeMachine(t, serviceAccount, fileOwner{uid: 0, gid: 0, mode: fs.ModeDir | 0o750}, "")
	finding := classify("/var/cache/onprem-ai/inference-node/distribution-cache", "update cache",
		permissionDenied("/var/cache/onprem-ai/inference-node/distribution-cache/x"))
	if finding.Cause != causeOwnership {
		t.Fatalf("cause = %s, want ownership", finding.Cause)
	}
	for _, want := range []string{
		"update cache /var/cache/onprem-ai/inference-node/distribution-cache", "owner root:root", "mode 0750",
		"runs as onprem-ai", "sudo chown -R onprem-ai:onprem-ai /var/cache/onprem-ai/inference-node/distribution-cache",
		"restart the inference node service",
	} {
		if !strings.Contains(finding.Message, want) {
			t.Fatalf("the message lacks %q:\n%s", want, finding.Message)
		}
	}
	if finding.Context["owner"] != "root:root" || finding.Context["mode"] != "0750" || finding.Context["cause"] != "ownership" {
		t.Fatalf("context = %v", finding.Context)
	}
}

func TestAReadOnlyFilesystemNamesTheMount(t *testing.T) {
	fakeMachine(t, serviceAccount, fileOwner{uid: 991, gid: 991, mode: fs.ModeDir | 0o750}, "")
	finding := classify("/srv/data", "data directory", &fs.PathError{Op: "open", Path: "/srv/data/x", Err: syscall.EROFS})
	if finding.Cause != causeReadOnlyFilesystem || !strings.Contains(finding.Message, "read-only filesystem mounted at /srv") ||
		!strings.Contains(finding.Message, "writable") || finding.Context["mount"] != "/srv" {
		t.Fatalf("finding = %+v", finding)
	}
}

func TestAFullDiskNamesTheFreeSpace(t *testing.T) {
	fakeMachine(t, serviceAccount, fileOwner{uid: 991, gid: 991, mode: fs.ModeDir | 0o750}, "")
	finding := classify("/srv/data", "data directory", &fs.PathError{Op: "write", Path: "/srv/data/x", Err: syscall.ENOSPC})
	if finding.Cause != causeNoSpace || !strings.Contains(finding.Message, "1.5 MB free") || !strings.Contains(finding.Message, "Free space") {
		t.Fatalf("finding = %+v", finding)
	}
}

func TestADenialTheModeAllowsNamesTheSecurityPolicyAndTheSELinuxMode(t *testing.T) {
	fakeMachine(t, serviceAccount, fileOwner{uid: 991, gid: 991, mode: fs.ModeDir | 0o750}, "enforcing")
	finding := classify("/var/lib/onprem-ai/inference-node", "data directory", permissionDenied("/var/lib/onprem-ai/inference-node/x"))
	if finding.Cause != causeSecurityPolicy {
		t.Fatalf("cause = %s, want security-policy", finding.Cause)
	}
	for _, want := range []string{"owner (onprem-ai:onprem-ai) and mode (0750) allow it", "SELinux (in enforcing mode on this machine) or AppArmor", "ausearch"} {
		if !strings.Contains(finding.Message, want) {
			t.Fatalf("the message lacks %q:\n%s", want, finding.Message)
		}
	}
	if strings.Contains(finding.Message, "chown") {
		t.Fatalf("a policy denial must not suggest an ownership change:\n%s", finding.Message)
	}
	// A machine without SELinux names the policies without a mode.
	fakeMachine(t, serviceAccount, fileOwner{uid: 991, gid: 991, mode: fs.ModeDir | 0o750}, "")
	finding = classify("/var/lib/onprem-ai/inference-node", "data directory", permissionDenied("/x"))
	if !strings.Contains(finding.Message, "a security policy such as SELinux or AppArmor is denying") {
		t.Fatalf("message:\n%s", finding.Message)
	}
}

func TestGroupWriteCountsForTheAccountsGroup(t *testing.T) {
	owner := fileOwner{uid: 0, gid: 991, mode: fs.ModeDir | 0o770}
	if !modeAllows(owner, serviceAccount) {
		t.Fatal("a group-writable directory of the account's group does not allow the account")
	}
	if modeAllows(fileOwner{uid: 0, gid: 0, mode: fs.ModeDir | 0o755}, serviceAccount) {
		t.Fatal("a root directory without other-write allows the account")
	}
}

func TestAsFindingLeavesOtherFailuresToTheirOwnClassification(t *testing.T) {
	fakeMachine(t, serviceAccount, fileOwner{uid: 0, gid: 0, mode: fs.ModeDir | 0o750}, "")
	if AsFinding("/x", "update cache", fmt.Errorf("unexpected EOF")) != nil {
		t.Fatal("a failure no directory fix resolves was classified as a directory finding")
	}
	if AsFinding("/x", "update cache", fmt.Errorf("could not store: %w", permissionDenied("/x/y"))) == nil {
		t.Fatal("a wrapped permission denial was not classified")
	}
}

func TestTheProbeWritesAndRemovesAFileAndCreatesAMissingDirectory(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "cache", "distribution-cache")
	if finding := Probe(directory, "update cache"); finding != nil {
		t.Fatalf("Probe() = %v, want writable", finding)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the probe left %v (%v)", entries, err)
	}
}

func TestTheProbeReportsADirectoryItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory anyway")
	}
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
	finding := Probe(directory, "cache directory")
	if finding == nil || finding.Path != directory || finding.Cause != causeOwnership || !strings.Contains(finding.Message, "sudo chown -R") {
		t.Fatalf("Probe() = %+v, want the ownership finding", finding)
	}
}

func TestForeignEntriesNameEveryFileAnotherAccountOwns(t *testing.T) {
	directory := t.TempDir()
	for _, name := range []string{"inference-node.sqlite-wal", "kept"} {
		if err := os.WriteFile(filepath.Join(directory, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	saved, savedOwner, savedUser, savedGroup := currentAccount, ownerOf, lookupUserName, lookupGroupName
	t.Cleanup(func() {
		currentAccount, ownerOf, lookupUserName, lookupGroupName = saved, savedOwner, savedUser, savedGroup
	})
	currentAccount = func() account { return serviceAccount }
	lookupUserName = func(id uint32) string { return map[uint32]string{0: "root", 991: "onprem-ai"}[id] }
	lookupGroupName = lookupUserName
	ownerOf = func(path string) (fileOwner, bool) {
		if strings.HasSuffix(path, "-wal") {
			return fileOwner{uid: 0, gid: 0, mode: 0o644}, true
		}
		return fileOwner{uid: 991, gid: 991, mode: 0o600}, true
	}
	finding := ForeignEntries(directory, "data directory")
	if finding == nil || !strings.Contains(finding.Message, "inference-node.sqlite-wal (owned by root:root)") ||
		strings.Contains(finding.Message, "kept") || !strings.Contains(finding.Message, "sudo chown -R onprem-ai:onprem-ai "+directory) {
		t.Fatalf("ForeignEntries() = %+v", finding)
	}
}

func TestTheMountPointIsTheLongestPrefix(t *testing.T) {
	mountinfo := "22 1 8:1 / / rw - ext4 /dev/sda1 rw\n" +
		"30 22 8:2 / /var rw - ext4 /dev/sda2 rw\n" +
		"31 22 8:3 / /var/lib/my\\040disk ro - ext4 /dev/sda3 ro\n"
	for path, want := range map[string]string{
		"/var/cache/onprem-ai":        "/var",
		"/opt/onprem-ai":              "/",
		"/var/lib/my disk/x":          "/var/lib/my disk",
		"/variable/not-under-var/sub": "/",
	} {
		if got := longestMountPoint(mountinfo, path); got != want {
			t.Fatalf("longestMountPoint(%q) = %q, want %q", path, got, want)
		}
	}
}
