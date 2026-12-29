package main

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/version"
)

// The Context line is read on the machine itself, and a fact that could not
// be read is said, never left out: support reads the line as it was copied.
func TestTheContextLineNamesTheBuildTheSystemAndTheUser(t *testing.T) {
	line := failureContext("semanage-missing", time.Date(2026, 12, 29, 9, 0, 12, 0, time.FixedZone("CET", 3600)), machineFacts())

	if !strings.HasPrefix(line, "semanage-missing, 2026-12-29 08:00:12 UTC, onprem-ai-ctl "+version.StableReleaseVersion) {
		t.Errorf("the line does not start with the code, the moment in UTC and the build: %q", line)
	}
	for _, want := range []string{" " + runtime.GOARCH + ", ", ", as "} {
		if !strings.Contains(line, want) {
			t.Errorf("the line lacks %q: %q", want, line)
		}
	}
	if runtime.GOOS == "linux" && !strings.Contains(line, ", SELinux ") {
		t.Errorf("a Linux machine's line does not say its SELinux mode: %q", line)
	}
	t.Log(line)
	if strings.Contains(line, "\n") {
		t.Errorf("the line is more than one line: %q", line)
	}
}
