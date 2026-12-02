// The inference-node telemetry collector: host telemetry from the operating
// system, GPU telemetry from the hardware provider registry, and the wire
// conversion that omits a device with no sample rather than zeroing it.

package telemetry

import (
	"context"
	"fmt"
	"sync"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// Collector collects one node's telemetry per call. Whether the hardware
// has been probed is the registry's own fact (Registry.Initialized); the
// collector keeps no copy of it, so a registry the composition root
// initialized directly is never probed a second time through here.
type Collector struct {
	registry *hardware.Registry

	mu     sync.Mutex
	closed bool
	// dcgmHealthSnapshot is the DCGM health manager's snapshot getter, the
	// same one the metrics exposition reads; nil where the exporter does not
	// run, and then the memory temperature stays absent.
	dcgmHealthSnapshot dcgmHealthSnapshotSource
}

// SetDCGMHealthSnapshot attaches the DCGM health snapshot source the
// telemetry reads each GPU's memory temperature from: the same getter the
// metrics exposition reads, so the live value and the stored series are one
// reading. NVML is not asked for it: NVML reports the memory temperature only
// for HBM GPUs, and DCGM already carries it wherever it exists.
func (c *Collector) SetDCGMHealthSnapshot(source dcgmHealthSnapshotSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dcgmHealthSnapshot = source
}

// NewCollector creates the collector over a registry the caller owns and
// closes.
func NewCollector(registry *hardware.Registry) *Collector {
	return &Collector{registry: registry}
}

// Initialize probes hardware once; the composition root normally does this at
// startup, ahead of the first connection, and hands the registry in already
// initialized.
func (c *Collector) Initialize(ctx context.Context) ([]domain.ComputeDevice, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
			"Cannot initialize the inference-node telemetry collector: it was " +
				"already closed, so its hardware-provider registry may have shut " +
				"down its providers (e.g. NVML) and must not be probed again",
		)
	}
	return c.registry.Initialize(ctx)
}

// Collect samples the host and every available provider and converts the
// result to the wire telemetry, defaulting unset numeric fields to zero and
// omitting devices without samples.
func (c *Collector) Collect(ctx context.Context) (*platformv1.HostTelemetry, []*platformv1.GpuTelemetry, error) {
	c.mu.Lock()
	closed := c.closed
	dcgmHealthSnapshot := c.dcgmHealthSnapshot
	c.mu.Unlock()
	if closed {
		return nil, nil, fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
			"Cannot collect inference-node telemetry: the telemetry collector has already been closed",
		)
	}
	if !c.registry.Initialized() {
		if _, err := c.Initialize(ctx); err != nil {
			return nil, nil, err
		}
	}
	host, err := collectHostTelemetry()
	if err != nil {
		return nil, nil, err
	}
	observations, samples, err := c.registry.Sample(ctx)
	if err != nil {
		return nil, nil, err
	}
	gpus := toWireGpuTelemetry(observations, samples)
	if dcgmHealthSnapshot != nil {
		addMemoryTemperatures(gpus, dcgmHealthSnapshot())
	}
	return host, gpus, nil
}

// addMemoryTemperatures copies each GPU's DCGM memory temperature onto its
// telemetry, matched by GPU uuid. A GPU the snapshot does not state it for
// (a GDDR GPU, a scrape that failed) keeps the field absent.
func addMemoryTemperatures(gpus []*platformv1.GpuTelemetry, snapshot dcgm.HealthSnapshot) {
	byUUID := make(map[string]float64, len(snapshot.Samples))
	for _, sample := range snapshot.Samples {
		if sample.MemoryTempCelsius != nil {
			byUUID[sample.GPUUUID] = *sample.MemoryTempCelsius
		}
	}
	for _, gpu := range gpus {
		if temperature, ok := byUUID[gpu.GpuUuid]; ok {
			gpu.MemoryTemperatureCelsius = &temperature
		}
	}
}

// toWireGpuTelemetry maps samples onto devices by compute-device id; a
// device with no sample is omitted, not zeroed.
func toWireGpuTelemetry(
	observations []domain.ComputeDeviceObservation,
	samples []domain.ComputeDeviceTelemetry,
) []*platformv1.GpuTelemetry {
	sampleByID := map[string]domain.ComputeDeviceTelemetry{}
	for _, sample := range samples {
		sampleByID[sample.ComputeDeviceID] = sample
	}
	var telemetry []*platformv1.GpuTelemetry
	for _, observation := range observations {
		sample, ok := sampleByID[observationDeviceID(observation)]
		if !ok {
			continue
		}
		gpuTelemetry := &platformv1.GpuTelemetry{
			GpuUuid:               observationDeviceID(observation),
			PciBusId:              pciAddressOrEmpty(observation.Pci),
			Vendor:                stringOrEmpty(true, observation.Vendor),
			ModelName:             stringOrEmpty(true, observation.DisplayName),
			VramTotalBytes:        uint64OrZero(firstUint64(sample.MemoryCapacityBytes, observationMemoryCapacity(observation))),
			VramUsedBytes:         uint64OrZero(sample.MemoryUsedBytes),
			GpuUtilizationPercent: float64OrZero(sample.UtilizationPercent),
			TemperatureCelsius:    float64OrZero(sample.TemperatureCelsius),
			PowerUsageWatts:       float64OrZero(sample.PowerUsageWatts),
			Health:                healthOf(sample.Healthy),
		}
		// The health counters: each field is set only when the sample
		// carries it, so a card that does not expose a counter stays at the
		// message's documented zero rather than a lie, and the throttle
		// reason names are rendered here — the one place the bitmask is
		// decoded for the panel.
		if sample.EccCorrectedVolatileCount != nil {
			gpuTelemetry.EccCorrectedVolatileCount = *sample.EccCorrectedVolatileCount
		}
		if sample.EccUncorrectedVolatileCount != nil {
			gpuTelemetry.EccUncorrectedVolatileCount = *sample.EccUncorrectedVolatileCount
		}
		if sample.EccCorrectedAggregateCount != nil {
			gpuTelemetry.EccCorrectedAggregateCount = *sample.EccCorrectedAggregateCount
		}
		if sample.EccUncorrectedAggregateCount != nil {
			gpuTelemetry.EccUncorrectedAggregateCount = *sample.EccUncorrectedAggregateCount
		}
		if sample.RowRemappingCorrectedRows != nil {
			gpuTelemetry.RowRemappingCorrectedRows = *sample.RowRemappingCorrectedRows
		}
		if sample.RowRemappingUncorrectableRows != nil {
			gpuTelemetry.RowRemappingUncorrectableRows = *sample.RowRemappingUncorrectableRows
		}
		if sample.RowRemappingPending != nil {
			gpuTelemetry.RowRemappingPending = *sample.RowRemappingPending
		}
		if sample.RowRemappingFailure != nil {
			gpuTelemetry.RowRemappingFailure = *sample.RowRemappingFailure
		}
		if sample.TotalEnergyMillijoules != nil {
			gpuTelemetry.TotalEnergyMillijoules = *sample.TotalEnergyMillijoules
		}
		if sample.SMClockMegaHertz != nil {
			gpuTelemetry.SmClockMegahertz = *sample.SMClockMegaHertz
		}
		if sample.MemoryClockMegaHertz != nil {
			gpuTelemetry.MemoryClockMegahertz = *sample.MemoryClockMegaHertz
		}
		if sample.ThrottleReasons != nil {
			gpuTelemetry.ThrottleReasonsBitmask = *sample.ThrottleReasons
			gpuTelemetry.ThrottleReasonNames = sample.ThrottleReasonNames
		}
		// The power limit, PCIe link, fan and performance state are optional
		// on the wire: absent, not zero, when the GPU did not report them.
		gpuTelemetry.PowerLimitEnforcedWatts = sample.PowerLimitEnforcedWatts
		gpuTelemetry.PcieLinkGenerationCurrent = sample.PcieLinkGenerationCurrent
		gpuTelemetry.PcieLinkGenerationMax = sample.PcieLinkGenerationMax
		gpuTelemetry.PcieLinkWidthCurrent = sample.PcieLinkWidthCurrent
		gpuTelemetry.PcieLinkWidthMax = sample.PcieLinkWidthMax
		gpuTelemetry.FanSpeedPercent = sample.FanSpeedPercent
		gpuTelemetry.PerformanceState = sample.PerformanceState
		gpuTelemetry.NvlinkActiveLinkCount = sample.NvlinkActiveLinkCount
		gpuTelemetry.NvlinkFabricState = sample.NvlinkFabricState
		gpuTelemetry.NvlinkFabricHealth = sample.NvlinkFabricHealth
		telemetry = append(telemetry, gpuTelemetry)
	}
	return telemetry
}

func observationDeviceID(observation domain.ComputeDeviceObservation) string {
	if observation.ProviderDeviceID != nil {
		return *observation.ProviderDeviceID
	}
	if observation.ComputeDeviceID != nil {
		return *observation.ComputeDeviceID
	}
	return ""
}

func observationMemoryCapacity(observation domain.ComputeDeviceObservation) *uint64 {
	if observation.Memory != nil {
		return observation.Memory.CapacityBytes
	}
	return nil
}

func stringOrEmpty(set bool, value *string) string {
	if !set || value == nil {
		return ""
	}
	return *value
}

// pciAddressOrEmpty is nil-safe at the call site: Go evaluates both arguments
// of a two-argument helper before the call, so a nil Pci must never reach a
// helper as an already-dereferenced field.
func pciAddressOrEmpty(pci *domain.PciIdentity) string {
	if pci == nil || pci.Address == nil {
		return ""
	}
	return *pci.Address
}

func firstUint64(primary, fallback *uint64) *uint64 {
	if primary != nil {
		return primary
	}
	return fallback
}

func uint64OrZero(value *uint64) uint64 {
	if value == nil {
		return 0
	}
	return *value
}

func float64OrZero(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

func healthOf(healthy *bool) platformv1.GpuHealth {
	if healthy == nil {
		return platformv1.GpuHealth_GPU_HEALTH_UNKNOWN
	}
	if *healthy {
		return platformv1.GpuHealth_GPU_HEALTH_HEALTHY
	}
	return platformv1.GpuHealth_GPU_HEALTH_UNHEALTHY
}
