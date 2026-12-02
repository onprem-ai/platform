package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTheUpdateJobRefusesAMissingTrustBundleWithTheReason pins that the
// update job stops before any connection when the shared trust bundle is not
// there, and names the file, the reason and the fix in the operator layout;
// a readable, non-empty bundle passes.
func TestTheUpdateJobRefusesAMissingTrustBundleWithTheReason(t *testing.T) {
	directory := t.TempDir()
	present := filepath.Join(directory, "ca-bundle.pem")
	if err := os.WriteFile(present, []byte("___probe___ roots\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(directory, "empty.pem")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if refusal := updateJobTrustBundleRefusal(present); refusal != nil {
		t.Fatalf("a present bundle is refused: %s", refusal.Render())
	}
	for name, testCase := range map[string]struct{ file, cause string }{
		"not set": {"", "SSL_CERT_FILE is not set"},
		"missing": {filepath.Join(directory, "absent.pem"), "absent.pem cannot be read: "},
		"empty":   {empty, "empty.pem is empty."},
	} {
		t.Run(name, func(t *testing.T) {
			refusal := updateJobTrustBundleRefusal(testCase.file)
			if refusal == nil {
				t.Fatal("no refusal")
			}
			rendered := refusal.Render()
			for _, want := range []string{testCase.cause, "Cause:", "Fix:", "sudo onprem-ai-ctl restart"} {
				if !strings.Contains(rendered, want) {
					t.Errorf("the refusal misses %q:\n%s", want, rendered)
				}
			}
		})
	}
}
