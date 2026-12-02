package version

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// TestStableReleaseVersionIsTheDeclaredRelease keeps the copy equal to VERSION.toml, so a
// release that bumped one and not the other fails here instead of shipping a
// program that names the wrong release.
func TestStableReleaseVersionIsTheDeclaredRelease(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "VERSION.toml"))
	if err != nil {
		t.Fatalf("could not read the declared release VERSION.toml: %v", err)
	}
	match := regexp.MustCompile(`(?m)^version = "([0-9]+\.[0-9]+\.[0-9]+)"$`).FindSubmatch(content)
	if match == nil {
		t.Fatal(`VERSION.toml has no version = "X.Y.Z" line`)
	}
	if declared := string(match[1]); StableReleaseVersion != declared {
		t.Fatalf("onprem-ai-ctl's StableReleaseVersion is %q, the declared release in VERSION.toml is %q; release/release.sh bumps both together", StableReleaseVersion, declared)
	}
}
