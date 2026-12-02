package hardware

import (
	"context"
	"strings"
	"testing"
)

func TestNotApplicableProviderStubsReportThroughTheRegistry(t *testing.T) {
	stubs := NotApplicableProviderStubs(PlatformLinux)
	// Linux hosts every provider except Apple Metal.
	if len(stubs) != 1 {
		t.Fatalf("the Linux stubs = %d providers, want the one (apple-metal)", len(stubs))
	}
	detection := stubs[0].Probe(context.Background())
	if detection.ProviderName != "apple-metal" ||
		detection.Overall != DetectionStatusNotApplicableOnPlatform {
		t.Fatalf("the stub's detection = %+v, want apple-metal not applicable", detection)
	}
	if detection.NotApplicableReason == "" || strings.Contains(detection.NotApplicableReason, "\u2014") {
		t.Fatalf("the stub's reason = %q, want the platform reason with no em dash", detection.NotApplicableReason)
	}
	// Discover and Sample answer nothing, and Close closes nothing.
	if observations, err := stubs[0].Discover(context.Background(), detection); err != nil || observations != nil {
		t.Fatalf("the stub's Discover = %v, %v", observations, err)
	}
	if _, _, err := stubs[0].Sample(context.Background(), detection); err != nil {
		t.Fatalf("the stub's Sample errored: %v", err)
	}
	if err := stubs[0].Close(context.Background()); err != nil {
		t.Fatalf("the stub's Close errored: %v", err)
	}
}
