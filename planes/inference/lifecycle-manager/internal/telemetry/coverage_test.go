package telemetry

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
)

func TestRenderScrapeConfiguration(t *testing.T) {
	reconciler, err := NewVmagentReconciler(t.TempDir(), "/Library/Application Support/onprem.ai/state/inference-node/diagnostics.sock",
		NewMetricsRelay(nodeidentity.In(t.TempDir()), nil), func() string { return "" }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	config := reconciler.renderScrapeConfiguration()
	expected := "global:\n  scrape_interval: 2s\nscrape_configs:\n  - job_name: onprem_ai_inference_node\n    static_configs:\n" +
		"      - targets: ['inference-node']\n        labels:\n" +
		"          __unix_socket__: \"/Library/Application Support/onprem.ai/state/inference-node/diagnostics.sock\"\n"
	if string(config) != expected {
		t.Fatalf("config = %q, want %q", config, expected)
	}
}

func TestCollectHostTelemetry(t *testing.T) {
	host, err := collectHostTelemetry()
	if err != nil {
		t.Fatalf("collectHostTelemetry() error = %v", err)
	}
	if host.MemoryTotalBytes <= 0 {
		t.Fatalf("memory_total = %d, want positive", host.MemoryTotalBytes)
	}
	if host.CpuUtilizationPercent < 0 || host.CpuUtilizationPercent > 100 {
		t.Fatalf("cpu = %f, want [0, 100]", host.CpuUtilizationPercent)
	}
}

// Every local filesystem's usage rides the host sample; one the node could
// not measure carries its reason with a stable code, never zeroes as if it
// were empty, and a mount table the node cannot read fails the sample.
func TestHostTelemetryCarriesEachFilesystemsUsageAndTheReasonForOneNotMeasured(t *testing.T) {
	original := filesystemUsages
	filesystemUsages = func() ([]hardware.FilesystemUsage, error) {
		return []hardware.FilesystemUsage{
			{Device: "/dev/mapper/vg-data", TotalBytes: 8000, UsedBytes: 5400, AvailableBytes: 2600, UsedPercent: 67.5},
			{Device: "/dev/mapper/vg-pod", Error: "could not measure the filesystem on /dev/mapper/vg-pod: /mnt/x: permission denied"},
		}, nil
	}
	t.Cleanup(func() { filesystemUsages = original })
	host, err := collectHostTelemetry()
	if err != nil {
		t.Fatalf("collectHostTelemetry() error = %v", err)
	}
	if len(host.GetFilesystemUsage()) != 2 {
		t.Fatalf("filesystem usage = %v", host.GetFilesystemUsage())
	}
	data, pod := host.GetFilesystemUsage()[0], host.GetFilesystemUsage()[1]
	if data.GetUsedBytes() != 5400 || data.GetTotalBytes() != 8000 || data.GetUsedPercent() != 67.5 || data.GetError() != nil {
		t.Fatalf("data = %v", data)
	}
	if pod.GetError().GetCode() != filesystemUsageUnreadableCode || pod.GetError().GetMessage() == "" || pod.GetTotalBytes() != 0 {
		t.Fatalf("pod = %v, want the reason with its code", pod)
	}

	filesystemUsages = func() ([]hardware.FilesystemUsage, error) {
		return nil, errors.New("could not read this machine's mounted filesystems: /proc/self/mounts: gone")
	}
	if _, err := collectHostTelemetry(); err == nil || !strings.Contains(err.Error(), "/proc/self/mounts: gone") {
		t.Fatalf("err = %v, want the mount table's reason", err)
	}
}

func TestCollectorOmitsDevicesWithoutSamples(t *testing.T) {
	// Build a fake registry with two devices, one with a sample and one without.
	provider := &fakeRegistryProvider{
		name:      "nvidia",
		detection: hardware.ProviderDetection{ProviderName: "nvidia", Overall: hardware.DetectionStatusFullyCapable, AccessBackend: "nvml"},
		discover: []domain.ComputeDeviceObservation{{
			ComputeDeviceID:  stringPtr("GPU-a"),
			Provider:         "nvidia",
			ProviderDeviceID: stringPtr("GPU-a"),
		}, {
			ComputeDeviceID:  stringPtr("GPU-b"),
			Provider:         "nvidia",
			ProviderDeviceID: stringPtr("GPU-b"),
		}},
		sample: []domain.ComputeDeviceTelemetry{{
			ComputeDeviceID:    "GPU-a",
			UtilizationPercent: float64Ptr(50),
		}},
	}
	registry := hardware.NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		},
		nil, provider,
	)
	collector := NewCollector(registry)
	_, gpus, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	// GPU-a has a sample; GPU-b does not: only GPU-a appears.
	if len(gpus) != 1 {
		t.Fatalf("gpus = %d, want 1 (the sampled device only)", len(gpus))
	}
	if gpus[0].GetGpuUuid() != "GPU-a" {
		t.Fatalf("uuid = %q, want GPU-a", gpus[0].GetGpuUuid())
	}
}

func TestCollectorMapsHealthCorrectly(t *testing.T) {
	healthy := true
	unhealthy := false
	provider := &fakeRegistryProvider{
		name:      "nvidia",
		detection: hardware.ProviderDetection{ProviderName: "nvidia", Overall: hardware.DetectionStatusFullyCapable, AccessBackend: "nvml"},
		discover: []domain.ComputeDeviceObservation{{
			ComputeDeviceID:  stringPtr("GPU-a"),
			Provider:         "nvidia",
			ProviderDeviceID: stringPtr("GPU-a"),
		}, {
			ComputeDeviceID:  stringPtr("GPU-b"),
			Provider:         "nvidia",
			ProviderDeviceID: stringPtr("GPU-b"),
		}},
		sample: []domain.ComputeDeviceTelemetry{
			{ComputeDeviceID: "GPU-a", Healthy: &healthy},
			{ComputeDeviceID: "GPU-b", Healthy: &unhealthy},
		},
	}
	registry := hardware.NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		},
		nil, provider,
	)
	collector := NewCollector(registry)
	_, gpus, _ := collector.Collect(context.Background())
	if len(gpus) != 2 {
		t.Fatalf("gpus = %d, want 2", len(gpus))
	}
	if gpus[0].GetHealth() != platformv1.GpuHealth_GPU_HEALTH_HEALTHY {
		t.Fatalf("GPU-a health = %v, want HEALTHY", gpus[0].GetHealth())
	}
	if gpus[1].GetHealth() != platformv1.GpuHealth_GPU_HEALTH_UNHEALTHY {
		t.Fatalf("GPU-b health = %v, want UNHEALTHY", gpus[1].GetHealth())
	}
}

func TestMetricsRenderWithNoTelemetry(t *testing.T) {
	metrics := NewMetrics("node-id")
	rendered := string(metrics.Render())
	// The host gauges exist at 0 when no sample has arrived.
	if !strings.Contains(rendered, "onprem_ai_inference_node_cpu_utilization_percent") {
		t.Fatal("cpu gauge missing from an empty render")
	}
	if !strings.Contains(rendered, " 0\n") {
		t.Fatal("the empty render should carry zero values")
	}
	// No GPU gauges with samples.
	if strings.Contains(rendered, `gpu_uuid="`) {
		t.Fatal("GPU gauges should not carry samples when no telemetry arrived")
	}
}

// TestMetricsRenderCarriesTheDCGMHealthFamilies covers the DCGM families
// the exporter's values become — reachability and the XID error code
// gauges, the PCIe replay and four NVLink error counters as counters, the
// memory temperature gauge, all on the three-label GPU set — the way the
// exposition's other families are covered: present with their help and
// types when the DCGM seam is wired, and not present at all when the seam
// is not, which is the absent-not-zero contract (the NVLink families
// exist only on cards with NVLink, absent elsewhere by design).
func TestMetricsRenderCarriesTheDCGMHealthFamilies(t *testing.T) {
	rendered := string(newDCGMHealthMetrics(&fakeDCGMHealthSeam{
		snapshot: dcgm.HealthSnapshot{ScrapeSucceeded: true, Samples: dcgmHealthTestValues()},
	}).Render())
	for _, line := range []string{
		"# TYPE onprem_ai_gpu_dcgm_reachable gauge",
		"# TYPE onprem_ai_gpu_xid_error_code gauge",
		"# TYPE onprem_ai_gpu_pcie_replay_total counter",
		"# TYPE onprem_ai_gpu_nvlink_crc_flit_errors_total counter",
		"# TYPE onprem_ai_gpu_nvlink_crc_data_errors_total counter",
		"# TYPE onprem_ai_gpu_nvlink_replay_errors_total counter",
		"# TYPE onprem_ai_gpu_nvlink_recovery_errors_total counter",
		"# TYPE onprem_ai_gpu_memory_temperature_celsius gauge",
		`onprem_ai_gpu_dcgm_reachable{gpu_uuid="GPU-first",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000"} 1`,
		`onprem_ai_gpu_xid_error_code{gpu_uuid="GPU-first",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000"} 79`,
		`onprem_ai_gpu_pcie_replay_total{gpu_uuid="GPU-second",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA H100"} 11`,
		`onprem_ai_gpu_nvlink_crc_flit_errors_total{gpu_uuid="GPU-second",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA H100"} 2`,
		`onprem_ai_gpu_nvlink_crc_data_errors_total{gpu_uuid="GPU-second",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA H100"} 0`,
		`onprem_ai_gpu_nvlink_replay_errors_total{gpu_uuid="GPU-second",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA H100"} 7`,
		`onprem_ai_gpu_nvlink_recovery_errors_total{gpu_uuid="GPU-second",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA H100"} 1`,
		`onprem_ai_gpu_memory_temperature_celsius{gpu_uuid="GPU-first",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000"} 78`,
	} {
		if !strings.Contains(rendered, line) {
			t.Fatalf("the exposition is missing %q:\n%s", line, rendered)
		}
	}
	// Without the seam — the detection never started the exporter on this
	// node — none of the DCGM families appear at all.
	unwired := string(newDCGMHealthMetrics(nil).Render())
	for _, family := range []string{
		"onprem_ai_gpu_dcgm_reachable", "onprem_ai_gpu_xid_error_code", "onprem_ai_gpu_pcie_replay_total",
		"onprem_ai_gpu_nvlink_crc_flit_errors_total", "onprem_ai_gpu_nvlink_crc_data_errors_total",
		"onprem_ai_gpu_nvlink_replay_errors_total", "onprem_ai_gpu_nvlink_recovery_errors_total",
		"onprem_ai_gpu_memory_temperature_celsius",
	} {
		if strings.Contains(unwired, family) {
			t.Fatalf("an unwired DCGM source must not emit the %s family:\n%s", family, unwired)
		}
	}
}

// fakeRegistryProvider is a controllable hardware.Provider.
type fakeRegistryProvider struct {
	name      string
	detection hardware.ProviderDetection
	discover  []domain.ComputeDeviceObservation
	sample    []domain.ComputeDeviceTelemetry
	// probes counts Probe calls; the registry probes in its own goroutines,
	// so the count is atomic.
	probes atomic.Int64
}

func (p *fakeRegistryProvider) ProviderName() string { return p.name }
func (p *fakeRegistryProvider) Probe(context.Context) hardware.ProviderDetection {
	p.probes.Add(1)
	return p.detection
}
func (p *fakeRegistryProvider) Discover(context.Context, hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	return p.discover, nil
}
func (p *fakeRegistryProvider) Sample(context.Context, hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return p.discover, p.sample, nil
}
func (p *fakeRegistryProvider) Close(context.Context) error { return nil }

func stringPtr(s string) *string    { return &s }
func float64Ptr(f float64) *float64 { return &f }

func TestCollectorCarriesTheHealthCountersAndThrottleNames(t *testing.T) {
	throttleBits := uint64(1 << 2)
	corrected := uint64(4)
	uncorrected := uint64(1)
	energy := uint64(9001000)
	smClock := uint32(1965)
	memClock := uint32(2619)
	pending := true
	failure := false
	powerLimit := 500.0
	pcieWidth := uint32(16)
	performanceState := uint32(0)
	provider := &fakeRegistryProvider{
		name: "nvidia",
		detection: hardware.ProviderDetection{
			ProviderName: "nvidia", Overall: hardware.DetectionStatusFullyCapable, AccessBackend: "nvml",
		},
		discover: []domain.ComputeDeviceObservation{{
			ComputeDeviceID: stringPtr("GPU-a"), Provider: "nvidia",
			ProviderDeviceID: stringPtr("GPU-a"),
		}},
		sample: []domain.ComputeDeviceTelemetry{{
			ComputeDeviceID:             "GPU-a",
			EccCorrectedVolatileCount:   &corrected,
			EccUncorrectedVolatileCount: &uncorrected,
			RowRemappingPending:         &pending,
			RowRemappingFailure:         &failure,
			TotalEnergyMillijoules:      &energy,
			SMClockMegaHertz:            &smClock,
			MemoryClockMegaHertz:        &memClock,
			ThrottleReasons:             &throttleBits,
			ThrottleReasonNames:         []string{"software power cap"},
			PowerLimitEnforcedWatts:     &powerLimit,
			PcieLinkWidthCurrent:        &pcieWidth,
			PerformanceState:            &performanceState,
		}},
	}
	registry := hardware.NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		}, nil, provider)
	if _, err := registry.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	collector := NewCollector(registry)
	_, gpus, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if len(gpus) != 1 {
		t.Fatalf("gpus = %d", len(gpus))
	}
	gpu := gpus[0]
	if gpu.EccCorrectedVolatileCount != 4 || gpu.EccUncorrectedVolatileCount != 1 {
		t.Fatalf("ecc counters = %d/%d", gpu.EccCorrectedVolatileCount, gpu.EccUncorrectedVolatileCount)
	}
	if !gpu.RowRemappingPending || gpu.RowRemappingFailure {
		t.Fatalf("row remapping flags = %v/%v", gpu.RowRemappingPending, gpu.RowRemappingFailure)
	}
	if gpu.TotalEnergyMillijoules != 9001000 {
		t.Fatalf("energy = %d", gpu.TotalEnergyMillijoules)
	}
	if gpu.SmClockMegahertz != 1965 || gpu.MemoryClockMegahertz != 2619 {
		t.Fatalf("clocks = %d/%d", gpu.SmClockMegahertz, gpu.MemoryClockMegahertz)
	}
	if gpu.ThrottleReasonsBitmask != 1<<2 {
		t.Fatalf("throttle bitmask = %d", gpu.ThrottleReasonsBitmask)
	}
	if len(gpu.ThrottleReasonNames) != 1 || gpu.ThrottleReasonNames[0] != "software power cap" {
		t.Fatalf("throttle names = %v", gpu.ThrottleReasonNames)
	}
	if gpu.GetPowerLimitEnforcedWatts() != 500 || gpu.GetPcieLinkWidthCurrent() != 16 {
		t.Fatalf("power limit = %v, PCIe width = %v", gpu.PowerLimitEnforcedWatts, gpu.PcieLinkWidthCurrent)
	}
	// P0 is a real state: optional on the wire, so zero is carried, not dropped.
	if gpu.PerformanceState == nil || *gpu.PerformanceState != 0 {
		t.Fatalf("performance state = %v, want P0 carried", gpu.PerformanceState)
	}
	if gpu.FanSpeedPercent != nil || gpu.PcieLinkGenerationCurrent != nil {
		t.Fatal("unsampled values must stay absent on the wire, not zero")
	}
}

func TestCollectorLeavesUnsampledCountersAtZero(t *testing.T) {
	provider := &fakeRegistryProvider{
		name: "nvidia",
		detection: hardware.ProviderDetection{
			ProviderName: "nvidia", Overall: hardware.DetectionStatusFullyCapable, AccessBackend: "nvml",
		},
		discover: []domain.ComputeDeviceObservation{{
			ComputeDeviceID: stringPtr("GPU-a"), Provider: "nvidia",
			ProviderDeviceID: stringPtr("GPU-a"),
		}},
		sample: []domain.ComputeDeviceTelemetry{{ComputeDeviceID: "GPU-a"}},
	}
	registry := hardware.NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		}, nil, provider)
	if _, err := registry.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	collector := NewCollector(registry)
	_, gpus, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	gpu := gpus[0]
	if gpu.EccCorrectedVolatileCount != 0 || gpu.TotalEnergyMillijoules != 0 ||
		gpu.ThrottleReasonsBitmask != 0 || len(gpu.ThrottleReasonNames) != 0 {
		t.Fatalf("unsampled counters must stay at the message's documented zero: %+v", gpu)
	}
}

// TestACollectorOverAnInitializedRegistryNeverProbesAgain pins the single
// owner of "the hardware has been probed": the composition root
// initializes the registry directly and hands it to the collector, and
// neither the collector's Initialize nor its Collect may probe the
// providers a second time — the registry's own record answers both.
func TestACollectorOverAnInitializedRegistryNeverProbesAgain(t *testing.T) {
	provider := &fakeRegistryProvider{
		name:      "nvidia",
		detection: hardware.ProviderDetection{ProviderName: "nvidia", Overall: hardware.DetectionStatusFullyCapable, AccessBackend: "nvml"},
		discover: []domain.ComputeDeviceObservation{{
			ComputeDeviceID:  stringPtr("GPU-a"),
			Provider:         "nvidia",
			ProviderDeviceID: stringPtr("GPU-a"),
		}},
	}
	registry := hardware.NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		}, nil, provider)
	if _, err := registry.Initialize(context.Background()); err != nil {
		t.Fatalf("registry.Initialize() error = %v", err)
	}
	collector := NewCollector(registry)

	devices, err := collector.Initialize(context.Background())
	if err != nil {
		t.Fatalf("collector.Initialize() error = %v", err)
	}
	if len(devices) != 1 || devices[0].ComputeDeviceID != "GPU-a" {
		t.Fatalf("collector.Initialize() devices = %+v, want the registry's resolved GPU-a", devices)
	}
	if _, _, err := collector.Collect(context.Background()); err != nil {
		t.Fatalf("collector.Collect() error = %v", err)
	}
	if probes := provider.probes.Load(); probes != 1 {
		t.Fatalf("the provider was probed %d times, want 1: an initialized registry is never probed again", probes)
	}
}

// TestCollectorCarriesTheDCGMMemoryTemperature pins that the live telemetry
// carries the same memory temperature reading the metrics series does, matched
// by GPU uuid, and leaves it absent for a GPU the health monitor does not state
// it for (a GDDR GPU).
func TestCollectorCarriesTheDCGMMemoryTemperature(t *testing.T) {
	provider := &fakeRegistryProvider{
		name: "nvidia",
		detection: hardware.ProviderDetection{
			ProviderName: "nvidia", Overall: hardware.DetectionStatusFullyCapable, AccessBackend: "nvml",
		},
		discover: []domain.ComputeDeviceObservation{
			{ComputeDeviceID: stringPtr("GPU-hbm"), Provider: "nvidia", ProviderDeviceID: stringPtr("GPU-hbm")},
			{ComputeDeviceID: stringPtr("GPU-gddr"), Provider: "nvidia", ProviderDeviceID: stringPtr("GPU-gddr")},
		},
		sample: []domain.ComputeDeviceTelemetry{{ComputeDeviceID: "GPU-hbm"}, {ComputeDeviceID: "GPU-gddr"}},
	}
	registry := hardware.NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		}, nil, provider)
	if _, err := registry.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	collector := NewCollector(registry)
	memoryTemperature := 71.0
	collector.SetDCGMHealthSnapshot(func() dcgm.HealthSnapshot {
		return dcgm.HealthSnapshot{ScrapeSucceeded: true, Samples: []dcgm.GPUHealthSample{
			{GPUUUID: "GPU-hbm", MemoryTempCelsius: &memoryTemperature},
			{GPUUUID: "GPU-gddr"},
		}}
	})
	_, gpus, err := collector.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	byUUID := map[string]*platformv1.GpuTelemetry{}
	for _, gpu := range gpus {
		byUUID[gpu.GpuUuid] = gpu
	}
	if got := byUUID["GPU-hbm"].MemoryTemperatureCelsius; got == nil || *got != 71 {
		t.Fatalf("HBM GPU memory temperature = %v, want 71", got)
	}
	if got := byUUID["GPU-gddr"].MemoryTemperatureCelsius; got != nil {
		t.Fatalf("GDDR GPU memory temperature = %v, want absent", *got)
	}
}
