// Package nvidia is the NVIDIA hardware provider: NVML for inventory and
// telemetry, the nvidia-smi CSV fallback when NVML sees no GPUs, the model
// alias table, and the backend names "nvml" and "nvidia-smi".
package nvidia

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// Backend names: the NVML library and the nvidia-smi fallback.
const (
	backendNVML = "nvml"
	backendSMI  = "nvidia-smi"
)

// modelAliases canonicalizes marketing names, in order: the first alias whose
// key is a substring of the canonical name wins.
var modelAliases = []struct{ key, canonical string }{
	{"rtx-pro-6000-blackwell", "nvidia-rtx-pro-6000-blackwell"},
	{"rtx-6000-blackwell", "nvidia-rtx-pro-6000-blackwell"},
	{"gh200", "nvidia-gh200"},
	{"h200", "nvidia-h200"},
	{"h100", "nvidia-h100"},
	{"b200", "nvidia-b200"},
	{"b300", "nvidia-b300"},
}

// canonicalModel canonicalizes a device name and applies the alias table.
func canonicalModel(name string) string {
	canonical := domain.CanonicalizeID(name)
	for _, alias := range modelAliases {
		if strings.Contains(canonical, alias.key) {
			return alias.canonical
		}
	}
	return canonical
}

// memoryInfo is the device memory sample. Reserved is the part of Total the
// driver keeps for itself (NVML's v2 memory info); nil when the driver answers
// only the v1 call, which has no such figure.
type memoryInfo struct {
	Total    uint64
	Used     uint64
	Reserved *uint64
}

// nvmlUtilization is the device utilization sample.
type nvmlUtilization struct {
	GPU float64
}

// errCounterNotSupported is the device seam's answer when the card does not
// expose a counter (NVML answers NOT_SUPPORTED): a fact about the card, so
// the telemetry leaves the field unset rather than recording a zero that
// would lie.
var errCounterNotSupported = errors.New("this GPU does not report this counter")

// notSupported checks a seam error for the not-supported fact.
func notSupported(err error) bool { return errors.Is(err, errCounterNotSupported) }

// nvmlDevice is the NVML device seam the provider needs; the real binding lives
// behind a Linux build tag, and tests provide fakes.
type nvmlDevice interface {
	Name() (string, error)
	UUID() (string, error)
	pciBusID() (string, error)
	memoryInfo() (memoryInfo, error)
	// cudaComputeCapability reads the GPU's CUDA compute capability; it
	// returns errCounterNotSupported when the driver does not report it.
	cudaComputeCapability() (major, minor int, err error)
	utilizationRates() (nvmlUtilization, error)
	TemperatureCelsius() (float64, error)
	powerUsageMilliwatts() (uint64, error)
	// The health-counter reads (the per-card telemetry of
	// docs/architecture/hardware-detection.md). Each returns errCounterNotSupported
	// when the card does not expose the counter — a fact about the card,
	// never a read failure.
	eccErrorCounter(corrected, volatile bool) (uint64, error)
	remappedRows() (correctedRows, uncorrectableRows uint32, pending, failure bool, err error)
	totalEnergyMillijoules() (uint64, error)
	smClockMegaHertz() (uint32, error)
	memoryClockMegaHertz() (uint32, error)
	currentThrottleReasons() (uint64, error)
	// The power, PCIe, fan and performance-state reads of each sample, and
	// the fixed limits read with the inventory. Each returns
	// errCounterNotSupported when the GPU does not report the value (a
	// passively cooled GPU has no fan speed), never a zero.
	//
	// They are single NVML calls, one per value, like the counters above.
	// NVML's batch read (nvmlDeviceGetFieldValues) was considered and not
	// used: most of these values have no field id (the power limits, the
	// performance state, the VBIOS version), the Go binding's reuse of the
	// result buffer adds the old value into the new one
	// (github.com/NVIDIA/go-nvml issue 46), and every call is a fast read of
	// the driver's memory, sampled every few seconds.
	enforcedPowerLimitMilliwatts() (uint32, error)
	// pcieLinkGeneration / pcieLinkWidth read the link now, or its maximum
	// when maximum is true.
	pcieLinkGeneration(maximum bool) (uint32, error)
	pcieLinkWidth(maximum bool) (uint32, error)
	fanSpeedPercent() (uint32, error)
	performanceState() (uint32, error)
	powerLimitDefaultMilliwatts() (uint32, error)
	powerLimitRangeMilliwatts() (minLimit, maxLimit uint32, err error)
	// temperatureThresholdCelsius reads the slowdown threshold, or the
	// shutdown threshold when shutdown is true.
	temperatureThresholdCelsius(shutdown bool) (uint32, error)
	vbiosVersion() (string, error)
	// maxClockMegaHertz reads the highest SM clock, or the highest memory
	// clock when memory is true.
	maxClockMegaHertz(memory bool) (uint32, error)
	// The topology reads (topology.go): how the GPU is attached to the
	// machine and how it connects to another GPU. Each returns
	// errCounterNotSupported when the driver or the GPU does not report the
	// value, never a zero.
	//
	// numaNodeIDs reads the NUMA nodes whose memory is closest to the GPU,
	// cpuAffinity the CPUs closest to it, both as the indexes of the bits
	// NVML set.
	numaNodeIDs() ([]uint32, error)
	cpuAffinity() ([]uint32, error)
	// nvlinkLink reads one NVLink link by index. ok is false past the GPU's
	// last link (NVML answers INVALID_ARGUMENT there: an older driver knows
	// fewer links than the header's maximum). details asks also for an active
	// link's version and remote end; without it only the state is read, the
	// cheap read the telemetry sample makes every few seconds.
	nvlinkLink(index int, details bool) (link nvlinkLinkState, ok bool, err error)
	// nvlinkFabric reads the NVLink fabric's registration on NVSwitch
	// systems; errCounterNotSupported where there is none, or where the
	// driver predates the call.
	nvlinkFabric() (nvlinkFabricState, error)
	// commonAncestor reads the PCIe path to the other GPU; p2pStatus whether
	// the driver allows direct copies of one kind from this GPU to it.
	commonAncestor(other nvmlDevice) (pciePathLevel, error)
	p2pStatus(other nvmlDevice, kind p2pKind) (string, error)
}

// nvmlBinding is the NVML library seam.
type nvmlBinding interface {
	initialize() error
	shutdown()
	deviceCount() (int, error)
	deviceByIndex(index int) (nvmlDevice, error)
	systemDriverVersion() (string, error)
	systemNVMLVersion() (string, error)
	systemCudaDriverVersion() (uint32, error)
}

// Provider is the NVIDIA hardware provider.
type Provider struct {
	binding nvmlBinding
	deps    DetectionDependencies
	// vendorHardwareScan is gate 1's seam: the real vendor hardware scan
	// over the kernel's PCI device list, the driver nodes, and lspci,
	// returning the presence and the scan's probe evidence. The
	// composition root never overrides it; tests inject the presence they
	// are exercising a gate past.
	vendorHardwareScan func() (hardware.Presence, []probeevidence.Evidence)
	// initialized records whether this provider initialized NVML and must
	// shut it down.
	initialized bool
}

// NewProvider creates the provider; a nil binding gets the platform default
// (the real NVML binding on Linux, an honestly-unavailable stub elsewhere),
// and a nil deps uses the shared default seams the detection gates document.
func NewProvider(binding nvmlBinding, deps *DetectionDependencies) *Provider {
	if binding == nil {
		binding = defaultBinding()
	}
	if deps == nil {
		deps = &DetectionDependencies{}
	}
	return &Provider{
		binding: binding,
		deps:    *deps,
		vendorHardwareScan: func() (hardware.Presence, []probeevidence.Evidence) {
			return hardware.DetectVendorHardware(hardware.VendorHardwareSpec{
				Name:           "nvidia",
				PciVendorID:    nvidiaPciVendorID,
				DeviceNodeGlob: nvidiaDeviceGlob,
			})
		},
	}
}

// ProviderName is the provider's name.
func (p *Provider) ProviderName() string { return "nvidia" }

// Discover enumerates the GPUs the probed backend can see.
func (p *Provider) Discover(ctx context.Context, detection hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	switch detection.AccessBackend {
	case backendNVML:
		return p.discoverWithNVML()
	case backendSMI:
		return discoverWithSmi()
	default:
		return nil, fmt.Errorf("the NVIDIA provider was not probed before discovery (backend %q)", detection.AccessBackend)
	}
}

// Sample collects one telemetry round through the probed backend.
func (p *Provider) Sample(ctx context.Context, detection hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	switch detection.AccessBackend {
	case backendNVML:
		return p.sampleWithNVML()
	case backendSMI:
		return sampleWithSmi()
	default:
		return nil, nil, fmt.Errorf("the NVIDIA provider was not probed before sampling (backend %q)", detection.AccessBackend)
	}
}

// Close shuts NVML down when this provider initialized it.
func (p *Provider) Close(context.Context) error {
	if p.initialized {
		p.binding.shutdown()
		p.initialized = false
	}
	return nil
}

func (p *Provider) discoverWithNVML() ([]domain.ComputeDeviceObservation, error) {
	count, err := p.binding.deviceCount()
	if err != nil {
		return nil, fmt.Errorf("could not count NVIDIA GPUs through NVML: %w", err)
	}
	observations := make([]domain.ComputeDeviceObservation, 0, count)
	// The handles, ids and links of every GPU, in NVML's order, for the pair
	// reads after the loop. NVML's order is the physical one, not
	// CUDA_VISIBLE_DEVICES': every fact is keyed by the GPU UUID.
	topologyEntries := make([]gpuTopologyEntry, 0, count)
	for index := range count {
		device, err := p.binding.deviceByIndex(index)
		if err != nil {
			return nil, fmt.Errorf("could not open NVIDIA GPU %d through NVML: %w", index, err)
		}
		name, nameErr := device.Name()
		uuid, uuidErr := device.UUID()
		busID, busErr := device.pciBusID()
		memory, memoryErr := device.memoryInfo()
		if nameErr != nil {
			return nil, fmt.Errorf("could not read the name of NVIDIA GPU %d: %w", index, nameErr)
		}
		if uuidErr != nil {
			return nil, fmt.Errorf("could not read the UUID of NVIDIA GPU %d: %w", index, uuidErr)
		}
		if memoryErr != nil {
			return nil, fmt.Errorf("could not read the memory of NVIDIA GPU %d: %w", index, memoryErr)
		}
		observation := nvidiaObservation(name, uuid, memory.Total, memory.Reserved)
		observation.ComputeCapability = readComputeCapability(device)
		observation.Limits = readLimits(device)
		if busErr == nil && busID != "" {
			address := busID
			observation.Pci = &domain.PciIdentity{Address: &address}
		} else {
			busID = ""
		}
		topology, links, linksRead := readTopology(device, busID)
		observation.Topology = topology
		topologyEntries = append(topologyEntries, gpuTopologyEntry{device: device, uuid: uuid, busID: busID, links: links, linksRead: linksRead})
		observation.AccessBackends = []domain.AccessBackend{{
			ID: backendNVML, Status: domain.AccessBackendAvailable,
		}}
		observations = append(observations, observation)
	}
	peerConnections := readPeerConnections(topologyEntries)
	for index := range observations {
		if id := observations[index].ComputeDeviceID; id != nil {
			observations[index].PeerConnections = peerConnections[*id]
		}
	}
	return observations, nil
}

func (p *Provider) sampleWithNVML() ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	count, err := p.binding.deviceCount()
	if err != nil {
		return nil, nil, fmt.Errorf("could not count NVIDIA GPUs through NVML: %w", err)
	}
	var observations []domain.ComputeDeviceObservation
	var telemetry []domain.ComputeDeviceTelemetry
	for index := range count {
		device, err := p.binding.deviceByIndex(index)
		if err != nil {
			return nil, nil, fmt.Errorf("could not open NVIDIA GPU %d through NVML: %w", index, err)
		}
		name, nameErr := device.Name()
		uuid, uuidErr := device.UUID()
		if nameErr != nil || uuidErr != nil {
			return nil, nil, fmt.Errorf("could not read NVIDIA GPU %d (name %v, uuid %v)", index, nameErr, uuidErr) //nolint:errorlint // exactly one of the two reads may have succeeded (nil error); %w would render the nil one as %!w(<nil>), changing the operator-visible text
		}
		memory, memoryErr := device.memoryInfo()
		if memoryErr != nil {
			return nil, nil, fmt.Errorf("could not read the memory of NVIDIA GPU %d: %w", index, memoryErr)
		}
		observation := nvidiaObservation(name, uuid, memory.Total, memory.Reserved)
		observation.ComputeCapability = readComputeCapability(device)
		observation.Limits = readLimits(device)
		observation.AccessBackends = []domain.AccessBackend{{
			ID: backendNVML, Status: domain.AccessBackendAvailable,
		}}
		if busID, busErr := device.pciBusID(); busErr == nil && busID != "" {
			address := busID
			observation.Pci = &domain.PciIdentity{Address: &address}
		}
		observations = append(observations, observation)

		sample := domain.ComputeDeviceTelemetry{
			ComputeDeviceID:     uuid,
			MemoryCapacityBytes: uint64Pointer(memory.Total),
			MemoryUsedBytes:     uint64Pointer(memory.Used),
			Healthy:             boolPointer(true),
		}
		if utilization, err := device.utilizationRates(); err == nil {
			sample.UtilizationPercent = float64Pointer(utilization.GPU)
		}
		if temperature, err := device.TemperatureCelsius(); err == nil {
			sample.TemperatureCelsius = float64Pointer(temperature)
		}
		if milliwatts, err := device.powerUsageMilliwatts(); err == nil {
			sample.PowerUsageWatts = float64Pointer(float64(milliwatts) / 1000)
		}
		collectHealthCounters(&sample, device)
		telemetry = append(telemetry, sample)
	}
	return observations, telemetry, nil
}

// readComputeCapability is the GPU's compute capability as major.minor, or
// nil when the driver does not report it. A failed read is logged with its
// cause and leaves the field absent: the capability is one fact of the
// inventory, never a reason to lose the GPU from it.
func readComputeCapability(device nvmlDevice) *string {
	major, minor, err := device.cudaComputeCapability()
	if err != nil {
		if !notSupported(err) {
			slog.Warn("GPU compute capability read failed", "error", err.Error())
		}
		return nil
	}
	capability := fmt.Sprintf("%d.%d", major, minor)
	return &capability
}

// readLimits reads the GPU's fixed limits and firmware: the power limit range,
// the temperature thresholds, the VBIOS version and the highest clocks. A value
// the GPU does not report stays nil; a failed read is logged with its cause and
// leaves only that value nil, never the GPU out of the inventory.
func readLimits(device nvmlDevice) domain.ComputeDeviceLimits {
	var limits domain.ComputeDeviceLimits
	if limit, err := device.powerLimitDefaultMilliwatts(); err == nil {
		limits.PowerLimitDefaultWatts = float64Pointer(float64(limit) / 1000)
	} else if !notSupported(err) {
		logLimitReadFailure("default power limit", err)
	}
	if minLimit, maxLimit, err := device.powerLimitRangeMilliwatts(); err == nil {
		limits.PowerLimitSettableMinWatts = float64Pointer(float64(minLimit) / 1000)
		limits.PowerLimitSettableMaxWatts = float64Pointer(float64(maxLimit) / 1000)
	} else if !notSupported(err) {
		logLimitReadFailure("power limit range", err)
	}
	if threshold, err := device.temperatureThresholdCelsius(false); err == nil {
		limits.TemperatureSlowdownCelsius = float64Pointer(float64(threshold))
	} else if !notSupported(err) {
		logLimitReadFailure("slowdown temperature", err)
	}
	if threshold, err := device.temperatureThresholdCelsius(true); err == nil {
		limits.TemperatureShutdownCelsius = float64Pointer(float64(threshold))
	} else if !notSupported(err) {
		logLimitReadFailure("shutdown temperature", err)
	}
	if version, err := device.vbiosVersion(); err == nil && version != "" {
		limits.VbiosVersion = &version
	} else if err != nil && !notSupported(err) {
		logLimitReadFailure("VBIOS version", err)
	}
	if clock, err := device.maxClockMegaHertz(false); err == nil {
		limits.SMClockMaxMegaHertz = uint32Pointer(clock)
	} else if !notSupported(err) {
		logLimitReadFailure("maximum SM clock", err)
	}
	if clock, err := device.maxClockMegaHertz(true); err == nil {
		limits.MemoryClockMaxMegaHertz = uint32Pointer(clock)
	} else if !notSupported(err) {
		logLimitReadFailure("maximum memory clock", err)
	}
	return limits
}

// logLimitReadFailure logs one fixed limit's read failure with its complete
// reason: the inventory keeps the GPU and its other values.
func logLimitReadFailure(what string, err error) {
	slog.Warn("GPU limit read failed", "limit", what, "error", err.Error())
}

// nvidiaObservation is one GPU's inventory entry. driverReserved is the part of
// memoryTotal the driver keeps for itself; nil when it was not read (the
// nvidia-smi fallback, a driver without NVML's v2 memory info).
func nvidiaObservation(name, uuid string, memoryTotal uint64, driverReserved *uint64) domain.ComputeDeviceObservation {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	model := canonicalModel(name)
	displayName := name
	providerDeviceID := uuid
	computeDeviceID := uuid
	dedicated := domain.MemoryModelDedicated
	return domain.ComputeDeviceObservation{
		ComputeDeviceID:  &computeDeviceID,
		Kind:             &kind,
		Vendor:           &vendor,
		Model:            &model,
		DisplayName:      &displayName,
		Provider:         "nvidia",
		ProviderDeviceID: &providerDeviceID,
		Memory: &domain.ComputeDeviceMemory{
			Model:               &dedicated,
			CapacityBytes:       uint64Pointer(memoryTotal),
			DriverReservedBytes: driverReserved,
		},
		Capabilities:   []string{"inference"},
		IdentitySource: &domain.IdentitySource{Provider: "nvidia", Confidence: domain.IdentityConfidenceExact},
	}
}

// The nvidia-smi fallback's queries and parsing.

const (
	// The telemetry query's columns, in order; driver_version is the last —
	// the driver gate reads it on the nvidia-smi backend, where NVML's own
	// version calls are unavailable.
	smiTelemetryQuery = "uuid,pci.bus_id,name,memory.total,memory.used,utilization.gpu,temperature.gpu,power.draw,driver_version"
	smiProcessQuery   = "gpu_uuid,pid,process_name,used_memory"
	smiQueryArgs      = "--format=csv,noheader,nounits"
	// smiDriverVersionColumn is the driver_version column's index in the
	// telemetry query's rows.
	smiDriverVersionColumn = 8
	// smiTelemetryColumnCount is the telemetry query's column count — the
	// row-skip rule below keeps rows that do not carry it.
	smiTelemetryColumnCount = 9
	// smiDetailsQuery reads the power limits, the PCIe link, the fan, the
	// performance state, the VBIOS and the highest clocks, keyed by uuid. It is
	// a second query on purpose: nvidia-smi refuses a whole query when it does
	// not know one field name ("is not a valid field to query"), so an older
	// driver missing one of these fields loses only them, never the telemetry
	// and the driver gate the first query carries. enforced.power.limit is the
	// limit after every limiter, a BMC's included (power.limit misses that).
	// The temperature thresholds are not here: --query-gpu has no field for
	// them, so on this backend they stay absent.
	smiDetailsQuery = "uuid,enforced.power.limit,pcie.link.gen.current,pcie.link.gen.max,pcie.link.width.current,pcie.link.width.max,fan.speed,pstate,power.default_limit,power.min_limit,power.max_limit,vbios_version,clocks.max.sm,clocks.max.memory"
	// smiDetailsColumnCount is the details query's column count.
	smiDetailsColumnCount = 14
)

// execSmiOutput is the exec.Command.Output seam, injectable for tests.
var execSmiOutput = func(smiPath, query string) ([]byte, error) {
	return exec.Command(smiPath, "--query-gpu="+query, smiQueryArgs).Output() //nolint:gosec // fixed nvidia-smi invocation built in code (a PATH lookup of the constant binary name plus a constant query); never operator input
}

// execLookPath is the exec.LookPath seam, mirroring the engines package's
// seam (one concept, one pattern; the two packages stay decoupled because
// each needs its own test isolation).
var execLookPath = exec.LookPath

// execToolkitVersionOutput is the `nvidia-ctk --version` seam, injectable
// for tests — the container gate's toolkit version read. The real command
// answers like:
//
//	NVIDIA Container Toolkit CLI version 1.19.1
//	commit: 09ceee5dde66ba9ce25c7cc69b1ebd5e6e3266fa
var execToolkitVersionOutput = func() ([]byte, error) {
	return exec.Command("nvidia-ctk", "--version").Output() //nolint:gosec // fixed nvidia-ctk invocation with a constant argument, never operator input
}

// execNvccVersionOutput is the `nvcc --version` seam, injectable for tests
// — the host CUDA toolkit's version read. The real command answers like:
//
//	nvcc: NVIDIA (R) Cuda compiler driver
//	Cuda compilation tools, release 12.4, V12.4.131
var execNvccVersionOutput = func() ([]byte, error) {
	return exec.Command("nvcc", "--version").Output() //nolint:gosec // fixed nvcc invocation with a constant argument, never operator input
}

// runSmiQuery runs one nvidia-smi CSV query and parses its rows, returning
// the raw output alongside the parse so the driver gate's probe evidence
// records what nvidia-smi actually printed.
func runSmiQuery(smiPath, query string) ([][]string, []byte, error) {
	return runSmiQueryColumns(smiPath, query, smiTelemetryColumnCount)
}

// runSmiQueryColumns is runSmiQuery for a query with columnCount columns.
func runSmiQueryColumns(smiPath, query string, columnCount int) ([][]string, []byte, error) {
	output, err := execSmiOutput(smiPath, query)
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return nil, output, fmt.Errorf("nvidia-smi exited with code %d: %s",
				exitError.ExitCode(), strings.TrimSpace(string(exitError.Stderr)))
		}
		return nil, output, fmt.Errorf("nvidia-smi is not installed: %w", err)
	}
	var rows [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		columns := strings.Split(line, ",")
		for i := range columns {
			columns[i] = strings.TrimSpace(columns[i])
		}
		// Rows with an unexpected column count are skipped silently.
		if len(columns) != columnCount {
			continue
		}
		rows = append(rows, columns)
	}
	return rows, output, nil
}

// smiDetails is one GPU's row of the details query.
type smiDetails struct {
	limits    domain.ComputeDeviceLimits
	telemetry domain.ComputeDeviceTelemetry
}

// readSmiDetails runs the details query and answers its values by GPU uuid.
// A failed query is logged with its reason and answers no details: the GPUs
// and their telemetry from the first query stay, without these values.
func readSmiDetails() map[string]smiDetails {
	rows, _, err := runSmiQueryColumns("nvidia-smi", smiDetailsQuery, smiDetailsColumnCount)
	if err != nil {
		slog.Warn("GPU details read through nvidia-smi failed", "error", err.Error())
		return nil
	}
	details := make(map[string]smiDetails, len(rows))
	for _, columns := range rows {
		var row smiDetails
		row.telemetry.PowerLimitEnforcedWatts = smiOptionalFloatPointer(columns[1])
		row.telemetry.PcieLinkGenerationCurrent = smiOptionalUint32(columns[2])
		row.telemetry.PcieLinkGenerationMax = smiOptionalUint32(columns[3])
		row.telemetry.PcieLinkWidthCurrent = smiOptionalUint32(columns[4])
		row.telemetry.PcieLinkWidthMax = smiOptionalUint32(columns[5])
		row.telemetry.FanSpeedPercent = smiOptionalUint32(columns[6])
		row.telemetry.PerformanceState = smiPerformanceState(columns[7])
		row.limits.PowerLimitDefaultWatts = smiOptionalFloatPointer(columns[8])
		row.limits.PowerLimitSettableMinWatts = smiOptionalFloatPointer(columns[9])
		row.limits.PowerLimitSettableMaxWatts = smiOptionalFloatPointer(columns[10])
		if version := columns[11]; smiValuePresent(version) {
			row.limits.VbiosVersion = &version
		}
		row.limits.SMClockMaxMegaHertz = smiOptionalUint32(columns[12])
		row.limits.MemoryClockMaxMegaHertz = smiOptionalUint32(columns[13])
		details[columns[0]] = row
	}
	return details
}

// smiValuePresent is false for nvidia-smi's missing-value spellings.
func smiValuePresent(column string) bool {
	_, missing := smiMissingValues[strings.ToLower(strings.TrimSpace(column))]
	return !missing
}

// smiMissingValues are nvidia-smi's spellings of "no value": a passively
// cooled GPU answers [N/A] for fan.speed, for example.
var smiMissingValues = map[string]struct{}{
	"": {}, "n/a": {}, "[n/a]": {}, "[not supported]": {}, "not supported": {},
}

func smiOptionalFloatPointer(column string) *float64 {
	if value, ok := smiOptionalFloat(column); ok {
		return float64Pointer(value)
	}
	return nil
}

func smiOptionalUint32(column string) *uint32 {
	value, ok := smiOptionalFloat(column)
	if !ok || value < 0 || value > math.MaxUint32 {
		return nil
	}
	return uint32Pointer(uint32(value))
}

// smiPerformanceState parses nvidia-smi's "P0".."P15" into 0..15.
func smiPerformanceState(column string) *uint32 {
	trimmed := strings.TrimSpace(column)
	if len(trimmed) < 2 || (trimmed[0] != 'P' && trimmed[0] != 'p') {
		return nil
	}
	state, err := strconv.ParseUint(trimmed[1:], 10, 32)
	if err != nil || state > 15 {
		return nil
	}
	return uint32Pointer(uint32(state))
}

func discoverWithSmi() ([]domain.ComputeDeviceObservation, error) {
	rows, _, err := runSmiQuery("nvidia-smi", smiTelemetryQuery)
	if err != nil {
		return nil, err
	}
	details := readSmiDetails()
	observations := make([]domain.ComputeDeviceObservation, 0, len(rows))
	for _, columns := range rows {
		uuid, busID, name := columns[0], columns[1], columns[2]
		totalBytes, totalErr := smiMemoryBytes(columns[3])
		if totalErr != nil {
			return nil, totalErr
		}
		observation := nvidiaObservation(name, uuid, totalBytes, nil)
		observation.Limits = details[uuid].limits
		if busID != "" {
			address := busID
			observation.Pci = &domain.PciIdentity{Address: &address}
		}
		observation.AccessBackends = []domain.AccessBackend{{
			ID: backendSMI, Status: domain.AccessBackendAvailable,
		}}
		observations = append(observations, observation)
	}
	return observations, nil
}

func sampleWithSmi() ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	rows, _, err := runSmiQuery("nvidia-smi", smiTelemetryQuery)
	if err != nil {
		return nil, nil, err
	}
	details := readSmiDetails()
	var observations []domain.ComputeDeviceObservation
	var telemetry []domain.ComputeDeviceTelemetry
	for _, columns := range rows {
		uuid, busID, name := columns[0], columns[1], columns[2]
		totalBytes, totalErr := smiMemoryBytes(columns[3])
		usedBytes, usedErr := smiMemoryBytes(columns[4])
		if totalErr != nil || usedErr != nil {
			return nil, nil, fmt.Errorf("Could not parse nvidia-smi telemetry row %q: %w", columns, errorsJoin(totalErr, usedErr)) //nolint:staticcheck // deliberately capitalized operator-facing wording
		}
		gpuDetails := details[uuid]
		observation := nvidiaObservation(name, uuid, totalBytes, nil)
		observation.Limits = gpuDetails.limits
		if busID != "" {
			address := busID
			observation.Pci = &domain.PciIdentity{Address: &address}
		}
		observation.AccessBackends = []domain.AccessBackend{{
			ID: backendSMI, Status: domain.AccessBackendAvailable,
		}}
		observations = append(observations, observation)

		sample := gpuDetails.telemetry
		sample.ComputeDeviceID = uuid
		sample.MemoryCapacityBytes = uint64Pointer(totalBytes)
		sample.MemoryUsedBytes = uint64Pointer(usedBytes)
		sample.Healthy = boolPointer(true)
		if value, ok := smiOptionalFloat(columns[5]); ok {
			sample.UtilizationPercent = float64Pointer(value)
		}
		if value, ok := smiOptionalFloat(columns[6]); ok {
			sample.TemperatureCelsius = float64Pointer(value)
		}
		if value, ok := smiOptionalFloat(columns[7]); ok {
			sample.PowerUsageWatts = float64Pointer(value)
		}
		telemetry = append(telemetry, sample)
	}
	return observations, telemetry, nil
}

// smiMemoryBytes converts a MiB column to bytes.
func smiMemoryBytes(column string) (uint64, error) {
	value, err := strconv.ParseFloat(column, 64)
	if err != nil {
		return 0, fmt.Errorf("Could not parse nvidia-smi telemetry row value %q: %w", column, err) //nolint:staticcheck // deliberately capitalized operator-facing wording in the nvidia-smi parse-error family; this value-level wording is operator-visible and pinned by no test, so the text stays as written
	}
	return uint64(value * 1024 * 1024), nil
}

// smiOptionalFloat maps nvidia-smi's missing-value spellings to not-set.
func smiOptionalFloat(column string) (float64, bool) {
	switch strings.ToLower(strings.TrimSpace(column)) {
	case "", "n/a", "[not supported]", "not supported":
		return 0, false
	default:
		value, err := strconv.ParseFloat(strings.TrimSpace(column), 64)
		if err != nil {
			return 0, false
		}
		return value, true
	}
}

func uint64Pointer(value uint64) *uint64    { return &value }
func float64Pointer(value float64) *float64 { return &value }
func boolPointer(value bool) *bool          { return &value }

// errorsJoin joins errors without dropping either reason.
func errorsJoin(errors ...error) error {
	var messages []string
	for _, err := range errors {
		if err != nil {
			messages = append(messages, err.Error())
		}
	}
	if len(messages) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(messages, "; "))
}

// collectHealthCounters reads the per-card health counters (the
// per-card telemetry of docs/architecture/hardware-detection.md) into one telemetry
// sample: the ECC error counters, the row remapper's state, the cumulative
// energy, the clocks, and the throttle reasons. A counter the card does not
// expose stays unset — a card without ECC is a fact, not a zero — and a
// read failure other than not-supported also leaves the field unset, with
// the provider's caller seeing the sample's remaining fields; the per-field
// errors are bounded one-read facts, so a broken counter never costs the
// sample its memory, utilization, temperature, and power reads.
func collectHealthCounters(sample *domain.ComputeDeviceTelemetry, device nvmlDevice) {
	if counter, err := device.eccErrorCounter(true, true); err == nil {
		sample.EccCorrectedVolatileCount = uint64Pointer(counter)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("ECC corrected volatile counter", err)
	}
	if counter, err := device.eccErrorCounter(false, true); err == nil {
		sample.EccUncorrectedVolatileCount = uint64Pointer(counter)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("ECC uncorrected volatile counter", err)
	}
	if counter, err := device.eccErrorCounter(true, false); err == nil {
		sample.EccCorrectedAggregateCount = uint64Pointer(counter)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("ECC corrected aggregate counter", err)
	}
	if counter, err := device.eccErrorCounter(false, false); err == nil {
		sample.EccUncorrectedAggregateCount = uint64Pointer(counter)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("ECC uncorrected aggregate counter", err)
	}
	if correctedRows, uncorrectableRows, pending, failure, err := device.remappedRows(); err == nil {
		sample.RowRemappingCorrectedRows = uint32Pointer(correctedRows)
		sample.RowRemappingUncorrectableRows = uint32Pointer(uncorrectableRows)
		sample.RowRemappingPending = boolPointer(pending)
		sample.RowRemappingFailure = boolPointer(failure)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("row remapping state", err)
	}
	if energy, err := device.totalEnergyMillijoules(); err == nil {
		sample.TotalEnergyMillijoules = uint64Pointer(energy)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("energy counter", err)
	}
	if clock, err := device.smClockMegaHertz(); err == nil {
		sample.SMClockMegaHertz = uint32Pointer(clock)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("SM clock", err)
	}
	if clock, err := device.memoryClockMegaHertz(); err == nil {
		sample.MemoryClockMegaHertz = uint32Pointer(clock)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("memory clock", err)
	}
	if reasons, err := device.currentThrottleReasons(); err == nil {
		sample.ThrottleReasons = uint64Pointer(reasons)
		sample.ThrottleReasonNames = throttleReasonNames(reasons)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("throttle reasons", err)
	}
	if limit, err := device.enforcedPowerLimitMilliwatts(); err == nil {
		sample.PowerLimitEnforcedWatts = float64Pointer(float64(limit) / 1000)
	} else if !notSupported(err) {
		logHealthCounterReadFailure("enforced power limit", err)
	}
	sample.PcieLinkGenerationCurrent = readOptionalCounter("current PCIe link generation", func() (uint32, error) { return device.pcieLinkGeneration(false) })
	sample.PcieLinkGenerationMax = readOptionalCounter("maximum PCIe link generation", func() (uint32, error) { return device.pcieLinkGeneration(true) })
	sample.PcieLinkWidthCurrent = readOptionalCounter("current PCIe link width", func() (uint32, error) { return device.pcieLinkWidth(false) })
	sample.PcieLinkWidthMax = readOptionalCounter("maximum PCIe link width", func() (uint32, error) { return device.pcieLinkWidth(true) })
	sample.FanSpeedPercent = readOptionalCounter("fan speed", device.fanSpeedPercent)
	sample.PerformanceState = readOptionalCounter("performance state", device.performanceState)
	collectNvlinkLiveState(sample, device)
}

// readOptionalCounter reads one uint32 value: nil when the GPU does not
// report it, and nil with the cause logged when the read failed.
func readOptionalCounter(what string, read func() (uint32, error)) *uint32 {
	value, err := read()
	if err == nil {
		return uint32Pointer(value)
	}
	if !notSupported(err) {
		logHealthCounterReadFailure(what, err)
	}
	return nil
}

// logHealthCounterReadFailure logs one counter's read failure with its
// complete reason: the sample keeps its other fields, and the operator can
// see why one counter is missing.
func logHealthCounterReadFailure(what string, err error) {
	slog.Warn("GPU health counter read failed",
		"counter", what, "error", err.Error())
}

// throttleReasonBits is NVML's throttle-reason bitmask table, verbatim from
// the driver's documented bits: the reason names an operator reads, the one
// place the bits are decoded.
var throttleReasonBits = []struct {
	bit  uint64
	name string
}{
	{1 << 0, "GPU idle"},
	{1 << 1, "application clocks setting"},
	{1 << 2, "software power cap"},
	{1 << 3, "hardware slowdown"},
	{1 << 4, "sync boost"},
	{1 << 5, "software thermal slowdown"},
	{1 << 6, "hardware thermal slowdown"},
	{1 << 7, "hardware power brake slowdown"},
	{1 << 8, "SW thermal cap (constant)"},
	{1 << 9, "HW thermal cap (constant)"},
	{1 << 10, "SW power cap (constant)"},
	{1 << 11, "HW power cap (constant)"},
}

// throttleReasonNames renders the NVML throttle-reason bitmask into the
// reason names, in bit order; an empty answer means the card is not
// throttled. An unknown bit is named by its number, so a future driver's
// new reason is visible rather than dropped.
func throttleReasonNames(bitmask uint64) []string {
	var names []string
	known := uint64(0)
	for _, reason := range throttleReasonBits {
		known |= reason.bit
		if bitmask&reason.bit != 0 {
			names = append(names, reason.name)
		}
	}
	for bit := uint64(0); bit < 64; bit++ {
		mask := uint64(1) << bit
		if mask&known != 0 || bitmask&mask == 0 {
			continue
		}
		names = append(names, fmt.Sprintf("unknown reason bit %d", bit))
	}
	return names
}

func uint32Pointer(value uint32) *uint32 { return &value }
