// The AMD and Intel providers: gate 1 (hardware present) is real — the PCI
// display-controller scan answers it for any vendor — and everything past
// gate 1 is honestly not implemented in this release
// (docs/architecture/hardware-detection.md): the ROCm
// and Intel detection chains are separate features that arrive with the
// hardware. What exists today is the honest answer an operator needs on a
// machine that has such a GPU: the hardware was found, and this release
// cannot use it, with no pretending otherwise.

package hardware

import (
	"context"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// presenceProvider is the gate-1-only provider for a vendor whose full
// detection chain has not been implemented yet: the hardware-presence scan
// runs for real, and every capability past it reports honestly that the
// vendor's chain is not implemented in this release.
type presenceProvider struct {
	spec VendorHardwareSpec
	// notImplementedReason is what every capability carries when hardware
	// was found — the honest statement that this release does not include
	// this vendor's detection chain.
	notImplementedReason string
}

// AmdProvider is the AMD hardware provider: gate 1 real (PCI vendor 1002
// display controllers and the /dev/kfd compute node), the ROCm chain
// honestly not implemented yet.
func AmdProvider() Provider {
	return &presenceProvider{
		spec: VendorHardwareSpec{
			Name:           "amd",
			PciVendorID:    "1002",
			DeviceNodeGlob: "/dev/kfd*",
		},
		notImplementedReason: "AMD GPU hardware was found in this machine, but this release does " +
			"not include the AMD (ROCm) detection chain yet; NVIDIA GPUs are fully supported. " +
			"Deploy this workload to a node with NVIDIA GPUs, or wait for the AMD support this " +
			"release does not include",
	}
}

// IntelProvider is the Intel hardware provider: gate 1 real (PCI vendor
// 8086 display controllers), the Intel chain honestly not implemented yet.
func IntelProvider() Provider {
	return &presenceProvider{
		spec: VendorHardwareSpec{
			Name:        "intel",
			PciVendorID: "8086",
		},
		notImplementedReason: "Intel GPU hardware was found in this machine, but this release does " +
			"not include the Intel GPU detection chain yet; NVIDIA GPUs are fully supported. " +
			"Deploy this workload to a node with NVIDIA GPUs, or wait for the Intel support this " +
			"release does not include",
	}
}

// ProviderName is the vendor's canonical name.
func (p *presenceProvider) ProviderName() string { return p.spec.Name }

// Probe runs gate 1 for real and reports the rest honestly.
func (p *presenceProvider) Probe(context.Context) ProviderDetection {
	presence, evidence := DetectVendorHardware(p.spec)
	if !presence.Found {
		reason := "not checked: no " + p.spec.name() + " GPU was found in this machine (the node " +
			"looked at this machine's PCI device list for " + p.spec.name() + " display " +
			"controllers and at its device nodes; what was read is in this detection's details), " +
			"so this capability could not be tested"
		capabilities := make([]ProviderCapability, 0, len(UniversalCapabilityNames))
		for _, name := range UniversalCapabilityNames {
			capabilities = append(capabilities, ProviderCapability{
				Name: name, Status: CapabilityStatusNotChecked, Reason: reason,
			})
		}
		return ProviderDetection{
			ProviderName:  p.spec.Name,
			Overall:       DetectionStatusNotPresent,
			Capabilities:  capabilities,
			ProbeEvidence: evidence,
		}
	}
	devices := make([]DetectedHardware, 0, len(presence.Devices))
	for _, observed := range presence.Devices {
		devices = append(devices, DetectedHardware{
			DeviceIdentifier: observed.Address,
			Vendor:           p.spec.Name,
			PciIdentifier:    observed.PciIdentifier(),
			Usability:        UsabilityNotSupported,
			UsabilityDetail:  p.notImplementedReason,
		})
	}
	if len(devices) == 0 {
		// Hardware was found through the device nodes, which name no PCI
		// device: one entry with the fact that is known.
		devices = append(devices, DetectedHardware{
			Vendor:          p.spec.Name,
			Usability:       UsabilityNotSupported,
			UsabilityDetail: p.notImplementedReason,
		})
	}
	capabilities := make([]ProviderCapability, 0, len(UniversalCapabilityNames))
	for _, name := range UniversalCapabilityNames {
		capabilities = append(capabilities, ProviderCapability{
			Name:   name,
			Status: CapabilityStatusUnavailable,
			Reason: p.notImplementedReason,
		})
	}
	return ProviderDetection{
		ProviderName:  p.spec.Name,
		Overall:       DetectionStatusHardwarePresentButUnusable,
		Devices:       devices,
		Capabilities:  capabilities,
		ProbeEvidence: evidence,
	}
}

// Discover contributes no devices: a vendor whose chain is not implemented
// has no driver backend to enumerate through, and pretending otherwise is
// what this provider exists not to do.
func (p *presenceProvider) Discover(context.Context, ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	return nil, nil
}

// Sample contributes no telemetry, for the same reason as Discover.
func (p *presenceProvider) Sample(context.Context, ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return nil, nil, nil
}

// Close releases nothing: the provider holds no driver handles.
func (p *presenceProvider) Close(context.Context) error { return nil }

// name renders the spec's vendor name for the operator-facing reason text.
func (s VendorHardwareSpec) name() string {
	if s.Name == "amd" {
		return "AMD"
	}
	if s.Name == "intel" {
		return "Intel"
	}
	return s.Name
}
