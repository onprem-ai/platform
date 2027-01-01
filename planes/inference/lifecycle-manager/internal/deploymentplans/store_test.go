package deploymentplans

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// planFiles is a small plan: a compose file, a marker, and one container file.
var planFiles = map[string][]byte{
	"compose.yaml":                        []byte("services:\n  engine:\n    image: example\n"),
	"ai-deploy.yaml":                      []byte("runtime:\n  engine: vllm\n"),
	"container-files/chat_template.jinja": []byte("{{ messages }}"),
}

func sha256Hex(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

// referenceOf is the reference the control plane would send for files.
func referenceOf(files map[string][]byte) *platformv1.DeploymentPlanReference {
	listed := make([]File, 0, len(files))
	message := &platformv1.DeploymentPlanReference{DeploymentPlanFormatVersion: FormatVersion}
	for relativePath, content := range files {
		listed = append(listed, File{RelativePath: relativePath, SHA256: sha256Hex(content)})
		message.Files = append(message.Files, &platformv1.DeploymentPlanFile{
			RelativePath: relativePath,
			SizeBytes:    uint64(len(content)),
			Sha256:       sha256Hex(content),
		})
	}
	message.DeploymentPlanDigest = TreeDigest(listed)
	return message
}

func mustReference(t *testing.T, files map[string][]byte) Reference {
	t.Helper()
	reference, err := ReferenceFromProtobuf(referenceOf(files))
	if err != nil {
		t.Fatal(err)
	}
	return reference
}

// fetch runs one whole download of a file into the store.
func fetch(t *testing.T, store *Store, reference Reference, relativePath string, content []byte) error {
	t.Helper()
	download, err := store.BeginDownload(reference.Digest, relativePath, uint64(len(content)), sha256Hex(content))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := download.Write(content[download.Offset():]); err != nil {
		_ = download.Close()
		return err
	}
	_, _, err = download.Commit()
	return err
}

func TestTheTreeDigestIsTheControlPlanesDigest(t *testing.T) {
	// The value tree_digest.py computes for these two files:
	// {"a.txt": b"a", "b/c.txt": b"c"}.
	files := []File{
		{RelativePath: "b/c.txt", SHA256: sha256Hex([]byte("c"))},
		{RelativePath: "a.txt", SHA256: sha256Hex([]byte("a"))},
	}
	manual := sha256.New()
	for _, line := range []string{
		"a.txt\x00" + sha256Hex([]byte("a")) + "\n",
		"b/c.txt\x00" + sha256Hex([]byte("c")) + "\n",
	} {
		manual.Write([]byte(line))
	}
	want := "tree-" + hex.EncodeToString(manual.Sum(nil))
	if got := TreeDigest(files); got != want {
		t.Fatalf("TreeDigest = %s, want %s", got, want)
	}
}

func TestAReferenceIsCheckedBeforeAnythingIsFetched(t *testing.T) {
	valid := referenceOf(planFiles)
	cases := map[string]struct {
		mutate func(*platformv1.DeploymentPlanReference)
		want   string
	}{
		"digest shape": {
			func(r *platformv1.DeploymentPlanReference) { r.DeploymentPlanDigest = "sha256-abc" },
			"is not tree- followed by a lowercase hex SHA-256",
		},
		"format version": {
			func(r *platformv1.DeploymentPlanReference) {
				r.DeploymentPlanFormatVersion = FormatVersion + 1
			},
			fmt.Sprintf("is format version %d; this inference node runs format versions 4", FormatVersion+1),
		},
		// A format of an earlier major is refused with the reason: release 5
		// runs the formats of release 5 only, and the model is deployed again.
		"format version 3": {
			func(r *platformv1.DeploymentPlanReference) { r.DeploymentPlanFormatVersion = 3 },
			"is format version 3; this inference node runs format versions 4",
		},
		"no files": {
			func(r *platformv1.DeploymentPlanReference) { r.Files = nil },
			"lists no files",
		},
		"escaping path": {
			func(r *platformv1.DeploymentPlanReference) { r.Files[0].RelativePath = "../etc/passwd" },
			"is not a plain relative path",
		},
		"absolute path": {
			func(r *platformv1.DeploymentPlanReference) { r.Files[0].RelativePath = "/etc/passwd" },
			"is not a plain relative path",
		},
		"duplicate path": {
			func(r *platformv1.DeploymentPlanReference) { r.Files[1].RelativePath = r.Files[0].RelativePath },
			"twice",
		},
		"bad sha": {
			func(r *platformv1.DeploymentPlanReference) { r.Files[0].Sha256 = "XYZ" },
			"is not a lowercase hex SHA-256",
		},
		"list does not add up": {
			func(r *platformv1.DeploymentPlanReference) { r.Files[0].Sha256 = strings.Repeat("0", 64) },
			"the file list does not belong to the plan it names",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			reference := referenceOf(planFiles)
			slices.SortFunc(reference.Files, func(a, b *platformv1.DeploymentPlanFile) int {
				return strings.Compare(a.RelativePath, b.RelativePath)
			})
			testCase.mutate(reference)
			_, err := ReferenceFromProtobuf(reference)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want it to contain %q", err, testCase.want)
			}
		})
	}
	if _, err := ReferenceFromProtobuf(valid); err != nil {
		t.Fatalf("a valid reference was refused: %v", err)
	}
}

func TestAPlanIsHeldOnlyOnceEveryFileIsVerified(t *testing.T) {
	store := NewStore(t.TempDir())
	reference := mustReference(t, planFiles)

	readiness, err := store.Promote(reference)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Held || !strings.Contains(readiness.Waiting, "waiting for 3 of 3 files") {
		t.Fatalf("readiness = %+v", readiness)
	}
	if err := fetch(t, store, reference, "compose.yaml", planFiles["compose.yaml"]); err != nil {
		t.Fatal(err)
	}
	if digests, _ := store.HeldDigests(); len(digests) != 0 {
		t.Fatalf("a partly fetched plan is reported held: %v", digests)
	}
	readiness, err = store.Promote(reference)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Held || !strings.Contains(readiness.Waiting, `"ai-deploy.yaml", "container-files/chat_template.jinja"`) {
		t.Fatalf("readiness = %+v", readiness)
	}
	for _, relativePath := range []string{"ai-deploy.yaml", "container-files/chat_template.jinja"} {
		if err := fetch(t, store, reference, relativePath, planFiles[relativePath]); err != nil {
			t.Fatal(err)
		}
	}
	readiness, err = store.Promote(reference)
	if err != nil {
		t.Fatal(err)
	}
	if !readiness.Held {
		t.Fatalf("readiness = %+v", readiness)
	}
	digests, err := store.HeldDigests()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(digests, []string{reference.Digest}) {
		t.Fatalf("HeldDigests = %v", digests)
	}
	content, err := os.ReadFile(filepath.Join(store.PlanDirectory(reference.Digest), "container-files", "chat_template.jinja"))
	if err != nil || string(content) != string(planFiles["container-files/chat_template.jinja"]) {
		t.Fatalf("container file content = %q, %v", content, err)
	}
	held, err := store.HeldFile(reference.Digest, "compose.yaml",
		uint64(len(planFiles["compose.yaml"])), sha256Hex(planFiles["compose.yaml"]))
	if err != nil || !held {
		t.Fatalf("HeldFile = %v, %v", held, err)
	}
}

// TestAHeldPlanIsReadableByTheGroupAndNoOneElse: a replica's container reads
// its plan's container-files through a read-only mount as whatever user its
// image runs as, with the reader group the deployment plan directory hands
// down; so every directory of a held plan is 0750 and every file 0640, and
// nothing is readable by every user.
func TestAHeldPlanIsReadableByTheGroupAndNoOneElse(t *testing.T) {
	store := NewStore(t.TempDir())
	reference := mustReference(t, planFiles)
	for relativePath, content := range planFiles {
		if err := fetch(t, store, reference, relativePath, content); err != nil {
			t.Fatal(err)
		}
	}
	if readiness, err := store.Promote(reference); err != nil || !readiness.Held {
		t.Fatalf("readiness = %+v, %v", readiness, err)
	}
	seen := 0
	err := filepath.WalkDir(store.PlanDirectory(reference.Digest), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		want := os.FileMode(0o640)
		if entry.IsDir() {
			want = 0o750
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %04o, want %04o", path, info.Mode().Perm(), want)
		}
		seen++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != 5 { // the plan directory, container-files and the three files
		t.Fatalf("walked %d paths, want 5", seen)
	}
}

func TestBytesThatDifferFromTheAnnouncementAreNeverKept(t *testing.T) {
	store := NewStore(t.TempDir())
	reference := mustReference(t, planFiles)
	content := planFiles["compose.yaml"]
	download, err := store.BeginDownload(reference.Digest, "compose.yaml", uint64(len(content)), sha256Hex(content))
	if err != nil {
		t.Fatal(err)
	}
	tampered := slices.Clone(content)
	tampered[0] = 'X'
	if _, err := download.Write(tampered); err != nil {
		t.Fatal(err)
	}
	_, _, err = download.Commit()
	var mismatch *FileMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("Commit error = %v, want a FileMismatchError", err)
	}
	if !strings.Contains(err.Error(), "so the bytes were deleted") {
		t.Fatalf("message = %q", err.Error())
	}
	// Nothing is left: the next attempt starts at zero.
	download, err = store.BeginDownload(reference.Digest, "compose.yaml", uint64(len(content)), sha256Hex(content))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = download.Close() }()
	if download.Offset() != 0 {
		t.Fatalf("offset after a mismatch = %d, want 0", download.Offset())
	}
}

func TestMoreBytesThanAnnouncedAreRefusedBeforeTheyAreWritten(t *testing.T) {
	store := NewStore(t.TempDir())
	reference := mustReference(t, planFiles)
	download, err := store.BeginDownload(reference.Digest, "compose.yaml", 3, sha256Hex([]byte("abc")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = download.Close() }()
	if _, err := download.Write([]byte("abcd")); err == nil ||
		!strings.Contains(err.Error(), "more than the 3 bytes it announced") {
		t.Fatalf("Write error = %v", err)
	}
	if download.Offset() != 0 {
		t.Fatalf("offset = %d", download.Offset())
	}
}

func TestAnInterruptedFetchResumesAtTheBytesItHolds(t *testing.T) {
	store := NewStore(t.TempDir())
	reference := mustReference(t, planFiles)
	content := planFiles["compose.yaml"]
	first, err := store.BeginDownload(reference.Digest, "compose.yaml", uint64(len(content)), sha256Hex(content))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Write(content[:10]); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := store.BeginDownload(reference.Digest, "compose.yaml", uint64(len(content)), sha256Hex(content))
	if err != nil {
		t.Fatal(err)
	}
	if second.Offset() != 10 {
		t.Fatalf("resumed at %d, want 10", second.Offset())
	}
	if _, err := second.Write(content[10:]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := second.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestAHeldPlanThatChangedOnDiskIsFetchedAgain(t *testing.T) {
	store := NewStore(t.TempDir())
	reference := mustReference(t, planFiles)
	for relativePath, content := range planFiles {
		if err := fetch(t, store, reference, relativePath, content); err != nil {
			t.Fatal(err)
		}
	}
	if readiness, err := store.Promote(reference); err != nil || !readiness.Held {
		t.Fatalf("Promote = %+v, %v", readiness, err)
	}
	composePath := filepath.Join(store.PlanDirectory(reference.Digest), "compose.yaml")
	if err := os.WriteFile(composePath, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	readiness, err := store.Promote(reference)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Held || !strings.Contains(readiness.Waiting, `failed verification ("compose.yaml" is 13 bytes`) {
		t.Fatalf("readiness = %+v", readiness)
	}
	if digests, _ := store.HeldDigests(); len(digests) != 0 {
		t.Fatalf("a plan that failed verification is still reported held: %v", digests)
	}
}

func TestANodeWithoutPlansHoldsNone(t *testing.T) {
	digests, err := NewStore(t.TempDir()).HeldDigests()
	if err != nil || digests != nil {
		t.Fatalf("HeldDigests = %v, %v", digests, err)
	}
}

func TestAHeldFileIsReadOnlyWhileItIsTheListedFile(t *testing.T) {
	store := NewStore(t.TempDir())
	reference := mustReference(t, planFiles)
	for relativePath, content := range planFiles {
		if err := fetch(t, store, reference, relativePath, content); err != nil {
			t.Fatal(err)
		}
	}
	if readiness, err := store.Promote(reference); err != nil || !readiness.Held {
		t.Fatalf("Promote = %+v, %v", readiness, err)
	}
	content, err := store.ReadFile(reference, "compose.yaml")
	if err != nil || string(content) != string(planFiles["compose.yaml"]) {
		t.Fatalf("ReadFile = %q, %v", content, err)
	}
	if _, err := store.ReadFile(reference, "missing.yaml"); err == nil ||
		!strings.Contains(err.Error(), `has no file "missing.yaml"`) {
		t.Fatalf("ReadFile of an unlisted file = %v", err)
	}
	composePath := filepath.Join(store.PlanDirectory(reference.Digest), "compose.yaml")
	if err := os.WriteFile(composePath, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadFile(reference, "compose.yaml"); err == nil ||
		!strings.Contains(err.Error(), "is 13 bytes with SHA-256") {
		t.Fatalf("ReadFile of a changed file = %v", err)
	}
	if err := os.Remove(composePath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadFile(reference, "compose.yaml"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFile of a deleted file = %v", err)
	}
}

func TestAWaitingPlanNamesWhyAFileCouldNotBeFetched(t *testing.T) {
	// A plan file the node could not fetch is not only missing: the replica
	// waiting for it says why, so an operator is never left with "waiting
	// for 2 of 2 files" while every fetch fails the same way.
	store := NewStore(t.TempDir())
	reference := mustReference(t, planFiles)
	reason := "The certificate presented by 192.0.2.10:443 does not name 192.0.2.10"

	store.RecordFetchFailure(reference.Digest, "compose.yaml", reason)
	readiness, err := store.Promote(reference)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Held || !strings.Contains(readiness.Waiting, `the last attempt to fetch "compose.yaml" failed: `+reason) {
		t.Fatalf("readiness = %+v", readiness)
	}

	// The file arrives: its failure is forgotten, and nothing names it again.
	if err := fetch(t, store, reference, "compose.yaml", planFiles["compose.yaml"]); err != nil {
		t.Fatal(err)
	}
	readiness, err = store.Promote(reference)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readiness.Waiting, reason) {
		t.Fatalf("a fetched file still carries its old failure: %+v", readiness)
	}
}

// TestEveryFormatOfThisMajorIsRun: a node runs every deployment plan format in
// SupportedFormatVersions, so an update within the major never refuses a plan
// an earlier release of it rendered, and FormatVersion is the newest of them.
func TestEveryFormatOfThisMajorIsRun(t *testing.T) {
	if len(SupportedFormatVersions) == 0 || SupportedFormatVersions[len(SupportedFormatVersions)-1] != FormatVersion {
		t.Fatalf("SupportedFormatVersions = %v, want the newest replica plan format %d last", SupportedFormatVersions, FormatVersion)
	}
	for _, formatVersion := range []uint32{mountedEnvFilesFormatVersion, JobFormatVersion, JobMountsFormatVersion} {
		if !slices.Contains(SupportedFormatVersions, formatVersion) {
			t.Fatalf("SupportedFormatVersions = %v lacks the format %d", SupportedFormatVersions, formatVersion)
		}
	}
	if !slices.IsSorted(SupportedFormatVersions) {
		t.Fatalf("SupportedFormatVersions = %v, want ascending", SupportedFormatVersions)
	}
	for _, formatVersion := range SupportedFormatVersions {
		message := referenceOf(map[string][]byte{"compose.yaml": []byte("services: {}\n")})
		message.DeploymentPlanFormatVersion = formatVersion
		if _, err := ReferenceFromProtobuf(message); err != nil {
			t.Fatalf("format %d: %v, want it run", formatVersion, err)
		}
	}
}
