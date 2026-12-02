package nvidia

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// rtxProDetails is an RTX PRO 6000 Blackwell capped at 500 of its 600 W, idle
// on a PCIe Gen5 x16 link that dropped to Gen1, with its fan at 30 percent.
func rtxProDetails() *fakeDetails {
	fan := uint32(30)
	return &fakeDetails{
		enforcedPowerLimitMilliwatts: 500000,
		pcieGenerationCurrent:        1,
		pcieGenerationMax:            5,
		pcieWidthCurrent:             16,
		pcieWidthMax:                 16,
		fanSpeedPercent:              &fan,
		performanceState:             8,
		powerLimitDefaultMilliwatts:  600000,
		powerLimitMinMilliwatts:      150000,
		powerLimitMaxMilliwatts:      600000,
		slowdownCelsius:              90,
		shutdownCelsius:              95,
		vbiosVersion:                 "98.02.2E.00.0B",
		smClockMaxMegaHertz:          3090,
		memoryClockMaxMegaHertz:      14001,
	}
}

func TestSampleReadsThePowerLimitPcieLinkFanAndPerformanceState(t *testing.T) {
	withSmiAbsent(t)
	binding := &fakeBinding{
		deviceTotal: 1,
		devices: map[int]fakeDevice{
			0: {name: "NVIDIA RTX PRO 6000 Blackwell", uuid: "GPU-abc", memory: memoryInfo{Total: 1024}, details: rtxProDetails()},
		},
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	_, telemetry, err := provider.Sample(context.Background(), detection)
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	sample := telemetry[0]
	if sample.PowerLimitEnforcedWatts == nil || *sample.PowerLimitEnforcedWatts != 500 {
		t.Fatalf("power limit = %v, want 500 W (the enforced cap, mW to W)", sample.PowerLimitEnforcedWatts)
	}
	for name, got := range map[string]*uint32{
		"PCIe generation current": sample.PcieLinkGenerationCurrent,
		"PCIe generation max":     sample.PcieLinkGenerationMax,
		"PCIe width current":      sample.PcieLinkWidthCurrent,
		"PCIe width max":          sample.PcieLinkWidthMax,
		"fan speed":               sample.FanSpeedPercent,
		"performance state":       sample.PerformanceState,
	} {
		if got == nil {
			t.Fatalf("%s is absent, want the GPU's value", name)
		}
	}
	if *sample.PcieLinkGenerationCurrent != 1 || *sample.PcieLinkGenerationMax != 5 || *sample.PcieLinkWidthCurrent != 16 || *sample.PcieLinkWidthMax != 16 {
		t.Fatalf("PCIe link = Gen%d/%d x%d/%d, want Gen1/5 x16/16",
			*sample.PcieLinkGenerationCurrent, *sample.PcieLinkGenerationMax, *sample.PcieLinkWidthCurrent, *sample.PcieLinkWidthMax)
	}
	if *sample.FanSpeedPercent != 30 || *sample.PerformanceState != 8 {
		t.Fatalf("fan = %d, P-state = %d, want 30 and 8", *sample.FanSpeedPercent, *sample.PerformanceState)
	}
}

func TestDiscoverAndSampleReadTheFixedLimits(t *testing.T) {
	withSmiAbsent(t)
	binding := &fakeBinding{
		deviceTotal: 1,
		devices: map[int]fakeDevice{
			0: {name: "NVIDIA RTX PRO 6000 Blackwell", uuid: "GPU-abc", memory: memoryInfo{Total: 1024}, details: rtxProDetails()},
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
		limits := observations[0].Limits
		if limits.PowerLimitDefaultWatts == nil || *limits.PowerLimitDefaultWatts != 600 ||
			limits.PowerLimitSettableMinWatts == nil || *limits.PowerLimitSettableMinWatts != 150 ||
			limits.PowerLimitSettableMaxWatts == nil || *limits.PowerLimitSettableMaxWatts != 600 {
			t.Fatalf("%s: power limits = %v/%v/%v, want 600/150/600 W", path, limits.PowerLimitDefaultWatts, limits.PowerLimitSettableMinWatts, limits.PowerLimitSettableMaxWatts)
		}
		if limits.TemperatureSlowdownCelsius == nil || *limits.TemperatureSlowdownCelsius != 90 ||
			limits.TemperatureShutdownCelsius == nil || *limits.TemperatureShutdownCelsius != 95 {
			t.Fatalf("%s: thresholds = %v/%v, want 90/95", path, limits.TemperatureSlowdownCelsius, limits.TemperatureShutdownCelsius)
		}
		if limits.VbiosVersion == nil || *limits.VbiosVersion != "98.02.2E.00.0B" {
			t.Fatalf("%s: VBIOS = %v", path, limits.VbiosVersion)
		}
		if limits.SMClockMaxMegaHertz == nil || *limits.SMClockMaxMegaHertz != 3090 ||
			limits.MemoryClockMaxMegaHertz == nil || *limits.MemoryClockMaxMegaHertz != 14001 {
			t.Fatalf("%s: max clocks = %v/%v", path, limits.SMClockMaxMegaHertz, limits.MemoryClockMaxMegaHertz)
		}
	}
}

// TestUnreportedOrFailedDetailsStayAbsent pins that a GPU that does not report
// a value (a passively cooled GPU has no fan), or whose read fails, keeps it
// absent, never zero, and stays in the inventory and the telemetry.
func TestUnreportedOrFailedDetailsStayAbsent(t *testing.T) {
	withSmiAbsent(t)
	passive := rtxProDetails()
	passive.fanSpeedPercent = nil
	binding := &fakeBinding{
		deviceTotal: 3,
		devices: map[int]fakeDevice{
			0: {name: "NVIDIA H100", uuid: "GPU-none", memory: memoryInfo{Total: 1024}},
			1: {name: "NVIDIA H100", uuid: "GPU-failed", memory: memoryInfo{Total: 1024}, details: &fakeDetails{readError: errors.New("NVML could not read: Unknown Error")}},
			2: {name: "NVIDIA RTX PRO 6000 Blackwell Server Edition", uuid: "GPU-passive", memory: memoryInfo{Total: 1024}, details: passive},
		},
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	observations, telemetry, err := provider.Sample(context.Background(), detection)
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	if len(observations) != 3 || len(telemetry) != 3 {
		t.Fatalf("observations = %d, telemetry = %d, want every GPU kept", len(observations), len(telemetry))
	}
	for index := range 2 {
		if observations[index].Limits != (domain.ComputeDeviceLimits{}) {
			t.Fatalf("%s: limits = %+v, want all absent", telemetry[index].ComputeDeviceID, observations[index].Limits)
		}
		sample := telemetry[index]
		if sample.PowerLimitEnforcedWatts != nil || sample.PcieLinkGenerationCurrent != nil || sample.FanSpeedPercent != nil || sample.PerformanceState != nil {
			t.Fatalf("%s: a detail is set, want all absent", sample.ComputeDeviceID)
		}
	}
	if telemetry[2].FanSpeedPercent != nil {
		t.Fatalf("passively cooled GPU: fan speed = %d, want absent", *telemetry[2].FanSpeedPercent)
	}
	if telemetry[2].PowerLimitEnforcedWatts == nil {
		t.Fatal("passively cooled GPU: the power limit must still be read")
	}
}

func TestSmiDetailsQueryColumnCount(t *testing.T) {
	columns := strings.Split(smiDetailsQuery, ",")
	if len(columns) != smiDetailsColumnCount || columns[0] != "uuid" {
		t.Fatalf("details query columns = %d starting %q, want %d starting uuid", len(columns), columns[0], smiDetailsColumnCount)
	}
	// The temperature thresholds have no --query-gpu field; the query must not
	// guess one, because an unknown field fails the whole query.
	if strings.Contains(smiDetailsQuery, "temperature") {
		t.Fatalf("details query %q names a temperature field", smiDetailsQuery)
	}
}

// withSmiAnswers makes nvidia-smi answer the telemetry and the details query
// with the given output, or fail the details query when details is nil.
func withSmiAnswers(t *testing.T, telemetry string, details *string) {
	t.Helper()
	original := execSmiOutput
	execSmiOutput = func(_, query string) ([]byte, error) {
		if query == smiDetailsQuery {
			if details == nil {
				return nil, os.ErrPermission
			}
			return []byte(*details), nil
		}
		return []byte(telemetry), nil
	}
	t.Cleanup(func() { execSmiOutput = original })
}

const smiTelemetryRow = "GPU-abc, 00000000:01:00.0, NVIDIA RTX PRO 6000 Blackwell Server Edition, 97887, 512, 0, 41, 75.5, 595.71.05\n"

func TestSampleWithSmiReadsTheDetailsQuery(t *testing.T) {
	details := "GPU-abc, 500.00, 1, 5, 16, 16, [N/A], P8, 600.00, 150.00, 600.00, 98.02.2E.00.0B, 3090, 14001\n"
	withSmiAnswers(t, smiTelemetryRow, &details)
	observations, telemetry, err := sampleWithSmi()
	if err != nil {
		t.Fatalf("sampleWithSmi() error = %v", err)
	}
	sample := telemetry[0]
	if sample.PowerUsageWatts == nil || *sample.PowerUsageWatts != 75.5 {
		t.Fatalf("power draw = %v, want the telemetry query's 75.5", sample.PowerUsageWatts)
	}
	if sample.PowerLimitEnforcedWatts == nil || *sample.PowerLimitEnforcedWatts != 500 {
		t.Fatalf("power limit = %v, want 500", sample.PowerLimitEnforcedWatts)
	}
	if sample.FanSpeedPercent != nil {
		t.Fatalf("fan speed = %d, want absent for [N/A]", *sample.FanSpeedPercent)
	}
	if sample.PerformanceState == nil || *sample.PerformanceState != 8 {
		t.Fatalf("performance state = %v, want 8 from P8", sample.PerformanceState)
	}
	if sample.PcieLinkWidthCurrent == nil || *sample.PcieLinkWidthCurrent != 16 {
		t.Fatalf("PCIe width = %v, want 16", sample.PcieLinkWidthCurrent)
	}
	limits := observations[0].Limits
	if limits.PowerLimitSettableMaxWatts == nil || *limits.PowerLimitSettableMaxWatts != 600 || limits.VbiosVersion == nil || *limits.VbiosVersion != "98.02.2E.00.0B" {
		t.Fatalf("limits = %+v", limits)
	}
	if limits.TemperatureSlowdownCelsius != nil {
		t.Fatal("nvidia-smi has no threshold field; the threshold must stay absent")
	}
}

// TestSmiKeepsTheTelemetryWhenTheDetailsQueryFails pins why the details are a
// second query: an older driver that refuses one of its fields loses only
// these values, never the GPUs and their telemetry.
func TestSmiKeepsTheTelemetryWhenTheDetailsQueryFails(t *testing.T) {
	withSmiAnswers(t, smiTelemetryRow, nil)
	observations, telemetry, err := sampleWithSmi()
	if err != nil {
		t.Fatalf("sampleWithSmi() error = %v", err)
	}
	if len(observations) != 1 || len(telemetry) != 1 {
		t.Fatalf("observations = %d, telemetry = %d, want the GPU kept", len(observations), len(telemetry))
	}
	if telemetry[0].PowerUsageWatts == nil || telemetry[0].PowerLimitEnforcedWatts != nil {
		t.Fatalf("power draw = %v, limit = %v; want the draw kept and the limit absent", telemetry[0].PowerUsageWatts, telemetry[0].PowerLimitEnforcedWatts)
	}
	discovered, err := discoverWithSmi()
	if err != nil || len(discovered) != 1 {
		t.Fatalf("discoverWithSmi() = %d GPUs, error %v; want the GPU kept", len(discovered), err)
	}
}

func TestSmiPerformanceState(t *testing.T) {
	for column, want := range map[string]*uint32{
		"P0": uint32Pointer(0), "P8": uint32Pointer(8), "P15": uint32Pointer(15),
		"[N/A]": nil, "": nil, "P16": nil, "8": nil,
	} {
		got := smiPerformanceState(column)
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("smiPerformanceState(%q) = %v, want %v", column, got, want)
		}
	}
}
