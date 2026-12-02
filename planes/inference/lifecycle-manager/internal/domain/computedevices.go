// Package domain holds the strict domain models shared across the lifecycle
// manager: missing values are represented by nil, never by sentinel strings,
// and the enum vocabularies are the contract's own.
package domain

import (
	"regexp"
	"strings"
	"time"
)

// ComputeDeviceKind names what a compute device is.
type ComputeDeviceKind string

// The compute-device kinds a provider can report.
const (
	ComputeDeviceKindGPU   ComputeDeviceKind = "gpu"
	ComputeDeviceKindCPU   ComputeDeviceKind = "cpu"
	ComputeDeviceKindNPU   ComputeDeviceKind = "npu"
	ComputeDeviceKindHPU   ComputeDeviceKind = "hpu"
	ComputeDeviceKindTPU   ComputeDeviceKind = "tpu"
	ComputeDeviceKindOther ComputeDeviceKind = "other"
)

// MemoryModel says what memory a compute device owns.
type MemoryModel string

// The memory-model values: what memory a compute device owns.
const (
	MemoryModelDedicated MemoryModel = "dedicated"
	MemoryModelUnified   MemoryModel = "unified"
	MemoryModelHost      MemoryModel = "host"
)

// accessBackendStatus is one access backend's usability.
type accessBackendStatus string

// The access-backend status values.
const (
	AccessBackendAvailable     accessBackendStatus = "available"
	AccessBackendUnavailable   accessBackendStatus = "unavailable"
	AccessBackendMisconfigured accessBackendStatus = "misconfigured"
)

// identityConfidence says how the identity was derived.
type identityConfidence string

// The identity-confidence values, from an exact identifier to an inference.
const (
	IdentityConfidenceExact    identityConfidence = "exact"
	IdentityConfidenceMapped   identityConfidence = "mapped"
	IdentityConfidenceInferred identityConfidence = "inferred"
)

// EnvironmentType says how this host is virtualized.
type EnvironmentType string

// The environment-type values: how this host is virtualized.
const (
	EnvironmentTypePhysical       EnvironmentType = "physical"
	EnvironmentTypeVirtualMachine EnvironmentType = "virtual-machine"
	EnvironmentTypeContainer      EnvironmentType = "container"
)

// PciIdentity is a compute device's PCI location and ids.
type PciIdentity struct {
	Address           *string `json:"address"`
	VendorID          *string `json:"vendor_id"`
	DeviceID          *string `json:"device_id"`
	SubsystemVendorID *string `json:"subsystem_vendor_id"`
	SubsystemDeviceID *string `json:"subsystem_device_id"`
}

// ComputeDeviceMemory is a compute device's memory.
type ComputeDeviceMemory struct {
	Model         *MemoryModel `json:"model"`
	CapacityBytes *uint64      `json:"capacity_bytes"`
	// DriverReservedBytes is the part of CapacityBytes the driver keeps for
	// itself, which no program can allocate; nil when it was not read.
	DriverReservedBytes *uint64 `json:"driver_reserved_bytes,omitempty"`
}

// AccessBackend is one way to reach a compute device.
type AccessBackend struct {
	ID      string              `json:"id"`
	Status  accessBackendStatus `json:"status"`
	Version *string             `json:"version"`
}

// IdentitySource names who produced an identity and how confidently.
type IdentitySource struct {
	Provider   string             `json:"provider"`
	Confidence identityConfidence `json:"confidence"`
}

// ComputeDevice is one discovered compute device with its resolved identity.
type ComputeDevice struct {
	ComputeDeviceID       string             `json:"compute_device_id"`
	Kind                  *ComputeDeviceKind `json:"kind"`
	Vendor                *string            `json:"vendor"`
	Model                 *string            `json:"model"`
	DisplayName           *string            `json:"display_name"`
	Provider              string
	ProviderDeviceID      *string              `json:"provider_device_id"`
	Pci                   *PciIdentity         `json:"pci"`
	ParentComputeDeviceID *string              `json:"parent_compute_device_id"`
	PartitionProfile      *string              `json:"partition_profile"`
	Memory                *ComputeDeviceMemory `json:"memory"`
	AccessBackends        []AccessBackend      `json:"access_backends"`
	Capabilities          []string             `json:"capabilities"`
	IdentitySource        *IdentitySource      `json:"identity_source"`
	// ComputeCapability is the GPU's CUDA compute capability, major.minor
	// ("12.0"); nil when the provider has none or could not read it.
	ComputeCapability *string `json:"compute_capability"`
	// Limits holds the GPU's fixed limits (power, temperature, clocks, VBIOS);
	// nil fields where the provider could not read them.
	Limits ComputeDeviceLimits `json:"limits"`
	// Topology is how the GPU is attached to the machine; nil fields where the
	// provider could not read them.
	Topology ComputeDeviceTopology `json:"topology"`
	// PeerConnections are the GPU's connections to the GPUs after it in the
	// provider's order, so every pair is listed once.
	PeerConnections []GpuPeerConnection `json:"peer_connections,omitempty"`
}

// ComputeDeviceTopology is how one GPU is attached to the machine, read once
// with the inventory: its NUMA nodes and CPUs, its NVLink links and fabric,
// and its PCI device's IOMMU mode. Every field is nil (or empty) when the
// provider has no such notion or could not read it; the contract's
// ComputeDevice fields carry the meaning of each value.
type ComputeDeviceTopology struct {
	NumaNodeIDs                 []uint32 `json:"numa_node_ids,omitempty"`
	CPUAffinityList             *string  `json:"cpu_affinity_list"`
	NvlinkLinkCount             *uint32  `json:"nvlink_link_count"`
	NvlinkActiveLinkCount       *uint32  `json:"nvlink_active_link_count"`
	NvlinkVersion               *string  `json:"nvlink_version"`
	NvlinkActiveLinksToNvswitch *uint32  `json:"nvlink_active_links_to_nvswitch"`
	NvlinkActiveLinksToGPU      *uint32  `json:"nvlink_active_links_to_gpu"`
	NvlinkFabricState           *string  `json:"nvlink_fabric_state"`
	NvlinkFabricHealth          *string  `json:"nvlink_fabric_health"`
	NvlinkFabricError           *string  `json:"nvlink_fabric_error"`
	IommuMode                   *string  `json:"iommu_mode"`
}

// GpuPeerConnection is how a GPU connects to one other GPU of the machine:
// the contract's GpuPairConnection seen from the first GPU of the pair.
type GpuPeerConnection struct {
	PeerComputeDeviceID   string  `json:"peer_compute_device_id"`
	PciePath              *string `json:"pcie_path"`
	NvlinkDirectLinkCount *uint32 `json:"nvlink_direct_link_count"`
	NvlinkThroughNvswitch *bool   `json:"nvlink_through_nvswitch"`
	P2PRead               *string `json:"p2p_read"`
	P2PWrite              *string `json:"p2p_write"`
	P2PAtomics            *string `json:"p2p_atomics"`
	P2PNvlink             *string `json:"p2p_nvlink"`
	P2PPcie               *string `json:"p2p_pcie"`
}

// ComputeDeviceLimits are a GPU's fixed limits and firmware: facts that do not
// change from sample to sample, read once with the inventory. Every field is
// nil when the provider has no such notion or could not read it.
type ComputeDeviceLimits struct {
	// PowerLimitDefaultWatts is the limit the GPU starts with;
	// PowerLimitSettableMinWatts and PowerLimitSettableMaxWatts the range an administrator
	// may set. The limit enforced now is ComputeDeviceTelemetry.PowerLimitEnforcedWatts.
	PowerLimitDefaultWatts     *float64 `json:"power_limit_default_watts"`
	PowerLimitSettableMinWatts *float64 `json:"power_limit_settable_min_watts"`
	PowerLimitSettableMaxWatts *float64 `json:"power_limit_settable_max_watts"`
	// TemperatureSlowdownCelsius / TemperatureShutdownCelsius are where the
	// driver slows the GPU down and where it shuts it off.
	TemperatureSlowdownCelsius *float64 `json:"temperature_slowdown_celsius"`
	TemperatureShutdownCelsius *float64 `json:"temperature_shutdown_celsius"`
	VbiosVersion               *string  `json:"vbios_version"`
	// SMClockMaxMegaHertz / MemoryClockMaxMegaHertz are the highest clocks
	// the GPU can run at: the top of the sampled clocks.
	SMClockMaxMegaHertz     *uint32 `json:"sm_clock_max_megahertz"`
	MemoryClockMaxMegaHertz *uint32 `json:"memory_clock_max_megahertz"`
}

// ComputeDeviceObservation is what a provider reports before identity
// resolution: a provider that can identify its own devices sets
// ComputeDeviceID, and the resolver then does no database work at all.
type ComputeDeviceObservation struct {
	ComputeDeviceID       *string
	Kind                  *ComputeDeviceKind
	Vendor                *string
	Model                 *string
	DisplayName           *string              `json:"display_name"`
	Provider              string               `json:"provider"`
	ProviderDeviceID      *string              `json:"provider_device_id"`
	Pci                   *PciIdentity         `json:"pci"`
	ParentComputeDeviceID *string              `json:"parent_compute_device_id"`
	PartitionProfile      *string              `json:"partition_profile"`
	Memory                *ComputeDeviceMemory `json:"memory"`
	AccessBackends        []AccessBackend      `json:"access_backends"`
	Capabilities          []string             `json:"capabilities"`
	IdentitySource        *IdentitySource      `json:"identity_source"`
	// ComputeCapability is the GPU's CUDA compute capability, major.minor
	// ("12.0"); nil when the provider has none or could not read it.
	ComputeCapability *string `json:"compute_capability"`
	// Limits holds the GPU's fixed limits; see ComputeDeviceLimits.
	Limits ComputeDeviceLimits `json:"limits"`
	// Topology and PeerConnections: see ComputeDevice.
	Topology        ComputeDeviceTopology `json:"topology"`
	PeerConnections []GpuPeerConnection   `json:"peer_connections,omitempty"`
}

// ToComputeDevice stamps a resolved identity onto the observation: a device
// that already carries its provider's stable id keeps it, and the resolver's
// answer fills the rest.
func (o ComputeDeviceObservation) ToComputeDevice(computeDeviceID string) ComputeDevice {
	id := computeDeviceID
	if o.ComputeDeviceID != nil {
		id = *o.ComputeDeviceID
	}
	return ComputeDevice{
		ComputeDeviceID:       id,
		Kind:                  o.Kind,
		Vendor:                o.Vendor,
		Model:                 o.Model,
		DisplayName:           o.DisplayName,
		Provider:              o.Provider,
		ProviderDeviceID:      o.ProviderDeviceID,
		Pci:                   o.Pci,
		ParentComputeDeviceID: o.ParentComputeDeviceID,
		PartitionProfile:      o.PartitionProfile,
		Memory:                o.Memory,
		AccessBackends:        o.AccessBackends,
		Capabilities:          o.Capabilities,
		IdentitySource:        o.IdentitySource,
		ComputeCapability:     o.ComputeCapability,
		Limits:                o.Limits,
		Topology:              o.Topology,
		PeerConnections:       o.PeerConnections,
	}
}

// ComputeDeviceTelemetry is one device's telemetry sample. ObservedAt is nil
// on the NVIDIA paths; the wire message's
// observed_at is the send time. The health-counter fields (ECC, row
// remapping, energy, clocks, throttle reasons — the
// per-card telemetry of docs/architecture/hardware-detection.md) are nil
// when unsampled or when the card does not expose the counter: a card that
// does not report ECC is a fact, not a zero, and a zero would lie.
type ComputeDeviceTelemetry struct {
	ComputeDeviceID     string
	ObservedAt          *time.Time
	UtilizationPercent  *float64
	MemoryCapacityBytes *uint64
	MemoryUsedBytes     *uint64
	TemperatureCelsius  *float64
	PowerUsageWatts     *float64
	Healthy             *bool
	// EccCorrectedVolatileCount / EccUncorrectedVolatileCount are the
	// volatile (since the last driver load) ECC error counts; the
	// Aggregate pair accumulates across driver loads.
	EccCorrectedVolatileCount    *uint64
	EccUncorrectedVolatileCount  *uint64
	EccCorrectedAggregateCount   *uint64
	EccUncorrectedAggregateCount *uint64
	// RowRemapping is the row remapper's state (Ampere+ datacenter cards).
	RowRemappingCorrectedRows     *uint32
	RowRemappingUncorrectableRows *uint32
	RowRemappingPending           *bool
	RowRemappingFailure           *bool
	// TotalEnergyMillijoules is the card's cumulative energy counter.
	TotalEnergyMillijoules *uint64
	// SMClockMegaHertz / MemoryClockMegaHertz are the current clocks.
	SMClockMegaHertz     *uint32
	MemoryClockMegaHertz *uint32
	// ThrottleReasons is the raw NVML throttle-reason bitmask, and
	// ThrottleReasonNames its rendered names — the provider that filled the
	// sample renders them once, so no consumer re-derives them.
	ThrottleReasons     *uint64
	ThrottleReasonNames []string
	// PowerLimitEnforcedWatts is the limit the driver enforces now, a cap included.
	PowerLimitEnforcedWatts *float64
	// The PCIe link's generation and width, now and at most. A low current
	// generation at idle is power saving, not a fault; a low width is.
	PcieLinkGenerationCurrent *uint32
	PcieLinkGenerationMax     *uint32
	PcieLinkWidthCurrent      *uint32
	PcieLinkWidthMax          *uint32
	// FanSpeedPercent is nil on a passively cooled GPU.
	FanSpeedPercent *uint32
	// PerformanceState is 0 (P0, full performance) to 15.
	PerformanceState *uint32
	// NvlinkActiveLinkCount is the NVLink links active now; nil on a GPU
	// without NVLink. NvlinkFabricState and NvlinkFabricHealth are the NVLink
	// fabric now, in the inventory's words; nil without a fabric.
	NvlinkActiveLinkCount *uint32
	NvlinkFabricState     *string
	NvlinkFabricHealth    *string
}

// CanonicalizeID lowercases and folds runs of non-alphanumerics into single
// hyphens. This is the one canonical-id rule kept as code: the providers
// canonicalize the values they report through it
// (providers/nvidia/provider.go's CanonicalModel), so every canonical-id
// field a Go struct carries was canonical by construction before it existed.
func CanonicalizeID(value string) string {
	folded := regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(strings.TrimSpace(value)), "-")
	return strings.Trim(folded, "-")
}

// The construction-time validators on the canonical-id and observed-text
// fields — the pattern check and the refusal of sentinel strings where a
// missing value belongs — have no Go counterpart, deliberately. A Go
// struct literal cannot run construction-time validation, the values the
// providers put in those fields are canonical by construction
// (CanonicalizeID above, provider-owned constants), and missing values are
// mapped to nil at the provider boundary before any domain struct exists
// (internal/hardware/nvidia/provider.go's smiOptionalFloat). No call site
// any Go path reaches needs them.
