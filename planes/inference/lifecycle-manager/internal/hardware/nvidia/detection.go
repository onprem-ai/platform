// The NVIDIA detection chain (the four gates of
// docs/architecture/hardware-detection.md): hardware present, driver usable, container
// runtime for this vendor, health monitoring — each gate's failure marks
// every downstream capability not_checked, and every reason an operator
// reads says what was tested, why it stopped, and the next step. The chain
// replaces the old binary probe: the provider now answers with the full
// detection, and the devices it found are reported even when unusable.

package nvidia

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// nvidiaPciVendorID is NVIDIA's PCI vendor id; /dev/nvidia* are the driver's
// device nodes — the two things gate 1 looks for.
const (
	nvidiaPciVendorID       = "10de"
	nvidiaDeviceGlob        = "/dev/nvidia*"
	defaultProbeDialTimeout = 5 * time.Second
)

// DetectionDependencies carries the seams the container and health gates
// probe through. Both default to the shared implementations — the same
// containers.Probe the node's own startup verdict uses, and the same
// dcgm.ProbeAvailability the health-monitoring manager owns — so the
// detection's answer can never disagree with the wiring it gates. The
// composition root wires the settings-backed versions; the defaults keep
// every other caller (the doctor, the collector child) on the identical
// implementation with the default settings.
type DetectionDependencies struct {
	// DockerRuntimeProbe answers the container gate: the shared Docker
	// runtime probe run over this provider's devices. Nil means the
	// standard probe with the default settings.
	DockerRuntimeProbe func(devices []domain.ComputeDevice) containers.ProbeResult
	// DcgmHealthProbe answers the health-monitoring gate: whether DCGM is
	// available on this host. Nil means the standard probe.
	DcgmHealthProbe func(ctx context.Context) dcgm.Availability
}

// dockerProbe runs the container gate's probe: the shared implementation,
// never a second copy.
func (d DetectionDependencies) dockerProbe(devices []domain.ComputeDevice) containers.ProbeResult {
	if d.DockerRuntimeProbe != nil {
		return d.DockerRuntimeProbe(devices)
	}
	timeout := defaultProbeDialTimeout
	return containers.Probe(
		func(socketPath string) (containers.DockerClient, error) {
			return containers.Dial(socketPath, timeout)
		},
		devices,
		containers.ProbeSettings{},
	)
}

// dcgmProbe runs the health-monitoring gate's probe.
func (d DetectionDependencies) dcgmProbe(ctx context.Context) dcgm.Availability {
	if d.DcgmHealthProbe != nil {
		return d.DcgmHealthProbe(ctx)
	}
	return dcgm.ProbeAvailability(ctx, func() (containers.DockerClient, error) {
		return containers.Dial(containers.ResolveSocket(nil), defaultProbeDialTimeout)
	}, dcgm.DefaultExporterImage)
}

// driverGateOutcome is gate 2's answer: the backend the driver stack
// answered through, the dependency versions it reported (the driver, the
// NVML library, CUDA — the debugging record), the exact error when no
// backend is usable, and the probe evidence of every backend it tried.
type driverGateOutcome struct {
	backend            string // backendNVML, backendSMI, or empty when the gate failed
	dependencyVersions []hardware.ProviderDependencyVersion
	evidence           []probeevidence.Evidence
	failed             bool
	err                error
}

// nvmlLibraryProbeDescription is the NVML library probe's one-line
// description in the evidence record.
const nvmlLibraryProbeDescription = "initialize the NVML library (the NVIDIA driver's monitoring interface) and count the GPUs it sees"

// probeDriver runs the driver gate: NVML first, the nvidia-smi fallback
// second — the same chain the old binary probe ran, its operator-visible
// texts preserved verbatim, now reported as the gate's outcome instead of
// the provider's whole answer. Every backend the gate tried is captured as
// probe evidence, successful or not.
func (p *Provider) probeDriver() driverGateOutcome {
	var evidence []probeevidence.Evidence
	var bindingError error
	if err := p.binding.initialize(); err != nil {
		bindingError = err
		evidence = append(evidence, probeevidence.Capture(nvmlLibraryProbeDescription, "", err))
	} else {
		p.initialized = true
		count, countErr := p.binding.deviceCount()
		switch {
		case countErr == nil && count > 0:
			evidence = append(evidence, probeevidence.Capture(nvmlLibraryProbeDescription,
				fmt.Sprintf("the NVML library answered with %d GPUs", count), nil))
			// The driver answered through NVML; read the dependency stack's
			// versions for the operator-facing report and the debugging
			// record — the driver, the NVML library itself (the version that
			// changes between binding upgrades, which is why the chain reads
			// it explicitly), and the CUDA driver version. A version read
			// failure does not fail the gate: the driver works, and an
			// unreadable version is a missing detail, not a broken driver —
			// so the row carries the missing detail as its reason, never a
			// silent absence.
			var versions []hardware.ProviderDependencyVersion
			if driver, err := p.binding.systemDriverVersion(); err == nil && driver != "" {
				versions = append(versions, hardware.ProviderDependencyVersion{
					Name: hardware.DependencyVersionDriver, Version: driver,
					State: hardware.DependencyStateAvailable,
					Form:  hardware.DependencyFormHost})
			} else {
				versions = append(versions, hardware.ProviderDependencyVersion{
					Name:   hardware.DependencyVersionDriver,
					State:  hardware.DependencyStateUnavailable,
					Form:   hardware.DependencyFormHost,
					Reason: "the driver works but its version could not be read through the NVML interface",
				})
			}
			if library, err := p.binding.systemNVMLVersion(); err == nil && library != "" {
				versions = append(versions, hardware.ProviderDependencyVersion{
					Name: hardware.DependencyVersionNVMLLibrary, Version: library,
					State: hardware.DependencyStateAvailable,
					Form:  hardware.DependencyFormHost})
			} else {
				versions = append(versions, hardware.ProviderDependencyVersion{
					Name:   hardware.DependencyVersionNVMLLibrary,
					State:  hardware.DependencyStateUnavailable,
					Form:   hardware.DependencyFormHost,
					Reason: "the NVML library works but its version could not be read",
				})
			}
			if cuda, err := p.binding.systemCudaDriverVersion(); err == nil && cuda != 0 {
				versions = append(versions, hardware.ProviderDependencyVersion{
					Name: hardware.DependencyVersionCUDA, Version: cudaVersionString(cuda),
					State: hardware.DependencyStateAvailable,
					Form:  hardware.DependencyFormHost})
			} else {
				versions = append(versions, hardware.ProviderDependencyVersion{
					Name:   hardware.DependencyVersionCUDA,
					State:  hardware.DependencyStateUnavailable,
					Form:   hardware.DependencyFormHost,
					Reason: "the CUDA driver version could not be read through the NVML interface",
				})
			}
			return driverGateOutcome{backend: backendNVML, dependencyVersions: versions, evidence: evidence}
		case countErr != nil:
			bindingError = countErr
			evidence = append(evidence, probeevidence.Capture(nvmlLibraryProbeDescription,
				"the NVML library initialized", countErr))
		default:
			bindingError = fmt.Errorf("NVML found no visible NVIDIA GPUs")
			evidence = append(evidence, probeevidence.Capture(nvmlLibraryProbeDescription,
				"the NVML library initialized and sees no GPUs", nil))
		}
		p.binding.shutdown()
		p.initialized = false
	}

	smiPath, err := execLookPath("nvidia-smi")
	evidence = append(evidence, probeevidence.Capture(
		"locate nvidia-smi on this machine's PATH", smiPath, err))
	if err != nil {
		return driverGateOutcome{
			evidence: evidence,
			failed:   true,
			err:      fmt.Errorf("NVML unavailable (%w); nvidia-smi not found", bindingError), //nolint:staticcheck // deliberately capitalized operator-facing wording
		}
	}
	rows, smiRaw, smiErr := runSmiQuery(smiPath, smiTelemetryQuery)
	evidence = append(evidence, probeevidence.CaptureCommand(
		smiPath+" --query-gpu="+smiTelemetryQuery+" "+smiQueryArgs, smiRaw, smiErr))
	if smiErr != nil {
		// Both backends failed: the driver error carries BOTH complete
		// reasons — the NVML failure is the primary diagnostic and the smi
		// failure the secondary, and dropping either would hide the
		// operator's best clue from them.
		return driverGateOutcome{evidence: evidence, failed: true, err: fmt.Errorf(
			"NVML failed (%w); nvidia-smi also failed: %w", bindingError, smiErr)}
	}
	if len(rows) == 0 {
		return driverGateOutcome{
			evidence: evidence,
			failed:   true,
			err:      fmt.Errorf("nvidia-smi found no visible NVIDIA GPUs"), //nolint:staticcheck // deliberately capitalized operator-facing wording
		}
	}
	// The smi backend reports the driver version itself (the query's last
	// column); the NVML library and CUDA versions are NVML-library facts
	// and stay absent here — the honest shape, never a guessed value.
	var versions []hardware.ProviderDependencyVersion
	if driver := rows[0][smiDriverVersionColumn]; driver != "" {
		versions = append(versions, hardware.ProviderDependencyVersion{
			Name: hardware.DependencyVersionDriver, Version: driver})
	}
	return driverGateOutcome{backend: backendSMI, dependencyVersions: versions, evidence: evidence}
}

// Probe runs the four-gate detection chain and answers with the full
// detection.
func (p *Provider) Probe(ctx context.Context) hardware.ProviderDetection {
	// Gate 1 — hardware present: the driver-independent evidence. The PCI
	// scan and the device nodes need no driver, so this gate answers before
	// anything can fail for a driver reason, and its failure means no
	// NVIDIA GPU exists in this machine at all.
	presence, evidence := p.vendorHardwareScan()
	if !presence.Found {
		return nvidiaNotPresent(evidence)
	}

	// Gate 2 — driver usable. Failure names the GPUs the PCI scan found
	// with the exact driver error, so the operator sees what is in the
	// machine and why it cannot be used.
	driver := p.probeDriver()
	evidence = append(evidence, driver.evidence...)
	if driver.failed {
		detection := hardware.ProviderDetection{
			ProviderName:  "nvidia",
			Overall:       hardware.DetectionStatusHardwarePresentButUnusable,
			Devices:       detectedHardwareFromPresence(presence, hardware.UsabilityDriverFailed, driver.err.Error()),
			ProbeEvidence: evidence,
		}
		blocked := driverBlockedCapabilities()
		blocked[0] = hardware.ProviderCapability{
			Name:   hardware.CapabilityInferenceDirectProcess,
			Status: hardware.CapabilityStatusUnavailable,
			Reason: "an NVIDIA GPU was found in this machine but the driver failed, so nothing " +
				"can run on it: " + driver.err.Error() + ". Reinstall or update the NVIDIA driver " +
				"on this machine (on Ubuntu: `sudo ubuntu-drivers autoinstall`, or install the " +
				"driver package your distribution ships), then run `onprem-ai-node doctor` again",
		}
		detection.Capabilities = blocked
		return detection
	}

	// The driver answered. Enumerate its devices for the detection's device
	// list — the same enumeration discovery uses, so the detection and the
	// inventory can never name different GPUs. An enumeration failure on a
	// working driver is the defect class, reported as the gate failing with
	// the exact reason rather than a silent device-less report.
	observations, enumErr := p.enumerateDriverDevices(driver.backend)
	if enumErr != nil {
		evidence = append(evidence, probeevidence.Capture(
			"enumerate the GPUs through the "+driver.backend+" backend", "", enumErr))
		detection := hardware.ProviderDetection{
			ProviderName:  "nvidia",
			Overall:       hardware.DetectionStatusHardwarePresentButUnusable,
			AccessBackend: "",
			// The dependency versions the driver gate did read ride along:
			// an enumeration failure on a working driver keeps the record of
			// which stack it was.
			DependencyVersions: driver.dependencyVersions,
			Devices:            detectedHardwareFromPresence(presence, hardware.UsabilityDriverFailed, enumErr.Error()),
			ProbeEvidence:      evidence,
		}
		blocked := driverBlockedCapabilities()
		blocked[0] = hardware.ProviderCapability{
			Name:   hardware.CapabilityInferenceDirectProcess,
			Status: hardware.CapabilityStatusUnavailable,
			Reason: "the NVIDIA driver answered but the GPUs could not be read through it: " +
				enumErr.Error() + ". This looks like a defect in this node's software or a " +
				"wedged driver stack rather than a host condition; if reinstalling the NVIDIA " +
				"driver does not clear it, send the logs to support",
		}
		detection.Capabilities = blocked
		return detection
	}
	evidence = append(evidence, probeevidence.Capture(
		"enumerate the GPUs through the "+driver.backend+" backend",
		fmt.Sprintf("the %s backend enumerated %d GPUs", driver.backend, len(observations)), nil))
	devices := detectedHardwareFromObservations(observations, presence)

	// Gate 3 — the container runtime for this vendor: the shared Docker
	// runtime probe over this provider's devices, whose GPU-reachable check
	// is exactly "Docker reachable and the NVIDIA container runtime
	// registered".
	probe := p.deps.dockerProbe(domainDevicesFromObservations(observations))
	evidence = append(evidence, probeevidence.Capture(
		"probe the Docker runtime for NVIDIA containers (the shared Docker runtime probe)",
		probe.Message, nil))
	containerAvailable := probe.NodeStatus == containers.NodeStatusAvailable &&
		probe.ExecutionClass == containers.ExecutionClassContainer
	var containerReason string
	if !containerAvailable {
		reasonCode := probe.ReasonCode
		if reasonCode == "" {
			reasonCode = containers.ReasonDockerProbeFailed
		}
		containerReason = "the NVIDIA driver works but containers cannot use the GPU: " +
			probe.Message + ". " + containers.OperatorNextStep(reasonCode)
	}

	// Gate 4 — health monitoring: DCGM. Non-blocking by design — everything
	// upstream works, and this gate only decides whether hardware health
	// monitoring is available. It is not checked when the container gate
	// failed, because the exporter runs as a container.
	var healthAvailability *dcgm.Availability
	if containerAvailable {
		availability := p.deps.dcgmProbe(ctx)
		healthAvailability = &availability
		evidence = append(evidence, probeevidence.Capture(
			"check whether the DCGM health monitoring container is available (the shared DCGM availability probe)",
			dcgmProbeAnswer(availability), nil))
	}

	// The dependency-version record: what the driver gate read, plus the
	// container toolkit and the DCGM exporter, each carrying its verdict —
	// every expected dependency has a row, because an absent row leaves the
	// operator guessing and the absent row is often the diagnostic itself:
	// the container-gated dependencies disappear exactly when the container
	// runtime probe failed, which is the fact the operator most needs.
	// A version rides only an available row; every other row carries its
	// reason instead.
	dependencyVersions := append([]hardware.ProviderDependencyVersion(nil), driver.dependencyVersions...)

	// The host CUDA toolkit: a host lookup, never Docker-gated, because
	// what it answers (is a toolkit installed on this machine) is
	// independent of whether containers work. Non-blocking: a detail,
	// never a gate. The row always carries its verdict, and the reason
	// says when it matters at all.
	toolkitRow := hardware.ProviderDependencyVersion{
		Name:  hardware.DependencyVersionCUDAToolkit,
		State: hardware.DependencyStateUnavailable,
		Form:  hardware.DependencyFormHost,
		Reason: "no CUDA toolkit on this host; container engines bring their own, " +
			"so this matters only for direct-process GPU engines that use the host's CUDA",
	}
	nvccPath, nvccErr := execLookPath("nvcc")
	evidence = append(evidence, probeevidence.Capture(
		"locate nvcc, the CUDA toolkit's compiler, on this machine's PATH", nvccPath, nvccErr))
	if nvccErr == nil {
		nvccVersion, nvccRaw, nvccVersionErr := cudaToolkitVersion()
		evidence = append(evidence, probeevidence.CaptureCommand("nvcc --version", nvccRaw, nvccVersionErr))
		if nvccVersionErr == nil {
			toolkitRow.State = hardware.DependencyStateAvailable
			toolkitRow.Version = nvccVersion
			toolkitRow.Reason = ""
		} else {
			toolkitRow.Reason = "a CUDA toolkit is installed but its version could not be read: " + nvccVersionErr.Error()
		}
	}
	dependencyVersions = append(dependencyVersions, toolkitRow)
	if containerAvailable {
		toolkit, toolkitRaw, toolkitErr := toolkitVersion()
		evidence = append(evidence, probeevidence.CaptureCommand("nvidia-ctk --version", toolkitRaw, toolkitErr))
		if toolkitErr == nil && toolkit != "" {
			dependencyVersions = append(dependencyVersions, hardware.ProviderDependencyVersion{
				Name: hardware.DependencyVersionNvidiaContainerToolkit, Version: toolkit,
				State: hardware.DependencyStateAvailable,
				Form:  hardware.DependencyFormHost})
		} else {
			dependencyVersions = append(dependencyVersions, hardware.ProviderDependencyVersion{
				Name:  hardware.DependencyVersionNvidiaContainerToolkit,
				State: hardware.DependencyStateUnavailable,
				Form:  hardware.DependencyFormHost,
				Reason: "the container runtime works but the NVIDIA Container Toolkit could not be read" +
					" (nvidia-ctk --version did not answer); install it and run onprem-ai-node doctor to confirm",
			})
		}
	} else {
		dependencyVersions = append(dependencyVersions, hardware.ProviderDependencyVersion{
			Name:   hardware.DependencyVersionNvidiaContainerToolkit,
			State:  hardware.DependencyStateNotChecked,
			Reason: "not checked because the container runtime probe failed: " + probe.Message,
		})
	}
	// The exporter's row: one row whatever the verdict, the verdict chosen
	// by what could run.
	exporterRow := hardware.ProviderDependencyVersion{
		Name:   hardware.DependencyVersionDcgmExporter,
		State:  hardware.DependencyStateNotChecked,
		Reason: "not checked because the container runtime probe failed: " + probe.Message,
	}
	switch {
	case healthAvailability != nil && healthAvailability.Available && healthAvailability.ExporterVersion != "":
		exporterRow.State = hardware.DependencyStateAvailable
		exporterRow.Version = healthAvailability.ExporterVersion
		exporterRow.Reason = ""
	case healthAvailability != nil && healthAvailability.Available:
		exporterRow.State = hardware.DependencyStateUnavailable
		exporterRow.Reason = "the DCGM health monitoring container is available but its exporter version could not be read"
	case containerAvailable:
		exporterRow.State = hardware.DependencyStateUnavailable
		exporterRow.Reason = "the DCGM health monitoring container is not available on this machine's container runtime"
	}
	dependencyVersions = append(dependencyVersions, exporterRow)

	// The capability report, in the universal order.
	perProcess := hardware.ProviderCapability{Name: hardware.CapabilityMonitoringPerProcess, Status: hardware.CapabilityStatusAvailable}
	if driver.backend != backendNVML {
		perProcess = hardware.ProviderCapability{
			Name:   hardware.CapabilityMonitoringPerProcess,
			Status: hardware.CapabilityStatusUnavailable,
			Reason: "per-process GPU accounting needs the NVML driver interface, and this " +
				"machine's driver stack only answers through nvidia-smi, which does not report " +
				"per-process tables. Fixing the NVIDIA driver (the direct-process capability " +
				"above says how) restores it",
		}
	}
	container := hardware.ProviderCapability{Name: hardware.CapabilityInferenceContainer, Status: hardware.CapabilityStatusAvailable}
	if !containerAvailable {
		container = hardware.ProviderCapability{
			Name:   hardware.CapabilityInferenceContainer,
			Status: hardware.CapabilityStatusUnavailable,
			Reason: containerReason,
		}
	}
	deviceHealth := hardware.ProviderCapability{Name: hardware.CapabilityMonitoringDeviceHealth, Status: hardware.CapabilityStatusAvailable}
	switch {
	case healthAvailability == nil:
		deviceHealth = hardware.ProviderCapability{
			Name:   hardware.CapabilityMonitoringDeviceHealth,
			Status: hardware.CapabilityStatusNotChecked,
			Reason: "not checked: the container gate failed, and the DCGM health monitoring " +
				"container cannot be tested without it; fix the container capability first " +
				"(its reason above says how)",
		}
	case !healthAvailability.Available:
		deviceHealth = hardware.ProviderCapability{
			Name:   hardware.CapabilityMonitoringDeviceHealth,
			Status: hardware.CapabilityStatusUnavailable,
			Reason: "Inference works but " + healthAvailability.Reason,
		}
	}
	capabilities := []hardware.ProviderCapability{
		{Name: hardware.CapabilityInferenceDirectProcess, Status: hardware.CapabilityStatusAvailable},
		container,
		perProcess,
		deviceHealth,
	}

	overall := hardware.DetectionStatusFullyCapable
	for _, capability := range capabilities {
		if capability.Status == hardware.CapabilityStatusUnavailable {
			overall = hardware.DetectionStatusPartiallyCapable
		}
	}
	return hardware.ProviderDetection{
		ProviderName:       "nvidia",
		Overall:            overall,
		AccessBackend:      driver.backend,
		DependencyVersions: dependencyVersions,
		Devices:            devices,
		Capabilities:       capabilities,
		ProbeEvidence:      evidence,
	}
}

// enumerateDriverDevices enumerates the GPUs through the backend the driver
// gate settled on — the same enumeration discovery runs, one implementation.
func (p *Provider) enumerateDriverDevices(backend string) ([]domain.ComputeDeviceObservation, error) {
	switch backend {
	case backendNVML:
		return p.discoverWithNVML()
	case backendSMI:
		return discoverWithSmi()
	default:
		return nil, fmt.Errorf("the NVIDIA provider enumerated devices before the driver gate settled on a backend (backend %q)", backend)
	}
}

// nvidiaNotPresent is gate 1's failure: no NVIDIA GPU in this machine, and
// every capability not_checked naming the gate that blocked it.
func nvidiaNotPresent(evidence []probeevidence.Evidence) hardware.ProviderDetection {
	reason := "not checked: no NVIDIA GPU was found in this machine (the node looked at this " +
		"machine's PCI device list for NVIDIA display controllers, at /dev/nvidia* device " +
		"nodes, and at lspci; what was read is in this detection's details), so this " +
		"capability could not be tested"
	capabilities := make([]hardware.ProviderCapability, 0, len(hardware.UniversalCapabilityNames))
	for _, name := range hardware.UniversalCapabilityNames {
		capabilities = append(capabilities, hardware.ProviderCapability{
			Name: name, Status: hardware.CapabilityStatusNotChecked, Reason: reason,
		})
	}
	return hardware.ProviderDetection{
		ProviderName:  "nvidia",
		Overall:       hardware.DetectionStatusNotPresent,
		Capabilities:  capabilities,
		ProbeEvidence: evidence,
	}
}

// dcgmProbeAnswer renders the DCGM availability probe's answer for the
// evidence record.
func dcgmProbeAnswer(availability dcgm.Availability) string {
	if availability.Available {
		answer := "the DCGM health monitoring probe answered: available"
		if availability.Backend != "" {
			answer += " through the " + availability.Backend + " backend"
		}
		if availability.ExporterVersion != "" {
			answer += " (exporter version " + availability.ExporterVersion + ")"
		}
		return answer
	}
	if availability.Reason != "" {
		return "the DCGM health monitoring probe answered: not available: " + availability.Reason
	}
	return "the DCGM health monitoring probe answered: not available"
}

// driverBlockedCapabilities is the four capabilities with the driver gate's
// blocker, for the paths where the driver failed: direct-process first (the
// caller replaces it with its own specific verdict), the rest blocked.
func driverBlockedCapabilities() []hardware.ProviderCapability {
	reason := "not checked: the NVIDIA driver gate failed, so this could not be tested; fix " +
		"the driver first (the direct-process capability's reason says how)"
	return []hardware.ProviderCapability{
		{Name: hardware.CapabilityInferenceDirectProcess, Status: hardware.CapabilityStatusNotChecked, Reason: reason},
		{Name: hardware.CapabilityInferenceContainer, Status: hardware.CapabilityStatusNotChecked, Reason: reason},
		{Name: hardware.CapabilityMonitoringPerProcess, Status: hardware.CapabilityStatusNotChecked, Reason: reason},
		{Name: hardware.CapabilityMonitoringDeviceHealth, Status: hardware.CapabilityStatusNotChecked, Reason: reason},
	}
}

// detectedHardwareFromPresence maps the PCI scan's devices into the
// detection's device list — the driverless view of what is in the machine:
// PCI address as the identifier, PCI ids as the only identity, and the
// usability the caller's gate verdict decided.
func detectedHardwareFromPresence(
	presence hardware.Presence, usability hardware.Usability, detail string,
) []hardware.DetectedHardware {
	devices := make([]hardware.DetectedHardware, 0, len(presence.Devices))
	for _, observed := range presence.Devices {
		devices = append(devices, hardware.DetectedHardware{
			DeviceIdentifier: observed.Address,
			Vendor:           "nvidia",
			PciIdentifier:    observed.PciIdentifier(),
			Usability:        usability,
			UsabilityDetail:  detail,
		})
	}
	if len(devices) == 0 && presence.Found {
		// Hardware was found through the device nodes, which name no PCI
		// device: one entry with the fact that is known, so the list is
		// never empty when hardware exists.
		devices = append(devices, hardware.DetectedHardware{
			Vendor:          "nvidia",
			Usability:       usability,
			UsabilityDetail: detail,
		})
	}
	return devices
}

// detectedHardwareFromObservations maps the working driver's enumerated
// GPUs into the detection's device list: the GPU UUID as the identifier,
// the name the driver reported, and the PCI ids joined in from the presence
// scan when the bus address matches.
func detectedHardwareFromObservations(
	observations []domain.ComputeDeviceObservation, presence hardware.Presence,
) []hardware.DetectedHardware {
	pciIDsByAddress := map[string]string{}
	for _, observed := range presence.Devices {
		pciIDsByAddress[normalizeBusAddress(observed.Address)] = observed.PciIdentifier()
	}
	devices := make([]hardware.DetectedHardware, 0, len(observations))
	for _, observation := range observations {
		identifier := observationDeviceIdentifier(observation)
		modelName := ""
		if observation.DisplayName != nil {
			modelName = *observation.DisplayName
		}
		pciIdentifier := ""
		if observation.Pci != nil && observation.Pci.Address != nil {
			pciIdentifier = pciIDsByAddress[normalizeBusAddress(*observation.Pci.Address)]
		}
		devices = append(devices, hardware.DetectedHardware{
			DeviceIdentifier: identifier,
			Vendor:           "nvidia",
			ModelName:        modelName,
			PciIdentifier:    pciIdentifier,
			Usability:        hardware.UsabilityUsable,
		})
	}
	return devices
}

// observationDeviceIdentifier is the observation's stable identity.
func observationDeviceIdentifier(observation domain.ComputeDeviceObservation) string {
	if observation.ProviderDeviceID != nil && *observation.ProviderDeviceID != "" {
		return *observation.ProviderDeviceID
	}
	if observation.ComputeDeviceID != nil {
		return *observation.ComputeDeviceID
	}
	return ""
}

// normalizeBusAddress lowercases and strips a PCI bus address so the NVML
// spelling ("00000000:01:00.0") joins against the kernel's
// ("0000:01:00.0") — the domain part is zero-padded in one and absent in
// the other, so both are reduced to the segment-and-device tail.
func normalizeBusAddress(address string) string {
	address = strings.ToLower(strings.TrimSpace(address))
	if segment := strings.LastIndex(address, ":"); segment >= 0 {
		return address[segment+1:]
	}
	return address
}

// domainDevicesFromObservations maps the enumerated GPUs into the domain
// shape the Docker runtime probe reads — the probe's GPU-reachable check
// needs the vendor and the kind, and every enumerated GPU is both.
func domainDevicesFromObservations(observations []domain.ComputeDeviceObservation) []domain.ComputeDevice {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	devices := make([]domain.ComputeDevice, 0, len(observations))
	for _, observation := range observations {
		devices = append(devices, domain.ComputeDevice{
			ComputeDeviceID:  observationDeviceIdentifier(observation),
			Kind:             &kind,
			Vendor:           &vendor,
			Provider:         "nvidia",
			ProviderDeviceID: observation.ProviderDeviceID,
		})
	}
	return devices
}

// cudaVersionString renders NVML's packed CUDA driver version
// (major*1000 + minor*10, 13020 → "13.2") into the spelling CUDA itself
// uses.
func cudaVersionString(packed uint32) string {
	major := packed / 1000
	minor := (packed % 1000) / 10
	return fmt.Sprintf("%d.%d", major, minor)
}

// toolkitVersion reads the NVIDIA Container Toolkit's version through the
// `nvidia-ctk --version` seam — the debug guide's own check, so the
// detection and the guide can never disagree about what to run. The raw
// output rides along for the probe evidence. The output opens with the
// version line:
//
//	NVIDIA Container Toolkit CLI version 1.19.1
//
// The first version-shaped token is the answer; an unreadable or
// versionless answer is an absent dependency, never a failed gate.
func toolkitVersion() (version string, rawOutput []byte, err error) {
	output, err := execToolkitVersionOutput()
	if err != nil {
		return "", output, fmt.Errorf("nvidia-ctk --version failed: %w", err)
	}
	for _, field := range strings.Fields(string(output)) {
		if versionPattern.MatchString(field) {
			return field, output, nil
		}
	}
	return "", output, fmt.Errorf("nvidia-ctk --version output contained no version: %q", strings.TrimSpace(string(output)))
}

// cudaToolkitVersion reads the host CUDA toolkit's version from
// `nvcc --version`, whose output carries the release on a line like "Cuda
// compilation tools, release 12.4, V12.4.131" — the release number is the
// version the dependency row reports.
func cudaToolkitVersion() (version string, rawOutput []byte, err error) {
	output, err := execNvccVersionOutput()
	if err != nil {
		return "", output, fmt.Errorf("nvcc --version failed: %w", err)
	}
	release := nvccReleasePattern.FindStringSubmatch(string(output))
	if release == nil {
		return "", output, fmt.Errorf(
			"nvcc --version output contained no release version: %q", strings.TrimSpace(string(output)))
	}
	return release[1], output, nil
}

// nvccReleasePattern reads the release number from nvcc's version line.
var nvccReleasePattern = regexp.MustCompile(`release ([0-9]+\.[0-9]+)`)

// versionPattern is a version-shaped token: dotted integers with an
// optional trailing suffix ("1.19.1", "595.71.05", "13.0.0rc2").
var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+(?:\.[0-9]+)?[0-9A-Za-z.-]*$`)
