// The Apple Metal hardware provider (the Apple chain of
// docs/architecture/hardware-detection.md): two gates — the hardware gate (an Apple GPU in
// this machine, through the operating system's own hardware reporter) and
// the framework gate (Metal usable on it) — and an honest capability report.
// It replaces the old "not implemented" placeholder: the provider now
// detects and reports honestly instead of pretending, and the parts that
// are not implemented in this release say so in their capability reasons.
//
// The platform gate instantiates this provider on macOS only; on every other
// platform it is not instantiated at all, and `onprem-ai-node doctor` lists it as not
// applicable with the platform reason. The framework gate reads the
// hardware reporter's Metal support field rather than initializing the
// Metal framework directly: a native Metal device enumeration needs cgo
// against the macOS frameworks, which would break this node's pure-Go
// cross-platform builds, so the reporter's own answer is the honest
// pure-Go proxy — and when the reporter's output cannot be interpreted,
// the capability says not checked rather than guessing.
//
// Every probe the chain runs is captured as probe evidence — what ran and
// what came back, always — so an operator comparing the verdict against
// reality reads the exact report the node read. The spellings the parser
// accepts are the research corpus's inventory
// (docs/architecture/detection-mechanisms/apple-metal/research.md), which is where a new
// macOS spelling is recorded when an operator's evidence shows one.

package hardware

import (
	"context"
	"encoding/json"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// AppleMetalProvider is the Apple Metal hardware provider.
type AppleMetalProvider struct {
	// systemProfiler is the system_profiler seam, injectable for tests; the
	// default runs Apple's hardware reporter with exactly the arguments
	// given, so the evidence's probe line is the command that ran. It only
	// exists on macOS, and its failure is the provider's honest answer,
	// never a crash.
	systemProfiler func(arguments ...string) (string, error)
}

// NewAppleMetalProvider creates the provider.
func NewAppleMetalProvider() *AppleMetalProvider {
	return &AppleMetalProvider{systemProfiler: runSystemProfilerQuery}
}

// runSystemProfilerQuery runs Apple's hardware reporter with the given
// arguments. The combined output is returned even on failure — the probe
// evidence records what a failing reporter printed, never only the fact
// that it failed.
func runSystemProfilerQuery(arguments ...string) (string, error) {
	invocation := append([]string{"/usr/sbin/system_profiler"}, arguments...)
	output, err := exec.Command(invocation[0], invocation[1:]...).CombinedOutput() //nolint:gosec,noctx // Apple's fixed hardware reporter with constant arguments; it exists only on macOS, and the detection chain's timeout already bounds it
	return string(output), err
}

// systemProfilerProbeLine is the one-line command description the evidence
// records, exactly what ran.
func systemProfilerProbeLine(arguments ...string) string {
	return strings.Join(append([]string{"/usr/sbin/system_profiler"}, arguments...), " ")
}

// ProviderName is the provider's name.
func (p *AppleMetalProvider) ProviderName() string { return "apple-metal" }

// Probe runs the two-gate chain and reports the full detection.
func (p *AppleMetalProvider) Probe(context.Context) ProviderDetection {
	var evidence []probeevidence.Evidence

	report, reportErr := p.systemProfiler("SPDisplaysDataType", "-json")
	evidence = append(evidence, probeevidence.CaptureCommand(
		systemProfilerProbeLine("SPDisplaysDataType", "-json"), []byte(report), reportErr))

	// Gate 1 — hardware present: an Apple GPU in this machine. A Mac's
	// hardware report lists its display adapters; an Apple GPU is the
	// built-in chip (an AMD or NVIDIA card in a Mac is that vendor's
	// provider's hardware, and Metal passthrough to containers does not
	// exist either way).
	if reportErr != nil {
		return withEvidence(appleMetalDetection(
			DetectionStatusNotPresent, nil,
			"not checked: could not read this Mac's hardware report: Apple's hardware reporter "+
				"(system_profiler) failed; the exact failure is in this detection's details (the GPU "+
				"info in the control plane's node panel, or `onprem-ai-node doctor`); fix what it "+
				"names, then run the detection again", ""), evidence)
	}
	appleGPU, found := findAppleGPU(report)
	if !found {
		return withEvidence(appleMetalDetection(
			DetectionStatusNotPresent, nil,
			"not checked: no Apple GPU was found in this machine; this Mac's hardware report "+
				"lists no built-in Apple display adapter; the report the node read is in this "+
				"detection's details", ""), evidence)
	}

	// Gate 2 — Metal framework usable: the hardware reporter's own Metal
	// support answer for the Apple GPU, read from that GPU's own entry. A
	// report that does not state Metal support is not a yes: the capability
	// says not checked rather than guessing, naming what was missing — and
	// before concluding that, the chain retries the report once at full
	// detail, because some macOS versions answer the Metal field only
	// there.
	metal, metalKnown, metalLevel := metalSupportOfEntry(appleGPU.entry)
	if !metalKnown {
		fullReport, fullErr := p.systemProfiler("SPDisplaysDataType", "-json", "-detailLevel", "full")
		evidence = append(evidence, probeevidence.CaptureCommand(
			systemProfilerProbeLine("SPDisplaysDataType", "-json", "-detailLevel", "full"), []byte(fullReport), fullErr))
		if fullErr == nil {
			if fullAppleGPU, fullFound := findAppleGPU(fullReport); fullFound {
				metal, metalKnown, metalLevel = metalSupportOfEntry(fullAppleGPU.entry)
			}
		}
	}
	device := DetectedHardware{
		DeviceIdentifier: appleGPU.modelName,
		Vendor:           "apple",
		ModelName:        appleGPU.modelName,
		GpuCoreCount:     gpuCoreCountOfEntry(appleGPU.entry),
		Usability:        UsabilityUsable,
	}
	if !metalKnown {
		device.Usability = UsabilityUnknown
		return withEvidence(appleMetalDetection(
			DetectionStatusHardwarePresentButUnusable, &device,
			"not checked: the Metal framework gate could not run; the node read this Mac's "+
				"hardware report twice (default detail and full detail; both raw reports are in "+
				"this detection's details) and the Apple GPU's entry states no Metal support in "+
				"any spelling the node knows; contact support with the detection details so the "+
				"reading can be taught the new spelling", ""), evidence)
	}
	if !metal {
		device.Usability = UsabilityDriverFailed
		device.UsabilityDetail = "this Mac's hardware report states the GPU does not support Metal"
		return withEvidence(appleMetalDetection(
			DetectionStatusHardwarePresentButUnusable, &device,
			"not checked: the Metal framework gate failed; the GPU does not support Metal",
			"an Apple GPU ("+appleGPU.modelName+") was found but this Mac's hardware report states "+
				"it does not support Metal, so engines cannot use it and this Mac cannot run GPU "+
				"inference"), evidence)
	}

	// Both gates passed: the hardware is usable, direct-process inference
	// works on it, and the capability report is honest about what this
	// release implements on the monitoring side. The Metal generation the
	// gate read rides the dependency record — the machine fact behind the
	// verdict, in the same shape NVIDIA's stack versions ride it — and the
	// GPU's core count rides the device, the facts the panel's rows and the
	// doctor's report read.
	detection := appleMetalDetection(DetectionStatusPartiallyCapable, &device, "", "")
	if metalLevel != "" {
		detection.DependencyVersions = []ProviderDependencyVersion{
			{Name: "metal", Version: metalLevel},
		}
	}
	return withEvidence(detection, evidence)
}

// withEvidence attaches the chain's probe evidence to the detection.
func withEvidence(detection ProviderDetection, evidence []probeevidence.Evidence) ProviderDetection {
	detection.ProbeEvidence = evidence
	return detection
}

// Discover contributes no devices yet: the Apple GPU's identity is reported
// through the detection (the hardware report's chipset name), and the
// identity-stable inventory the registry resolves arrives with the native
// macOS telemetry work. Nothing is invented here in the meantime.
func (p *AppleMetalProvider) Discover(context.Context, ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	return nil, nil
}

// Sample collects no telemetry yet: Apple GPU sampling (memory, utilization)
// arrives with the native macOS telemetry work. The detection's capability
// report says so; sampling nothing keeps the telemetry honest rather than
// zeros.
func (p *AppleMetalProvider) Sample(context.Context, ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return nil, nil, nil
}

// Close releases nothing: the provider holds no framework handles.
func (p *AppleMetalProvider) Close(context.Context) error { return nil }

// appleMetalDetection assembles the provider's full report from the chain's
// outcome. The four capabilities in the universal order: direct-process
// inference carries the chain's own verdict (available, unavailable with
// directUnavailableReason, or not_checked with blockedReason), container
// inference is never applicable on macOS, and the two monitoring
// capabilities are blocked by the failed gate when it failed, honestly
// not-implemented when the hardware is usable.
func appleMetalDetection(
	overall DetectionStatus,
	device *DetectedHardware,
	blockedReason string,
	directUnavailableReason string,
) ProviderDetection {
	directProcess := ProviderCapability{Name: CapabilityInferenceDirectProcess, Status: CapabilityStatusAvailable}
	if directUnavailableReason != "" {
		directProcess = ProviderCapability{
			Name:   CapabilityInferenceDirectProcess,
			Status: CapabilityStatusUnavailable,
			Reason: directUnavailableReason,
		}
	} else if blockedReason != "" {
		directProcess = ProviderCapability{
			Name:   CapabilityInferenceDirectProcess,
			Status: CapabilityStatusNotChecked,
			Reason: blockedReason,
		}
	}
	monitoringPerProcess := ProviderCapability{
		Name:   CapabilityMonitoringPerProcess,
		Status: CapabilityStatusUnavailable,
		Reason: "per-process GPU accounting on Apple GPUs is not implemented in this release yet; " +
			"device-level telemetry arrives with the macOS monitoring work, and per-process " +
			"attribution after it",
	}
	monitoringDeviceHealth := ProviderCapability{
		Name:   CapabilityMonitoringDeviceHealth,
		Status: CapabilityStatusUnavailable,
		Reason: "Apple GPU hardware health monitoring is not implemented in this release yet; it " +
			"arrives with the macOS monitoring work",
	}
	if blockedReason != "" {
		monitoringPerProcess = ProviderCapability{
			Name: CapabilityMonitoringPerProcess, Status: CapabilityStatusNotChecked, Reason: blockedReason,
		}
		monitoringDeviceHealth = ProviderCapability{
			Name: CapabilityMonitoringDeviceHealth, Status: CapabilityStatusNotChecked, Reason: blockedReason,
		}
	}
	detection := ProviderDetection{
		ProviderName: "apple-metal",
		Overall:      overall,
		Capabilities: []ProviderCapability{
			directProcess,
			{
				Name:   CapabilityInferenceContainer,
				Status: CapabilityStatusNotApplicable,
				Reason: "not applicable: macOS executes containers inside a Linux virtual machine " +
					"with no Metal passthrough, so no GPU reaches a container on a Mac",
			},
			monitoringPerProcess,
			monitoringDeviceHealth,
		},
	}
	if device != nil {
		detection.Devices = []DetectedHardware{*device}
	}
	return detection
}

// appleGPUObservation is the Apple GPU the hardware report named.
type appleGPUObservation struct {
	modelName string
	// entry is the GPU's own report entry — the object the framework gate
	// reads the Metal support answer from, so the answer comes from this
	// GPU and never from a sibling entry.
	entry map[string]any
}

// findAppleGPU scans the hardware report's display adapters for the
// built-in Apple GPU: an entry whose vendor is Apple or whose name is an
// Apple chip. The report's JSON shape is read tolerantly — every macOS
// version spells the chipset differently — and a report that names no Apple
// adapter is the not-present answer, not an error.
func findAppleGPU(report string) (appleGPUObservation, bool) {
	var parsed map[string][]map[string]any
	if err := json.Unmarshal([]byte(report), &parsed); err != nil {
		return appleGPUObservation{}, false
	}
	for _, entry := range parsed["SPDisplaysDataType"] {
		name := appleDisplayEntryName(entry)
		if name == "" {
			continue
		}
		if isAppleGPUEntry(entry, name) {
			return appleGPUObservation{modelName: name, entry: entry}, true
		}
	}
	return appleGPUObservation{}, false
}

// appleDisplayEntryName is the entry's device name: the chipset-model key
// macOS spells "spdisplays_chipset-model", falling back to the entry's
// own _name.
func appleDisplayEntryName(entry map[string]any) string {
	for _, key := range []string{"spdisplays_chipset-model", "_name"} {
		if text, ok := entry[key].(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

// isAppleGPUEntry says whether one display entry is the built-in Apple GPU:
// Apple's vendor id in the entry, or an Apple chip name.
func isAppleGPUEntry(entry map[string]any, name string) bool {
	for key, value := range entry {
		if !strings.Contains(strings.ToLower(key), "vendor") {
			continue
		}
		if text, ok := value.(string); ok && strings.Contains(strings.ToLower(text), "apple") {
			return true
		}
	}
	return strings.Contains(strings.ToLower(name), "apple")
}

// metalSupportKeyPriority is the Metal-support key inventory the research
// corpus verified, most explicit first. macOS has spelled the key three
// ways across its versions: "spdisplays_metal" (the classic spelling,
// values like "spdisplays_supported"), "spdisplays_mtlgpufamilysupport"
// (the compressed "mtl" spelling macOS 26 reports, values like
// "spdisplays_metal4"), and "spdisplays_metalfamily" (the Intel-Iris-era
// spelling, values like "spdisplays_mtlgpufamilymac1"). A future spelling
// still answers through the tolerance match on any key holding "metal" or
// "mtl".
var metalSupportKeyPriority = []string{
	"spdisplays_metal",
	"spdisplays_mtlgpufamilysupport",
	"spdisplays_metalfamily",
}

// metalSupportOfEntry reads the Metal support answer from one display
// entry — the Apple GPU's own entry, the one the hardware gate found, so
// the answer is this GPU's and never a sibling's. The value vocabulary is
// the research corpus's: negations first ("spdisplays_notsupported",
// "unsupported"), then the supported spellings — "metal" (the numbered
// families "spdisplays_metal3", "spdisplays_metal4"), the "mtlgpufamily"
// family values Apple Silicon reports ("spdisplays_mtlgpufamilyapple7",
// which contain neither "metal" nor "supported"), and "supported" (the
// classic "spdisplays_supported"). Non-string values never answer: the
// sibling "spdisplays_metal_*" keys (headless, peer group) are booleans
// and counts, not the support answer. A report without any answer is
// unknown — never a silent yes.
func metalSupportOfEntry(entry map[string]any) (supported, known bool, level string) {
	for _, key := range metalSupportKeyPriority {
		if keySupported, keyKnown, answered, keyLevel := metalAnswerOfValue(entry[key]); answered {
			return keySupported, keyKnown, keyLevel
		}
	}
	// The tolerance pass: a spelling the inventory has not met yet still
	// answers. Keys are walked in sorted order so the same report always
	// answers the same way.
	keys := make([]string, 0, len(entry))
	for key := range entry {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		lowered := strings.ToLower(key)
		if !strings.Contains(lowered, "metal") && !strings.Contains(lowered, "mtl") {
			continue
		}
		if keySupported, keyKnown, answered, keyLevel := metalAnswerOfValue(entry[key]); answered {
			return keySupported, keyKnown, keyLevel
		}
	}
	return false, false, ""
}

// metalAnswerOfValue reads one candidate Metal-support value. An answered
// value says yes or no; a non-string, an empty string, or a string outside
// the vocabulary does not answer at all. A yes that states its generation
// ("spdisplays_metal4") carries it in level.
func metalAnswerOfValue(value any) (supported, known, answered bool, level string) {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return false, false, false, ""
	}
	lowered := strings.ToLower(text)
	if strings.Contains(lowered, "notsupported") || strings.Contains(lowered, "unsupported") {
		return false, true, true, ""
	}
	if strings.Contains(lowered, "metal") ||
		strings.Contains(lowered, "mtlgpufamily") ||
		strings.Contains(lowered, "supported") {
		return true, true, true, metalLevelOfValue(text)
	}
	return false, false, false, ""
}

// metalLevelOfValue reads the Metal generation from a support value that
// answered yes: "spdisplays_metal4" carries generation "4". A plain
// supported answer states no generation and answers "".
func metalLevelOfValue(value string) string {
	index := strings.Index(strings.ToLower(value), "metal")
	if index < 0 {
		return ""
	}
	var digits strings.Builder
	for _, r := range value[index+len("metal"):] {
		if !unicode.IsDigit(r) {
			break
		}
		digits.WriteRune(r)
	}
	return digits.String()
}

// gpuCoreCountOfEntry reads the GPU core count the hardware report states
// in the GPU's own entry ("sppci_cores": "14"); 0 when the entry states
// none or states one that is not a count.
func gpuCoreCountOfEntry(entry map[string]any) uint32 {
	text, ok := entry["sppci_cores"].(string)
	if !ok {
		return 0
	}
	count, err := strconv.ParseUint(strings.TrimSpace(text), 10, 32)
	if err != nil {
		return 0
	}
	return uint32(count)
}
