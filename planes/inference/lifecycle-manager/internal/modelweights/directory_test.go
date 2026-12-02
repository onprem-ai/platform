package modelweights

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A node updated from a release before 5.6.0 finds its files in
// <data>/model-weights: they become <data>/cached-file-sets, every file kept.
func TestTheEarlierDefaultDirectoryIsRenamedWithItsFiles(t *testing.T) {
	data := t.TempDir()
	weights := filepath.Join(EarlierDefaultDirectory(data), "onprem-ai", "probe---model", "weights.bin")
	if err := os.MkdirAll(filepath.Dir(weights), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(weights, []byte("___probe___"), 0o600); err != nil {
		t.Fatal(err)
	}
	adoption, err := AdoptEarlierDefaultDirectory(data)
	if err != nil || adoption != EarlierDefaultRenamed {
		t.Fatalf("adoption = %v, err = %v", adoption, err)
	}
	moved := filepath.Join(DefaultDirectory(data), "onprem-ai", "probe---model", "weights.bin")
	if content, err := os.ReadFile(moved); err != nil || string(content) != "___probe___" {
		t.Fatalf("the file after the rename = %q (err %v)", content, err)
	}
	if _, err := os.Stat(EarlierDefaultDirectory(data)); !os.IsNotExist(err) {
		t.Fatalf("the earlier directory still exists: %v", err)
	}
	// A second start changes nothing.
	if adoption, err := AdoptEarlierDefaultDirectory(data); err != nil || adoption != EarlierDefaultNotFound {
		t.Fatalf("a second start: adoption = %v, err = %v", adoption, err)
	}
}

// A node that has the new directory already, or never had the old one,
// changes nothing; an old name that is a file stops the start with the reason.
func TestTheRenameTouchesNothingElse(t *testing.T) {
	both := t.TempDir()
	for _, directory := range []string{EarlierDefaultDirectory(both), DefaultDirectory(both)} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if adoption, err := AdoptEarlierDefaultDirectory(both); err != nil || adoption != EarlierDefaultNotFound {
		t.Fatalf("with both directories: adoption = %v, err = %v", adoption, err)
	}
	if adoption, err := AdoptEarlierDefaultDirectory(t.TempDir()); err != nil || adoption != EarlierDefaultNotFound {
		t.Fatalf("with neither: adoption = %v, err = %v", adoption, err)
	}
	file := t.TempDir()
	if err := os.WriteFile(EarlierDefaultDirectory(file), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AdoptEarlierDefaultDirectory(file); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("an earlier name that is a file: err = %v", err)
	}
}
