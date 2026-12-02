package telemetry

import (
	"context"
	"testing"
)

// The closed-collector refusals are operator-facing contract wording,
// deliberately capitalized and frozen; these tests pin them verbatim. The
// closed state has no production setter yet (the composition root builds
// one collector for the process's lifetime), so the tests set the field
// directly — the wording is pinned for the day a close path exists.
func TestInitializeOnAClosedCollectorRefusesWithThePinnedWording(t *testing.T) {
	collector := NewCollector(nil)
	collector.closed = true

	_, err := collector.Initialize(context.Background())
	if err == nil {
		t.Fatal("Initialize() on a closed collector = nil, want the refusal")
	}
	want := "Cannot initialize the inference-node telemetry collector: it was " +
		"already closed, so its hardware-provider registry may have shut " +
		"down its providers (e.g. NVML) and must not be probed again"
	if err.Error() != want {
		t.Fatalf("Initialize() error = %q, want the pinned wording %q", err.Error(), want)
	}
}

func TestCollectOnAClosedCollectorRefusesWithThePinnedWording(t *testing.T) {
	collector := NewCollector(nil)
	collector.closed = true

	_, _, err := collector.Collect(context.Background())
	if err == nil {
		t.Fatal("Collect() on a closed collector = nil, want the refusal")
	}
	want := "Cannot collect inference-node telemetry: the telemetry collector has already been closed"
	if err.Error() != want {
		t.Fatalf("Collect() error = %q, want the pinned wording %q", err.Error(), want)
	}
}
