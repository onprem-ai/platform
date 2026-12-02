// The NVIDIA detection chain's tests: the four gates and the
// exact result matrix of docs/architecture/hardware-detection.md — every row an operator can land on, with the
// capability states and the operator-facing reasons each row must carry.
// The gates run through their seams (the vendor scan, the shared Docker
// runtime probe, the DCGM availability probe) so no test depends on this
// machine's real hardware, and the driver gate runs through the fake NVML
// binding with the nvidia-smi fallback faked absent or answering.

package nvidia

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// fakePresence is gate 1's canned answer: the PCI devices the scan "found".
func fakePresence(found bool, devices ...hardware.PciDeviceObservation) hardware.Presence {
	presence := hardware.Presence{Devices: devices}
	if found {
		presence.Found = true
		if len(devices) == 0 {
			presence.Sources = []string{"device-nodes"}
		} else {
			presence.Sources = []string{"pci-scan"}
		}
	}
	return presence
}

// availableDockerProbe is gate 3's passing answer: the shared probe's
// container-class verdict over the vendor's devices.
func availableDockerProbe([]domain.ComputeDevice) containers.ProbeResult {
	return containers.ProbeResult{
		ExecutionClass:      containers.ExecutionClassContainer,
		NodeStatus:          containers.NodeStatusAvailable,
		DockerServerVersion: "27.5.1",
	}
}

// failedDockerProbe is gate 3's failing answer: the shared probe's verdict
// with the NVIDIA-container-runtime reason and its Docker-owned message.
func failedDockerProbe([]domain.ComputeDevice) containers.ProbeResult {
	return containers.ProbeResult{
		ExecutionClass: containers.ExecutionClassDirectProcess,
		NodeStatus:     containers.NodeStatusMisconfigured,
		ReasonCode:     containers.ReasonNvidiaRuntimeNotRegistered,
		Message:        "node reports NVIDIA GPUs but the daemon registers runtimes [runc] and no CDI spec directories",
	}
}

// dcgmProbeWith is gate 4's canned answer: available through the pinned
// image (with the version the gate read) or unavailable with the reason.
func dcgmProbeWith(available bool, reason string) func(context.Context) dcgm.Availability {
	return func(context.Context) dcgm.Availability {
		if available {
			return dcgm.Availability{Available: true, Backend: "container", ExporterVersion: "4.8.3"}
		}
		return dcgm.Availability{Reason: reason}
	}
}

// detectionProvider builds a provider with every gate seam canned: gate 1
// through the vendor scan, gate 2 through the fake binding (with the
// nvidia-smi fallback faked absent unless a test wants it), gates 3 and 4
// through their seams.
func detectionProvider(
	presence hardware.Presence,
	binding *fakeBinding,
	dockerProbe func([]domain.ComputeDevice) containers.ProbeResult,
	dcgmProbe func(context.Context) dcgm.Availability,
) *Provider {
	provider := NewProvider(binding, &DetectionDependencies{
		DockerRuntimeProbe: dockerProbe,
		DcgmHealthProbe:    dcgmProbe,
	})
	provider.vendorHardwareScan = func() (hardware.Presence, []probeevidence.Evidence) {
		return presence, nil
	}
	return provider
}

// dependencyVersionOf finds one dependency's version in the detection, the
// tests' lookup over the reported record.
func dependencyVersionOf(t *testing.T, detection hardware.ProviderDetection, name string) (hardware.ProviderDependencyVersion, bool) {
	t.Helper()
	for _, dependency := range detection.DependencyVersions {
		if dependency.Name == name {
			return dependency, true
		}
	}
	return hardware.ProviderDependencyVersion{}, false
}

// capabilityOf finds one capability's report in the detection.
func capabilityOf(t *testing.T, detection hardware.ProviderDetection, name string) hardware.ProviderCapability {
	t.Helper()
	for _, capability := range detection.Capabilities {
		if capability.Name == name {
			return capability
		}
	}
	t.Fatalf("capability %s was not reported; capabilities = %+v", name, detection.Capabilities)
	return hardware.ProviderCapability{}
}

// assertMatrixRow checks one row of the result matrix: the
// overall verdict and the four capability states.
func assertMatrixRow(t *testing.T, detection hardware.ProviderDetection, overall hardware.DetectionStatus,
	directProcess, container, perProcess, deviceHealth hardware.CapabilityStatus,
) {
	t.Helper()
	if detection.Overall != overall {
		t.Fatalf("overall = %q, want %q", detection.Overall, overall)
	}
	capabilities := map[string]hardware.CapabilityStatus{
		hardware.CapabilityInferenceDirectProcess: directProcess,
		hardware.CapabilityInferenceContainer:     container,
		hardware.CapabilityMonitoringPerProcess:   perProcess,
		hardware.CapabilityMonitoringDeviceHealth: deviceHealth,
	}
	for name, want := range capabilities {
		capability := capabilityOf(t, detection, name)
		if capability.Status != want {
			t.Fatalf("capability %s = %q, want %q", name, capability.Status, want)
		}
	}
}

func TestDetectionMatrixRowNoHardware(t *testing.T) {
	withSmiAbsent(t)
	provider := detectionProvider(fakePresence(false), &fakeBinding{}, availableDockerProbe, dcgmProbeWith(true, ""))
	detection := provider.Probe(context.Background())
	assertMatrixRow(t, detection, hardware.DetectionStatusNotPresent,
		hardware.CapabilityStatusNotChecked, hardware.CapabilityStatusNotChecked,
		hardware.CapabilityStatusNotChecked, hardware.CapabilityStatusNotChecked)
	if len(detection.Devices) != 0 {
		t.Fatalf("devices = %d, want none (no hardware was found)", len(detection.Devices))
	}
	// The not-present reason names every place the node looked, so "no GPU"
	// is an answer an operator can trust.
	reason := capabilityOf(t, detection, hardware.CapabilityInferenceDirectProcess).Reason
	for _, looked := range []string{"PCI device list", "/dev/nvidia*", "lspci"} {
		if !strings.Contains(reason, looked) {
			t.Fatalf("reason %q does not name %s", reason, looked)
		}
	}
}

func TestDetectionMatrixRowDriverFailed(t *testing.T) {
	withSmiAbsent(t)
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	binding := &fakeBinding{initError: errors.New("NVML initialization failed: driver/library version mismatch")}
	provider := detectionProvider(presence, binding, availableDockerProbe, dcgmProbeWith(true, ""))
	detection := provider.Probe(context.Background())
	assertMatrixRow(t, detection, hardware.DetectionStatusHardwarePresentButUnusable,
		hardware.CapabilityStatusUnavailable, hardware.CapabilityStatusNotChecked,
		hardware.CapabilityStatusNotChecked, hardware.CapabilityStatusNotChecked)

	// The GPUs the PCI scan found are reported with the exact driver error
	// — the operator sees what is in the machine and why it cannot be used.
	if len(detection.Devices) != 1 {
		t.Fatalf("devices = %d, want the PCI-scanned GPU", len(detection.Devices))
	}
	device := detection.Devices[0]
	if device.Usability != hardware.UsabilityDriverFailed {
		t.Fatalf("usability = %q, want driver_failed", device.Usability)
	}
	if !strings.Contains(device.UsabilityDetail, "driver/library version mismatch") {
		t.Fatalf("usability detail = %q, want the exact NVML error", device.UsabilityDetail)
	}
	if device.PciIdentifier != "10de:2bb1" {
		t.Fatalf("pci identifier = %q, want 10de:2bb1", device.PciIdentifier)
	}

	// The direct-process reason carries the exact error AND the operator
	// action (reinstall or update the driver).
	reason := capabilityOf(t, detection, hardware.CapabilityInferenceDirectProcess).Reason
	if !strings.Contains(reason, "driver/library version mismatch") {
		t.Fatalf("reason %q does not carry the exact driver error", reason)
	}
	if !strings.Contains(reason, "Reinstall or update the NVIDIA driver") {
		t.Fatalf("reason %q does not carry the operator action", reason)
	}

	// The blocked capabilities name the driver as the blocker.
	blocked := capabilityOf(t, detection, hardware.CapabilityInferenceContainer).Reason
	if !strings.Contains(blocked, "driver gate failed") {
		t.Fatalf("blocked reason %q does not name the driver gate", blocked)
	}
}

func TestDetectionMatrixRowDriverFailedThroughBothBackendsSeeingNothing(t *testing.T) {
	withSmiAbsent(t)
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	// NVML initializes but sees zero GPUs — with the PCI scan having found
	// one, that is a driver that cannot see the card on the bus.
	binding := &fakeBinding{deviceTotal: 0}
	provider := detectionProvider(presence, binding, availableDockerProbe, dcgmProbeWith(true, ""))
	detection := provider.Probe(context.Background())
	if detection.Overall != hardware.DetectionStatusHardwarePresentButUnusable {
		t.Fatalf("overall = %q, want hardware_present_but_unusable", detection.Overall)
	}
	directProcess := capabilityOf(t, detection, hardware.CapabilityInferenceDirectProcess)
	if directProcess.Status != hardware.CapabilityStatusUnavailable {
		t.Fatalf("direct-process = %q, want unavailable", directProcess.Status)
	}
	if !strings.Contains(directProcess.Reason, "NVML found no visible NVIDIA GPUs") {
		t.Fatalf("reason = %q, want the NVML zero-GPU detail", directProcess.Reason)
	}
}

func TestDetectionMatrixRowContainerUnavailable(t *testing.T) {
	withSmiAbsent(t)
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	binding := &fakeBinding{
		deviceTotal:   1,
		driverVersion: "595.71.05",
		devices: map[int]fakeDevice{
			0: {name: "NVIDIA RTX PRO 6000 Blackwell", uuid: "GPU-abc", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1024}},
		},
	}
	provider := detectionProvider(presence, binding, failedDockerProbe, dcgmProbeWith(true, ""))
	detection := provider.Probe(context.Background())
	assertMatrixRow(t, detection, hardware.DetectionStatusPartiallyCapable,
		hardware.CapabilityStatusAvailable, hardware.CapabilityStatusUnavailable,
		hardware.CapabilityStatusAvailable, hardware.CapabilityStatusNotChecked)

	// The driver works: the devices carry their UUIDs and names, and the
	// driver version the gate read is reported. The toolkit's and the DCGM
	// exporter's rows are PRESENT with not-checked verdicts naming the
	// prerequisite that failed — the container-gated dependencies are the
	// diagnostic when the container runtime probe fails, and their
	// disappearance was the confusion this contract change removes. No
	// version rides a row that is not available.
	if driver, ok := dependencyVersionOf(t, detection, hardware.DependencyVersionDriver); !ok || driver.Version != "595.71.05" || driver.State != hardware.DependencyStateAvailable {
		t.Fatalf("driver version = %+v", detection.DependencyVersions)
	}
	if toolkit, ok := dependencyVersionOf(t, detection, hardware.DependencyVersionNvidiaContainerToolkit); !ok ||
		toolkit.State != hardware.DependencyStateNotChecked || toolkit.Version != "" ||
		!strings.Contains(toolkit.Reason, "container runtime probe failed") {
		t.Fatalf("the toolkit row = %+v, want not-checked naming the failed prerequisite", toolkit)
	}
	if exporter, ok := dependencyVersionOf(t, detection, hardware.DependencyVersionDcgmExporter); !ok ||
		exporter.State != hardware.DependencyStateNotChecked || exporter.Version != "" ||
		!strings.Contains(exporter.Reason, "container runtime probe failed") {
		t.Fatalf("the exporter row = %+v, want not-checked naming the failed prerequisite", exporter)
	}
	if len(detection.Devices) != 1 || detection.Devices[0].DeviceIdentifier != "GPU-abc" {
		t.Fatalf("devices = %+v, want the NVML-enumerated GPU", detection.Devices)
	}
	if detection.Devices[0].ModelName != "NVIDIA RTX PRO 6000 Blackwell" {
		t.Fatalf("model = %q", detection.Devices[0].ModelName)
	}
	if detection.Devices[0].PciIdentifier != "10de:2bb1" {
		t.Fatalf("pci identifier = %q, want the presence-joined ids", detection.Devices[0].PciIdentifier)
	}

	// The container capability carries the probe's own message and the
	// reason-code next step — the debug guide's fix, never a code alone.
	reason := capabilityOf(t, detection, hardware.CapabilityInferenceContainer).Reason
	if !strings.Contains(reason, "registers runtimes [runc]") {
		t.Fatalf("reason %q does not carry Docker's own message", reason)
	}
	if !strings.Contains(reason, "nvidia-ctk runtime configure --runtime=docker") {
		t.Fatalf("reason %q does not carry the next step", reason)
	}

	// Device health is blocked by the container gate, not tested.
	health := capabilityOf(t, detection, hardware.CapabilityMonitoringDeviceHealth)
	if !strings.Contains(health.Reason, "container gate failed") {
		t.Fatalf("health reason %q does not name the container gate", health.Reason)
	}
}

func TestDetectionMatrixRowHealthMonitoringUnavailable(t *testing.T) {
	withSmiAbsent(t)
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	binding := &fakeBinding{deviceTotal: 1, devices: map[int]fakeDevice{
		0: {name: "NVIDIA H100", uuid: "GPU-abc", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1}},
	}}
	dcgmReason := "hardware health monitoring is unavailable: no dcgm-exporter binary is on this " +
		"host's PATH and the pinned DCGM exporter image is not in this host's Docker image store yet"
	provider := detectionProvider(presence, binding, availableDockerProbe, dcgmProbeWith(false, dcgmReason))
	detection := provider.Probe(context.Background())
	assertMatrixRow(t, detection, hardware.DetectionStatusPartiallyCapable,
		hardware.CapabilityStatusAvailable, hardware.CapabilityStatusAvailable,
		hardware.CapabilityStatusAvailable, hardware.CapabilityStatusUnavailable)

	// The health reason says inference works — the non-blocking gate.
	reason := capabilityOf(t, detection, hardware.CapabilityMonitoringDeviceHealth).Reason
	if !strings.Contains(reason, "Inference works but hardware health monitoring is unavailable") {
		t.Fatalf("reason = %q, want the non-blocking verdict first", reason)
	}
	if !strings.Contains(reason, dcgmReason) {
		t.Fatalf("reason = %q does not carry the DCGM gate's own reason", reason)
	}
}

func TestDetectionMatrixRowFullyCapable(t *testing.T) {
	withSmiAbsent(t)
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	binding := &fakeBinding{deviceTotal: 1, driverVersion: "595.71.05", devices: map[int]fakeDevice{
		0: {name: "NVIDIA H100", uuid: "GPU-abc", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1}},
	}}
	provider := detectionProvider(presence, binding, availableDockerProbe, dcgmProbeWith(true, ""))
	detection := provider.Probe(context.Background())
	assertMatrixRow(t, detection, hardware.DetectionStatusFullyCapable,
		hardware.CapabilityStatusAvailable, hardware.CapabilityStatusAvailable,
		hardware.CapabilityStatusAvailable, hardware.CapabilityStatusAvailable)
	if !detection.Usable() || detection.AccessBackend != backendNVML {
		t.Fatalf("detection = %+v, want usable through NVML", detection)
	}
}

// The dependency-version record is the debugging pair — a behavior and the
// stack it happened on: the driver, the NVML library (the version that
// changes between binding upgrades), CUDA rendered from NVML's packed form,
// the container toolkit read through the debug guide's own command, and the
// DCGM exporter's image tag when the health gate answered through it.
func TestDetectionCarriesTheDependencyVersions(t *testing.T) {
	withSmiAbsent(t)
	withNvccFound(t, "12.4")
	withToolkitVersion(t, "NVIDIA Container Toolkit CLI version 1.19.1\ncommit: 09ceee5dde66ba9ce25c7cc69b1ebd5e6e3266fa\n")
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	binding := &fakeBinding{
		deviceTotal: 1, driverVersion: "595.71.05",
		nvmlVersion: "13.0.0", cudaVersion: 13020,
		devices: map[int]fakeDevice{
			0: {name: "NVIDIA H100", uuid: "GPU-abc", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1}},
		},
	}
	provider := detectionProvider(presence, binding, availableDockerProbe, dcgmProbeWith(true, ""))
	detection := provider.Probe(context.Background())

	want := map[string]string{
		hardware.DependencyVersionDriver:                 "595.71.05",
		hardware.DependencyVersionNVMLLibrary:            "13.0.0",
		hardware.DependencyVersionCUDA:                   "13.2",
		hardware.DependencyVersionCUDAToolkit:            "12.4",
		hardware.DependencyVersionNvidiaContainerToolkit: "1.19.1",
		hardware.DependencyVersionDcgmExporter:           "4.8.3",
	}
	for name, version := range want {
		got, ok := dependencyVersionOf(t, detection, name)
		if !ok || got.Version != version {
			t.Fatalf("dependency %s = %+v, want %s", name, got, version)
		}
	}
	if len(detection.DependencyVersions) != len(want) {
		t.Fatalf("dependency versions = %+v, want exactly the %d expected rows", detection.DependencyVersions, len(want))
	}
}

// A version read that fails does not fail its gate: the dependency is
// absent from the record, never a guessed value, and the chain still
// answers fully capable.
func TestDetectionCarriesUnreadableVersionsAsRowsWithReasons(t *testing.T) {
	withSmiAbsent(t)
	withNvccAbsent(t)
	withToolkitVersion(t, "no version here at all\n")
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	binding := &fakeBinding{deviceTotal: 1, devices: map[int]fakeDevice{
		0: {name: "NVIDIA H100", uuid: "GPU-abc", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1}},
	}}
	// Gate 4 answers through a host dcgm-exporter binary: available, but
	// no version is read on that backend, so the exporter's row carries
	// the unreadable-version reason like every other.
	binaryBackendProbe := func(context.Context) dcgm.Availability {
		return dcgm.Availability{Available: true, Backend: "binary"}
	}
	provider := detectionProvider(presence, binding, availableDockerProbe, binaryBackendProbe)
	detection := provider.Probe(context.Background())
	if detection.Overall != hardware.DetectionStatusFullyCapable {
		t.Fatalf("overall = %q, want fully_capable (versions are details, not gates)", detection.Overall)
	}
	// The new contract: nothing could be read, and every expected row
	// still carries its verdict with its reason, because an absent row
	// leaves the operator guessing. All six are unavailable (the driver
	// works; the reads did not), each with a reason naming what could not
	// be read, and no version rides a row that is not available. The CUDA
	// toolkit's reason says when the toolkit matters at all.
	if len(detection.DependencyVersions) != 6 {
		t.Fatalf("dependency versions = %+v, want all six expected rows carrying their verdicts", detection.DependencyVersions)
	}
	for _, dependency := range detection.DependencyVersions {
		if dependency.State != hardware.DependencyStateUnavailable || dependency.Version != "" || dependency.Reason == "" {
			t.Fatalf("the %s row = %+v, want unavailable with a reason and no version", dependency.Name, dependency)
		}
		if strings.Contains(dependency.Reason, "\u2014") {
			t.Fatalf("the %s reason contains an em dash; UI strings never do: %q", dependency.Name, dependency.Reason)
		}
	}
}

// withNvccFound fakes the host CUDA toolkit seam as installed: the PATH
// lookup answers and nvcc reports the given release.
func withNvccFound(t *testing.T, release string) {
	t.Helper()
	originalLookPath, originalOutput := execLookPath, execNvccVersionOutput
	execLookPath = func(string) (string, error) { return "/usr/local/cuda/bin/nvcc", nil }
	execNvccVersionOutput = func() ([]byte, error) {
		return []byte("nvcc: NVIDIA (R) Cuda compiler driver\nCuda compilation tools, release " + release + ", V" + release + ".131\n"), nil
	}
	t.Cleanup(func() { execLookPath, execNvccVersionOutput = originalLookPath, originalOutput })
}

// withNvccAbsent fakes the host CUDA toolkit seam as not installed: the
// PATH lookup refuses, and no test may run the real binary, whatever this
// host has installed.
func withNvccAbsent(t *testing.T) {
	t.Helper()
	originalLookPath, originalOutput := execLookPath, execNvccVersionOutput
	execLookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	execNvccVersionOutput = func() ([]byte, error) { return nil, exec.ErrNotFound }
	t.Cleanup(func() { execLookPath, execNvccVersionOutput = originalLookPath, originalOutput })
}

// withToolkitVersion fakes the nvidia-ctk --version seam: no test may run
// the real binary, whatever this host has installed.
func withToolkitVersion(t *testing.T, output string) {
	t.Helper()
	original := execToolkitVersionOutput
	execToolkitVersionOutput = func() ([]byte, error) { return []byte(output), nil }
	t.Cleanup(func() { execToolkitVersionOutput = original })
}

func TestDetectionSmiBackendReportsPerProcessUnavailable(t *testing.T) {
	// NVML cannot init; nvidia-smi answers with a GPU: the driver gate
	// passes through the smi backend, and the per-process capability says
	// honestly that the smi fallback cannot attribute processes.
	originalLookPath, originalSmiOutput := execLookPath, execSmiOutput
	execLookPath = func(string) (string, error) { return "/usr/bin/fake-nvidia-smi", nil }
	execSmiOutput = func(_, _ string) ([]byte, error) {
		return []byte("GPU-abc, 00000000:01:00.0, NVIDIA H100, 81559, 512, 0, 41, 175.5, 550.127.15\n"), nil
	}
	t.Cleanup(func() { execLookPath, execSmiOutput = originalLookPath, originalSmiOutput })

	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	binding := &fakeBinding{initError: os.ErrNotExist}
	provider := detectionProvider(presence, binding, availableDockerProbe, dcgmProbeWith(true, ""))
	detection := provider.Probe(context.Background())
	if detection.AccessBackend != backendSMI {
		t.Fatalf("backend = %q, want the smi fallback", detection.AccessBackend)
	}
	perProcess := capabilityOf(t, detection, hardware.CapabilityMonitoringPerProcess)
	if perProcess.Status != hardware.CapabilityStatusUnavailable {
		t.Fatalf("per-process = %q, want unavailable on the smi backend", perProcess.Status)
	}
	if !strings.Contains(perProcess.Reason, "needs the NVML driver interface") {
		t.Fatalf("reason = %q, want the NVML-interface reason", perProcess.Reason)
	}
	// The smi backend reads the driver version from its query; the NVML
	// library and CUDA versions are NVML-library facts and stay absent.
	if driver, ok := dependencyVersionOf(t, detection, hardware.DependencyVersionDriver); !ok || driver.Version != "550.127.15" {
		t.Fatalf("driver version = %+v, want the query's 550.127.15", detection.DependencyVersions)
	}
	if _, nvml := dependencyVersionOf(t, detection, hardware.DependencyVersionNVMLLibrary); nvml {
		t.Fatalf("the NVML library version must be absent on the smi backend: %+v", detection.DependencyVersions)
	}
	if _, cuda := dependencyVersionOf(t, detection, hardware.DependencyVersionCUDA); cuda {
		t.Fatalf("the CUDA version must be absent on the smi backend: %+v", detection.DependencyVersions)
	}
}

func TestDetectionEnumerationFailureIsTheDefectClass(t *testing.T) {
	withSmiAbsent(t)
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	// The driver gate passes (one device), but opening the device fails —
	// a working driver that cannot be read is a defect, not a host
	// condition, and the reason says so.
	binding := &fakeBinding{deviceTotal: 1}
	provider := detectionProvider(presence, binding, availableDockerProbe, dcgmProbeWith(true, ""))
	detection := provider.Probe(context.Background())
	if detection.Overall != hardware.DetectionStatusHardwarePresentButUnusable {
		t.Fatalf("overall = %q, want hardware_present_but_unusable", detection.Overall)
	}
	reason := capabilityOf(t, detection, hardware.CapabilityInferenceDirectProcess).Reason
	if !strings.Contains(reason, "could not be read") {
		t.Fatalf("reason = %q, want the read-failure detail", reason)
	}
	if !strings.Contains(reason, "defect in this node's software") {
		t.Fatalf("reason = %q, want the defect-class honesty", reason)
	}
}

func TestDetectionDockerProbeSeesTheVendorDevices(t *testing.T) {
	withSmiAbsent(t)
	presence := fakePresence(true, hardware.PciDeviceObservation{
		Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
	})
	binding := &fakeBinding{deviceTotal: 1, devices: map[int]fakeDevice{
		0: {name: "NVIDIA H100", uuid: "GPU-abc", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1}},
	}}
	var seen []domain.ComputeDevice
	provider := detectionProvider(presence, binding, func(devices []domain.ComputeDevice) containers.ProbeResult {
		seen = devices
		return availableDockerProbe(devices)
	}, dcgmProbeWith(true, ""))
	provider.Probe(context.Background())
	if len(seen) != 1 {
		t.Fatalf("the Docker probe saw %d devices, want the enumerated GPU", len(seen))
	}
	if seen[0].Vendor == nil || *seen[0].Vendor != "nvidia" || seen[0].Kind == nil || *seen[0].Kind != domain.ComputeDeviceKindGPU {
		t.Fatalf("the Docker probe saw %+v, want an NVIDIA GPU", seen[0])
	}
}
