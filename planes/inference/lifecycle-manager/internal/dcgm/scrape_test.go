// The DCGM scrape tests: the exposition parser, the health-event rules and
// their coalescing, the availability gate's probes, and the conditional
// rule — no Docker, no host, everything through fakes.

package dcgm

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

const liveExposition = `# HELP DCGM_FI_DEV_GPU_TEMP GPU Temperature.
# TYPE DCGM_FI_DEV_GPU_TEMP gauge
DCGM_FI_DEV_GPU_TEMP{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA RTX PRO 6000",Hostname="node"} 41
DCGM_FI_DEV_ROW_REMAP_FAILURE{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA RTX PRO 6000",Hostname="node"} 0
DCGM_FI_DEV_UNCORRECTABLE_REMAPPED_ROWS{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA RTX PRO 6000",Hostname="node"} 0
DCGM_FI_DEV_PCIE_REPLAY_COUNTER{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA RTX PRO 6000",Hostname="node"} 3
`

// nvlinkExposition is the exposition of an NVLink card (an H100-class
// machine): the four NVLink error counters the manager's counters file
// turns on, and the memory temperature the default counter set already
// carries, beside a PCIe replay counter that is not growing.
const nvlinkExposition = `# HELP DCGM_FI_DEV_MEMORY_TEMP GPU Memory Temperature.
# TYPE DCGM_FI_DEV_MEMORY_TEMP gauge
DCGM_FI_DEV_MEMORY_TEMP{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA H100",Hostname="node"} 66
DCGM_FI_DEV_PCIE_REPLAY_COUNTER{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA H100",Hostname="node"} 3
DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA H100",Hostname="node"} 2
DCGM_FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA H100",Hostname="node"} 0
DCGM_FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA H100",Hostname="node"} 7
DCGM_FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL{gpu="0",UUID="GPU-5c0",device="nvidia0",modelName="NVIDIA H100",Hostname="node"} 1
`

func TestParseExpositionKeepsTheEvaluatedFamilies(t *testing.T) {
	samples, _ := parseExposition(liveExposition)
	if len(samples) != 1 {
		t.Fatalf("samples = %d, want the one GPU", len(samples))
	}
	sample := samples[0]
	if sample.GPUUUID != "GPU-5c0" || sample.GPU != "0" || sample.ModelName != "NVIDIA RTX PRO 6000" {
		t.Fatalf("sample identity = %+v", sample)
	}
	// Only the evaluated families are kept; the temperature family the
	// exporter also emitted is not part of the health rules.
	if len(sample.Values) != 3 {
		t.Fatalf("values = %+v, want the three evaluated families", sample.Values)
	}
	if sample.Values[familyPCIeReplayCounter] != 3 {
		t.Fatalf("pcie replay = %v, want 3", sample.Values[familyPCIeReplayCounter])
	}
}

func TestParseExpositionSkipsSamplesWithoutADeviceIdentity(t *testing.T) {
	body := `DCGM_FI_DEV_XID_ERRORS{gpu="0"} 79
`
	if samples, _ := parseExposition(body); len(samples) != 0 {
		t.Fatalf("a family without a UUID must not pin a hardware failure on some GPU: %+v", samples)
	}
}

func TestDeriveHealthEventsFiresOnGrowthAndChange(t *testing.T) {
	samples := []deviceSample{{
		GPUUUID:   "GPU-5c0",
		GPU:       "0",
		ModelName: "NVIDIA RTX PRO 6000",
		Values: map[string]float64{
			familyPCIeReplayCounter: 5,
		},
	}}
	// First scrape: the counter grew from nothing — an event.
	events, nextSeen := deriveHealthEvents(samples, nil)
	if len(events) != 1 || events[0].Kind != "pcie-replay" {
		t.Fatalf("events = %+v, want the pcie-replay event", events)
	}
	if events[0].Report {
		t.Fatalf("pcie replay is the audit-only class, not the error-report class: %+v", events[0])
	}
	// Same value again: no event — repeats coalesce.
	events, _ = deriveHealthEvents(samples, nextSeen)
	if len(events) != 0 {
		t.Fatalf("a counter at the same value must not re-fire: %+v", events)
	}
	// Growth: a new event.
	samples[0].Values[familyPCIeReplayCounter] = 9
	events, nextSeen = deriveHealthEvents(samples, nextSeen)
	if len(events) != 1 {
		t.Fatalf("counter growth must fire: %+v", events)
	}
	_ = nextSeen
}

func TestDeriveHealthEventsXIDIsALevelAndReports(t *testing.T) {
	samples := []deviceSample{{
		GPUUUID: "GPU-5c0", GPU: "0", ModelName: "NVIDIA RTX PRO 6000",
		Values: map[string]float64{familyXIDErrors: 79},
	}}
	events, nextSeen := deriveHealthEvents(samples, nil)
	if len(events) != 1 || events[0].Kind != "xid-error" || !events[0].Report {
		t.Fatalf("events = %+v, want the reporting xid-error event", events)
	}
	if !strings.Contains(events[0].Message(), "XID 79") {
		t.Fatalf("the message must decode the XID code for the operator: %q", events[0].Message())
	}
	if !strings.Contains(events[0].Message(), "save this error report") &&
		!strings.Contains(strings.ToLower(events[0].Message()), "save this error report") {
		t.Fatalf("the message must tell the operator to save the package: %q", events[0].Message())
	}
	// The same XID code again: no re-fire. A different code: a new event.
	events, _ = deriveHealthEvents(samples, nextSeen)
	if len(events) != 0 {
		t.Fatalf("the same XID code must not re-fire: %+v", events)
	}
	samples[0].Values[familyXIDErrors] = 43
	events, _ = deriveHealthEvents(samples, nextSeen)
	if len(events) != 1 {
		t.Fatalf("a new XID code must fire again: %+v", events)
	}
}

func TestDeriveHealthEventsRowRemapFailureCarriesTheServiceNextStep(t *testing.T) {
	samples := []deviceSample{{
		GPUUUID: "GPU-5c0", GPU: "0", ModelName: "NVIDIA H100",
		Values: map[string]float64{familyRowRemapFailure: 1},
	}}
	events, _ := deriveHealthEvents(samples, nil)
	if len(events) != 1 || events[0].Kind != "row-remap-failure" || !events[0].Report {
		t.Fatalf("events = %+v, want the reporting row-remap-failure event", events)
	}
	if !strings.Contains(events[0].Message(), "must be serviced or replaced") {
		t.Fatalf("the message must carry the next step: %q", events[0].Message())
	}
}

func TestParseExpositionKeepsTheNvlinkErrorCountersAndMemoryTemp(t *testing.T) {
	samples, _ := parseExposition(nvlinkExposition)
	if len(samples) != 1 {
		t.Fatalf("samples = %d, want the one GPU", len(samples))
	}
	if samples[0].ModelName != "NVIDIA H100" {
		t.Fatalf("sample identity = %+v", samples[0])
	}
	// The four NVLink error counters and the memory temperature are kept as
	// samples — a stated zero (the data CRC count) is kept too, a value the
	// exporter actually stated.
	for family, want := range map[string]float64{
		familyNvlinkCRCFlitErrors:  2,
		familyNvlinkCRCDataErrors:  0,
		familyNvlinkReplayErrors:   7,
		familyNvlinkRecoveryErrors: 1,
		familyMemoryTemp:           66,
		familyPCIeReplayCounter:    3,
	} {
		if got, stated := samples[0].Values[family]; !stated || got != want {
			t.Fatalf("family %s = (%v, stated %v), want the stated value %v", family, got, stated, want)
		}
	}
}

// TestParseExpositionLeavesUnstatedNvlinkAndMemoryTempFamiliesAbsent: a
// card whose exposition carries no NVLink error lines and no memory
// temperature (liveExposition's card) has those families absent from its
// values — absent, never zero — which is what keeps a card without NVLink
// from ever firing an NVLink rule.
func TestParseExpositionLeavesUnstatedNvlinkAndMemoryTempFamiliesAbsent(t *testing.T) {
	samples, _ := parseExposition(liveExposition)
	if len(samples) != 1 {
		t.Fatalf("samples = %d, want the one GPU", len(samples))
	}
	for _, family := range []string{
		familyNvlinkCRCFlitErrors, familyNvlinkCRCDataErrors,
		familyNvlinkReplayErrors, familyNvlinkRecoveryErrors, familyMemoryTemp,
	} {
		if _, stated := samples[0].Values[family]; stated {
			t.Fatalf("family %s was never stated, so it must be absent, never zero", family)
		}
	}
	// Nothing NVLink-derived fires from an exposition that never stated the
	// families: the only event is the PCIe replay the exposition carried.
	events, _ := deriveHealthEvents(samples, nil)
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "nvlink-") {
			t.Fatalf("an unstated NVLink family must not fire: %+v", event)
		}
	}
}

// TestDeriveHealthEventsNvlinkCountersFireOnGrowthAndNeverReport: the four
// NVLink error counters are counter rules in the PCIe replay's own class —
// they fire when the value grows, repeats coalesce — and none of them is
// the error-report class, because the Xid path owns the device-failure
// reports a degraded link eventually produces.
func TestDeriveHealthEventsNvlinkCountersFireOnGrowthAndNeverReport(t *testing.T) {
	samples := []deviceSample{{
		GPUUUID: "GPU-5c0", GPU: "0", ModelName: "NVIDIA H100",
		Values: map[string]float64{
			familyNvlinkCRCFlitErrors:  2,
			familyNvlinkCRCDataErrors:  0,
			familyNvlinkReplayErrors:   7,
			familyNvlinkRecoveryErrors: 1,
		},
	}}
	// First scrape: the three nonzero counters grew from nothing; the
	// fourth is stated at zero, and a stated zero is not growth.
	events, nextSeen := deriveHealthEvents(samples, nil)
	wantKinds := []string{"nvlink-crc-flit-error", "nvlink-replay-error", "nvlink-recovery-error"}
	if len(events) != len(wantKinds) {
		t.Fatalf("events = %+v, want %v", events, wantKinds)
	}
	for index, event := range events {
		if event.Kind != wantKinds[index] {
			t.Fatalf("event %d kind = %q, want %q", index, event.Kind, wantKinds[index])
		}
		if event.Report {
			t.Fatalf("the NVLink class is audit-only, never the error-report class: %+v", event)
		}
	}
	// Same values again: repeats coalesce.
	events, _ = deriveHealthEvents(samples, nextSeen)
	if len(events) != 0 {
		t.Fatalf("counters at the same values must not re-fire: %+v", events)
	}
	// Growth: the growing counter's own event, still audit-only.
	samples[0].Values[familyNvlinkReplayErrors] = 9
	events, _ = deriveHealthEvents(samples, nextSeen)
	if len(events) != 1 || events[0].Kind != "nvlink-replay-error" || events[0].Report {
		t.Fatalf("events = %+v, want the one audit-only nvlink-replay-error event", events)
	}
}

// TestNvlinkEventMessagesCarryTheHardwareCheckNextStep: each NVLink event
// kind's operator text names the link class and the next step, the way the
// other event classes' texts do.
func TestNvlinkEventMessagesCarryTheHardwareCheckNextStep(t *testing.T) {
	samples := []deviceSample{{
		GPUUUID: "GPU-5c0", GPU: "0", ModelName: "NVIDIA H100",
		Values: map[string]float64{
			familyNvlinkCRCFlitErrors:  2,
			familyNvlinkCRCDataErrors:  3,
			familyNvlinkReplayErrors:   7,
			familyNvlinkRecoveryErrors: 1,
		},
	}}
	events, _ := deriveHealthEvents(samples, nil)
	if len(events) != 4 {
		t.Fatalf("events = %d, want one per NVLink error counter: %+v", len(events), events)
	}
	for _, event := range events {
		if !strings.Contains(event.Message(), "NVLink") {
			t.Fatalf("the message must name the link class: %q", event.Message())
		}
		if !strings.Contains(event.Message(), "maintenance guide") {
			t.Fatalf("the message must carry the next step: %q", event.Message())
		}
	}
}

// TestDeriveHealthEventsMemoryTempIsPassiveAndNeverFires: the memory
// temperature is a point-in-time reading, not a health signal — no rule
// evaluates it, however far it moves; the fleet's alert rule watches the
// series the metrics exposition renders from it.
func TestDeriveHealthEventsMemoryTempIsPassiveAndNeverFires(t *testing.T) {
	samples := []deviceSample{{
		GPUUUID: "GPU-5c0", GPU: "0", ModelName: "NVIDIA H100",
		Values: map[string]float64{familyMemoryTemp: 66},
	}}
	events, nextSeen := deriveHealthEvents(samples, nil)
	if len(events) != 0 {
		t.Fatalf("the memory temperature must not fire a node event: %+v", events)
	}
	samples[0].Values[familyMemoryTemp] = 104
	events, _ = deriveHealthEvents(samples, nextSeen)
	if len(events) != 0 {
		t.Fatalf("a moving memory temperature must not fire a node event either: %+v", events)
	}
}

// fakeDialClient is the availability gate's dial seam: a fake Docker client
// whose image inspect answers from a canned table.
type fakeDialClient struct {
	images     map[string]bool
	inspectErr error
}

func (c *fakeDialClient) Ping(context.Context) error { return nil }
func (c *fakeDialClient) DaemonVersion(context.Context) (containers.DaemonVersion, error) {
	return containers.DaemonVersion{}, nil
}
func (c *fakeDialClient) DaemonFacts(context.Context) (containers.DaemonFacts, error) {
	return containers.DaemonFacts{}, nil
}
func (c *fakeDialClient) PullImage(context.Context, string) ([]containers.ImagePullEvent, error) {
	return nil, nil
}
func (c *fakeDialClient) PullImageEventsStream(context.Context, string, func(containers.ImagePullEvent) error) error {
	return nil
}
func (c *fakeDialClient) CreateNetwork(context.Context, containers.NetworkCreateRequest) (string, error) {
	return "", nil
}
func (c *fakeDialClient) RemoveNetwork(context.Context, string) error { return nil }
func (c *fakeDialClient) ListNetworks(context.Context, string) ([]containers.ListedNetwork, error) {
	return nil, nil
}
func (c *fakeDialClient) CreateContainer(context.Context, containers.ContainerCreateRequest) (string, error) {
	return "", nil
}
func (c *fakeDialClient) StartContainer(context.Context, string) error { return nil }
func (c *fakeDialClient) StopContainer(context.Context, string, float64) error {
	return nil
}
func (c *fakeDialClient) WaitContainer(context.Context, string) error { return nil }
func (c *fakeDialClient) RemoveContainer(context.Context, string, bool) error {
	return nil
}
func (c *fakeDialClient) InspectContainer(context.Context, string) (containers.ContainerInspection, error) {
	return containers.ContainerInspection{}, nil
}
func (c *fakeDialClient) InspectImage(_ context.Context, reference string) (containers.ImageRecord, error) {
	if c.inspectErr != nil {
		return containers.ImageRecord{}, c.inspectErr
	}
	if !c.images[reference] {
		return containers.ImageRecord{}, &containers.DockerNotFoundError{What: "image " + reference}
	}
	return containers.ImageRecord{}, nil
}
func (c *fakeDialClient) ContainerLogs(context.Context, string, int64) ([]byte, error) {
	return nil, nil
}
func (c *fakeDialClient) ContainerLogLines(context.Context, string, int64) ([]containers.LogLine, error) {
	return nil, nil
}

func (c *fakeDialClient) DaemonEvents(context.Context, int64, int64) ([]containers.RuntimeEvent, error) {
	return nil, nil
}

func (c *fakeDialClient) ContainerLogLinesTail(context.Context, string, int) ([]containers.LogLine, error) {
	return nil, nil
}
func (c *fakeDialClient) ListContainers(context.Context, string) ([]containers.ListedContainer, error) {
	return nil, nil
}
func (c *fakeDialClient) Close() {}

func TestProbeAvailabilityThroughTheLocalImage(t *testing.T) {
	original := execLookPath
	execLookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	t.Cleanup(func() { execLookPath = original })

	client := &fakeDialClient{images: map[string]bool{DefaultExporterImage: true}}
	availability := ProbeAvailability(context.Background(), func() (containers.DockerClient, error) {
		return client, nil
	}, DefaultExporterImage)
	if !availability.Available || availability.Backend != backendContainer {
		t.Fatalf("availability = %+v, want available through the local image", availability)
	}
	// The exporter's version is read from the pinned image's tag — the
	// dependency-version record carries what is actually serving.
	if availability.ExporterVersion != "4.8.3" {
		t.Fatalf("exporter version = %q, want the pinned image's tag", availability.ExporterVersion)
	}
}

// The version read is the image reference's tag: the digest drops, a
// registry-qualified reference's port colon does not fool it, and a
// digest-only reference invents nothing.
func TestVersionFromImageReference(t *testing.T) {
	cases := map[string]string{
		"nvidia/dcgm-exporter:4.8.3@sha256:613ab":             "4.8.3",
		"nvidia/dcgm-exporter:4.8.3":                          "4.8.3",
		"registry.internal:5000/dcgm-exporter:3.1.4@sha256:x": "3.1.4",
		"nvidia/dcgm-exporter@sha256:613ab":                   "",
		"nvidia/dcgm-exporter":                                "",
	}
	for reference, want := range cases {
		if got := versionFromImageReference(reference); got != want {
			t.Fatalf("versionFromImageReference(%q) = %q, want %q", reference, got, want)
		}
	}
}

func TestProbeAvailabilityWithNothingPresentCarriesTheNextStep(t *testing.T) {
	original := execLookPath
	execLookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	t.Cleanup(func() { execLookPath = original })

	client := &fakeDialClient{images: map[string]bool{}}
	availability := ProbeAvailability(context.Background(), func() (containers.DockerClient, error) {
		return client, nil
	}, DefaultExporterImage)
	if availability.Available {
		t.Fatalf("availability = %+v, want unavailable", availability)
	}
	for _, want := range []string{"no dcgm-exporter binary", "docker pull", "onprem-ai-node doctor"} {
		if !strings.Contains(availability.Reason, want) {
			t.Fatalf("reason %q does not carry %q", availability.Reason, want)
		}
	}
}

func TestProbeAvailabilityDialFailureCarriesTheDockerNextStep(t *testing.T) {
	original := execLookPath
	execLookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	t.Cleanup(func() { execLookPath = original })

	availability := ProbeAvailability(context.Background(), func() (containers.DockerClient, error) {
		return nil, errors.New("no Docker Engine API socket was found")
	}, DefaultExporterImage)
	if availability.Available {
		t.Fatalf("availability = %+v, want unavailable", availability)
	}
	if !strings.Contains(availability.Reason, "no Docker Engine API socket was found") {
		t.Fatalf("the dial's complete reason must survive: %q", availability.Reason)
	}
	if !strings.Contains(availability.Reason, "fix Docker first") {
		t.Fatalf("the reason must send the operator to the container capability: %q", availability.Reason)
	}
}

func TestExporterImageOrDefault(t *testing.T) {
	if got := ExporterImageOrDefault(""); got != DefaultExporterImage {
		t.Fatalf("blank setting resolved to %q, want the pinned default", got)
	}
	configured := "registry.example/dcgm-exporter:1.0.0@" + strings.Repeat("a", 64)
	if got := ExporterImageOrDefault(" " + configured + " "); got != configured {
		t.Fatalf("set setting resolved to %q, want it trimmed and unchanged", got)
	}
}

func TestShouldRunIsTheDetectionChainVerdicts(t *testing.T) {
	fullyCapable := hardware.ProviderDetection{
		ProviderName: "nvidia", Overall: hardware.DetectionStatusFullyCapable, AccessBackend: "nvml",
		Capabilities: []hardware.ProviderCapability{
			{Name: hardware.CapabilityInferenceContainer, Status: hardware.CapabilityStatusAvailable},
		},
	}
	if !ShouldRun(fullyCapable) {
		t.Fatal("a fully capable detection must run the health monitoring container")
	}
	// A failed container gate stops it, even with a working driver.
	noDocker := fullyCapable
	noDocker.Capabilities = []hardware.ProviderCapability{
		{Name: hardware.CapabilityInferenceContainer, Status: hardware.CapabilityStatusUnavailable},
	}
	if ShouldRun(noDocker) {
		t.Fatal("a failed container gate must stop the health monitoring container")
	}
	// A failed driver gate stops it, even with Docker working.
	driverFailed := hardware.ProviderDetection{
		ProviderName: "nvidia", Overall: hardware.DetectionStatusHardwarePresentButUnusable,
		Capabilities: []hardware.ProviderCapability{
			{Name: hardware.CapabilityInferenceContainer, Status: hardware.CapabilityStatusNotChecked},
		},
	}
	if ShouldRun(driverFailed) {
		t.Fatal("a failed driver gate must stop the health monitoring container")
	}
	// No NVIDIA detection at all: never constructed.
	if ShouldRun(hardware.ProviderDetection{}) {
		t.Fatal("an absent detection must never run the health monitoring container")
	}
}

// TestEveryHealthRuleFamilyIsEnabledInTheExportersCountersFile pins the
// defect this change fixes: four of thirteen health rules once evaluated
// exposition families the embedded counters file never enabled — the two
// volatile ECC fields and the two throttling-violation durations — and the
// exporter exposes only what its counters file lists, so uncorrectable-ecc
// (an error-report-generating class), correctable-ecc, power-violation,
// and thermal-violation could never fire in production while doc.go
// claimed ECC and violation monitoring. The scrape tests passed only
// because they hand-built expositions containing the families. The file
// and the rules are now pinned together: every rule's family must appear
// as an active row.
func TestEveryHealthRuleFamilyIsEnabledInTheExportersCountersFile(t *testing.T) {
	enabled := map[string]bool{}
	for _, line := range strings.Split(string(exporterCountersCSV), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		field, _, _ := strings.Cut(line, ",")
		enabled[strings.TrimSpace(field)] = true
	}
	for _, rule := range healthRules {
		if !enabled[rule.family] {
			t.Fatalf("the health rule %q evaluates family %q, which the exporter's counters file does not enable; enable the row or drop the rule", rule.eventKind, rule.family)
		}
	}
}

// TestUnconsumedFamiliesAreNotDegradations pins #127: a healthy exporter
// states families this node does not read (the counters file keeps the
// image's default set), and those well-formed lines are not degradations.
// Counting them made the degradation warning fire on every scrape of a
// healthy node, which hid the degradation it exists to show.
func TestUnconsumedFamiliesAreNotDegradations(t *testing.T) {
	body := `DCGM_FI_DEV_XID_ERRORS{gpu="0",UUID="GPU-abc"} 0
DCGM_FI_DEV_DEC_UTIL{gpu="0",UUID="GPU-abc",modelName="NVIDIA RTX PRO 6000"} 0
DCGM_FI_DEV_ENC_UTIL{gpu="0",UUID="GPU-abc"} 0
DCGM_FI_DEV_DEC_UTIL{gpu="1",UUID="GPU-def"} 3
`
	samples, dropped := parseExposition(body)
	if dropped.count != 0 || dropped.first != "" {
		t.Fatalf("dropped = %d (%q), want no degradation for well-formed lines of unread families", dropped.count, dropped.first)
	}
	if len(dropped.unconsumedFamilies) != 2 || !dropped.unconsumedFamilies["DCGM_FI_DEV_DEC_UTIL"] || !dropped.unconsumedFamilies["DCGM_FI_DEV_ENC_UTIL"] {
		t.Fatalf("unconsumed families = %v, want exactly the two unread family names", dropped.unconsumedFamilies)
	}
	if len(samples) != 1 || samples[0].Values["DCGM_FI_DEV_XID_ERRORS"] != 0 {
		t.Fatalf("samples = %+v, want the consumed family still parsed", samples)
	}
}

// TestUnconsumedFamiliesAreLoggedOnlyWhenTheSetChanges: the set of unread
// families is logged once when it first appears and again only when it
// changes, so a healthy node writes nothing per scrape while an exporter
// or counters-file change stays visible.
func TestUnconsumedFamiliesAreLoggedOnlyWhenTheSetChanges(t *testing.T) {
	var logged bytes.Buffer
	m := &Manager{log: slog.New(slog.NewTextHandler(&logged, nil))}
	first := map[string]bool{"DCGM_FI_DEV_DEC_UTIL": true, "DCGM_FI_DEV_ENC_UTIL": true}
	m.noteUnconsumedFamilies(first)
	m.noteUnconsumedFamilies(map[string]bool{"DCGM_FI_DEV_ENC_UTIL": true, "DCGM_FI_DEV_DEC_UTIL": true})
	if got := strings.Count(logged.String(), "families this node does not read"); got != 1 {
		t.Fatalf("logged %d times for an unchanged set, want once:\n%s", got, logged.String())
	}
	m.noteUnconsumedFamilies(map[string]bool{"DCGM_FI_DEV_DEC_UTIL": true})
	if got := strings.Count(logged.String(), "families this node does not read"); got != 2 {
		t.Fatalf("logged %d times after the set changed, want twice:\n%s", got, logged.String())
	}
	if !strings.Contains(logged.String(), "families=DCGM_FI_DEV_DEC_UTIL,DCGM_FI_DEV_ENC_UTIL") {
		t.Fatalf("the line must name the sorted families:\n%s", logged.String())
	}
	if strings.Contains(logged.String(), "level=WARN") {
		t.Fatalf("unread families are not a warning:\n%s", logged.String())
	}
}

// TestMalformedExpositionLinesAreCountedNeverDroppedSilently pins the
// review finding: unparsable lines and label-shape degradations once
// vanished without a trace, so an exporter that broke its exposition
// produced a quietly empty health snapshot — an operator saw healthy GPUs
// where the scrape had read nothing. The drops are counted and the first
// is kept as a sample now.
func TestMalformedExpositionLinesAreCountedNeverDroppedSilently(t *testing.T) {
	body := `DCGM_FI_DEV_XID_ERRORS{gpu="0",UUID="GPU-abc"} 79
DCGM_FI_DEV_XID_ERRORS{gpu="0" 79
DCGM_FI_DEV_XID_ERRORS 61
DCGM_FI_DEV_XID_ERRORS{gpu="0"} 62
`
	samples, dropped := parseExposition(body)
	// The torn label block, the label-less line (three fields, not two),
	// and the UUID-less tagged line are the three unusable shapes; each is
	// a different way an exporter's exposition degrades.
	if dropped.count != 3 {
		t.Fatalf("dropped = %d, want the three unusable lines (torn labels, label-less, no device identity)", dropped.count)
	}
	if dropped.first != `DCGM_FI_DEV_XID_ERRORS{gpu="0" 79` {
		t.Fatalf("the first dropped line = %q, want the torn one kept as the sample", dropped.first)
	}
	// The usable line still produced its sample: the device and its value.
	if len(samples) != 1 || samples[0].GPUUUID != "GPU-abc" {
		t.Fatalf("samples = %+v, want the single device the usable line names", samples)
	}
	if values, has := samples[0].Values["DCGM_FI_DEV_XID_ERRORS"]; !has || values != 79 {
		t.Fatalf("the sample's values = %+v, want the UUID-tagged XID line's 79", samples[0].Values)
	}
}
