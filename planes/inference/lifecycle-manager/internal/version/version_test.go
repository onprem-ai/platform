package version

import (
	"regexp"
	"testing"
)

func TestComponentIdentity(t *testing.T) {
	if ComponentName != "lifecycle manager" {
		t.Fatalf("component name = %q, want %q", ComponentName, "lifecycle manager")
	}
}

func TestReleaseIdentityFormat(t *testing.T) {
	// The release script (release/release.sh) parses the
	// StableReleaseVersion constant as one quoted X.Y.Z line in internal/version/version.go
	// and bumps it in place; the format is therefore a contract between the
	// constant and the script, asserted here so a hand edit that breaks the
	// parse fails here first.
	releaseIdentity := regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	if !releaseIdentity.MatchString(StableReleaseVersion) {
		t.Fatalf("StableReleaseVersion = %q, want a plain X.Y.Z release identity (no rc suffix, no build metadata)", StableReleaseVersion)
	}
}
