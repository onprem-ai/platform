package nvidia

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// fakeBinding is a controllable NVML seam.
type fakeBinding struct {
	initError     error
	deviceTotal   int
	countError    error
	devices       map[int]fakeDevice
	driverVersion string
	nvmlVersion   string
	cudaVersion   uint32
}

type fakeDevice struct {
	name        string
	nameError   error
	uuid        string
	uuidError   error
	busID       string
	busIDError  error
	memory      memoryInfo
	memoryError error
	// computeCapability is major, minor; nil means the driver does not
	// report it.
	computeCapability      *[2]int
	computeCapabilityError error
	utilization            nvmlUtilization
	utilError              error
	temperature            float64
	tempError              error
	power                  uint64
	powerError             error
	// The health-counter reads; the notSupported flags make the seam answer
	// the not-supported fact the way the real binding does for a card that
	// does not expose the counter.
	eccCorrectedVolatile             uint64
	eccCorrectedVolatileSupported    bool
	eccCorrectedVolatileError        error
	eccUncorrectedVolatile           uint64
	eccUncorrectedVolatileSupported  bool
	eccUncorrectedVolatileError      error
	eccCorrectedAggregate            uint64
	eccCorrectedAggregateSupported   bool
	eccCorrectedAggregateError       error
	eccUncorrectedAggregate          uint64
	eccUncorrectedAggregateSupported bool
	eccUncorrectedAggregateError     error
	remappedCorrectedRows            uint32
	remappedUncorrectableRows        uint32
	remappedPending                  bool
	remappedFailure                  bool
	remappedRowsSupported            bool
	remappedRowsError                error
	totalEnergy                      uint64
	totalEnergySupported             bool
	totalEnergyError                 error
	smClock                          uint32
	smClockSupported                 bool
	smClockError                     error
	memoryClock                      uint32
	memoryClockSupported             bool
	memoryClockError                 error
	throttleReasons                  uint64
	throttleReasonsSupported         bool
	throttleReasonsError             error
	// details answers the power, PCIe, fan, performance-state and limit
	// reads; nil means the GPU reports none of them.
	details *fakeDetails
	// topology answers the topology reads; nil means the GPU reports none.
	topology *fakeTopology
}

// fakeTopology is one fake GPU's topology, in the shapes the NVML seam
// answers. Pair facts are keyed by the other GPU's UUID.
type fakeTopology struct {
	numaNodes   []uint32
	cpus        []uint32
	readError   error
	links       []nvlinkLinkState
	nvlinkError error
	// noNvlink makes link 0 answer not supported: a GPU without NVLink.
	noNvlink   bool
	fabric     *nvlinkFabricState
	paths      map[string]pciePathLevel
	p2p        map[string]map[p2pKind]string
	pairsError error
}

func (d *fakeDevice) numaNodeIDs() ([]uint32, error) {
	if d.topology == nil {
		return nil, errCounterNotSupported
	}
	return d.topology.numaNodes, d.topology.readError
}

func (d *fakeDevice) cpuAffinity() ([]uint32, error) {
	if d.topology == nil {
		return nil, errCounterNotSupported
	}
	return d.topology.cpus, d.topology.readError
}

// nvlinkLink answers the fake's links, then INVALID_ARGUMENT's meaning past
// the last one: the end of the links.
func (d *fakeDevice) nvlinkLink(index int, _ bool) (nvlinkLinkState, bool, error) {
	if d.topology == nil || d.topology.noNvlink {
		return nvlinkLinkState{}, false, errCounterNotSupported
	}
	if d.topology.nvlinkError != nil {
		return nvlinkLinkState{}, false, d.topology.nvlinkError
	}
	if index >= len(d.topology.links) {
		return nvlinkLinkState{}, false, nil
	}
	return d.topology.links[index], true, nil
}

func (d *fakeDevice) nvlinkFabric() (nvlinkFabricState, error) {
	if d.topology == nil || d.topology.fabric == nil {
		return nvlinkFabricState{}, errCounterNotSupported
	}
	return *d.topology.fabric, nil
}

func (d *fakeDevice) commonAncestor(other nvmlDevice) (pciePathLevel, error) {
	if d.topology == nil {
		return 0, errCounterNotSupported
	}
	if d.topology.pairsError != nil {
		return 0, d.topology.pairsError
	}
	peer, _ := other.UUID()
	level, ok := d.topology.paths[peer]
	if !ok {
		return 0, errCounterNotSupported
	}
	return level, nil
}

func (d *fakeDevice) p2pStatus(other nvmlDevice, kind p2pKind) (string, error) {
	if d.topology == nil {
		return "", errCounterNotSupported
	}
	peer, _ := other.UUID()
	status, ok := d.topology.p2p[peer][kind]
	if !ok {
		return "", errCounterNotSupported
	}
	return status, nil
}

// fakeDetails are one fake GPU's power limits, PCIe link, fan, performance
// state and fixed limits, in the units the NVML seam answers.
type fakeDetails struct {
	enforcedPowerLimitMilliwatts uint32
	pcieGenerationCurrent        uint32
	pcieGenerationMax            uint32
	pcieWidthCurrent             uint32
	pcieWidthMax                 uint32
	// fanSpeedPercent nil is a passively cooled GPU.
	fanSpeedPercent             *uint32
	performanceState            uint32
	powerLimitDefaultMilliwatts uint32
	powerLimitMinMilliwatts     uint32
	powerLimitMaxMilliwatts     uint32
	slowdownCelsius             uint32
	shutdownCelsius             uint32
	vbiosVersion                string
	smClockMaxMegaHertz         uint32
	memoryClockMaxMegaHertz     uint32
	// readError, when set, is every read's answer: a failed read, not the
	// not-supported fact.
	readError error
}

func (b *fakeBinding) initialize() error { return b.initError }
func (b *fakeBinding) shutdown()         {}
func (b *fakeBinding) deviceCount() (int, error) {
	return b.deviceTotal, b.countError
}
func (b *fakeBinding) systemDriverVersion() (string, error) { return b.driverVersion, nil }

func (b *fakeBinding) systemNVMLVersion() (string, error) { return b.nvmlVersion, nil }

func (b *fakeBinding) systemCudaDriverVersion() (uint32, error) { return b.cudaVersion, nil }
func (b *fakeBinding) deviceByIndex(index int) (nvmlDevice, error) {
	device, ok := b.devices[index]
	if !ok {
		// The real binding errors when a device cannot be opened; a missing
		// fake device is the same fact, never a nil device the caller would
		// crash on.
		return nil, errors.New("NVML could not open device: not present in the fake")
	}
	return &device, nil
}

func (d *fakeDevice) Name() (string, error)                      { return d.name, d.nameError }
func (d *fakeDevice) UUID() (string, error)                      { return d.uuid, d.uuidError }
func (d *fakeDevice) pciBusID() (string, error)                  { return d.busID, d.busIDError }
func (d *fakeDevice) memoryInfo() (memoryInfo, error)            { return d.memory, d.memoryError }
func (d *fakeDevice) utilizationRates() (nvmlUtilization, error) { return d.utilization, d.utilError }

func (d *fakeDevice) cudaComputeCapability() (int, int, error) {
	if d.computeCapabilityError != nil {
		return 0, 0, d.computeCapabilityError
	}
	if d.computeCapability == nil {
		return 0, 0, errCounterNotSupported
	}
	return d.computeCapability[0], d.computeCapability[1], nil
}
func (d *fakeDevice) TemperatureCelsius() (float64, error)  { return d.temperature, d.tempError }
func (d *fakeDevice) powerUsageMilliwatts() (uint64, error) { return d.power, d.powerError }

func (d *fakeDevice) eccErrorCounter(corrected, volatile bool) (uint64, error) {
	switch {
	case corrected && volatile:
		if !d.eccCorrectedVolatileSupported {
			return 0, errCounterNotSupported
		}
		return d.eccCorrectedVolatile, d.eccCorrectedVolatileError
	case !corrected && volatile:
		if !d.eccUncorrectedVolatileSupported {
			return 0, errCounterNotSupported
		}
		return d.eccUncorrectedVolatile, d.eccUncorrectedVolatileError
	case corrected && !volatile:
		if !d.eccCorrectedAggregateSupported {
			return 0, errCounterNotSupported
		}
		return d.eccCorrectedAggregate, d.eccCorrectedAggregateError
	default:
		if !d.eccUncorrectedAggregateSupported {
			return 0, errCounterNotSupported
		}
		return d.eccUncorrectedAggregate, d.eccUncorrectedAggregateError
	}
}

func (d *fakeDevice) remappedRows() (uint32, uint32, bool, bool, error) {
	if !d.remappedRowsSupported {
		return 0, 0, false, false, errCounterNotSupported
	}
	return d.remappedCorrectedRows, d.remappedUncorrectableRows, d.remappedPending, d.remappedFailure, d.remappedRowsError
}

func (d *fakeDevice) totalEnergyMillijoules() (uint64, error) {
	if !d.totalEnergySupported {
		return 0, errCounterNotSupported
	}
	return d.totalEnergy, d.totalEnergyError
}

func (d *fakeDevice) smClockMegaHertz() (uint32, error) {
	if !d.smClockSupported {
		return 0, errCounterNotSupported
	}
	return d.smClock, d.smClockError
}

func (d *fakeDevice) memoryClockMegaHertz() (uint32, error) {
	if !d.memoryClockSupported {
		return 0, errCounterNotSupported
	}
	return d.memoryClock, d.memoryClockError
}

func (d *fakeDevice) currentThrottleReasons() (uint64, error) {
	if !d.throttleReasonsSupported {
		return 0, errCounterNotSupported
	}
	return d.throttleReasons, d.throttleReasonsError
}

// detail answers one detail read: not supported without details, the
// fake's read error when set, the value otherwise.
func detail[T any](d *fakeDevice, value func(*fakeDetails) T) (T, error) {
	var zero T
	if d.details == nil {
		return zero, errCounterNotSupported
	}
	if d.details.readError != nil {
		return zero, d.details.readError
	}
	return value(d.details), nil
}

func (d *fakeDevice) enforcedPowerLimitMilliwatts() (uint32, error) {
	return detail(d, func(f *fakeDetails) uint32 { return f.enforcedPowerLimitMilliwatts })
}

func (d *fakeDevice) pcieLinkGeneration(maximum bool) (uint32, error) {
	return detail(d, func(f *fakeDetails) uint32 {
		if maximum {
			return f.pcieGenerationMax
		}
		return f.pcieGenerationCurrent
	})
}

func (d *fakeDevice) pcieLinkWidth(maximum bool) (uint32, error) {
	return detail(d, func(f *fakeDetails) uint32 {
		if maximum {
			return f.pcieWidthMax
		}
		return f.pcieWidthCurrent
	})
}

func (d *fakeDevice) fanSpeedPercent() (uint32, error) {
	if d.details != nil && d.details.readError == nil && d.details.fanSpeedPercent == nil {
		return 0, errCounterNotSupported
	}
	return detail(d, func(f *fakeDetails) uint32 { return *f.fanSpeedPercent })
}

func (d *fakeDevice) performanceState() (uint32, error) {
	return detail(d, func(f *fakeDetails) uint32 { return f.performanceState })
}

func (d *fakeDevice) powerLimitDefaultMilliwatts() (uint32, error) {
	return detail(d, func(f *fakeDetails) uint32 { return f.powerLimitDefaultMilliwatts })
}

func (d *fakeDevice) powerLimitRangeMilliwatts() (uint32, uint32, error) {
	limits, err := detail(d, func(f *fakeDetails) [2]uint32 {
		return [2]uint32{f.powerLimitMinMilliwatts, f.powerLimitMaxMilliwatts}
	})
	return limits[0], limits[1], err
}

func (d *fakeDevice) temperatureThresholdCelsius(shutdown bool) (uint32, error) {
	return detail(d, func(f *fakeDetails) uint32 {
		if shutdown {
			return f.shutdownCelsius
		}
		return f.slowdownCelsius
	})
}

func (d *fakeDevice) vbiosVersion() (string, error) {
	return detail(d, func(f *fakeDetails) string { return f.vbiosVersion })
}

func (d *fakeDevice) maxClockMegaHertz(memory bool) (uint32, error) {
	return detail(d, func(f *fakeDetails) uint32 {
		if memory {
			return f.memoryClockMaxMegaHertz
		}
		return f.smClockMaxMegaHertz
	})
}

func TestCanonicalModelAppliesTheAliasTable(t *testing.T) {
	cases := map[string]string{
		// Direct alias match (first substring wins).
		"NVIDIA RTX PRO 6000 Blackwell Workstation Edition": "nvidia-rtx-pro-6000-blackwell",
		"NVIDIA RTX 6000 Blackwell":                         "nvidia-rtx-pro-6000-blackwell",
		"NVIDIA GH200":                                      "nvidia-gh200",
		"NVIDIA H200":                                       "nvidia-h200",
		"NVIDIA H100":                                       "nvidia-h100",
		"NVIDIA B200":                                       "nvidia-b200",
		"NVIDIA B300 SXM6 PC":                               "nvidia-b300",
		// No alias: canonicalized.
		"NVIDIA A100 80GB": "nvidia-a100-80gb",
		"Some Other GPU":   "some-other-gpu",
		// Already canonical.
		"nvidia-rtx-pro-6000-blackwell": "nvidia-rtx-pro-6000-blackwell",
	}
	for input, want := range cases {
		if got := canonicalModel(input); got != want {
			t.Fatalf("canonicalModel(%q) = %q, want %q", input, got, want)
		}
	}
}

// withSmiAbsent fakes the nvidia-smi fallback as absent: a unit test may
// not depend on this machine's real nvidia-smi answering (it does whenever
// NVML is free, and the fallback then honestly reports available).
func withSmiAbsent(t *testing.T) {
	t.Helper()
	originalLookPath, originalSmiOutput := execLookPath, execSmiOutput
	execLookPath = func(name string) (string, error) {
		if name == "nvidia-smi" {
			return "", os.ErrNotExist
		}
		return originalLookPath(name)
	}
	t.Cleanup(func() { execLookPath, execSmiOutput = originalLookPath, originalSmiOutput })
}

// nvmlDetectionProvider is a provider whose driver gate passes through the
// fake binding, for the discovery and sampling tests: hardware present, one
// or more NVML devices, every downstream gate passing.
func nvmlDetectionProvider(binding *fakeBinding) *Provider {
	provider := detectionProvider(
		fakePresence(true, hardware.PciDeviceObservation{
			Address: "0000:01:00.0", VendorID: "10de", DeviceID: "2bb1",
		}),
		binding, availableDockerProbe, dcgmProbeWith(true, ""))
	return provider
}

func TestDiscoverThroughNVML(t *testing.T) {
	withSmiAbsent(t)
	binding := &fakeBinding{
		deviceTotal: 2,
		devices: map[int]fakeDevice{
			0: {name: "NVIDIA RTX PRO 6000 Blackwell", uuid: "GPU-abc", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1024, Reserved: uint64Pointer(16)}},
			1: {name: "NVIDIA H100", uuid: "GPU-def", busID: "00000000:02:00.0", memory: memoryInfo{Total: 2048}},
		},
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	observations, err := provider.Discover(context.Background(), detection)
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("observations = %d, want 2", len(observations))
	}
	first := observations[0]
	if *first.ComputeDeviceID != "GPU-abc" {
		t.Fatalf("id = %q, want GPU-abc", *first.ComputeDeviceID)
	}
	if *first.Model != "nvidia-rtx-pro-6000-blackwell" {
		t.Fatalf("model = %q, want the alias", *first.Model)
	}
	if *first.DisplayName != "NVIDIA RTX PRO 6000 Blackwell" {
		t.Fatalf("display = %q", *first.DisplayName)
	}
	if first.Pci == nil || *first.Pci.Address != "00000000:01:00.0" {
		t.Fatalf("pci = %+v, want the bus id", first.Pci)
	}
	if first.Memory == nil || *first.Memory.CapacityBytes != 1024 {
		t.Fatalf("memory = %+v", first.Memory)
	}
	// The driver's reserved part when NVML answered it, nothing when it did not.
	if first.Memory.DriverReservedBytes == nil || *first.Memory.DriverReservedBytes != 16 {
		t.Fatalf("driver reserved = %v, want 16", first.Memory.DriverReservedBytes)
	}
	if second := observations[1]; second.Memory.DriverReservedBytes != nil {
		t.Fatalf("driver reserved = %d, want none when NVML answered no v2 figure", *second.Memory.DriverReservedBytes)
	}
	if first.Provider != "nvidia" {
		t.Fatalf("provider = %q", first.Provider)
	}
}

// TestDiscoverReportsTheComputeCapability pins the capability as the driver
// states it, major.minor, on both the discovery and the sampling paths.
func TestDiscoverReportsTheComputeCapability(t *testing.T) {
	withSmiAbsent(t)
	binding := &fakeBinding{
		deviceTotal: 1,
		devices: map[int]fakeDevice{
			0: {name: "NVIDIA RTX PRO 6000 Blackwell", uuid: "GPU-abc", memory: memoryInfo{Total: 1024}, computeCapability: &[2]int{12, 0}},
		},
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	discovered, err := provider.Discover(context.Background(), detection)
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	sampled, _, err := provider.Sample(context.Background(), detection)
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	for path, observations := range map[string][]domain.ComputeDeviceObservation{"discover": discovered, "sample": sampled} {
		if got := observations[0].ComputeCapability; got == nil || *got != "12.0" {
			t.Fatalf("%s: compute capability = %v, want 12.0", path, got)
		}
	}
}

// TestDiscoverLeavesAnUnreadableComputeCapabilityAbsent pins that a driver
// that does not report the capability, or fails to read it, leaves the
// field absent and keeps the GPU in the inventory: never a placeholder.
func TestDiscoverLeavesAnUnreadableComputeCapabilityAbsent(t *testing.T) {
	withSmiAbsent(t)
	binding := &fakeBinding{
		deviceTotal: 2,
		devices: map[int]fakeDevice{
			0: {name: "NVIDIA H100", uuid: "GPU-abc", memory: memoryInfo{Total: 1024}},
			1: {name: "NVIDIA H100", uuid: "GPU-def", memory: memoryInfo{Total: 1024}, computeCapabilityError: errors.New("NVML could not read the CUDA compute capability: Unknown Error")},
		},
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	observations, err := provider.Discover(context.Background(), detection)
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("observations = %d, want both GPUs kept", len(observations))
	}
	for _, observation := range observations {
		if observation.ComputeCapability != nil {
			t.Fatalf("%s: compute capability = %q, want absent", *observation.ComputeDeviceID, *observation.ComputeCapability)
		}
	}
}

func TestSampleThroughNVML(t *testing.T) {
	withSmiAbsent(t)
	binding := &fakeBinding{
		deviceTotal: 1,
		devices: map[int]fakeDevice{
			0: {
				name: "NVIDIA H100", uuid: "GPU-xyz", busID: "00000000:03:00.0",
				memory:      memoryInfo{Total: 1024, Used: 512},
				utilization: nvmlUtilization{GPU: 73.5},
				temperature: 41.0,
				power:       17500,
			},
		},
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	_, telemetry, err := provider.Sample(context.Background(), detection)
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	if len(telemetry) != 1 {
		t.Fatalf("telemetry = %d, want 1", len(telemetry))
	}
	sample := telemetry[0]
	if sample.ComputeDeviceID != "GPU-xyz" {
		t.Fatalf("id = %q", sample.ComputeDeviceID)
	}
	if *sample.MemoryUsedBytes != 512 {
		t.Fatalf("used = %d, want 512", *sample.MemoryUsedBytes)
	}
	if *sample.UtilizationPercent != 73.5 {
		t.Fatalf("utilization = %f", *sample.UtilizationPercent)
	}
	if *sample.TemperatureCelsius != 41.0 {
		t.Fatalf("temperature = %f", *sample.TemperatureCelsius)
	}
	if *sample.PowerUsageWatts != 17.5 {
		t.Fatalf("power = %f, want 17.5 (mW→W)", *sample.PowerUsageWatts)
	}
	if sample.Healthy == nil || !*sample.Healthy {
		t.Fatalf("healthy = %v, want true", sample.Healthy)
	}
}

func TestSmiOptionalFloat(t *testing.T) {
	missing := []string{"", "n/a", "[not supported]", "not supported", "NOT SUPPORTING"}
	for _, value := range missing {
		if _, ok := smiOptionalFloat(value); ok {
			t.Fatalf("smiOptionalFloat(%q) = ok, want not-ok", value)
		}
	}
	if value, ok := smiOptionalFloat("42.5"); !ok || value != 42.5 {
		t.Fatalf("smiOptionalFloat(42.5) = %f, %v; want 42.5, true", value, ok)
	}
	if _, ok := smiOptionalFloat("garbage"); ok {
		t.Fatal("smiOptionalFloat(garbage) = ok, want not-ok")
	}
}

func TestSmiMemoryBytesConvertsMiB(t *testing.T) {
	bytes, err := smiMemoryBytes("1.5")
	if err != nil {
		t.Fatalf("smiMemoryBytes(1.5) error = %v", err)
	}
	if bytes != 1572864 { // 1.5 * 1024 * 1024
		t.Fatalf("bytes = %d, want 1572864", bytes)
	}
	if _, err := smiMemoryBytes("N/A"); err == nil {
		t.Fatal("smiMemoryBytes(N/A) succeeded, want an error")
	}
}

func TestValidateSafePathComponentIsReused(t *testing.T) {
	// The nvidia provider relies on the domain package's path safety; make
	// sure the import is exercised through a call.
	// (The domain package's own tests cover the details.)
	_ = domain.ComputeDeviceKindGPU
}

func TestProviderCloseWithoutInit(t *testing.T) {
	provider := NewProvider(&fakeBinding{}, nil)
	if err := provider.Close(context.Background()); err != nil {
		t.Fatalf("Close() error = %v, want nil (never initialized)", err)
	}
}

func TestProviderName(t *testing.T) {
	if NewProvider(nil, nil).ProviderName() != "nvidia" {
		t.Fatal("ProviderName() != nvidia")
	}
}

// Verify the smi query constant keeps its column order, with the driver
// version the detection chain reads on this backend appended last.
func TestSmiTelemetryQueryColumnOrder(t *testing.T) {
	// uuid,pci.bus_id,name,memory.total,memory.used,utilization.gpu,temperature.gpu,power.draw,driver_version
	columns := strings.Split(smiTelemetryQuery, ",")
	if len(columns) != smiTelemetryColumnCount {
		t.Fatalf("query columns = %d, want %d", len(columns), smiTelemetryColumnCount)
	}
	if columns[0] != "uuid" || columns[7] != "power.draw" || columns[8] != "driver_version" {
		t.Fatalf("first = %q, power = %q, last = %q", columns[0], columns[7], columns[8])
	}
}

var _ hardware.ProviderDetection // the provider returns this type

func TestSmiQueryParsesCSVOutput(t *testing.T) {
	originalOutput := execSmiOutput
	execSmiOutput = func(smiPath, query string) ([]byte, error) {
		return []byte("GPU-abc, 00000000:01:00.0.0, NVIDIA H100 80GB, 81920 MiB, 512 MiB, 73, 41, 175.5, 595.71.05\n" +
			"GPU-def, 00000000:02:00.0.0, NVIDIA H100 80GB, 81920 MiB, 256 MiB, 12, 38, 160.2, 595.71.05\n"), nil
	}
	t.Cleanup(func() { execSmiOutput = originalOutput })

	rows, _, err := runSmiQuery("/usr/bin/nvidia-smi", smiTelemetryQuery)
	if err != nil {
		t.Fatalf("runSmiQuery() error = %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0][0] != "GPU-abc" {
		t.Fatalf("first uuid = %q", rows[0][0])
	}
	if rows[0][3] != "81920 MiB" {
		t.Fatalf("memory.total = %q", rows[0][3])
	}
}

func TestSmiQuerySkipsRowsWithWrongColumnCount(t *testing.T) {
	originalOutput := execSmiOutput
	execSmiOutput = func(smiPath, query string) ([]byte, error) {
		// The first line has the telemetry query's 9 columns (accepted);
		// the second has 4 (skipped silently); the third is blank (skipped).
		return []byte("GPU-abc, 00000000:01:00.0.0, NVIDIA H100, 81920 MiB, 512 MiB, 73, 41, 175.5, 595.71.05\n" +
			"GPU-bad, 00000000:02:00.0.0, NVIDIA H100, 81920 MiB\n" +
			"\n"), nil
	}
	t.Cleanup(func() { execSmiOutput = originalOutput })

	rows, _, err := runSmiQuery("/usr/bin/nvidia-smi", smiTelemetryQuery)
	if err != nil {
		t.Fatalf("runSmiQuery() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1 (the 9-column row only)", len(rows))
	}
}

func TestSmiQueryReportsExecError(t *testing.T) {
	originalOutput := execSmiOutput
	execSmiOutput = func(smiPath, query string) ([]byte, error) {
		return nil, os.ErrPermission
	}
	t.Cleanup(func() { execSmiOutput = originalOutput })

	_, _, err := runSmiQuery("/usr/bin/nvidia-smi", smiTelemetryQuery)
	if err == nil {
		t.Fatal("the exec error was swallowed, want it propagated")
	}
}

func TestSampleCollectsTheHealthCounters(t *testing.T) {
	withSmiAbsent(t)
	binding := &fakeBinding{
		deviceTotal: 1,
		devices: map[int]fakeDevice{
			0: {
				name: "NVIDIA H100", uuid: "GPU-xyz", busID: "00000000:03:00.0",
				memory:                           memoryInfo{Total: 1024, Used: 512},
				eccCorrectedVolatileSupported:    true,
				eccCorrectedVolatile:             4,
				eccUncorrectedVolatileSupported:  true,
				eccUncorrectedVolatile:           0,
				eccCorrectedAggregateSupported:   true,
				eccCorrectedAggregate:            12,
				eccUncorrectedAggregateSupported: true,
				eccUncorrectedAggregate:          1,
				remappedRowsSupported:            true,
				remappedCorrectedRows:            2,
				remappedUncorrectableRows:        0,
				remappedPending:                  true,
				remappedFailure:                  false,
				totalEnergySupported:             true,
				totalEnergy:                      9001000,
				smClockSupported:                 true,
				smClock:                          1965,
				memoryClockSupported:             true,
				memoryClock:                      2619,
				throttleReasonsSupported:         true,
				throttleReasons:                  1 << 2, // software power cap
			},
		},
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	_, telemetry, err := provider.Sample(context.Background(), detection)
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	sample := telemetry[0]
	if sample.EccCorrectedVolatileCount == nil || *sample.EccCorrectedVolatileCount != 4 {
		t.Fatalf("corrected volatile = %v, want 4", sample.EccCorrectedVolatileCount)
	}
	if sample.EccUncorrectedAggregateCount == nil || *sample.EccUncorrectedAggregateCount != 1 {
		t.Fatalf("uncorrected aggregate = %v, want 1", sample.EccUncorrectedAggregateCount)
	}
	if sample.RowRemappingCorrectedRows == nil || *sample.RowRemappingCorrectedRows != 2 {
		t.Fatalf("remapped corrected rows = %v, want 2", sample.RowRemappingCorrectedRows)
	}
	if sample.RowRemappingPending == nil || !*sample.RowRemappingPending {
		t.Fatal("remapping pending must be carried")
	}
	if sample.TotalEnergyMillijoules == nil || *sample.TotalEnergyMillijoules != 9001000 {
		t.Fatalf("energy = %v", sample.TotalEnergyMillijoules)
	}
	if sample.SMClockMegaHertz == nil || *sample.SMClockMegaHertz != 1965 {
		t.Fatalf("sm clock = %v", sample.SMClockMegaHertz)
	}
	if sample.MemoryClockMegaHertz == nil || *sample.MemoryClockMegaHertz != 2619 {
		t.Fatalf("memory clock = %v", sample.MemoryClockMegaHertz)
	}
	if sample.ThrottleReasons == nil || *sample.ThrottleReasons != 1<<2 {
		t.Fatalf("throttle reasons = %v", sample.ThrottleReasons)
	}
	// The names are rendered once, at sampling time, from the same bits.
	if len(sample.ThrottleReasonNames) != 1 || sample.ThrottleReasonNames[0] != "software power cap" {
		t.Fatalf("throttle reason names = %v, want the power cap", sample.ThrottleReasonNames)
	}
}

func TestSampleLeavesUnsupportedCountersUnset(t *testing.T) {
	withSmiAbsent(t)
	// A card that exposes none of the counters (a workstation card without
	// ECC, before Ampere's row remapper): every health field stays unset —
	// a card that does not report a counter is a fact, not a zero.
	binding := &fakeBinding{
		deviceTotal: 1,
		devices:     map[int]fakeDevice{0: {name: "NVIDIA H100", uuid: "GPU-xyz", memory: memoryInfo{Total: 1}}},
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	_, telemetry, err := provider.Sample(context.Background(), detection)
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	sample := telemetry[0]
	for _, field := range []string{
		"EccCorrectedVolatileCount", "EccUncorrectedVolatileCount",
		"EccCorrectedAggregateCount", "EccUncorrectedAggregateCount",
		"RowRemappingCorrectedRows", "RowRemappingUncorrectableRows",
		"RowRemappingPending", "RowRemappingFailure",
		"TotalEnergyMillijoules", "SMClockMegaHertz", "MemoryClockMegaHertz",
		"ThrottleReasons",
	} {
		if healthFieldIsSet(sample, field) {
			t.Fatalf("field %s must stay unset for a card that does not expose it", field)
		}
	}
}

func TestThrottleReasonNamesRendersEveryKnownBit(t *testing.T) {
	if got := throttleReasonNames(0); got != nil {
		t.Fatalf("no throttling must render no names, got %v", got)
	}
	if got := throttleReasonNames(1 << 2); len(got) != 1 || got[0] != "software power cap" {
		t.Fatalf("power cap bit = %v", got)
	}
	// An unknown future bit is named by its number, visible rather than
	// dropped.
	if got := throttleReasonNames(1 << 40); len(got) != 1 || !strings.Contains(got[0], "unknown reason bit 40") {
		t.Fatalf("unknown bit = %v", got)
	}
}

// healthFieldIsSet says whether one health-counter field of the sample is
// set, by name — the unset-for-unsupported rule's test helper, kept
// reflection-free by spelling each field once.
func healthFieldIsSet(s domain.ComputeDeviceTelemetry, field string) bool {
	switch field {
	case "EccCorrectedVolatileCount":
		return s.EccCorrectedVolatileCount != nil
	case "EccUncorrectedVolatileCount":
		return s.EccUncorrectedVolatileCount != nil
	case "EccCorrectedAggregateCount":
		return s.EccCorrectedAggregateCount != nil
	case "EccUncorrectedAggregateCount":
		return s.EccUncorrectedAggregateCount != nil
	case "RowRemappingCorrectedRows":
		return s.RowRemappingCorrectedRows != nil
	case "RowRemappingUncorrectableRows":
		return s.RowRemappingUncorrectableRows != nil
	case "RowRemappingPending":
		return s.RowRemappingPending != nil
	case "RowRemappingFailure":
		return s.RowRemappingFailure != nil
	case "TotalEnergyMillijoules":
		return s.TotalEnergyMillijoules != nil
	case "SMClockMegaHertz":
		return s.SMClockMegaHertz != nil
	case "MemoryClockMegaHertz":
		return s.MemoryClockMegaHertz != nil
	case "ThrottleReasons":
		return s.ThrottleReasons != nil
	default:
		return true
	}
}
