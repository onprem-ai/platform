// The capability-based detection model
// (docs/architecture/hardware-detection.md): each provider answers with a set of capabilities rather than one
// supported/unsupported flag, every capability carries one of four states, and
// a failed gate marks every downstream capability not_checked — "we could not
// test it because a prerequisite failed" is a different fact from "we tested
// it and it does not work", and the operator needs to know which one they are
// looking at.

package hardware

import (
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// DetectionStatus is one provider's overall detection verdict, the
// operator-facing summary of its chain.
type DetectionStatus string

// The detection-status values, from the best verdict to no hardware.
const (
	// DetectionStatusUnspecified is the verdict a detection that never
	// completed carries (a timeout or a crash inside the chain): not a
	// hardware fact. The registry's timeout wrapper is the only writer; a
	// provider's chain always answers one of the four real verdicts.
	DetectionStatusUnspecified DetectionStatus = "unspecified"
	// DetectionStatusFullyCapable: every applicable capability is available.
	DetectionStatusFullyCapable DetectionStatus = "fully_capable"
	// DetectionStatusPartiallyCapable: the hardware is usable, at least one
	// applicable capability is not.
	DetectionStatusPartiallyCapable DetectionStatus = "partially_capable"
	// DetectionStatusHardwarePresentButUnusable: hardware was found but the
	// driver stack failed, so nothing can run.
	DetectionStatusHardwarePresentButUnusable DetectionStatus = "hardware_present_but_unusable"
	// DetectionStatusNotPresent: no hardware of this vendor exists in this
	// machine.
	DetectionStatusNotPresent DetectionStatus = "not_present"
	// DetectionStatusNotApplicableOnPlatform: the provider never applies on
	// this platform, so it will never report hardware here; the detection's
	// NotApplicableReason says why. Every known provider reports on every
	// machine, so the row set is identical everywhere and only the
	// verdicts differ.
	DetectionStatusNotApplicableOnPlatform DetectionStatus = "not_applicable"
)

// CapabilityStatus is one capability's state, the four-state vocabulary the
// whole detection model turns on.
type CapabilityStatus string

// The capability-status values.
const (
	// CapabilityStatusAvailable: checked, works.
	CapabilityStatusAvailable CapabilityStatus = "available"
	// CapabilityStatusUnavailable: checked, does not work; the reason carries
	// the operator action.
	CapabilityStatusUnavailable CapabilityStatus = "unavailable"
	// CapabilityStatusNotChecked: could not be tested, blocked by a
	// prerequisite that failed; the reason names the prerequisite.
	CapabilityStatusNotChecked CapabilityStatus = "not_checked"
	// CapabilityStatusNotApplicable: wrong platform, will never apply here;
	// the reason carries the platform reason.
	CapabilityStatusNotApplicable CapabilityStatus = "not_applicable"
)

// Usability (the contract's HardwareUsability) says whether one found device can be used.
type Usability string

// The hardware-usability values.
const (
	// UsabilityUsable: the device answered the driver stack and can
	// be used.
	UsabilityUsable Usability = "usable"
	// UsabilityDriverFailed: the device exists but the driver stack
	// failed on it; UsabilityDetail carries the exact error.
	UsabilityDriverFailed Usability = "driver_failed"
	// UsabilityUnknown: the device was found without a usable
	// driver, so usability could not be tested.
	UsabilityUnknown Usability = "unknown"
	// UsabilityNotSupported: the device was found, but this release does
	// not include support for its vendor; UsabilityDetail carries the
	// reason and the next step.
	UsabilityNotSupported Usability = "not_supported"
)

// The universal capability vocabulary every provider must answer, in the
// panel's display order. Providers may add vendor-specific capabilities
// beyond these; the contract carries whatever the provider reports.
const (
	// CapabilityInferenceDirectProcess: can run engines as host processes.
	CapabilityInferenceDirectProcess = "inference_direct_process"
	// CapabilityInferenceContainer: can run engines in containers.
	CapabilityInferenceContainer = "inference_container"
	// CapabilityMonitoringPerProcess: can attribute VRAM and utilization per
	// process.
	CapabilityMonitoringPerProcess = "monitoring_per_process"
	// CapabilityMonitoringDeviceHealth: can detect hardware failures (ECC,
	// XID, and the like).
	CapabilityMonitoringDeviceHealth = "monitoring_device_health"
)

// UniversalCapabilityNames is the ordered universal vocabulary.
var UniversalCapabilityNames = []string{
	CapabilityInferenceDirectProcess,
	CapabilityInferenceContainer,
	CapabilityMonitoringPerProcess,
	CapabilityMonitoringDeviceHealth,
}

// The dependency-version names, one stable canonical name per dependency a
// provider's chain can settle on; the doctor and the panel render the same
// words. A provider reports only the dependencies it actually read.
const (
	// DependencyVersionDriver is the vendor's kernel driver ("595.71.05").
	DependencyVersionDriver = "driver"
	// DependencyVersionNVMLLibrary is the NVML userspace library the node's
	// binding talks to ("13.0.0") — the version that changes between
	// binding upgrades, which is why the chain reads it explicitly.
	DependencyVersionNVMLLibrary = "nvml-library"
	// DependencyVersionCUDA is the CUDA driver version ("13.2"): the
	// host's compatibility ceiling, the newest CUDA any program on this
	// machine can use, not an installed toolkit.
	DependencyVersionCUDA = "cuda"
	// DependencyVersionCUDAToolkit is a CUDA toolkit installed on the
	// host ("12.4"): the developer installation (nvcc and its libraries).
	// Optional by design: only direct-process GPU engines that use the
	// host's CUDA need it, and container engines bring their own.
	DependencyVersionCUDAToolkit = "cuda-toolkit"
	// DependencyVersionNvidiaContainerToolkit is the NVIDIA Container
	// Toolkit serving containers ("1.19.1").
	DependencyVersionNvidiaContainerToolkit = "nvidia-container-toolkit"
	// DependencyVersionDcgmExporter is the DCGM exporter serving hardware
	// health monitoring — the pinned exporter image's tag ("4.8.3"); a
	// host-binary exporter reads no version, so the dependency is simply
	// absent there.
	DependencyVersionDcgmExporter = "dcgm-exporter"
)

// DependencyVersionDisplayName is the dependency's operator-facing name —
// the one spelling the doctor's and the panel's version lines render.
func DependencyVersionDisplayName(name string) string {
	switch name {
	case DependencyVersionDriver:
		return "driver"
	case DependencyVersionNVMLLibrary:
		return "NVML library"
	case DependencyVersionCUDA:
		return "CUDA driver"
	case DependencyVersionCUDAToolkit:
		return "CUDA toolkit"
	case DependencyVersionNvidiaContainerToolkit:
		return "NVIDIA Container Toolkit"
	case DependencyVersionDcgmExporter:
		return "DCGM exporter"
	default:
		return name
	}
}

// DependencyState is a dependency gate's four-state verdict, the same
// vocabulary the capabilities carry: every expected dependency carries a
// row whatever the verdict, because an absent row leaves the operator
// guessing and the absent row is often the diagnostic itself.
type DependencyState string

const (
	// DependencyStateAvailable is the gate passed and the version is serving.
	DependencyStateAvailable DependencyState = "available"
	// DependencyStateNotChecked is a prerequisite failed before this gate
	// could run; the reason names the prerequisite.
	DependencyStateNotChecked DependencyState = "not-checked"
	// DependencyStateUnavailable is tested and failed; the reason says
	// what to fix.
	DependencyStateUnavailable DependencyState = "unavailable"
	// DependencyStateNotApplicable is wrong platform; the dependency will
	// never apply here.
	DependencyStateNotApplicable DependencyState = "not-applicable"
)

// ProviderDependencyVersion is one dependency's row as the chain reported
// it: the vendor's own version spelling when the gate passed, and the
// verdict with its reason when it did not.
type ProviderDependencyVersion struct {
	Name string
	// Version when the state is available; empty otherwise.
	Version string
	// State is the gate's verdict; every expected dependency carries a row.
	State DependencyState
	// Reason is the operator-facing text when the state is anything but
	// available. UI strings never contain em dashes.
	Reason string
	// Form is the boundary that decides the maintenance and modularity
	// profile, determined by what the detection actually found: host (a
	// binary or library on the machine) or containerized (a pinned image).
	// A property of the finding, never of the name; unspecified when the
	// gate could not run and the finding is unknown.
	Form DependencyForm
}

// DependencyForm is a finding's boundary: host things live on the machine
// (machine state, reboots, one version at a time), containerized things
// are packaged as images (atomic to swap, side by side, no drift).
type DependencyForm string

const (
	// DependencyFormHost lives on the machine.
	DependencyFormHost DependencyForm = "host"
	// DependencyFormContainerized is packaged as an image.
	DependencyFormContainerized DependencyForm = "containerized"
	// DependencyFormUnspecified is a gate that could not run, so the
	// finding's boundary is unknown.
	DependencyFormUnspecified DependencyForm = ""
)

// ProviderCapability is one capability of one provider. Reason is the
// complete operator-facing text: what was tested and the next step when
// unavailable, the blocking prerequisite when not_checked, the platform
// reason when not_applicable; empty when available.
type ProviderCapability struct {
	Name   string
	Status CapabilityStatus
	Reason string
}

// DetectedHardware is one piece of hardware the detection chain found,
// reported even when the device cannot be used, so the operator sees what is
// in the machine.
type DetectedHardware struct {
	// DeviceIdentifier is the compute device id: the GPU UUID when the
	// driver named it, the PCI address otherwise.
	DeviceIdentifier string
	// Vendor is the vendor name, "nvidia", "amd", "apple", "intel".
	Vendor string
	// ModelName is the marketing name when a name source existed; empty when
	// the device is only known by its PCI ids.
	ModelName string
	// PciIdentifier is the PCI "vendor:device" ids, "10de:2bb1", when the
	// device is PCI-visible; empty otherwise.
	PciIdentifier string
	// Usability says whether this device can be used.
	Usability Usability
	// UsabilityDetail is the exact driver error when Usability is
	// DRIVER_FAILED; empty otherwise.
	UsabilityDetail string
	// GpuCoreCount is the GPU core count the platform stated for this
	// device in its own hardware report — Apple Silicon's report carries
	// it in the GPU's entry; 0 when the platform states none.
	GpuCoreCount uint32
}

// ProviderDetection is one provider's full detection outcome: the overall
// verdict, the devices found even when unusable, every capability, and the
// dependency versions the gates read. The node-internal AccessBackend field
// carries what discovery and sampling need; the wire conversion keeps it
// off the contract, which carries what the provider reports.
type ProviderDetection struct {
	// ProviderName is the provider's name, "nvidia", "amd", "apple-metal",
	// "intel".
	ProviderName string
	// Overall is the operator-facing verdict of the whole chain.
	Overall DetectionStatus
	// NotApplicableReason is why a provider the platform knows carries no
	// hardware on this machine ("no NVIDIA display controllers on this
	// machine's PCI bus"). Every known provider reports on every machine,
	// so the row set is identical everywhere and only the verdicts differ;
	// this field is how the absent provider says why.
	NotApplicableReason string
	// AccessBackend is the backend the driver gate settled on ("nvml" or
	// "nvidia-smi"); empty when no driver backend is usable, so discovery
	// and sampling refuse rather than guess.
	AccessBackend string
	// DependencyVersions are the versions of the dependency stack the gates
	// read (the driver, the NVML library, CUDA, the container toolkit, and
	// the DCGM exporter's image tag when the health gate answered through
	// the pinned image) — the debugging record: a behavior and the versions
	// it happened on are the first pair anyone compares.
	DependencyVersions []ProviderDependencyVersion
	// Devices are the devices found, even when unusable.
	Devices []DetectedHardware
	// Capabilities are the reported capabilities.
	Capabilities []ProviderCapability
	// ProbeEvidence is what the chain ran and what came back — one entry
	// per probe, in the order the chain ran them, always. The transparency
	// record: a verdict that looks wrong is inspected against the exact
	// raw answer the node read.
	ProbeEvidence []probeevidence.Evidence
}

// Usable says whether this provider's hardware can be used at all — the
// driver gate passed, so discovery and sampling may run through the recorded
// access backend. The overall verdict's honest subset: fully_capable and
// partially_capable are usable; hardware_present_but_unusable and
// not_present are not; unspecified (a chain that never completed) must never
// drive discovery.
func (d ProviderDetection) Usable() bool {
	switch d.Overall {
	case DetectionStatusFullyCapable, DetectionStatusPartiallyCapable:
		return d.AccessBackend != ""
	default:
		return false
	}
}

// CapabilityOf is one capability's report by name; false when the provider
// did not report that capability.
func (d ProviderDetection) CapabilityOf(name string) (ProviderCapability, bool) {
	for _, capability := range d.Capabilities {
		if capability.Name == name {
			return capability, true
		}
	}
	return ProviderCapability{}, false
}

// dependencyStateToProtobuf maps the dependency gate's verdict onto the
// wire enum; a row without a state carries available, because the one
// producer that leaves it empty (the Apple Metal row) reports a version only
// when the GPU interface is serving.
func dependencyStateToProtobuf(state DependencyState) platformv1.ProviderDependencyState {
	switch state {
	case DependencyStateNotChecked:
		return platformv1.ProviderDependencyState_PROVIDER_DEPENDENCY_STATE_NOT_CHECKED
	case DependencyStateUnavailable:
		return platformv1.ProviderDependencyState_PROVIDER_DEPENDENCY_STATE_UNAVAILABLE
	case DependencyStateNotApplicable:
		return platformv1.ProviderDependencyState_PROVIDER_DEPENDENCY_STATE_NOT_APPLICABLE
	default:
		return platformv1.ProviderDependencyState_PROVIDER_DEPENDENCY_STATE_AVAILABLE
	}
}

// dependencyFormToProtobuf maps the finding's boundary onto the wire
// enum; unspecified travels as unspecified, never a guess.
func dependencyFormToProtobuf(form DependencyForm) platformv1.ProviderDependencyForm {
	switch form {
	case DependencyFormHost:
		return platformv1.ProviderDependencyForm_PROVIDER_DEPENDENCY_FORM_HOST
	case DependencyFormContainerized:
		return platformv1.ProviderDependencyForm_PROVIDER_DEPENDENCY_FORM_CONTAINERIZED
	default:
		return platformv1.ProviderDependencyForm_PROVIDER_DEPENDENCY_FORM_UNSPECIFIED
	}
}

// capabilityStatusToProtobuf maps the status onto the wire enum.
func capabilityStatusToProtobuf(status CapabilityStatus) platformv1.CapabilityStatus {
	switch status {
	case CapabilityStatusAvailable:
		return platformv1.CapabilityStatus_CAPABILITY_AVAILABLE
	case CapabilityStatusUnavailable:
		return platformv1.CapabilityStatus_CAPABILITY_UNAVAILABLE
	case CapabilityStatusNotChecked:
		return platformv1.CapabilityStatus_CAPABILITY_NOT_CHECKED
	case CapabilityStatusNotApplicable:
		return platformv1.CapabilityStatus_CAPABILITY_NOT_APPLICABLE
	default:
		return platformv1.CapabilityStatus_CAPABILITY_AVAILABLE
	}
}

// detectionStatusToProtobuf maps the verdict onto the wire enum.
func detectionStatusToProtobuf(status DetectionStatus) platformv1.DetectionStatus {
	switch status {
	case DetectionStatusFullyCapable:
		return platformv1.DetectionStatus_DETECTION_STATUS_FULLY_CAPABLE
	case DetectionStatusPartiallyCapable:
		return platformv1.DetectionStatus_DETECTION_STATUS_PARTIALLY_CAPABLE
	case DetectionStatusHardwarePresentButUnusable:
		return platformv1.DetectionStatus_DETECTION_STATUS_HARDWARE_PRESENT_BUT_UNUSABLE
	case DetectionStatusNotApplicableOnPlatform:
		return platformv1.DetectionStatus_DETECTION_STATUS_NOT_APPLICABLE
	case DetectionStatusNotPresent:
		return platformv1.DetectionStatus_DETECTION_STATUS_NOT_PRESENT
	default:
		return platformv1.DetectionStatus_DETECTION_STATUS_UNSPECIFIED
	}
}

// usabilityToProtobuf maps the usability onto the wire enum.
func usabilityToProtobuf(usability Usability) platformv1.HardwareUsability {
	switch usability {
	case UsabilityUsable:
		return platformv1.HardwareUsability_HARDWARE_USABILITY_USABLE
	case UsabilityDriverFailed:
		return platformv1.HardwareUsability_HARDWARE_USABILITY_DRIVER_FAILED
	case UsabilityUnknown:
		return platformv1.HardwareUsability_HARDWARE_USABILITY_UNKNOWN
	case UsabilityNotSupported:
		return platformv1.HardwareUsability_HARDWARE_USABILITY_NOT_SUPPORTED
	default:
		return platformv1.HardwareUsability_HARDWARE_USABILITY_UNSPECIFIED
	}
}

// ToProtobuf converts the detection to the wire message. The node-internal
// fields (AccessBackend, DriverVersion) stay off the wire.
func (d ProviderDetection) ToProtobuf() *platformv1.ProviderDetection {
	message := &platformv1.ProviderDetection{
		ProviderName:        d.ProviderName,
		Overall:             detectionStatusToProtobuf(d.Overall),
		NotApplicableReason: d.NotApplicableReason,
	}
	for _, dependency := range d.DependencyVersions {
		message.DependencyVersions = append(message.DependencyVersions, &platformv1.ProviderDependencyVersion{
			Name:    dependency.Name,
			Version: dependency.Version,
			State:   dependencyStateToProtobuf(dependency.State),
			Reason:  dependency.Reason,
			Form:    dependencyFormToProtobuf(dependency.Form),
		})
	}
	for _, device := range d.Devices {
		message.Devices = append(message.Devices, &platformv1.DetectedHardware{
			DeviceIdentifier: device.DeviceIdentifier,
			Vendor:           device.Vendor,
			ModelName:        device.ModelName,
			PciIdentifier:    device.PciIdentifier,
			Usability:        usabilityToProtobuf(device.Usability),
			UsabilityDetail:  device.UsabilityDetail,
			GpuCoreCount:     device.GpuCoreCount,
		})
	}
	for _, capability := range d.Capabilities {
		message.Capabilities = append(message.Capabilities, &platformv1.ProviderCapability{
			Name:   capability.Name,
			Status: capabilityStatusToProtobuf(capability.Status),
			Reason: capability.Reason,
		})
	}
	for _, evidence := range d.ProbeEvidence {
		message.ProbeEvidence = append(message.ProbeEvidence, &platformv1.ProbeEvidence{
			Probe:  evidence.Probe,
			Output: evidence.Output,
			Error:  evidence.Error,
		})
	}
	return message
}

// detectionFromProtobuf reads a wire detection back into the domain shape.
// The registry is the only writer on the node; this reader exists for the
// tests and for `onprem-ai-node doctor`'s rendering of the stored report.
func detectionFromProtobuf(message *platformv1.ProviderDetection) ProviderDetection {
	if message == nil {
		return ProviderDetection{}
	}
	detection := ProviderDetection{
		ProviderName: message.GetProviderName(),
		Overall:      detectionStatusFromProtobuf(message.GetOverall()),
	}
	for _, dependency := range message.GetDependencyVersions() {
		detection.DependencyVersions = append(detection.DependencyVersions, ProviderDependencyVersion{
			Name:    dependency.GetName(),
			Version: dependency.GetVersion(),
		})
	}
	for _, device := range message.GetDevices() {
		detection.Devices = append(detection.Devices, DetectedHardware{
			DeviceIdentifier: device.GetDeviceIdentifier(),
			Vendor:           device.GetVendor(),
			ModelName:        device.GetModelName(),
			PciIdentifier:    device.GetPciIdentifier(),
			Usability:        usabilityFromProtobuf(device.GetUsability()),
			UsabilityDetail:  device.GetUsabilityDetail(),
			GpuCoreCount:     device.GetGpuCoreCount(),
		})
	}
	for _, capability := range message.GetCapabilities() {
		detection.Capabilities = append(detection.Capabilities, ProviderCapability{
			Name:   capability.GetName(),
			Status: capabilityStatusFromProtobuf(capability.GetStatus()),
			Reason: capability.GetReason(),
		})
	}
	for _, evidence := range message.GetProbeEvidence() {
		detection.ProbeEvidence = append(detection.ProbeEvidence, probeevidence.Evidence{
			Probe:  evidence.GetProbe(),
			Output: evidence.GetOutput(),
			Error:  evidence.GetError(),
		})
	}
	return detection
}

func detectionStatusFromProtobuf(status platformv1.DetectionStatus) DetectionStatus {
	switch status {
	case platformv1.DetectionStatus_DETECTION_STATUS_FULLY_CAPABLE:
		return DetectionStatusFullyCapable
	case platformv1.DetectionStatus_DETECTION_STATUS_PARTIALLY_CAPABLE:
		return DetectionStatusPartiallyCapable
	case platformv1.DetectionStatus_DETECTION_STATUS_HARDWARE_PRESENT_BUT_UNUSABLE:
		return DetectionStatusHardwarePresentButUnusable
	case platformv1.DetectionStatus_DETECTION_STATUS_NOT_PRESENT:
		return DetectionStatusNotPresent
	default:
		return DetectionStatusUnspecified
	}
}

func capabilityStatusFromProtobuf(status platformv1.CapabilityStatus) CapabilityStatus {
	switch status {
	case platformv1.CapabilityStatus_CAPABILITY_UNAVAILABLE:
		return CapabilityStatusUnavailable
	case platformv1.CapabilityStatus_CAPABILITY_NOT_CHECKED:
		return CapabilityStatusNotChecked
	case platformv1.CapabilityStatus_CAPABILITY_NOT_APPLICABLE:
		return CapabilityStatusNotApplicable
	default:
		return CapabilityStatusAvailable
	}
}

func usabilityFromProtobuf(usability platformv1.HardwareUsability) Usability {
	switch usability {
	case platformv1.HardwareUsability_HARDWARE_USABILITY_USABLE:
		return UsabilityUsable
	case platformv1.HardwareUsability_HARDWARE_USABILITY_DRIVER_FAILED:
		return UsabilityDriverFailed
	case platformv1.HardwareUsability_HARDWARE_USABILITY_UNKNOWN:
		return UsabilityUnknown
	case platformv1.HardwareUsability_HARDWARE_USABILITY_NOT_SUPPORTED:
		return UsabilityNotSupported
	default:
		return UsabilityUnknown
	}
}
