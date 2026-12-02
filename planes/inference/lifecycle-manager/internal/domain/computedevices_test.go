package domain

import (
	"testing"
)

func TestCanonicalizeID(t *testing.T) {
	cases := map[string]string{
		"NVIDIA RTX PRO 6000":   "nvidia-rtx-pro-6000",
		"  padded  ":            "padded",
		"with--double--hyphens": "with-double-hyphens",
		"UPPER_lower 123":       "upper-lower-123",
		"trailing---":           "trailing",
		"---leading":            "leading",
		"---both---":            "both",
		"":                      "",
		"!!!":                   "",
	}
	for input, want := range cases {
		if got := CanonicalizeID(input); got != want {
			t.Fatalf("CanonicalizeID(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestToComputeDeviceStampsTheResolvedIdentity(t *testing.T) {
	kind := ComputeDeviceKindGPU
	vendor := "nvidia"
	observation := ComputeDeviceObservation{
		Kind:     &kind,
		Vendor:   &vendor,
		Provider: "nvidia",
	}

	// A self-identifying observation keeps its own id.
	selfID := "GPU-abc"
	observation.ComputeDeviceID = &selfID
	device := observation.ToComputeDevice("resolved-id")
	if device.ComputeDeviceID != "GPU-abc" {
		t.Fatalf("identity = %q, want the observation's own GPU-abc", device.ComputeDeviceID)
	}

	// An observation without its own id takes the resolver's answer.
	observation.ComputeDeviceID = nil
	device = observation.ToComputeDevice("resolved-id")
	if device.ComputeDeviceID != "resolved-id" {
		t.Fatalf("identity = %q, want resolved-id", device.ComputeDeviceID)
	}

	// Every field crosses.
	if device.Kind == nil || *device.Kind != ComputeDeviceKindGPU {
		t.Fatal("kind was not carried")
	}
	if device.Vendor == nil || *device.Vendor != "nvidia" {
		t.Fatal("vendor was not carried")
	}
	if device.Provider != "nvidia" {
		t.Fatal("provider was not carried")
	}
}

func TestEnvironmentTypeValues(t *testing.T) {
	if EnvironmentTypePhysical != "physical" {
		t.Fatalf("physical = %q", EnvironmentTypePhysical)
	}
	if EnvironmentTypeVirtualMachine != "virtual-machine" {
		t.Fatalf("virtual-machine = %q", EnvironmentTypeVirtualMachine)
	}
	if EnvironmentTypeContainer != "container" {
		t.Fatalf("container = %q", EnvironmentTypeContainer)
	}
}
