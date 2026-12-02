package rootprograms

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// mustRelease parses one release the tests name, and fails the test when the name is
// not one: a test that silently wrote an answer about a release that does not exist
// would be asserting a fact no update could ever produce.
func mustRelease(t *testing.T, exact string) version.ReleaseVersion {
	t.Helper()
	release, err := version.ParseReleaseVersion(exact)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// testClock is the moment every answer in these tests is stamped with, so a test
// asserts the completion time instead of tolerating whatever the machine's clock
// said.
var testClock = func() time.Time {
	return time.Date(2026, time.October, 7, 12, 0, 0, 0, time.UTC)
}

// serviceGroupIDUnderTest is the id the fake group database answers for the
// service account's group. It is not a real id on the test machine: what the tests
// assert is that the updater asked for that group, never that it exists here.
const serviceGroupIDUnderTest = 4242

// chownCall is one ownership the updater asked for.
type chownCall struct {
	path string
	uid  int
	gid  int
	// resultAlreadyThere records whether the final result path existed at the
	// moment this was asked. It must not: the ownership goes on the staged file,
	// before the rename, so an answer is never briefly readable by the wrong
	// account or owned by the wrong one at its final name.
	resultAlreadyThere bool
}

// testRoot is one machine's filesystem under a temporary root, with the directories
// the root updater works in already created: the one the inference node owns and
// writes its request into, and the runtime directory whose tmpfiles rule creates it
// at every boot (which the updater itself must never create). Its dependencies answer
// for the things a test cannot do as an ordinary account (hand a file to root) and for
// the machine the program talks to (its commands, whether it has SELinux).
type testRoot struct {
	t        *testing.T
	root     string
	layout   installer.Layout
	deps     Dependencies
	runner   *fakeRunner
	chowns   []chownCall
	said     []string
	groupAsk []string
}

func newTestRoot(t *testing.T) *testRoot {
	t.Helper()
	layout, err := installer.LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, directory := range []string{filepath.Dir(layout.RootProgramsRequestFile), layout.RuntimeDirectory} {
		if err := os.MkdirAll(filepath.Join(root, directory), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	trial := &testRoot{t: t, root: root, layout: layout}
	trial.runner = newFakeRunner(t)
	trial.deps = Dependencies{
		Layout: layout,
		FSRoot: root,
		Now:    testClock,
		Say: func(format string, args ...any) {
			trial.said = append(trial.said, fmt.Sprintf(format, args...))
		},
		GroupID: trial.groupID,
		Chown:   trial.chown,
		Runner:  trial.runner,
		// The machine the tests run on may or may not have SELinux; a test that
		// cares answers for one that does.
		SELinuxEnabled: func() bool { return false },
	}
	return trial
}

// groupID is the machine's group database: it knows the service account's group and
// no other name, so a test that finds a different name in the call has found an
// invented group rather than the layout's.
func (r *testRoot) groupID(name string) (int, error) {
	r.groupAsk = append(r.groupAsk, name)
	if name != r.layout.ServiceGroup {
		return 0, fmt.Errorf("the machine has no group %q", name)
	}
	return serviceGroupIDUnderTest, nil
}

// chown records the ownership asked for and grants none of it: a test running as an
// ordinary account cannot hand a file to root, so what it can prove is who the
// updater asked to be the owner and when it asked.
func (r *testRoot) chown(path string, uid, gid int) error {
	_, err := os.Lstat(filepath.Join(r.root, r.layout.RootProgramsResultFile))
	r.chowns = append(r.chowns, chownCall{
		path:               path,
		uid:                uid,
		gid:                gid,
		resultAlreadyThere: err == nil,
	})
	return nil
}

// path is where one layout path of this machine's root lives.
func (r *testRoot) path(layoutPath string) string {
	return filepath.Join(r.root, layoutPath)
}

// writeRequest puts one request file's body where the inference node would write it.
func (r *testRoot) writeRequest(body string) {
	r.t.Helper()
	r.writeFile(r.layout.RootProgramsRequestFile, body, 0o640)
}

// writeRequestForRelease puts a well-formed request for one release, under the test
// identifier that marks it as no real update.
func (r *testRoot) writeRequestForRelease(release string) {
	r.t.Helper()
	r.writeRequest(fmt.Sprintf(`{"request_id":%q,"release":%q}`, probeRequestID, release))
}

// writeRecord puts root's own record of the release its programs were installed from,
// the body this program writes for that fact.
func (r *testRoot) writeRecord(release string) {
	r.t.Helper()
	r.writeFile(r.layout.RootProgramsRecordFile, `{"release":"`+release+`"}`+"\n", 0o600)
}

// recordBody is that record's content, or "" with the reason it cannot be read, so a
// test can say both that it names one release and that nothing else was written.
func (r *testRoot) recordBody() string {
	r.t.Helper()
	body, err := os.ReadFile(r.path(r.layout.RootProgramsRecordFile))
	if err != nil {
		r.t.Fatalf("the record of the installed release could not be read at %s: %v", r.layout.RootProgramsRecordFile, err)
	}
	return string(body)
}

// recordIsThere answers whether this machine has a record at all.
func (r *testRoot) recordIsThere() bool {
	r.t.Helper()
	_, err := os.Lstat(r.path(r.layout.RootProgramsRecordFile))
	if err == nil {
		return true
	}
	if !errors.Is(err, os.ErrNotExist) {
		r.t.Fatalf("looking for the record at %s: %v", r.layout.RootProgramsRecordFile, err)
	}
	return false
}

// keptProgramName is the name the version one program replaces is kept under, in the
// directory root's programs live in: the layout's name for it, without the directory
// in front.
func (r *testRoot) keptProgramName(name string) string {
	r.t.Helper()
	return filepath.Base(r.layout.PreviousRootProgram(name))
}

// writeRootProgram puts one program where root's program directory holds it, which is
// how a test has this machine already be running a version of something.
func (r *testRoot) writeRootProgram(name, body string) {
	r.t.Helper()
	r.writeFile(r.layout.RootProgram(name), body, 0o755)
}

// readRootProgram is the content of one program that runs as root, at the name it is
// installed under.
func (r *testRoot) readRootProgram(name string) string {
	r.t.Helper()
	body, err := os.ReadFile(r.path(r.layout.RootProgram(name)))
	if err != nil {
		r.t.Fatalf("the program %s is not where it was installed: %v", r.layout.RootProgram(name), err)
	}
	return string(body)
}

// rootProgramMode is the mode of one installed program that runs as root.
func (r *testRoot) rootProgramMode(name string) os.FileMode {
	r.t.Helper()
	info, err := os.Stat(r.path(r.layout.RootProgram(name)))
	if err != nil {
		r.t.Fatalf("the program %s is not where it was installed: %v", r.layout.RootProgram(name), err)
	}
	return info.Mode().Perm()
}

// readKeptRootProgram is the content of the version one program replaced, kept beside
// it under its own name plus ".previous".
func (r *testRoot) readKeptRootProgram(name string) string {
	r.t.Helper()
	body, err := os.ReadFile(r.path(r.layout.PreviousRootProgram(name)))
	if err != nil {
		r.t.Fatalf("the kept version of %s is not where it was left at %s: %v",
			name, r.layout.PreviousRootProgram(name), err)
	}
	return string(body)
}

// rootProgramDirectoryNames is everything in root's program directory, so a test can
// say that the staged files are gone and that nothing else arrived.
func (r *testRoot) rootProgramDirectoryNames() []string {
	r.t.Helper()
	entries, err := os.ReadDir(r.path(r.layout.LibexecDirectory))
	if err != nil {
		r.t.Fatalf("root's program directory %s: %v", r.layout.LibexecDirectory, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

// serviceCacheDirectoryWritten answers whether anything landed in the cache directory
// the inference node owns, which is the one place this program must never write.
func (r *testRoot) serviceCacheDirectoryWritten() bool {
	r.t.Helper()
	info, err := os.Stat(r.path(r.layout.CacheDirectory))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			r.t.Fatalf("looking for the inference node's cache directory %s: %v", r.layout.CacheDirectory, err)
		}
		return false
	}
	return info.IsDir()
}

// readUnit is the content of one unit file this machine has, at the path the layout
// names for it. A unit the run was meant to write and did not fails the test asking
// for it, instead of being looked for in an empty string.
func (r *testRoot) readUnit(layoutPath string) string {
	r.t.Helper()
	body, err := os.ReadFile(r.path(layoutPath))
	if err != nil {
		r.t.Fatalf("the unit %s was not written: %v", layoutPath, err)
	}
	return string(body)
}

// writeFile puts one file's body under this machine's root, creating the directory it
// belongs to.
func (r *testRoot) writeFile(layoutPath, body string, mode os.FileMode) {
	r.t.Helper()
	path := r.path(layoutPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		r.t.Fatal(err)
	}
}

// requestFileMode is the mode of the request file as written, which the tests use to
// prove the updater never rewrote it.
func (r *testRoot) requestFileMode() os.FileMode {
	r.t.Helper()
	info, err := os.Stat(r.path(r.layout.RootProgramsRequestFile))
	if err != nil {
		r.t.Fatalf("the request file: %v", err)
	}
	return info.Mode().Perm()
}

// readWrittenResult reads the answer file back as the JSON the inference node reads
// it as, and returns its raw body too: the file's own names are the contract, so a
// test checks them in the body and not only in the decoded fields.
func (r *testRoot) readWrittenResult() (result, string) {
	r.t.Helper()
	body, err := os.ReadFile(r.path(r.layout.RootProgramsResultFile))
	if err != nil {
		r.t.Fatalf("the answer was not written at %s: %v", r.layout.RootProgramsResultFile, err)
	}
	var answer result
	if err := json.Unmarshal(body, &answer); err != nil {
		r.t.Fatalf("the answer at %s is not the JSON the inference node reads: %v\n%s",
			r.layout.RootProgramsResultFile, err, body)
	}
	return answer, string(body)
}

// resultFileMode is the mode of the written answer.
func (r *testRoot) resultFileMode() os.FileMode {
	r.t.Helper()
	info, err := os.Stat(r.path(r.layout.RootProgramsResultFile))
	if err != nil {
		r.t.Fatalf("the answer file: %v", err)
	}
	return info.Mode().Perm()
}

// runtimeDirectoryEntries is everything in the runtime directory, so a test can say
// that the staging file is gone and not merely that the answer arrived.
func (r *testRoot) runtimeDirectoryEntries() []string {
	r.t.Helper()
	entries, err := os.ReadDir(r.path(r.layout.RuntimeDirectory))
	if err != nil {
		r.t.Fatalf("the runtime directory: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
