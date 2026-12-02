package reconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

func gpuDevices() []computeDeviceForGPU {
	return []computeDeviceForGPU{
		{ComputeDeviceID: "dev-1", ProviderDeviceID: "GPU-abc"},
		{ComputeDeviceID: "dev-2", ProviderDeviceID: "GPU-def"},
	}
}

func TestResolveGPUDevicesEmptyRequestReturnsEmpty(t *testing.T) {
	devices, err := resolveGPUDevices("r", nil, gpuDevices())
	if err != nil || len(devices) != 0 {
		t.Fatalf("devices = %v, err = %v; want empty, nil", devices, err)
	}
}

func TestResolveGPUDevicesResolvesRequestedUUIDs(t *testing.T) {
	devices, err := resolveGPUDevices("r", []string{"GPU-abc", "GPU-def"}, gpuDevices())
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if len(devices) != 2 {
		t.Fatalf("devices = %d", len(devices))
	}
	if gpuUUIDOf(devices[0]) != "GPU-abc" {
		t.Fatalf("first = %q", gpuUUIDOf(devices[0]))
	}
}

func TestResolveGPUDevicesRefusesDuplicates(t *testing.T) {
	_, err := resolveGPUDevices("r", []string{"GPU-abc", "GPU-abc"}, gpuDevices())
	if err == nil {
		t.Fatal("duplicates were accepted")
	}
	var invalid *specInvalidError
	ok := errors.As(err, &invalid)
	if !ok || invalid.Code != gpuUnavailableCode {
		t.Fatalf("error = %+v, want the gpu-unavailable code", err)
	}
	if !strings.Contains(invalid.Message, "GPU GPU-abc 2 times") {
		t.Fatalf("message = %q, want the count detail", invalid.Message)
	}
	if !strings.Contains(invalid.Message, "each GPU UUID may appear once") {
		t.Fatalf("message = %q", invalid.Message)
	}
}

func TestResolveGPUDevicesRefusesUnknownUUID(t *testing.T) {
	_, err := resolveGPUDevices("r", []string{"GPU-missing"}, gpuDevices())
	if err == nil {
		t.Fatal("an unknown UUID was accepted")
	}
	var invalid *specInvalidError
	ok := errors.As(err, &invalid)
	if !ok || invalid.Code != gpuUnavailableCode {
		t.Fatalf("error = %+v", err)
	}
	if !strings.Contains(invalid.Message, "which this inference node does not have") {
		t.Fatalf("message = %q", invalid.Message)
	}
	if !strings.Contains(invalid.Message, "GPU-abc") || !strings.Contains(invalid.Message, "GPU-def") {
		t.Fatalf("message = %q, want the available list", invalid.Message)
	}
}

// gpuHardwareSampleWithCapacity is a hardware sample whose one GPU
// (GPU-abc) carries the given VRAM capacity and used memory.
func gpuHardwareSampleWithCapacity(capacityBytes, used uint64) func(context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	providerDeviceID := "GPU-abc"
	return func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		return []domain.ComputeDevice{{
			ComputeDeviceID:  "GPU-abc",
			Kind:             &kind,
			Vendor:           &vendor,
			ProviderDeviceID: &providerDeviceID,
			Memory:           &domain.ComputeDeviceMemory{CapacityBytes: &capacityBytes},
		}}, []domain.ComputeDeviceTelemetry{{
			ComputeDeviceID: "GPU-abc",
			MemoryUsedBytes: &used,
		}}, nil
	}
}

func TestFormatGiB(t *testing.T) {
	// formatGiB always spells one decimal — the one spelling every
	// drain message uses.
	if got := formatGiB(80 * 1024 * 1024 * 1024); got != "80.0 GiB" {
		t.Fatalf("formatGiB(80 GiB) = %q, want 80.0 GiB", got)
	}
	if got := formatGiB(40 * 1024 * 1024 * 1024); got != "40.0 GiB" {
		t.Fatalf("formatGiB(40 GiB) = %q, want 40.0 GiB", got)
	}
	if got := formatGiB(0); got != "0.0 GiB" {
		t.Fatalf("formatGiB(0) = %q, want 0.0 GiB", got)
	}
	// A fractional value renders with one decimal.
	if got := formatGiB(int64(40.5 * 1024 * 1024 * 1024)); got != "40.5 GiB" {
		t.Fatalf("formatGiB(40.5 GiB) = %q, want 40.5 GiB", got)
	}
}
