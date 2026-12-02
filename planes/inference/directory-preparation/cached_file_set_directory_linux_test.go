//go:build linux

package directorypreparation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeRules records what the policy asked of the machine's SELinux policy.
type fakeRules struct {
	enabled  bool
	recorded map[string]bool
	applied  []string
	err      error
}

func (f *fakeRules) Enabled() bool { return f.enabled }

func (f *fakeRules) Record(_ context.Context, directory string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	if f.recorded == nil {
		f.recorded = map[string]bool{}
	}
	changed := !f.recorded[directory]
	f.recorded[directory] = true
	return changed, nil
}

func (f *fakeRules) Apply(_ context.Context, directory string) error {
	f.applied = append(f.applied, directory)
	return nil
}

// testOwner is the account the tests run as: the one owner a test without
// root can give a directory to.
func testOwner() Owner {
	return Owner{UID: os.Getuid(), GID: os.Getgid(), Name: "___probe___-service-account"}
}

// testReaderGroupID stands in for the reader group: a group the test account
// may hand its files to without root. One of its supplementary groups, so a
// test sees the group change; its own when it has no other.
func testReaderGroupID(t *testing.T) int {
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

func prepareRequest(t *testing.T, directory string, rules FileContextRules) CachedFileSetDirectoryResult {
	t.Helper()
	return PrepareCachedFileSetDirectory(context.Background(), CachedFileSetDirectoryRequest{
		RequestID:              "___probe___-request",
		CachedFileSetDirectory: directory,
	}, testOwner(), testReaderGroupID(t), rules)
}

// statusOf reads a path's own status, never through a link.
func statusOf(t *testing.T, path string) syscall.Stat_t {
	t.Helper()
	var status syscall.Stat_t
	if err := syscall.Lstat(path, &status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestCreatesTheDirectoryAndItsParents(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "data", "onprem.ai", "model-weights")
	rules := &fakeRules{enabled: true}
	result := prepareRequest(t, directory, rules)
	if result.Outcome != OutcomePrepared || result.RequestID != "___probe___-request" || result.CachedFileSetDirectory != directory {
		t.Fatalf("got %+v", result)
	}
	if !strings.Contains(result.Message, "Created "+directory+" for ___probe___-service-account (2750, group onprem-ai-readers)") ||
		!strings.Contains(result.Message, "recorded the SELinux label container_file_t") {
		t.Fatalf("message %q", result.Message)
	}
	for _, path := range []string{filepath.Join(root, "data"), filepath.Join(root, "data", "onprem.ai")} {
		if status := statusOf(t, path); status.Mode&0o7777 != 0o755 {
			t.Fatalf("%s: mode %04o; want 0755", path, status.Mode&0o7777)
		}
	}
	// The directory itself is the reader group's to read, and hands the
	// group down to what the node writes into it.
	status := statusOf(t, directory)
	if status.Mode&0o7777 != 0o2750 || int(status.Gid) != testReaderGroupID(t) {
		t.Fatalf("%s: mode %04o group %d; want 2750 and the reader group %d", directory, status.Mode&0o7777, status.Gid, testReaderGroupID(t))
	}
	if len(rules.applied) != 1 || rules.applied[0] != directory {
		t.Fatalf("applied %v", rules.applied)
	}
}

// TestAMovedDirectoryThatHoldsWeightsIsSharedWithTheReaderGroup: a directory
// the account owns already, prepared by a release that wrote everything for
// the account alone, is given the reader group, and what it holds becomes
// group-readable: never writable by the group, never readable by others, and
// never through a link.
func TestAMovedDirectoryThatHoldsWeightsIsSharedWithTheReaderGroup(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "weights")
	model := filepath.Join(directory, "onprem-ai", "org--model")
	if err := os.MkdirAll(model, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{directory, filepath.Join(directory, "onprem-ai"), model} {
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	weights := filepath.Join(model, "model.safetensors")
	if err := os.WriteFile(weights, []byte("weights"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("not the node's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(model, "link")); err != nil {
		t.Fatal(err)
	}
	result := prepareRequest(t, directory, &fakeRules{})
	if result.Outcome != OutcomePrepared || !strings.Contains(result.Message, "Prepared "+directory+" for ___probe___-service-account (2750, group onprem-ai-readers)") ||
		!strings.Contains(result.Message, "the group onprem-ai-readers may now read 3 path(s) inside") {
		t.Fatalf("got %+v", result)
	}
	group := testReaderGroupID(t)
	for path, want := range map[string]uint32{
		directory: 0o2750, filepath.Join(directory, "onprem-ai"): 0o2750, model: 0o2750, weights: 0o640,
	} {
		status := statusOf(t, path)
		if status.Mode&0o7777 != want || int(status.Gid) != group {
			t.Errorf("%s: mode %04o group %d; want %04o and group %d", path, status.Mode&0o7777, status.Gid, want, group)
		}
	}
	if status := statusOf(t, outside); status.Mode&0o7777 != 0o600 || int(status.Gid) != os.Getgid() {
		t.Fatalf("the link's target outside the directory was changed: mode %04o group %d", status.Mode&0o7777, status.Gid)
	}
	again := prepareRequest(t, directory, &fakeRules{})
	if again.Outcome != OutcomePrepared || !strings.Contains(again.Message, directory+" already belongs to") || strings.Contains(again.Message, "may now read") {
		t.Fatalf("a second request changed something: %+v", again)
	}
}

func TestADirectoryTheAccountOwnsIsLeftAsItIsWhateverItHolds(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "weights")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(directory, -1, testReaderGroupID(t)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(directory, "model.safetensors")
	if err := os.WriteFile(weights, []byte("weights"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(weights, 0o640); err != nil {
		t.Fatal(err)
	}
	result := prepareRequest(t, directory, &fakeRules{})
	if result.Outcome != OutcomePrepared || !strings.Contains(result.Message, "already belongs to") ||
		!strings.Contains(result.Message, "runs no SELinux") {
		t.Fatalf("got %+v", result)
	}
}

func TestANonEmptyRootDirectoryIsRefusedAndLeftAsItIs(t *testing.T) {
	// /tmp is root's, not empty, outside every system tree: the one such
	// directory every Linux test machine has.
	before, err := os.Stat("/tmp")
	if err != nil {
		t.Skip("no /tmp")
	}
	if os.Getuid() == 0 {
		t.Skip("as root, /tmp would be refused for the same reason; the case is the non-root reading")
	}
	result := prepareRequest(t, "/tmp", &fakeRules{enabled: true})
	if result.Outcome != OutcomeRefused {
		t.Fatalf("got %+v", result)
	}
	if !strings.Contains(result.Message, "Cause: /tmp is not empty") || !strings.Contains(result.Message, "Fix:\n  1. Empty the directory") {
		t.Fatalf("message %q", result.Message)
	}
	after, err := os.Stat("/tmp")
	if err != nil || after.Mode() != before.Mode() {
		t.Fatalf("/tmp changed: %v -> %v (%v)", before.Mode(), after.Mode(), err)
	}
}

func TestALinkOnThePathIsRefusedAndNothingIsCreated(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	result := prepareRequest(t, filepath.Join(link, "model-weights"), &fakeRules{})
	if result.Outcome != OutcomeRefused || !strings.Contains(result.Message, link+" is a symbolic link") {
		t.Fatalf("got %+v", result)
	}
	if _, err := os.Stat(filepath.Join(target, "model-weights")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a directory was created through the link: %v", err)
	}
}

func TestAFileIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "weights")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	result := prepareRequest(t, path, &fakeRules{})
	if result.Outcome != OutcomeRefused || !strings.Contains(result.Message, path+" exists and is not a directory") {
		t.Fatalf("got %+v", result)
	}
}

func TestPathsNoRequestMayNameAreRefusedBeforeAnythingIsOpened(t *testing.T) {
	cases := map[string]string{
		"/etc/onprem-ai":           "inside the machine's own system directory /etc",
		"/var/lib/docker/models":   "inside the machine's own system directory /var/lib/docker",
		"/usr":                     "one of the machine's own system directories",
		"/mnt":                     "a top directory other programs share",
		"/home":                    "a top directory other programs share",
		"relative/weights":         "is not an absolute, clean path",
		"/data/../etc/models":      "is not an absolute, clean path",
		"/opt/onprem-ai/libexec/x": "inside the machine's own system directory /opt/onprem-ai/libexec",
		"":                         "names no directory",
	}
	for path, want := range cases {
		result := prepareRequest(t, path, &fakeRules{})
		if result.Outcome != OutcomeRefused || !strings.Contains(result.Message, want) {
			t.Errorf("%q: got %s %q; want a refusal saying %q", path, result.Outcome, result.Message, want)
		}
	}
}

func TestALabelRuleThatCannotBeRecordedIsAFailure(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "weights")
	result := prepareRequest(t, directory, &fakeRules{enabled: true, err: errors.New("semanage: policy store locked")})
	if result.Outcome != OutcomeFailed || !strings.Contains(result.Message, "semanage: policy store locked") ||
		!strings.Contains(result.Message, "This is a defect") {
		t.Fatalf("got %+v", result)
	}
}

func TestTheSpecEscapesThePath(t *testing.T) {
	if got := ContainerFileContextSpec("/data/onprem.ai/model-weights/"); got != `/data/onprem\.ai/model-weights(/.*)?` {
		t.Fatalf("got %q", got)
	}
	if got := ContainerFileContextSpec("/data/.*"); got != `/data/\.\*(/.*)?` {
		t.Fatalf("a path with .* must name one directory: got %q", got)
	}
}

// The request with a field this program does not know is read, and the field
// is ignored: the inference node of another release can write the request. An
// owner field gives nothing, because the request type has no owner: the unit
// names it.
func TestReadRequestRefusesALinkAndAnOversizedFileAndIgnoresAnUnknownField(t *testing.T) {
	root := t.TempDir()
	valid := filepath.Join(root, "request.json")
	if err := os.WriteFile(valid, []byte(`{"request_id":"___probe___","cached_file_set_directory":"/data/models"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	request, err := ReadCachedFileSetDirectoryRequest(valid)
	if err != nil || request.CachedFileSetDirectory != "/data/models" || request.RequestID != "___probe___" {
		t.Fatalf("got %+v, %v", request, err)
	}
	link := filepath.Join(root, "link.json")
	if err := os.Symlink(valid, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCachedFileSetDirectoryRequest(link); err == nil || !strings.Contains(err.Error(), "is a symbolic link") {
		t.Fatalf("a link: %v", err)
	}
	unknown := filepath.Join(root, "unknown.json")
	if err := os.WriteFile(unknown, []byte(`{"request_id":"x","cached_file_set_directory":"/data","owner":"root"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tolerant, err := ReadCachedFileSetDirectoryRequest(unknown)
	if err != nil || tolerant != (CachedFileSetDirectoryRequest{RequestID: "x", CachedFileSetDirectory: "/data"}) {
		t.Fatalf("a request with an unknown field: got %+v, %v, want the two fields this program knows", tolerant, err)
	}
	large := filepath.Join(root, "large.json")
	if err := os.WriteFile(large, []byte(strings.Repeat(" ", maximumRequestBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCachedFileSetDirectoryRequest(large); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("an oversized request: %v", err)
	}
}

func TestWriteResultReplacesALinkLeftAtTheStagingPath(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(root, "result.json")
	if err := os.Symlink(victim, result+".writing"); err != nil {
		t.Fatal(err)
	}
	if err := WriteCachedFileSetDirectoryResult(result, CachedFileSetDirectoryResult{
		RequestID: "___probe___", Outcome: OutcomePrepared, Message: "ok", FinishedAt: time.Unix(0, 0).UTC(),
	}, os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if content, _ := os.ReadFile(victim); string(content) != "keep" {
		t.Fatalf("the answer was written through the link: %q", content)
	}
	var written CachedFileSetDirectoryResult
	content, err := os.ReadFile(result)
	if err != nil || json.Unmarshal(content, &written) != nil || written.RequestID != "___probe___" {
		t.Fatalf("got %q, %v", content, err)
	}
	var status syscall.Stat_t
	if err := syscall.Lstat(result, &status); err != nil || status.Mode&syscall.S_IFMT != syscall.S_IFREG {
		t.Fatalf("the answer is not a regular file: %v", err)
	}
}

func TestANewDirectoryBesideRootsOwnProductFilesIsRefused(t *testing.T) {
	result := prepareRequest(t, "/var/lib/onprem-ai/___probe___-models", &fakeRules{})
	if result.Outcome != OutcomeRefused || !strings.Contains(result.Message, "where root keeps this product's own files") {
		t.Fatalf("got %+v", result)
	}
	if _, err := os.Stat("/var/lib/onprem-ai/___probe___-models"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the directory was created: %v", err)
	}
}

func TestTheAnswerIsHandedToTheGroupItIsReadWith(t *testing.T) {
	result := filepath.Join(t.TempDir(), "result.json")
	if err := WriteCachedFileSetDirectoryResult(result, CachedFileSetDirectoryResult{RequestID: "___probe___", Outcome: OutcomePrepared}, os.Getgid()); err != nil {
		t.Fatal(err)
	}
	var status syscall.Stat_t
	if err := syscall.Stat(result, &status); err != nil {
		t.Fatal(err)
	}
	if int(status.Gid) != os.Getgid() || status.Mode&0o777 != 0o640 {
		t.Fatalf("the answer is group %d mode %o, want group %d mode 640", status.Gid, status.Mode&0o777, os.Getgid())
	}
}

func TestBothSpecFormsAreLookedUp(t *testing.T) {
	if got := ContainerFileContextSpecs("/data/onprem.ai/models"); len(got) != 2 || got[1] != "/data/onprem.ai/models(/.*)?" {
		t.Fatalf("got %q, want the escaped spec and the one earlier releases recorded", got)
	}
	if got := ContainerFileContextSpecs("/var/lib/onprem-ai/inference-node/cached-file-sets"); len(got) != 1 {
		t.Fatalf("a path without metacharacters has one spec: %q", got)
	}
}
