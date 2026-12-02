// The platform gate's tests (the applicability table and the
// not-applicable listing), the AMD/Intel presence providers' honest
// reports, the PCI scan's parsers, and the detection model's wire
// round-trip — the capability-based detection contract's own shape.

package hardware

import (
	"context"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

func TestProviderApplicabilityFollowsThePlatformTable(t *testing.T) {
	cases := []struct {
		provider              string
		macos, linux, windows bool
	}{
		{"nvidia", true, true, true},
		{"amd", true, true, true},
		{"intel", false, true, false},
		{"apple-metal", true, false, false},
	}
	for _, testCase := range cases {
		for platform, want := range map[PlatformName]bool{
			PlatformMacOS: testCase.macos, PlatformLinux: testCase.linux, PlatformWindows: testCase.windows,
		} {
			if got := ProviderApplicableOn(testCase.provider, platform); got != want {
				t.Fatalf("ProviderApplicableOn(%s, %s) = %v, want %v",
					testCase.provider, platform, got, want)
			}
		}
	}
}

func TestNotApplicableProvidersListThePlatformReason(t *testing.T) {
	// Linux: Apple Metal is the one not-applicable provider, with the
	// platform reason and its headline form.
	listing := NotApplicableProviders(PlatformLinux)
	if len(listing) != 1 || listing[0].Name != "apple-metal" {
		t.Fatalf("listing = %+v, want Apple Metal only", listing)
	}
	if listing[0].ShortReason != "macOS only" {
		t.Fatalf("short reason = %q, want the headline form", listing[0].ShortReason)
	}
	if !strings.Contains(listing[0].Reason, "this machine runs Linux") {
		t.Fatalf("reason = %q, want the platform named", listing[0].Reason)
	}

	// macOS: Intel is the not-applicable one.
	listing = NotApplicableProviders(PlatformMacOS)
	if len(listing) != 1 || listing[0].Name != "intel" || listing[0].ShortReason != "Linux only" {
		t.Fatalf("listing = %+v, want Intel GPU only", listing)
	}

	// Windows: Apple Metal and Intel.
	if listing := NotApplicableProviders(PlatformWindows); len(listing) != 2 {
		t.Fatalf("listing = %+v, want Apple Metal and Intel GPU", listing)
	}
}

func TestAmdProviderAnswersForTheHardwareThisMachineHas(t *testing.T) {
	// The provider's gate 1 is the real PCI scan, so its answer follows the
	// machine the test runs on: a machine without AMD display controllers
	// gets not_present (the doctor's "not present" row, every capability
	// not_checked), and a machine with them -- the iGPU inside an AMD CPU
	// counts, it is a 1002 display controller on the PCI bus -- gets
	// hardware_present_but_unusable with the release's honest reason. The
	// test runs the same scan the provider runs and pins the mapping for
	// whichever answer this machine produces, instead of wishing for a
	// bare one; the spec it scans with is also the assertion that the
	// provider looks for AMD's actual vendor id.
	presence, _ := DetectVendorHardware(VendorHardwareSpec{
		Name:           "amd",
		PciVendorID:    "1002",
		DeviceNodeGlob: "/dev/kfd*",
	})
	detection := AmdProvider().Probe(context.Background())
	if !presence.Found {
		if detection.Overall != DetectionStatusNotPresent {
			t.Fatalf("overall = %q, want not_present: the scan found no AMD hardware", detection.Overall)
		}
		reason := detection.Capabilities[0].Reason
		if !strings.Contains(reason, "no AMD GPU was found in this machine") {
			t.Fatalf("reason = %q, want the no-AMD-GPU headline", reason)
		}
		for _, capability := range detection.Capabilities {
			if capability.Status != CapabilityStatusNotChecked {
				t.Fatalf("capability %q = %q, want not_checked: nothing could be tested", capability.Name, capability.Status)
			}
		}
		return
	}
	if detection.Overall != DetectionStatusHardwarePresentButUnusable {
		t.Fatalf("overall = %q, want hardware_present_but_unusable: the scan found AMD hardware", detection.Overall)
	}
	if len(detection.Devices) == 0 {
		t.Fatal("the detection names no devices although the scan found hardware")
	}
	// Each device says why: this release has no support for the vendor, a
	// verdict of its own, never the driver-failed or untested ones.
	for _, device := range detection.Devices {
		if device.Usability != UsabilityNotSupported || !strings.Contains(device.UsabilityDetail, "does not include the AMD") {
			t.Fatalf("device = %+v, want not_supported with the reason", device)
		}
	}
	if usabilityToProtobuf(UsabilityNotSupported).String() != "HARDWARE_USABILITY_NOT_SUPPORTED" ||
		usabilityFromProtobuf(usabilityToProtobuf(UsabilityNotSupported)) != UsabilityNotSupported {
		t.Fatal("not_supported does not survive the wire")
	}
	reason := detection.Capabilities[0].Reason
	if !strings.Contains(reason, "AMD GPU hardware was found in this machine") {
		t.Fatalf("reason = %q, want the found-but-unusable headline", reason)
	}
	for _, capability := range detection.Capabilities {
		if capability.Status != CapabilityStatusUnavailable {
			t.Fatalf("capability %q = %q, want unavailable: this release has no AMD chain", capability.Name, capability.Status)
		}
	}
}

func TestIntelProviderAnswersForTheHardwareThisMachineHas(t *testing.T) {
	// The same mapping as the AMD provider's, pinned the same way: the
	// answer follows the machine's real Intel display controllers, and the
	// spec the test scans with asserts the provider looks for Intel's
	// actual vendor id.
	presence, _ := DetectVendorHardware(VendorHardwareSpec{
		Name:        "intel",
		PciVendorID: "8086",
	})
	detection := IntelProvider().Probe(context.Background())
	if !presence.Found {
		if detection.Overall != DetectionStatusNotPresent {
			t.Fatalf("overall = %q, want not_present: the scan found no Intel hardware", detection.Overall)
		}
		reason := detection.Capabilities[0].Reason
		if !strings.Contains(reason, "no Intel GPU was found in this machine") {
			t.Fatalf("reason = %q, want the no-Intel-GPU headline", reason)
		}
		for _, capability := range detection.Capabilities {
			if capability.Status != CapabilityStatusNotChecked {
				t.Fatalf("capability %q = %q, want not_checked: nothing could be tested", capability.Name, capability.Status)
			}
		}
		return
	}
	if detection.Overall != DetectionStatusHardwarePresentButUnusable {
		t.Fatalf("overall = %q, want hardware_present_but_unusable: the scan found Intel hardware", detection.Overall)
	}
	if len(detection.Devices) == 0 {
		t.Fatal("the detection names no devices although the scan found hardware")
	}
	reason := detection.Capabilities[0].Reason
	if !strings.Contains(reason, "Intel GPU hardware was found in this machine") {
		t.Fatalf("reason = %q, want the found-but-unusable headline", reason)
	}
	for _, capability := range detection.Capabilities {
		if capability.Status != CapabilityStatusUnavailable {
			t.Fatalf("capability %q = %q, want unavailable: this release has no Intel chain", capability.Name, capability.Status)
		}
	}
}

func TestScanLspciDisplayControllersParsesTheMachineFormat(t *testing.T) {
	original := execLspciOutput
	execLspciOutput = func() ([]byte, error) {
		return []byte(`01:00.0 "VGA compatible controller [0300]" "NVIDIA Corporation" "Device [10de:2bb1]" -r a1
01:00.1 "Audio device [0403]" "NVIDIA Corporation" "Device [10de:22e8]" -r a1
00:02.0 "VGA compatible controller [0300]" "Intel Corporation" "Alder Lake-S GT1 [8086:4680]"
00:1f.3 "Audio device [0403]" "Intel Corporation" "Device [8086:7a68]"
`), nil
	}
	t.Cleanup(func() { execLspciOutput = original })

	nvidiaDevices, _, err := scanLspciDisplayControllers("10de")
	if err != nil {
		t.Fatalf("scanLspciDisplayControllers() error = %v", err)
	}
	// The audio function must not count: the class filter is what keeps a
	// vendor's other functions from reading as GPUs.
	if len(nvidiaDevices) != 1 || nvidiaDevices[0].DeviceID != "2bb1" {
		t.Fatalf("nvidia devices = %+v, want the display controller only", nvidiaDevices)
	}
	intelDevices, _, err := scanLspciDisplayControllers("8086")
	if err != nil {
		t.Fatalf("scanLspciDisplayControllers() error = %v", err)
	}
	if len(intelDevices) != 1 || intelDevices[0].DeviceID != "4680" {
		t.Fatalf("intel devices = %+v, want the display controller only", intelDevices)
	}
}

func TestProviderDetectionToProtobufRoundTrip(t *testing.T) {
	pending := true
	detection := ProviderDetection{
		ProviderName:  "nvidia",
		Overall:       DetectionStatusHardwarePresentButUnusable,
		AccessBackend: "nvml",
		DependencyVersions: []ProviderDependencyVersion{
			{Name: DependencyVersionDriver, Version: "595.71.05"},
			{Name: DependencyVersionNVMLLibrary, Version: "13.0.0"},
			{Name: DependencyVersionCUDA, Version: "13.2"},
		},
		Devices: []DetectedHardware{{
			DeviceIdentifier: "0000:01:00.0", Vendor: "nvidia",
			PciIdentifier:   "10de:2bb1",
			Usability:       UsabilityDriverFailed,
			UsabilityDetail: "NVML initialization failed: driver/library version mismatch",
		}},
		Capabilities: []ProviderCapability{
			{Name: CapabilityInferenceDirectProcess, Status: CapabilityStatusUnavailable,
				Reason: "an NVIDIA GPU was found but the driver failed"},
			{Name: CapabilityInferenceContainer, Status: CapabilityStatusNotChecked,
				Reason: "not checked: the driver gate failed"},
			{Name: CapabilityMonitoringPerProcess, Status: CapabilityStatusNotApplicable, Reason: "wrong platform"},
			{Name: CapabilityMonitoringDeviceHealth, Status: CapabilityStatusAvailable},
		},
		ProbeEvidence: []probeevidence.Evidence{
			{Probe: "read /sys/bus/pci/devices for 10de display controllers (the kernel's PCI device list)",
				Output: "0000:01:00.0 10de:2bb1"},
			{Probe: "initialize the NVML library (the NVIDIA driver's monitoring interface) and count the GPUs it sees",
				Output: "", Error: "NVML initialization failed: driver/library version mismatch"},
		},
	}
	_ = pending

	message := detection.ToProtobuf()
	if message.GetProviderName() != "nvidia" ||
		message.GetOverall() != platformv1.DetectionStatus_DETECTION_STATUS_HARDWARE_PRESENT_BUT_UNUSABLE {
		t.Fatalf("message = %s", message.String())
	}
	if len(message.GetDevices()) != 1 || message.GetDevices()[0].GetPciIdentifier() != "10de:2bb1" ||
		message.GetDevices()[0].GetUsability() != platformv1.HardwareUsability_HARDWARE_USABILITY_DRIVER_FAILED {
		t.Fatalf("message devices = %s", message.String())
	}
	if len(message.GetCapabilities()) != 4 ||
		message.GetCapabilities()[1].GetStatus() != platformv1.CapabilityStatus_CAPABILITY_NOT_CHECKED {
		t.Fatalf("message capabilities = %s", message.String())
	}
	if len(message.GetDependencyVersions()) != 3 ||
		message.GetDependencyVersions()[0].GetName() != "driver" ||
		message.GetDependencyVersions()[0].GetVersion() != "595.71.05" ||
		message.GetDependencyVersions()[2].GetName() != "cuda" {
		t.Fatalf("message dependency versions = %s", message.String())
	}
	// The dependency versions ride the wire — that is their purpose; the
	// node-internal AccessBackend does not, and there is no field for it.
	if len(message.GetProbeEvidence()) != 2 ||
		message.GetProbeEvidence()[0].GetProbe() != "read /sys/bus/pci/devices for 10de display controllers (the kernel's PCI device list)" ||
		message.GetProbeEvidence()[0].GetOutput() != "0000:01:00.0 10de:2bb1" ||
		message.GetProbeEvidence()[1].GetError() != "NVML initialization failed: driver/library version mismatch" {
		t.Fatalf("message probe evidence = %s", message.String())
	}

	// The reader restores the domain shape.
	read := detectionFromProtobuf(message)
	if read.Overall != DetectionStatusHardwarePresentButUnusable ||
		len(read.Devices) != 1 || read.Devices[0].UsabilityDetail != "NVML initialization failed: driver/library version mismatch" ||
		len(read.Capabilities) != 4 || read.Capabilities[2].Status != CapabilityStatusNotApplicable {
		t.Fatalf("detectionFromProtobuf() = %+v", read)
	}
	if len(read.DependencyVersions) != 3 || read.DependencyVersions[1].Name != DependencyVersionNVMLLibrary ||
		read.DependencyVersions[1].Version != "13.0.0" {
		t.Fatalf("detectionFromProtobuf() dependency versions = %+v", read.DependencyVersions)
	}
	// The node-internal access backend never rides the wire: there is no
	// field for it, so the read-back loses it while keeping everything the
	// provider reported.
	if read.AccessBackend != "" {
		t.Fatalf("the access backend is node-internal and must not survive the round-trip: %q", read.AccessBackend)
	}
	if len(read.ProbeEvidence) != 2 || read.ProbeEvidence[1].Error != "NVML initialization failed: driver/library version mismatch" {
		t.Fatalf("detectionFromProtobuf() probe evidence = %+v", read.ProbeEvidence)
	}
}

func TestProviderDetectionUsableRequiresABackend(t *testing.T) {
	// A usable verdict without an access backend must never drive
	// discovery: the backend is the thing discovery enumerates through.
	detection := ProviderDetection{Overall: DetectionStatusFullyCapable}
	if detection.Usable() {
		t.Fatal("a fully-capable verdict with no backend must not be usable")
	}
	detection.AccessBackend = "nvml"
	if !detection.Usable() {
		t.Fatal("a fully-capable verdict with a backend must be usable")
	}
	// The unusable verdicts never are.
	for _, overall := range []DetectionStatus{
		DetectionStatusHardwarePresentButUnusable, DetectionStatusNotPresent, DetectionStatusUnspecified,
	} {
		detection := ProviderDetection{Overall: overall, AccessBackend: "nvml"}
		if detection.Usable() {
			t.Fatalf("overall %q must not be usable", overall)
		}
	}
}
