package main

import "testing"

// TestADevelopmentCheckoutRefusesEachPinnedReleaseOnce: the pin rides every
// later desired state revision, so the refusal is told once per pinned
// release, and again when the operator pins a different one.
func TestADevelopmentCheckoutRefusesEachPinnedReleaseOnce(t *testing.T) {
	refusals := &refusedPins{}
	for index, want := range []struct {
		version string
		refuse  bool
	}{
		{"3.2.0-rc.7", true},
		{"3.2.0-rc.7", false},
		{"3.2.0-rc.8", true},
		{"3.2.0-rc.7", true},
	} {
		if got := refusals.refuseOnce(want.version); got != want.refuse {
			t.Fatalf("step %d: refuseOnce(%s) = %v, want %v", index, want.version, got, want.refuse)
		}
	}
}
