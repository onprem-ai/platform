//go:build linux

// The real NVML binding on Linux, through go-nvml (cgo). Linux release builds
// are native, where a C toolchain is always present; the other platforms never
// compile this file, so their builds stay pure Go and cross-compilable.

package nvidia

import (
	"fmt"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

type linuxBinding struct{ initialized bool }

func defaultBinding() nvmlBinding { return &linuxBinding{} }

func (b *linuxBinding) initialize() error {
	if ret := nvml.Init(); ret != nvml.SUCCESS {
		return fmt.Errorf("NVML initialization failed: %w", ret)
	}
	b.initialized = true
	return nil
}

func (b *linuxBinding) shutdown() {
	if b.initialized {
		_ = nvml.Shutdown()
		b.initialized = false
	}
}

func (b *linuxBinding) deviceCount() (int, error) {
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return 0, fmt.Errorf("NVML could not count devices: %w", ret)
	}
	return count, nil
}

func (b *linuxBinding) deviceByIndex(index int) (nvmlDevice, error) {
	device, ret := nvml.DeviceGetHandleByIndex(index)
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("NVML could not open device %d: %w", index, ret)
	}
	return &linuxDevice{device: device}, nil
}

func (b *linuxBinding) systemDriverVersion() (string, error) {
	version, ret := nvml.SystemGetDriverVersion()
	if ret != nvml.SUCCESS {
		return "", fmt.Errorf("NVML could not read the driver version: %w", ret)
	}
	return version, nil
}

func (b *linuxBinding) systemNVMLVersion() (string, error) {
	version, ret := nvml.SystemGetNVMLVersion()
	if ret != nvml.SUCCESS {
		return "", fmt.Errorf("NVML could not read the NVML library version: %w", ret)
	}
	return version, nil
}

func (b *linuxBinding) systemCudaDriverVersion() (uint32, error) {
	version, ret := nvml.SystemGetCudaDriverVersion()
	if ret != nvml.SUCCESS {
		return 0, fmt.Errorf("NVML could not read the CUDA driver version: %w", ret)
	}
	return uint32(version), nil //nolint:gosec // NVML reports the packed CUDA version as a non-negative int32; no value approaches uint32's bounds
}

type linuxDevice struct{ device nvml.Device }

func (d *linuxDevice) Name() (string, error) {
	name, ret := d.device.GetName()
	if ret != nvml.SUCCESS {
		return "", fmt.Errorf("NVML could not read the device name: %w", ret)
	}
	return name, nil
}

func (d *linuxDevice) UUID() (string, error) {
	uuid, ret := d.device.GetUUID()
	if ret != nvml.SUCCESS {
		return "", fmt.Errorf("NVML could not read the device UUID: %w", ret)
	}
	return uuid, nil
}

func (d *linuxDevice) pciBusID() (string, error) {
	pciInfo, ret := d.device.GetPciInfo()
	if ret != nvml.SUCCESS {
		return "", fmt.Errorf("NVML could not read the PCI info: %w", ret)
	}
	// The bus id buffer is ASCII with trailing NULs, in the standard
	// 00000000:01:00.0 spelling.
	return strings.TrimRight(string(bytesFromFixed(pciInfo.BusId[:])), "\x00 "), nil
}

// computeRunningProcesses is NVML's compute table for one device: the
// processes holding a compute context and the device memory each holds.
// Implements deviceProcessTables.
func (d *linuxDevice) computeRunningProcesses() ([]deviceProcessEntry, error) {
	processes, ret := d.device.GetComputeRunningProcesses()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("NVML could not list the compute processes: %w", ret)
	}
	return deviceProcessEntriesFrom(processes), nil
}

// mpsComputeRunningProcesses is NVML's MPS compute table: an MPS client
// holds memory but appears in this table only, which is why one table is
// not enough. Implements deviceProcessTables.
func (d *linuxDevice) mpsComputeRunningProcesses() ([]deviceProcessEntry, error) {
	processes, ret := d.device.GetMPSComputeRunningProcesses()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("NVML could not list the MPS compute processes: %w", ret)
	}
	return deviceProcessEntriesFrom(processes), nil
}

// graphicsRunningProcesses is NVML's graphics table: a desktop context is
// neither compute nor MPS, which is how a monitor plugged into an
// inference node becomes visible. Implements deviceProcessTables.
func (d *linuxDevice) graphicsRunningProcesses() ([]deviceProcessEntry, error) {
	processes, ret := d.device.GetGraphicsRunningProcesses()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("NVML could not list the graphics processes: %w", ret)
	}
	return deviceProcessEntriesFrom(processes), nil
}

// deviceProcessEntriesFrom maps the binding's ProcessInfo onto the seam's
// deviceProcessEntry: the driver always reports a value here, so the
// used-memory pointer is always set — nil stays reserved for "the driver
// would not say".
func deviceProcessEntriesFrom(processes []nvml.ProcessInfo) []deviceProcessEntry {
	if len(processes) == 0 {
		return nil
	}
	entries := make([]deviceProcessEntry, 0, len(processes))
	for _, process := range processes {
		used := process.UsedGpuMemory
		entries = append(entries, deviceProcessEntry{
			ProcessID:       process.Pid,
			UsedMemoryBytes: &used,
		})
	}
	return entries
}

// processUtilization is NVML's per-process utilization sample for one
// device: the share of the sample period each process's kernels kept the
// SMs, the memory bus, and the encode and decode engines busy. Implements
// deviceProcessUtilization.
func (d *linuxDevice) processUtilization() ([]deviceProcessUtilizationEntry, error) {
	samples, ret := d.device.GetProcessUtilization(0)
	if ret == nvml.ERROR_NOT_FOUND {
		// The driver's own "no per-process utilization samples are
		// retained newer than the last-seen timestamp": with a last-seen
		// of 0 (everything the driver still holds) this is the idle
		// card's honest answer — no process has a recent utilization
		// sample, the same fact nvidia-smi pmon renders as dashes for
		// every process. It is an empty sample list, not a read failure;
		// turning it into an error would leave the node's per-process
		// utilization blind exactly when the card is idle, which on an
		// inference node is most of the time between requests.
		return nil, nil
	}
	if ret == nvml.ERROR_INSUFFICIENT_SIZE {
		// The binding sizes its buffer from the count the first call
		// reports and asks exactly once more; a process that arrived
		// between those two calls grows the driver's per-process sample
		// ring and the second call comes back short. One re-read with
		// the fresh count closes that race.
		samples, ret = d.device.GetProcessUtilization(0)
	}
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("NVML could not sample the per-process utilization: %w", ret)
	}
	if len(samples) == 0 {
		return nil, nil
	}
	entries := make([]deviceProcessUtilizationEntry, 0, len(samples))
	for _, sample := range samples {
		entries = append(entries, deviceProcessUtilizationEntry{
			ProcessID:                         sample.Pid,
			TimeStamp:                         sample.TimeStamp,
			SMUtilizationPercent:              float64(sample.SmUtil),
			MemoryBandwidthUtilizationPercent: float64(sample.MemUtil),
			EncoderUtilizationPercent:         float64(sample.EncUtil),
			DecoderUtilizationPercent:         float64(sample.DecUtil),
		})
	}
	return entries, nil
}

// memoryInfo reads NVML's v2 memory info, which adds the memory the driver
// reserves for itself; a driver that does not offer v2 is read with v1, and the
// reserved figure stays unknown. Used keeps the meaning the v1 call gives it,
// which every reader of this sample relies on: total minus free, the reserved
// part included (v2's own "used" leaves it out; measured on an RTX PRO 6000
// Blackwell, v1 used = v2 used + reserved).
func (d *linuxDevice) memoryInfo() (memoryInfo, error) {
	memoryV2, ret := d.device.GetMemoryInfo_v2()
	if ret == nvml.SUCCESS {
		reserved := memoryV2.Reserved
		return memoryInfo{Total: memoryV2.Total, Used: memoryV2.Total - memoryV2.Free, Reserved: &reserved}, nil
	}
	memory, ret := d.device.GetMemoryInfo()
	if ret != nvml.SUCCESS {
		return memoryInfo{}, fmt.Errorf("NVML could not read the memory info: %w", ret)
	}
	return memoryInfo{Total: memory.Total, Used: memory.Used}, nil
}

func (d *linuxDevice) cudaComputeCapability() (int, int, error) {
	major, minor, ret := d.device.GetCudaComputeCapability()
	if ret == nvml.ERROR_NOT_SUPPORTED {
		return 0, 0, errCounterNotSupported
	}
	if ret != nvml.SUCCESS {
		return 0, 0, fmt.Errorf("NVML could not read the CUDA compute capability: %w", ret)
	}
	return major, minor, nil
}

func (d *linuxDevice) utilizationRates() (nvmlUtilization, error) {
	utilization, ret := d.device.GetUtilizationRates()
	if ret != nvml.SUCCESS {
		return nvmlUtilization{}, fmt.Errorf("NVML could not read the utilization: %w", ret)
	}
	return nvmlUtilization{GPU: float64(utilization.Gpu)}, nil
}

func (d *linuxDevice) TemperatureCelsius() (float64, error) {
	temperature, ret := d.device.GetTemperature(nvml.TEMPERATURE_GPU)
	if ret != nvml.SUCCESS {
		return 0, fmt.Errorf("NVML could not read the temperature: %w", ret)
	}
	return float64(temperature), nil
}

func (d *linuxDevice) powerUsageMilliwatts() (uint64, error) {
	power, ret := d.device.GetPowerUsage()
	if ret != nvml.SUCCESS {
		return 0, fmt.Errorf("NVML could not read the power usage: %w", ret)
	}
	return uint64(power), nil
}

// eccErrorCounter reads one ECC error counter at the device-memory
// location: the corrected/uncorrected and volatile/aggregate pairs the
// per-card telemetry of docs/architecture/hardware-detection.md carries.
// A card without ECC (or with ECC disabled) answers NOT_SUPPORTED, which is
// the not-supported fact, not a read failure.
func (d *linuxDevice) eccErrorCounter(corrected, volatile bool) (uint64, error) {
	errorType := nvml.MEMORY_ERROR_TYPE_UNCORRECTED
	if corrected {
		errorType = nvml.MEMORY_ERROR_TYPE_CORRECTED
	}
	counterType := nvml.AGGREGATE_ECC
	if volatile {
		counterType = nvml.VOLATILE_ECC
	}
	counter, ret := d.device.GetMemoryErrorCounter(errorType, counterType, nvml.MEMORY_LOCATION_DRAM)
	if ret == nvml.ERROR_NOT_SUPPORTED {
		return 0, errCounterNotSupported
	}
	if ret != nvml.SUCCESS {
		return 0, fmt.Errorf("NVML could not read the ECC error counter: %w", ret)
	}
	return counter, nil
}

// remappedRows reads the row remapper's state: the rows remapped after
// correctable and after uncorrectable memory errors, whether a remap is
// pending, and whether the remapper failed (it ran out of spare rows — the
// card must be serviced). Cards before Ampere answer NOT_SUPPORTED.
func (d *linuxDevice) remappedRows() (uint32, uint32, bool, bool, error) {
	correctedRows, uncorrectableRows, pending, failure, ret := d.device.GetRemappedRows()
	if ret == nvml.ERROR_NOT_SUPPORTED {
		return 0, 0, false, false, errCounterNotSupported
	}
	if ret != nvml.SUCCESS {
		return 0, 0, false, false, fmt.Errorf("NVML could not read the row remapping state: %w", ret)
	}
	return uint32(correctedRows), uint32(uncorrectableRows), pending, failure, nil //nolint:gosec // NVML reports row counts as uint32-shaped values; a GPU's remappable rows are far below any overflow
}

// totalEnergyMillijoules reads the card's cumulative energy counter.
func (d *linuxDevice) totalEnergyMillijoules() (uint64, error) {
	energy, ret := d.device.GetTotalEnergyConsumption()
	if ret == nvml.ERROR_NOT_SUPPORTED {
		return 0, errCounterNotSupported
	}
	if ret != nvml.SUCCESS {
		return 0, fmt.Errorf("NVML could not read the energy counter: %w", ret)
	}
	return energy, nil
}

func (d *linuxDevice) smClockMegaHertz() (uint32, error) {
	return d.clockInfoMegaHertz(nvml.CLOCK_SM, "SM clock")
}

func (d *linuxDevice) memoryClockMegaHertz() (uint32, error) {
	return d.clockInfoMegaHertz(nvml.CLOCK_MEM, "memory clock")
}

func (d *linuxDevice) clockInfoMegaHertz(clockType nvml.ClockType, name string) (uint32, error) {
	clock, ret := d.device.GetClockInfo(clockType)
	if ret == nvml.ERROR_NOT_SUPPORTED {
		return 0, errCounterNotSupported
	}
	if ret != nvml.SUCCESS {
		return 0, fmt.Errorf("NVML could not read the %s: %w", name, ret)
	}
	return clock, nil
}

// currentThrottleReasons reads the raw throttle-reason bitmask; the
// provider renders its names, so no consumer re-derives them.
func (d *linuxDevice) currentThrottleReasons() (uint64, error) {
	reasons, ret := d.device.GetCurrentClocksThrottleReasons()
	if ret == nvml.ERROR_NOT_SUPPORTED {
		return 0, errCounterNotSupported
	}
	if ret != nvml.SUCCESS {
		return 0, fmt.Errorf("NVML could not read the throttle reasons: %w", ret)
	}
	return reasons, nil
}

// nvmlValue turns one NVML answer into the seam's: NOT_SUPPORTED is the
// not-supported fact, any other failure an error naming what was read.
func nvmlValue[T any](value T, ret nvml.Return, what string) (T, error) {
	var zero T
	if ret == nvml.ERROR_NOT_SUPPORTED {
		return zero, errCounterNotSupported
	}
	if ret != nvml.SUCCESS {
		return zero, fmt.Errorf("NVML could not read the %s: %w", what, ret)
	}
	return value, nil
}

// enforcedPowerLimitMilliwatts reads the limit the driver enforces after
// every limiter. It is deliberately not GetPowerManagementLimit, the limit
// configured through NVML: that one misses a limit the machine's BMC sets out
// of band, so two identical GPUs could report the same limit and run at
// different ones.
func (d *linuxDevice) enforcedPowerLimitMilliwatts() (uint32, error) {
	limit, ret := d.device.GetEnforcedPowerLimit()
	return nvmlValue(limit, ret, "enforced power limit")
}

// pcieLinkGeneration reads the link's generation now or at most. The current
// generation drops while the GPU idles (Gen1 at P8 is normal power saving), so
// it is read together with the performance state, never judged alone. The
// maximum is the link's (the lower of the GPU's and the slot's), not
// GetGpuMaxPcieLinkGeneration, which is the GPU's own whatever the slot.
func (d *linuxDevice) pcieLinkGeneration(maximum bool) (uint32, error) {
	if maximum {
		generation, ret := d.device.GetMaxPcieLinkGeneration()
		return nvmlValue(uint32(generation), ret, "maximum PCIe link generation") //nolint:gosec // a PCIe generation is a small positive number
	}
	generation, ret := d.device.GetCurrPcieLinkGeneration()
	return nvmlValue(uint32(generation), ret, "current PCIe link generation") //nolint:gosec // a PCIe generation is a small positive number
}

// pcieLinkWidth reads the link's width in lanes now or at most. Unlike the
// generation, the width does not drop at idle: a current width below the
// maximum (x8 in an x16 slot) is a seating or riser fault worth showing.
func (d *linuxDevice) pcieLinkWidth(maximum bool) (uint32, error) {
	if maximum {
		width, ret := d.device.GetMaxPcieLinkWidth()
		return nvmlValue(uint32(width), ret, "maximum PCIe link width") //nolint:gosec // a PCIe width is at most 32 lanes
	}
	width, ret := d.device.GetCurrPcieLinkWidth()
	return nvmlValue(uint32(width), ret, "current PCIe link width") //nolint:gosec // a PCIe width is at most 32 lanes
}

// fanSpeedPercent reads the first fan's speed as the driver asks for it. A
// passively cooled GPU (the server editions) has no fan of its own and answers
// NOT_SUPPORTED: the machine's fans cool it, and NVML cannot see those.
func (d *linuxDevice) fanSpeedPercent() (uint32, error) {
	speed, ret := d.device.GetFanSpeed()
	return nvmlValue(speed, ret, "fan speed")
}

// performanceState reads the P-state, 0 (P0, full performance) to 15. NVML's
// PSTATE_UNKNOWN (32) is reported as not supported rather than as a state.
func (d *linuxDevice) performanceState() (uint32, error) {
	state, ret := d.device.GetPerformanceState()
	if ret == nvml.SUCCESS && state == nvml.PSTATE_UNKNOWN {
		return 0, errCounterNotSupported
	}
	return nvmlValue(uint32(state), ret, "performance state") //nolint:gosec // a P-state is 0 to 15 once PSTATE_UNKNOWN is excluded
}

func (d *linuxDevice) powerLimitDefaultMilliwatts() (uint32, error) {
	limit, ret := d.device.GetPowerManagementDefaultLimit()
	return nvmlValue(limit, ret, "default power limit")
}

func (d *linuxDevice) powerLimitRangeMilliwatts() (uint32, uint32, error) {
	minLimit, maxLimit, ret := d.device.GetPowerManagementLimitConstraints()
	if _, err := nvmlValue(0, ret, "power limit range"); err != nil {
		return 0, 0, err
	}
	return minLimit, maxLimit, nil
}

// temperatureThresholdCelsius reads the GPU core's slowdown or shutdown
// threshold. NVML's memory threshold (TEMPERATURE_THRESHOLD_MEM_MAX) is not
// read: the memory temperature itself reaches the control plane through the
// GPU health monitor (DCGM_FI_DEV_MEMORY_TEMP), and NVML reports it only for
// HBM GPUs (H100, H200), never for GDDR ones (RTX PRO 6000).
func (d *linuxDevice) temperatureThresholdCelsius(shutdown bool) (uint32, error) {
	if shutdown {
		threshold, ret := d.device.GetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_SHUTDOWN)
		return nvmlValue(threshold, ret, "shutdown temperature")
	}
	threshold, ret := d.device.GetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_SLOWDOWN)
	return nvmlValue(threshold, ret, "slowdown temperature")
}

func (d *linuxDevice) vbiosVersion() (string, error) {
	version, ret := d.device.GetVbiosVersion()
	return nvmlValue(version, ret, "VBIOS version")
}

func (d *linuxDevice) maxClockMegaHertz(memory bool) (uint32, error) {
	if memory {
		clock, ret := d.device.GetMaxClockInfo(nvml.CLOCK_MEM)
		return nvmlValue(clock, ret, "maximum memory clock")
	}
	clock, ret := d.device.GetMaxClockInfo(nvml.CLOCK_SM)
	return nvmlValue(clock, ret, "maximum SM clock")
}

// affinityBits sizes NVML's affinity masks: 64 bits per word on the 64-bit
// machines the node runs on, and room for 4096 CPUs and NUMA nodes.
const (
	affinityBitsPerWord = 64
	affinityMaxEntries  = 4096
)

// numaNodeIDs reads the NUMA nodes whose memory is closest to the GPU, scoped
// to the node (NVML falls back to the nearest non-I/O ancestor where the
// scope does not apply). Deliberately not GetNumaNodeId: that is the GPU's own
// NUMA node, which exists only where the GPU is one (Grace systems).
func (d *linuxDevice) numaNodeIDs() ([]uint32, error) {
	words, ret := d.device.GetMemoryAffinity(affinityMaxEntries, nvml.AFFINITY_SCOPE_NODE)
	if _, err := nvmlValue(0, ret, "NUMA nodes"); err != nil {
		return nil, err
	}
	return bitIndexes(words, affinityBitsPerWord), nil
}

// cpuAffinity reads the CPUs closest to the GPU, scoped to its NUMA node.
func (d *linuxDevice) cpuAffinity() ([]uint32, error) {
	words, ret := d.device.GetCpuAffinityWithinScope(affinityMaxEntries, nvml.AFFINITY_SCOPE_NODE)
	if _, err := nvmlValue(0, ret, "CPU affinity"); err != nil {
		return nil, err
	}
	return bitIndexes(words, affinityBitsPerWord), nil
}

// nvlinkLink reads one NVLink link. INVALID_ARGUMENT for the link index is
// the end of the GPU's links (an older driver knows fewer than the header's
// NVLINK_MAX_LINKS), never a failure. The version, the remote type and the
// remote bus id are read only for an active link: an inactive one has none.
func (d *linuxDevice) nvlinkLink(index int, details bool) (nvlinkLinkState, bool, error) {
	state, ret := d.device.GetNvLinkState(index)
	if ret == nvml.ERROR_INVALID_ARGUMENT {
		return nvlinkLinkState{}, false, nil
	}
	if _, err := nvmlValue(0, ret, fmt.Sprintf("state of NVLink link %d", index)); err != nil {
		return nvlinkLinkState{}, false, err
	}
	link := nvlinkLinkState{Active: state == nvml.FEATURE_ENABLED}
	if !link.Active || !details {
		return link, true, nil
	}
	if version, ret := d.device.GetNvLinkVersion(index); ret == nvml.SUCCESS {
		link.Version = version
	}
	if remote, ret := d.device.GetNvLinkRemoteDeviceType(index); ret == nvml.SUCCESS {
		switch remote {
		case nvml.NVLINK_DEVICE_TYPE_GPU:
			link.RemoteType = nvlinkRemoteGPU
		case nvml.NVLINK_DEVICE_TYPE_SWITCH:
			link.RemoteType = nvlinkRemoteSwitch
		case nvml.NVLINK_DEVICE_TYPE_IBMNPU:
			link.RemoteType = nvlinkRemoteOther
		case nvml.NVLINK_DEVICE_TYPE_UNKNOWN:
		}
	}
	if pci, ret := d.device.GetNvLinkRemotePciInfo(index); ret == nvml.SUCCESS {
		link.RemoteBusID = strings.TrimRight(string(bytesFromFixed(pci.BusId[:])), "\x00 ")
	}
	return link, true, nil
}

// nvlinkFabric reads the NVLink fabric registration (Hopper and newer on
// NVSwitch systems). The versioned call exists from driver 550: NVML is loaded
// lazily, so a driver without the symbol is checked before the call rather
// than crashing in it. v3 adds the health summary; a driver that knows only
// v2 answers ARGUMENT_VERSION_MISMATCH and is read through v2. The status is
// valid only once the state is completed.
func (d *linuxDevice) nvlinkFabric() (nvlinkFabricState, error) {
	if err := nvml.Extensions().LookupSymbol("nvmlDeviceGetGpuFabricInfoV"); err != nil {
		return nvlinkFabricState{}, errCounterNotSupported
	}
	handler := d.device.GetGpuFabricInfoV()
	var state, healthSummary uint8
	var status uint32
	info, ret := handler.V3()
	if ret == nvml.ERROR_ARGUMENT_VERSION_MISMATCH {
		older, olderRet := handler.V2()
		state, status, ret = older.State, older.Status, olderRet
	} else {
		state, status, healthSummary = info.State, info.Status, info.HealthSummary
	}
	if _, err := nvmlValue(0, ret, "NVLink fabric"); err != nil {
		return nvlinkFabricState{}, err
	}
	fabric := nvlinkFabricState{}
	switch state {
	case nvml.GPU_FABRIC_STATE_NOT_STARTED:
		fabric.State = "not-started"
	case nvml.GPU_FABRIC_STATE_IN_PROGRESS:
		fabric.State = "in-progress"
	case nvml.GPU_FABRIC_STATE_COMPLETED:
		fabric.State = "completed"
		if nvml.Return(status) != nvml.SUCCESS { //nolint:gosec // the status field holds an nvmlReturn_t
			fabric.Error = nvml.Return(status).Error() //nolint:gosec // the status field holds an nvmlReturn_t
		}
	default:
		// GPU_FABRIC_STATE_NOT_SUPPORTED: no NVLink fabric on this GPU.
		return nvlinkFabricState{}, errCounterNotSupported
	}
	switch healthSummary {
	case nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY:
		fabric.Health = "healthy"
	case nvml.GPU_FABRIC_HEALTH_SUMMARY_UNHEALTHY:
		fabric.Health = "unhealthy"
	case nvml.GPU_FABRIC_HEALTH_SUMMARY_LIMITED_CAPACITY:
		fabric.Health = "limited-capacity"
	}
	return fabric, nil
}

// commonAncestor reads the PCIe path to the other GPU. It is the PCIe path
// even when NVLink joins the two: the NVLink facts are read separately.
func (d *linuxDevice) commonAncestor(other nvmlDevice) (pciePathLevel, error) {
	peer, ok := other.(*linuxDevice)
	if !ok {
		return 0, fmt.Errorf("the other GPU is not an NVML device (%T)", other)
	}
	level, ret := d.device.GetTopologyCommonAncestor(peer.device)
	if _, err := nvmlValue(0, ret, "PCIe path between two GPUs"); err != nil {
		return 0, err
	}
	switch level {
	case nvml.TOPOLOGY_INTERNAL:
		return pciePathSameBoard, nil
	case nvml.TOPOLOGY_SINGLE:
		return pciePathSinglePcieSwitch, nil
	case nvml.TOPOLOGY_MULTIPLE:
		return pciePathMultiplePcieSwitches, nil
	case nvml.TOPOLOGY_HOSTBRIDGE:
		return pciePathHostBridge, nil
	case nvml.TOPOLOGY_NODE:
		return pciePathNumaNodeInterconnect, nil
	case nvml.TOPOLOGY_SYSTEM:
		return pciePathCPUInterconnect, nil
	default:
		return 0, fmt.Errorf("NVML answered an unknown PCIe path level %d between two GPUs", level)
	}
}

// p2pStatus reads whether the driver allows one kind of direct copy from this
// GPU to the other. PCI is read through P2P_CAPS_INDEX_PCI, not the deprecated
// PROP spelling of the same index.
func (d *linuxDevice) p2pStatus(other nvmlDevice, kind p2pKind) (string, error) {
	peer, ok := other.(*linuxDevice)
	if !ok {
		return "", fmt.Errorf("the other GPU is not an NVML device (%T)", other)
	}
	index := map[p2pKind]nvml.GpuP2PCapsIndex{
		p2pRead:    nvml.P2P_CAPS_INDEX_READ,
		p2pWrite:   nvml.P2P_CAPS_INDEX_WRITE,
		p2pAtomics: nvml.P2P_CAPS_INDEX_ATOMICS,
		p2pNvlink:  nvml.P2P_CAPS_INDEX_NVLINK,
		p2pPcie:    nvml.P2P_CAPS_INDEX_PCI,
	}[kind]
	status, ret := d.device.GetP2PStatus(peer.device, index)
	if _, err := nvmlValue(0, ret, "P2P status"); err != nil {
		return "", err
	}
	switch status {
	case nvml.P2P_STATUS_OK:
		return "ok", nil
	case nvml.P2P_STATUS_CHIPSET_NOT_SUPPORTED:
		return "chipset-not-supported", nil
	case nvml.P2P_STATUS_GPU_NOT_SUPPORTED:
		return "gpu-not-supported", nil
	case nvml.P2P_STATUS_IOH_TOPOLOGY_NOT_SUPPORTED:
		return "topology-not-supported", nil
	case nvml.P2P_STATUS_DISABLED_BY_REGKEY:
		return "disabled-by-registry-key", nil
	case nvml.P2P_STATUS_NOT_SUPPORTED:
		return "not-supported", nil
	default:
		return "driver-unknown", nil
	}
}

func bytesFromFixed(fixed []int8) []byte {
	bytes := make([]byte, 0, len(fixed))
	for _, value := range fixed {
		if value == 0 {
			break
		}
		bytes = append(bytes, byte(value)) //nolint:gosec // NVML's fixed bus-id buffer is NUL-terminated ASCII (values 0–127); a negative or overflowing int8 cannot occur
	}
	return bytes
}
