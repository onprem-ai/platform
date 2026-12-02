package errorreports

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestZipPackageProducesADeterministicArchive(t *testing.T) {
	dir := t.TempDir()
	// A package with files that sort in a specific order.
	files := map[string]string{
		"timeline.json":        `{"events":[]}`,
		"log_tail.txt":         "log line\n",
		"metrics_history.prom": "metric 1\n",
		"sub/state.json":       "{}",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	destination := filepath.Join(t.TempDir(), "package.zip")
	if err := ZipPackage(dir, destination); err != nil {
		t.Fatalf("ZipPackage() error = %v", err)
	}

	// Read the archive back.
	reader, err := zip.OpenReader(destination)
	if err != nil {
		t.Fatalf("could not open the archive: %v", err)
	}
	// Read-only zip reader; nothing actionable on close.
	defer func() { _ = reader.Close() }()

	// Every file is present, with the right content.
	found := map[string]string{}
	for _, entry := range reader.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		file, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		content := make([]byte, entry.UncompressedSize64)
		read, _ := file.Read(content)
		_ = file.Close()
		found[entry.Name] = string(content[:read])
	}
	for name, content := range files {
		want := strings.ReplaceAll(name, "\\", "/")
		if got, ok := found[want]; !ok || got != content {
			t.Fatalf("archive entry %q = %q, want %q", want, got, content)
		}
	}
}

func TestZipPackageIsDeterministic(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Two zips of the same package have the same entry order.
	dest1 := filepath.Join(t.TempDir(), "one.zip")
	dest2 := filepath.Join(t.TempDir(), "two.zip")
	if err := ZipPackage(dir, dest1); err != nil {
		t.Fatal(err)
	}
	if err := ZipPackage(dir, dest2); err != nil {
		t.Fatal(err)
	}

	names := func(path string) []string {
		reader, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		// Read-only zip reader; nothing actionable on close.
		defer func() { _ = reader.Close() }()
		var result []string
		for _, entry := range reader.File {
			if !entry.FileInfo().IsDir() {
				result = append(result, entry.Name)
			}
		}
		return result
	}
	first, second := names(dest1), names(dest2)
	if len(first) != len(second) {
		t.Fatalf("entry counts differ: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("entry order differs at %d: %q vs %q", i, first[i], second[i])
		}
	}
	if first[0] != "a.txt" || first[1] != "b.txt" {
		t.Fatalf("entries not sorted: %v", first)
	}
}

func TestZipPackageSkipsSymlinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "real.txt"), []byte("real"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A symlink inside the package pointing outside it.
	outside := filepath.Join(t.TempDir(), "outside-secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Skip("symlinks not available")
	}

	destination := filepath.Join(t.TempDir(), "package.zip")
	if err := ZipPackage(dir, destination); err != nil {
		t.Fatalf("ZipPackage() error = %v", err)
	}
	reader, err := zip.OpenReader(destination)
	if err != nil {
		t.Fatal(err)
	}
	// Read-only zip reader; nothing actionable on close.
	defer func() { _ = reader.Close() }()
	for _, entry := range reader.File {
		if entry.Name == "link.txt" {
			t.Fatal("the symlink was included; want it skipped")
		}
		if strings.Contains(entry.Name, "outside") {
			t.Fatalf("the symlink target was included: %q", entry.Name)
		}
	}
}

// TestZipPackageRefusesAMissingPackageDirectory pins the defect this change
// fixes: the walk swallowed the root's own error, so a package directory
// that was evicted, removed, or made unreadable between listing and zipping
// produced a valid zero-entry archive and a nil error -- and both callers
// (the CLI export and the control-plane upload) delivered an empty package
// as though it were the report. The missing root is now the complete,
// actionable error.
func TestZipPackageRefusesAMissingPackageDirectory(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "evicted-package")
	destination := filepath.Join(t.TempDir(), "package.zip")

	err := ZipPackage(missing, destination)
	if err == nil {
		t.Fatal("ZipPackage() of a missing package directory = nil error, want the complete refusal")
	}
	if !strings.Contains(err.Error(), "evicted-package") {
		t.Fatalf("the refusal = %v, want it to name the missing package directory", err)
	}
}
