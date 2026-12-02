package containers

import (
	"reflect"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// gpuRequestDevice builds one GPU compute device from an id and a vendor.
func gpuRequestDevice(computeDeviceID, vendor string) domain.ComputeDevice {
	kind := domain.ComputeDeviceKindGPU
	providerDeviceID := computeDeviceID
	return domain.ComputeDevice{
		ComputeDeviceID:  computeDeviceID,
		Kind:             &kind,
		Vendor:           &vendor,
		ProviderDeviceID: &providerDeviceID,
	}
}

// TestNvidiaWithRegisteredRuntimeUsesTheNvidiaDriverRequest pins the
// registered-runtime route.
func TestNvidiaWithRegisteredRuntimeUsesTheNvidiaDriverRequest(t *testing.T) {
	mapping, err := GPUDeviceMappingFor(
		[]domain.ComputeDevice{gpuRequestDevice("GPU-1", "nvidia"), gpuRequestDevice("GPU-2", "nvidia")},
		decodeDaemonFacts(map[string]any{"Runtimes": map[string]any{"nvidia": map[string]any{}}}),
	)
	hostConfig, markers := mapping.requests, mapping.markers
	if err != nil {
		t.Fatalf("GPUDeviceMappingFor() error = %v", err)
	}
	if hostConfig["Runtime"] != "nvidia" {
		t.Fatalf("Runtime = %v, want nvidia", hostConfig["Runtime"])
	}
	wantRequests := []any{map[string]any{
		"Driver":       "nvidia",
		"DeviceIDs":    []string{"GPU-1", "GPU-2"},
		"Capabilities": []any{[]any{"gpu"}},
	}}
	if !equalAny(hostConfig["DeviceRequests"], wantRequests) {
		t.Fatalf("DeviceRequests = %#v, want %#v", hostConfig["DeviceRequests"], wantRequests)
	}
	if len(markers) != 1 || markers[0] != "/dev/nvidia" {
		t.Fatalf("markers = %v, want [/dev/nvidia]", markers)
	}
}

// TestNvidiaWithoutRegisteredRuntimeUsesCDI pins the CDI route.
func TestNvidiaWithoutRegisteredRuntimeUsesCDI(t *testing.T) {
	mapping, err := GPUDeviceMappingFor(
		[]domain.ComputeDevice{gpuRequestDevice("GPU-1", "nvidia")},
		decodeDaemonFacts(map[string]any{"Runtimes": map[string]any{}}),
	)
	hostConfig := mapping.requests
	if err != nil {
		t.Fatalf("GPUDeviceMappingFor() error = %v", err)
	}
	wantRequests := []any{map[string]any{
		"Driver":    "cdi",
		"DeviceIDs": []string{"nvidia.com/gpu=GPU-1"},
	}}
	if !equalAny(hostConfig["DeviceRequests"], wantRequests) {
		t.Fatalf("DeviceRequests = %#v, want %#v", hostConfig["DeviceRequests"], wantRequests)
	}
	if _, hasRuntime := hostConfig["Runtime"]; hasRuntime {
		t.Fatalf("Runtime = %v, want unset on the CDI route", hostConfig["Runtime"])
	}
}

// TestNoGPUsMeansAnEmptyHostConfig pins the no-GPU case.
func TestNoGPUsMeansAnEmptyHostConfig(t *testing.T) {
	mapping, err := GPUDeviceMappingFor(nil, decodeDaemonFacts(map[string]any{
		"Runtimes": map[string]any{"nvidia": map[string]any{}},
	}))
	hostConfig, markers := mapping.requests, mapping.markers
	if err != nil {
		t.Fatalf("GPUDeviceMappingFor() error = %v", err)
	}
	if len(hostConfig) != 0 || len(markers) != 0 {
		t.Fatalf("hostConfig = %v, markers = %v, want both empty", hostConfig, markers)
	}
}

// TestUnknownVendorsAreRefusedByName pins the refusal case.
func TestUnknownVendorsAreRefusedByName(t *testing.T) {
	_, err := GPUDeviceMappingFor(
		[]domain.ComputeDevice{gpuRequestDevice("X-1", "intel")},
		decodeDaemonFacts(map[string]any{}),
	)
	if err == nil {
		t.Fatal("an unknown vendor must be refused")
	}
	if !strings.Contains(err.Error(), "intel") {
		t.Fatalf("error = %q, want the vendor named", err.Error())
	}
}

// TestAMDUsesTheDeviceNodeRoute covers the AMD branch the other cases
// leave uncovered (the route exists in production).
func TestAMDUsesTheDeviceNodeRoute(t *testing.T) {
	mapping, err := GPUDeviceMappingFor(
		[]domain.ComputeDevice{gpuRequestDevice("GPU-amd-1", "amd")},
		decodeDaemonFacts(map[string]any{}),
	)
	hostConfig, markers := mapping.requests, mapping.markers
	if err != nil {
		t.Fatalf("GPUDeviceMappingFor() error = %v", err)
	}
	wantDevices := []any{
		map[string]any{"PathOnHost": "/dev/kfd", "PathInContainer": "/dev/kfd", "CgroupPermissions": "rwm"},
		map[string]any{"PathOnHost": "/dev/dri", "PathInContainer": "/dev/dri", "CgroupPermissions": "rwm"},
	}
	if !equalAny(hostConfig["Devices"], wantDevices) {
		t.Fatalf("Devices = %#v, want %#v", hostConfig["Devices"], wantDevices)
	}
	if len(markers) != 2 || markers[0] != "/dev/kfd" || markers[1] != "/dev/dri/" {
		t.Fatalf("markers = %v, want [/dev/kfd /dev/dri/]", markers)
	}
}

func equalAny(got, want any) bool {
	return reflect.DeepEqual(got, want)
}

// TestGPUDeviceMappingRefusesAGPUWithoutAVendor pins the review's
// silent-pass finding: a GPU whose inventory carries no vendor once
// entered neither the vendor set nor the unknown-vendor refusal — it was
// silently not attached and every check reading the same inventory passed
// it, the exact shape of a workload that runs CPU-only with no
// operator-visible reason. The refusal names the count and the defect
// classification now.
func TestGPUDeviceMappingRefusesAGPUWithoutAVendor(t *testing.T) {
	good := gpuRequestDevice("GPU-1", "nvidia")
	kind := domain.ComputeDeviceKindGPU
	providerDeviceID := "GPU-2"
	vendorless := domain.ComputeDevice{
		ComputeDeviceID:  "GPU-2",
		Kind:             &kind,
		Vendor:           nil,
		ProviderDeviceID: &providerDeviceID,
	}

	_, err := GPUDeviceMappingFor([]domain.ComputeDevice{good, vendorless}, DaemonFacts{})
	if err == nil {
		t.Fatal("a GPU without a vendor was accepted; it would be silently not attached while every check passed")
	}
	if !strings.Contains(err.Error(), "1 GPU(s) without a vendor") ||
		!strings.Contains(err.Error(), "defect in the node's own GPU inventory") {
		t.Fatalf("the refusal = %v, want the count and the defect classification", err)
	}
}
