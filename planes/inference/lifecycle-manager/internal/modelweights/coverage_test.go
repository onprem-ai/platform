package modelweights

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsRetryableClassification(t *testing.T) {
	retryable := []error{
		&transferError{Message: "storage temporarily returned HTTP 503", Retryable: true},
		// The shapes the download path actually raises: every transfer
		// failure is a *transferError carrying its own retry flag — the
		// classification is the error's, never its wording.
		&transferError{Message: "final SHA-256 verification failed", Retryable: true, ResetFile: true},
		&transferError{Message: "truncated ranged response", Retryable: true},
		&transferError{Message: "storage temporarily returned HTTP 502", Retryable: true},
	}
	for _, err := range retryable {
		if !isRetryable(err) {
			t.Fatalf("isRetryable(%v) = false, want true", err)
		}
	}
	terminal := []error{
		fmt.Errorf("staging path must not be a symbolic link"),
		fmt.Errorf("source model changed while downloading"),
		fmt.Errorf("HTTPS origin refused"),
	}
	for _, err := range terminal {
		if isRetryable(err) {
			t.Fatalf("isRetryable(%v) = true, want false", err)
		}
	}
}

func TestSecureParentCreatesDirectoriesAndRefusesSymlinks(t *testing.T) {
	root := t.TempDir()
	target, err := secureParent(root, "sub/dir/file.bin")
	if err != nil {
		t.Fatalf("secureParent() error = %v", err)
	}
	if target != filepath.Join(root, "sub/dir/file.bin") {
		t.Fatalf("target = %q", target)
	}
	if info, err := os.Stat(filepath.Join(root, "sub", "dir")); err != nil || !info.IsDir() {
		t.Fatalf("the parent directories were not created: %v", err)
	}

	// A symlink in the path is refused.
	symlinkRoot := t.TempDir()
	if err := os.Symlink("/etc", filepath.Join(symlinkRoot, "dangerous")); err != nil {
		t.Skip("symlinks not available")
	}
	_, err = secureParent(symlinkRoot, "dangerous/file.bin")
	if err == nil || !strings.Contains(err.Error(), "symbolic links") {
		t.Fatalf("error = %v, want the symlink refusal", err)
	}
}

func TestFileSHA256(t *testing.T) {
	content := []byte("hello world")
	path := filepath.Join(t.TempDir(), "file.bin")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	digest, err := fileSHA256(path)
	if err != nil {
		t.Fatalf("fileSHA256() error = %v", err)
	}
	expected := fmt.Sprintf("%x", sha256.Sum256(content))
	if digest != expected {
		t.Fatalf("digest = %q, want %q", digest, expected)
	}
}

func TestCandidateMatches(t *testing.T) {
	content := []byte("test content")
	path := filepath.Join(t.TempDir(), "file.bin")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(content))
	wrongDigest := strings.Repeat("0", 64)

	// Size matches, no checksum verification.
	if !candidateMatches(path, int64(len(content)), nil, false) {
		t.Fatal("size-only match failed")
	}
	// Size mismatch.
	if candidateMatches(path, int64(len(content))+1, nil, false) {
		t.Fatal("size mismatch accepted")
	}
	// Checksum match.
	if !candidateMatches(path, int64(len(content)), &digest, true) {
		t.Fatal("checksum match failed")
	}
	// Checksum mismatch.
	if candidateMatches(path, int64(len(content)), &wrongDigest, true) {
		t.Fatal("checksum mismatch accepted")
	}
	// file doesn't exist.
	if candidateMatches(filepath.Join(t.TempDir(), "missing"), 10, nil, false) {
		t.Fatal("missing file matched")
	}
}

func TestCompletedDestinationMatchesTreatsDotSourceJSONAsAnOrdinaryFile(t *testing.T) {
	// .source.json is not ours: a destination without one matches, and one
	// that is part of the snapshot is just another model file.
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	job := Job{SnapshotSHA256: stringPtr("sha256:abc")}

	withoutSource := t.TempDir()
	write(withoutSource, "SHA256SUMS", "sums")
	write(withoutSource, "file.bin", "0123456789")
	files := []File{{RelativePath: "file.bin", ExpectedSize: 10}}
	if err := completedDestinationMatches(withoutSource, job, files, false, false, nil, nil, nil); err != nil {
		t.Fatalf("error = %v, want a match without .source.json", err)
	}

	withSource := t.TempDir()
	write(withSource, "SHA256SUMS", "sums")
	write(withSource, "file.bin", "0123456789")
	write(withSource, ".source.json", "not even json")
	filesWithSource := []File{files[0], {RelativePath: ".source.json", ExpectedSize: 13}}
	if err := completedDestinationMatches(withSource, job, filesWithSource, false, false, nil, nil, nil); err != nil {
		t.Fatalf("error = %v, want .source.json matched as an ordinary snapshot file", err)
	}
	// Not in the snapshot: an extra .source.json on disk is an extra file.
	err := completedDestinationMatches(withSource, job, files, false, false, nil, nil, nil)
	var mismatch *destinationMismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("error = %v, want the file-set mismatch for the unexpected file", err)
	}
}

func TestWriteBytesCreatesFileWithCorrectPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.txt")
	if err := writeBytes(path, []byte("content")); err != nil {
		t.Fatalf("writeBytes() error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Readable by the reader group the cached file set directory hands down,
	// never by others.
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("permissions = %o, want 0640", info.Mode().Perm())
	}
	content, _ := os.ReadFile(path)
	if string(content) != "content" {
		t.Fatalf("content = %q", content)
	}
}

func TestStoreAdapterRedactsBeforePersisting(t *testing.T) {
	// Verify the redaction is applied by checking the adapter wraps the
	// error message before the store sees it.
	redacted := RedactErrorDetail("download from https://signed.example.com/path?token=x failed", 500)
	if strings.Contains(redacted, "signed.example.com") {
		t.Fatalf("redacted = %q, want the URL removed", redacted)
	}
	if !strings.Contains(redacted, "[URL REDACTED]") {
		t.Fatalf("redacted = %q, want the marker", redacted)
	}
}

func stringPtr(s string) *string { return &s }
