//go:build linux

package directorypreparation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// fakeSELinux records labels in memory: the tests run on machines with and
// without SELinux alike.
type fakeSELinux struct {
	enabled bool
	types   map[string]string
	set     []string
}

func (f *fakeSELinux) Enabled() bool { return f.enabled }
func (f *fakeSELinux) Type(path string) (string, error) {
	return f.types[path], nil
}
func (f *fakeSELinux) SetType(path, labelType string) error {
	f.types[path] = labelType
	f.set = append(f.set, path)
	return nil
}

// self is the test process's own uid and gid: the only owner an unprivileged
// test can give a directory.
func self() (int, int) { return os.Getuid(), os.Getgid() }

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

func TestApplyCreatesSetsModeAndLabelThenLeavesItAlone(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	path := filepath.Join(root, "nested", "trusted-certificate-authorities")
	selinux := &fakeSELinux{enabled: true, types: map[string]string{}}
	entries := []Entry{{Path: path, Owner: uid, Group: gid, Mode: 0o750, SELinuxType: "container_file_t"}}

	changes, err := Apply(entries, Area{Root: root}, selinux)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || !changes[0].Created {
		t.Fatalf("changes %+v", changes)
	}
	if got := mode(t, path); got != 0o750 {
		t.Fatalf("mode %o, want 0750", got)
	}
	if got := mode(t, filepath.Dir(path)); got != 0o755 {
		t.Fatalf("the parent's mode %o, want 0755", got)
	}
	if selinux.types[path] != "container_file_t" {
		t.Fatalf("label %q", selinux.types[path])
	}

	// A second run changes nothing: the program runs at every start.
	changes, err = Apply(entries, Area{Root: root}, selinux)
	if err != nil {
		t.Fatal(err)
	}
	if changes[0].Created || len(changes[0].Changed) != 0 || len(selinux.set) != 1 {
		t.Fatalf("the second run changed something: %+v, labels set %v", changes, selinux.set)
	}
}

func TestApplyCorrectsModeIncludingSpecialBits(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	path := filepath.Join(root, "volume")
	if err := os.Mkdir(path, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o777|os.ModeSetgid|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	changes, err := Apply([]Entry{{Path: path, Owner: uid, Group: gid, Mode: 0o700}}, Area{Root: root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := mode(t, path); got != 0o700 {
		t.Fatalf("mode %o, want exactly 0700", got)
	}
	if strings.Join(changes[0].Changed, ",") != "mode 0700" {
		t.Fatalf("reported %v", changes[0].Changed)
	}
}

func TestApplyNeverTouchesWhatIsInside(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	path := filepath.Join(root, "volume")
	inside := filepath.Join(path, "data.pem")
	if err := os.Mkdir(path, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, []byte("content"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply([]Entry{{Path: path, Owner: uid, Group: gid, Mode: 0o700}}, Area{Root: root}, nil); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, inside); got != 0o640 {
		t.Fatalf("a file inside changed its mode to %o", got)
	}
	if content, _ := os.ReadFile(inside); string(content) != "content" {
		t.Fatal("a file inside changed")
	}
}

func TestApplyRefusesTheWholeListWhenOneEntryIsOutsideTheArea(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	inside := filepath.Join(root, "inside")
	outside := filepath.Join(t.TempDir(), "outside")
	_, err := Apply([]Entry{
		{Path: inside, Owner: uid, Group: gid, Mode: 0o755},
		{Path: outside, Owner: uid, Group: gid, Mode: 0o755},
	}, Area{Root: root}, nil)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") || !strings.Contains(err.Error(), outside) {
		t.Fatalf("got %v", err)
	}
	if _, statErr := os.Lstat(inside); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("the entry inside the area was created although the list was refused")
	}
}

func TestApplyNeverFollowsALink(t *testing.T) {
	uid, gid := self()
	for name, setup := range map[string]func(root, target string) string{
		"the directory itself is a link": func(root, target string) string {
			link := filepath.Join(root, "certs")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			return link
		},
		"a parent inside the area is a link": func(root, target string) string {
			if err := os.Symlink(target, filepath.Join(root, "parent")); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(root, "parent", "certs")
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := t.TempDir()
			if err := os.Chmod(target, 0o755); err != nil {
				t.Fatal(err)
			}
			path := setup(root, target)
			_, err := Apply([]Entry{{Path: path, Owner: uid, Group: gid, Mode: 0o700}}, Area{Root: root}, nil)
			if err == nil || !strings.Contains(err.Error(), "symbolic link") {
				t.Fatalf("got %v", err)
			}
			if got := mode(t, target); got != 0o755 {
				t.Fatalf("the link's target changed its mode to %o", got)
			}
			if entries, _ := os.ReadDir(target); len(entries) != 0 {
				t.Fatalf("something was created in the link's target: %v", entries)
			}
		})
	}
}

func TestApplyRefusesAFileWhereADirectoryIsExpected(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	path := filepath.Join(root, "certs")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Apply([]Entry{{Path: path, Owner: uid, Group: gid, Mode: 0o700}}, Area{Root: root}, nil)
	if err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("got %v", err)
	}
	if content, _ := os.ReadFile(path); string(content) != "x" {
		t.Fatal("the file was replaced")
	}
}

func TestApplyNamesAnOwnerItCannotSet(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may give any owner")
	}
	root := t.TempDir()
	path := filepath.Join(root, "volume")
	_, err := Apply([]Entry{{Path: path, Owner: 0, Group: 0, Mode: 0o700}}, Area{Root: root}, nil)
	if err == nil || !strings.Contains(err.Error(), "could not give "+path+" to 0:0") ||
		!errors.Is(err, syscall.EPERM) {
		t.Fatalf("got %v", err)
	}
}

func TestSELinuxIsLeftAloneWhenTheMachineHasNone(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	selinux := &fakeSELinux{enabled: false, types: map[string]string{}}
	path := filepath.Join(root, "certs")
	if _, err := Apply([]Entry{{Path: path, Owner: uid, Group: gid, Mode: 0o755, SELinuxType: "container_file_t"}},
		Area{Root: root}, selinux); err != nil {
		t.Fatal(err)
	}
	if len(selinux.set) != 0 {
		t.Fatalf("labels were set on a machine without SELinux: %v", selinux.set)
	}
	differences, err := Check([]Entry{{Path: filepath.Join(root, "other"), Owner: uid, Group: gid, Mode: 0o755, SELinuxType: "container_file_t"}},
		Area{Root: root}, selinux)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(differences[0].Changed, ","), "SELinux") {
		t.Fatalf("a label is reported on a machine without SELinux: %v", differences[0].Changed)
	}
}

func TestCheckChangesNothingAndAgreesWithApply(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	present := filepath.Join(root, "present")
	missing := filepath.Join(root, "missing")
	if err := os.Mkdir(present, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(present, 0o777); err != nil {
		t.Fatal(err)
	}
	entries := []Entry{
		{Path: present, Owner: uid, Group: gid, Mode: 0o700},
		{Path: missing, Owner: uid, Group: gid, Mode: 0o700},
	}
	differences, err := Check(entries, Area{Root: root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(differences) != 2 || !differences[1].Created || strings.Join(differences[0].Changed, ",") != "mode 0700" {
		t.Fatalf("differences %+v", differences)
	}
	if got := mode(t, present); got != 0o777 {
		t.Fatalf("check changed the mode to %o", got)
	}
	if _, statErr := os.Lstat(missing); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("check created a directory")
	}
	if _, err := Apply(entries, Area{Root: root}, nil); err != nil {
		t.Fatal(err)
	}
	if differences, err := Check(entries, Area{Root: root}, nil); err != nil || len(differences) != 0 {
		t.Fatalf("after Apply, Check still finds %+v (%v)", differences, err)
	}
}

// ownedBy answers path's owner and group without following a link.
func ownedBy(t *testing.T, path string) (int, int) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	return int(stat.Uid), int(stat.Gid)
}

func TestContentsAreCheckedAndLeftAloneWhenTheyAreAlreadyRight(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	path := filepath.Join(root, "volume")
	if err := os.MkdirAll(filepath.Join(path, "meta", "deeper"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "meta", "db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries := []Entry{{Path: path, Owner: uid, Group: gid, Mode: 0o700, OwnContents: true}}
	differences, err := Check(entries, Area{Root: root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(differences) != 0 {
		t.Fatalf("contents already owned were reported: %+v", differences)
	}
}

func TestContentsNeverFollowALinkOutOfTheDirectory(t *testing.T) {
	root := t.TempDir()
	uid, gid := self()
	path := filepath.Join(root, "volume")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(path, "link-to-directory")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(path, "link-to-file")); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply([]Entry{{Path: path, Owner: uid, Group: gid, Mode: 0o700, OwnContents: true}}, Area{Root: root}, nil); err != nil {
		t.Fatal(err)
	}
	if owner, group := ownedBy(t, victim); owner != uid || group != gid {
		t.Fatal("the test cannot tell: the victim is not the test's own file")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Fatalf("the walk went through the link: %v", entries)
	}
}

func TestContentsGiveEverythingInsideTheOwner(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("giving a file to another user needs root; the release's image test runs this as root")
	}
	root := t.TempDir()
	path := filepath.Join(root, "volume")
	inside := filepath.Join(path, "meta", "db")
	if err := os.MkdirAll(filepath.Dir(inside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	changes, err := Apply([]Entry{{Path: path, Owner: 1000, Group: 1000, Mode: 0o700, OwnContents: true}}, Area{Root: root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range []string{path, filepath.Dir(inside), inside} {
		if owner, group := ownedBy(t, each); owner != 1000 || group != 1000 {
			t.Errorf("%s is %d:%d", each, owner, group)
		}
	}
	if got := mode(t, inside); got != 0o640 {
		t.Errorf("the mode inside changed to %o", got)
	}
	if !strings.Contains(strings.Join(changes[0].Changed, ","), "2 path(s) inside") {
		t.Errorf("reported %v", changes[0].Changed)
	}
}

// TestReadContextReadsTheLinkItself runs the raw lgetxattr call against this
// machine's file system: a directory's own context on a machine with SELinux,
// no context and no error on one without, and the link's own context (never
// its target's error) for a link that points nowhere.
func TestReadContextReadsTheLinkItself(t *testing.T) {
	root := t.TempDir()
	if _, err := readContext(root); err != nil {
		t.Fatalf("reading the context of a directory: %v", err)
	}
	link := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "missing"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := readContext(link); err != nil {
		t.Fatalf("reading the context of a link to nothing followed the link: %v", err)
	}
}

// writeWithMode writes a file and sets its mode exactly, whatever the umask.
func writeWithMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("___probe___"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// TestGroupReadableContentsShareWhatTheNodeWroteForItselfAlone: a container
// directory an earlier release wrote 0700 and 0600 is shared with the reader
// group once: directories get group read, traverse and setgid, files group
// read (and execute where the owner has it). The group never gets write,
// others never get a bit they did not have, setuid and setgid on a file are
// cleared, the env files directory is never entered, and a link, a pipe and
// what a link points at stay as they are. Check reports the same without
// changing anything, and a second run changes nothing.
func TestGroupReadableContentsShareWhatTheNodeWroteForItselfAlone(t *testing.T) {
	root := t.TempDir()
	uid, _ := self()
	group := testReaderGroupID(t)
	path := filepath.Join(root, "deployment-plans")
	plan := filepath.Join(path, "sha256-0000", "container-files")
	writeWithMode(t, filepath.Join(plan, "b300.yaml"), 0o600)
	writeWithMode(t, filepath.Join(plan, "start.sh"), 0o700)
	writeWithMode(t, filepath.Join(plan, "writable.txt"), 0o660)
	writeWithMode(t, filepath.Join(plan, "others.txt"), 0o604)
	writeWithMode(t, filepath.Join(plan, "setuid"), 0o700|os.ModeSetuid)
	envFile := filepath.Join(path, EnvFilesDirectoryName, "replica-a", "hf-token.txt")
	writeWithMode(t, envFile, 0o600)
	for _, directory := range []string{filepath.Join(path, EnvFilesDirectoryName), filepath.Dir(envFile), plan, filepath.Dir(plan), path} {
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(root, "outside.txt")
	writeWithMode(t, outside, 0o600)
	if err := os.Symlink(outside, filepath.Join(plan, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(plan, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries := []Entry{{Path: path, Owner: uid, Group: group, Mode: ReaderGroupDirectoryMode, GroupReadableContents: true}}

	differences, err := Check(entries, Area{Root: root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(differences) != 1 || !strings.Contains(strings.Join(differences[0].Changed, ","), "readable for 7 path(s) inside") {
		t.Fatalf("differences %+v", differences)
	}
	if got := mode(t, filepath.Join(plan, "b300.yaml")); got != 0o600 {
		t.Fatalf("Check changed a file's mode to %o", got)
	}

	if _, err := Apply(entries, Area{Root: root}, nil); err != nil {
		t.Fatal(err)
	}
	for item, want := range map[string]uint32{
		path:                                0o2750,
		filepath.Dir(plan):                  0o2750,
		plan:                                0o2750,
		filepath.Join(plan, "b300.yaml"):    0o640,
		filepath.Join(plan, "start.sh"):     0o750,
		filepath.Join(plan, "writable.txt"): 0o640,
		filepath.Join(plan, "others.txt"):   0o644,
		filepath.Join(plan, "setuid"):       0o750,
	} {
		var status syscall.Stat_t
		if err := syscall.Lstat(item, &status); err != nil {
			t.Fatal(err)
		}
		if status.Mode&0o7777 != want || int(status.Gid) != group {
			t.Errorf("%s: mode %04o group %d; want %04o and group %d", item, status.Mode&0o7777, status.Gid, want, group)
		}
	}
	for item, want := range map[string]os.FileMode{
		filepath.Join(path, EnvFilesDirectoryName): 0o700, filepath.Dir(envFile): 0o700, envFile: 0o600,
		outside: 0o600, filepath.Join(plan, "pipe"): 0o600,
	} {
		if got := mode(t, item); got != want {
			t.Errorf("%s was changed: mode %o, want %o", item, got, want)
		}
	}
	if _, gotGroup := ownedBy(t, outside); gotGroup == group && group != os.Getgid() {
		t.Error("the file a link points at was given the group")
	}
	if differences, err := Check(entries, Area{Root: root}, nil); err != nil || len(differences) != 0 {
		t.Fatalf("after Apply, Check still finds %+v (%v)", differences, err)
	}
}

// TestUnixModePlacesTheSpecialBits: the setgid of a container directory is
// the system calls' 02000, not Go's own mode bit.
func TestUnixModePlacesTheSpecialBits(t *testing.T) {
	if got := unixMode(ReaderGroupDirectoryMode); got != 0o2750 {
		t.Fatalf("unixMode(ReaderGroupDirectoryMode) = %04o, want 2750", got)
	}
	if got := unixMode(0o755 | os.ModeSetuid | os.ModeSticky); got != 0o5755 {
		t.Fatalf("got %04o, want 5755", got)
	}
}
