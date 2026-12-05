// The Apple Metal provider's parser fixtures, one regression test per row
// of the research corpus's field inventory
// (docs/architecture/detection-mechanisms/apple-metal/research.md). Every spelling the
// corpus verified — across the macOS versions that spelled the Metal
// support key and value differently — is pinned here, so a parser change
// that loses a spelling fails a test that names it. When an operator's
// evidence shows a new spelling, the corpus and this file grow together.

package hardware

import (
	"context"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// appleReport renders one hardware report with the given entry fields, the
// shape system_profiler's -json output takes.
func appleReport(fields string) string {
	return `{"SPDisplaysDataType":[{"_name":"spdisplays_gpu","spdisplays_chipset-model":"Apple M1 Pro","spdisplays_vendor":"sppci_vendor_apple",` + fields + `}]}`
}

// appleDetectionWithReport runs the provider's probe against one fixed
// report (and a failing full-detail retry, so the retry path stays inert
// unless a test exercises it).
func appleDetectionWithReport(t *testing.T, report string) ProviderDetection {
	t.Helper()
	calls := 0
	provider := &AppleMetalProvider{systemProfiler: func(arguments ...string) (string, error) {
		calls++
		if strings.Join(arguments, " ") == "SPDisplaysDataType -json" {
			return report, nil
		}
		return "", context.Canceled
	}}
	t.Cleanup(func() {
		if calls > 2 {
			t.Fatalf("system_profiler ran %d times, want at most the default and the full-detail retry", calls)
		}
	})
	return provider.Probe(context.Background())
}

// The verified field inventory: every (key, value) spelling the corpus
// confirmed, with the verdict it must produce. This is the parser's
// contract, row by row.
func TestMetalSupportAnswersEveryVerifiedFieldSpelling(t *testing.T) {
	cases := []struct {
		name     string
		fields   string
		usable   Usability
		verdict  DetectionStatus
		evidence bool // the Metal answer is known, so no retry ran
	}{
		{
			name:     "the classic key with the classic supported value (older macOS)",
			fields:   `"spdisplays_metal":"spdisplays_supported"`,
			usable:   UsabilityUsable,
			verdict:  DetectionStatusPartiallyCapable,
			evidence: true,
		},
		{
			name:     "the classic key with the unsupported negation",
			fields:   `"spdisplays_metal":"spdisplays_notsupported"`,
			usable:   UsabilityDriverFailed,
			verdict:  DetectionStatusHardwarePresentButUnusable,
			evidence: true,
		},
		{
			name:     "the metalfamily key with the Intel Iris era family value",
			fields:   `"spdisplays_metalfamily":"spdisplays_mtlgpufamilymac1"`,
			usable:   UsabilityUsable,
			verdict:  DetectionStatusPartiallyCapable,
			evidence: true,
		},
		{
			name:     "the compressed mtl key with the Metal 4 value (macOS 26 on this node's hardware)",
			fields:   `"spdisplays_mtlgpufamilysupport":"spdisplays_metal4"`,
			usable:   UsabilityUsable,
			verdict:  DetectionStatusPartiallyCapable,
			evidence: true,
		},
		{
			name:     "the compressed mtl key with the Metal 3 value",
			fields:   `"spdisplays_mtlgpufamilysupport":"spdisplays_metal3"`,
			usable:   UsabilityUsable,
			verdict:  DetectionStatusPartiallyCapable,
			evidence: true,
		},
		{
			name:     "the Apple Silicon family value that names neither metal nor supported",
			fields:   `"spdisplays_mtlgpufamilysupport":"spdisplays_mtlgpufamilyapple7"`,
			usable:   UsabilityUsable,
			verdict:  DetectionStatusPartiallyCapable,
			evidence: true,
		},
		{
			name:     "the unsupported negation under the compressed mtl key",
			fields:   `"spdisplays_mtlgpufamilysupport":"spdisplays_unsupported"`,
			usable:   UsabilityDriverFailed,
			verdict:  DetectionStatusHardwarePresentButUnusable,
			evidence: true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			detection := appleDetectionWithReport(t, appleReport(testCase.fields))
			if detection.Overall != testCase.verdict {
				t.Fatalf("overall = %q, want %q", detection.Overall, testCase.verdict)
			}
			if len(detection.Devices) != 1 || detection.Devices[0].Usability != testCase.usable {
				t.Fatalf("devices = %+v, want usability %q", detection.Devices, testCase.usable)
			}
			if !testCase.evidence && len(detection.ProbeEvidence) != 2 {
				t.Fatalf("probe evidence = %d entries, want the default and the full-detail retry", len(detection.ProbeEvidence))
			}
			if testCase.evidence && len(detection.ProbeEvidence) != 1 {
				t.Fatalf("probe evidence = %d entries, want only the default-detail run (the Metal answer was known)", len(detection.ProbeEvidence))
			}
		})
	}
}

// The sibling non-answer keys must never answer: headless, peer group,
// peer index, removable, and slot are booleans and counts under keys that
// contain "metal" or "mtl", and a non-string value is not a support
// statement.
func TestMetalSupportIgnoresTheSiblingNonAnswerKeys(t *testing.T) {
	report := appleReport(`"spdisplays_metal-headless":true,"spdisplays_metal-peer-group":2,"spdisplays_mtlgpufamilysupport":"spdisplays_metal4"`)
	detection := appleDetectionWithReport(t, report)
	if detection.Overall != DetectionStatusPartiallyCapable {
		t.Fatalf("overall = %q, want the real support key to answer (partially_capable)", detection.Overall)
	}
}

// The healthy path carries the machine's facts: the GPU's core count from
// the GPU's own entry, and the Metal generation the framework gate read as
// the dependency record — the same shape NVIDIA's stack versions ride. A
// plain supported answer states no generation, so no dependency row; a
// core count that is not a count is not a fact.
func TestAppleMetalHealthyPathCarriesTheMachineFacts(t *testing.T) {
	report := appleReport(`"sppci_cores":"14","spdisplays_mtlgpufamilysupport":"spdisplays_metal4"`)
	detection := appleDetectionWithReport(t, report)
	if detection.Overall != DetectionStatusPartiallyCapable {
		t.Fatalf("overall = %q, want partially_capable", detection.Overall)
	}
	if len(detection.Devices) != 1 {
		t.Fatalf("devices = %d, want the one Apple GPU", len(detection.Devices))
	}
	if detection.Devices[0].GpuCoreCount != 14 {
		t.Fatalf("gpu core count = %d, want 14 (sppci_cores)", detection.Devices[0].GpuCoreCount)
	}
	if len(detection.DependencyVersions) != 1 ||
		detection.DependencyVersions[0].Name != "metal" ||
		detection.DependencyVersions[0].Version != "4" {
		t.Fatalf("dependency versions = %+v, want metal 4", detection.DependencyVersions)
	}

	// A plain supported answer states no generation: the dependency is
	// absent, the verdict still answers.
	plain := appleDetectionWithReport(t, appleReport(`"spdisplays_metal":"spdisplays_supported"`))
	if plain.Overall != DetectionStatusPartiallyCapable || len(plain.DependencyVersions) != 0 {
		t.Fatalf(
			"plain supported: overall %q with %+v, want partially_capable with no metal dependency",
			plain.Overall, plain.DependencyVersions,
		)
	}

	// A core count that is not a count is not a fact.
	garbled := appleDetectionWithReport(t, appleReport(`"sppci_cores":"fourteen","spdisplays_metal":"spdisplays_supported"`))
	if garbled.Devices[0].GpuCoreCount != 0 {
		t.Fatalf("garbled core count = %d, want 0", garbled.Devices[0].GpuCoreCount)
	}
}

// A report whose Apple GPU entry states no Metal support in any spelling
// is unknown, never a silent yes — and the chain retries at full detail
// before concluding that, because some macOS versions answer the field
// only there. The verdict names the two reads and points at the evidence.
func TestMetalSupportUnknownRetriesAtFullDetailBeforeConcluding(t *testing.T) {
	plain := appleReport(`"spdisplays_ndrvs":"3"`)
	full := appleReport(`"spdisplays_mtlgpufamilysupport":"spdisplays_metal4"`)
	var plainRan, fullRan bool
	provider := &AppleMetalProvider{systemProfiler: func(arguments ...string) (string, error) {
		if strings.Join(arguments, " ") == "SPDisplaysDataType -json" {
			plainRan = true
			return plain, nil
		}
		if strings.Join(arguments, " ") == "SPDisplaysDataType -json -detailLevel full" {
			fullRan = true
			return full, nil
		}
		t.Fatalf("unexpected system_profiler arguments: %v", arguments)
		return "", nil
	}}
	detection := provider.Probe(context.Background())
	if !plainRan || !fullRan {
		t.Fatalf("plain ran %v, full ran %v, want both (the plain report did not state Metal support)", plainRan, fullRan)
	}
	if detection.Overall != DetectionStatusPartiallyCapable {
		t.Fatalf("overall = %q, want the full-detail retry's answer (partially_capable)", detection.Overall)
	}
	if len(detection.ProbeEvidence) != 2 {
		t.Fatalf("probe evidence = %d entries, want both reads recorded", len(detection.ProbeEvidence))
	}
	if detection.ProbeEvidence[1].Probe != "/usr/sbin/system_profiler SPDisplaysDataType -json -detailLevel full" {
		t.Fatalf("evidence[1].probe = %q", detection.ProbeEvidence[1].Probe)
	}
}

// The Metal answer is read from the Apple GPU's own entry, never from a
// sibling entry: an Intel Mac with an AMD card reports the AMD entry's
// Metal support too, and that entry's answer is that vendor's business.
func TestMetalSupportIsReadFromTheAppleEntryOnly(t *testing.T) {
	report := `{"SPDisplaysDataType":[` +
		`{"_name":"spdisplays_gpu","spdisplays_chipset-model":"AMD Radeon Pro 5300M","spdisplays_vendor":"sppci_vendor_amd","spdisplays_metal":"spdisplays_metal3"},` +
		`{"_name":"spdisplays_gpu","spdisplays_chipset-model":"Intel UHD Graphics 630","spdisplays_vendor":"sppci_vendor_intel","spdisplays_metal":"spdisplays_notsupported"}` +
		`]}`
	detection := appleDetectionWithReport(t, report)
	if detection.Overall != DetectionStatusNotPresent {
		t.Fatalf("overall = %q, want not_present (no Apple GPU entry exists in this report)", detection.Overall)
	}
}

// A future spelling still answers through the tolerance match: a key
// holding "mtl" or "metal" that the inventory has not met yet is read
// with the same value vocabulary.
func TestMetalSupportAnswersAFutureKeySpellingThroughTolerance(t *testing.T) {
	detection := appleDetectionWithReport(t, appleReport(`"spdisplays_mtl_support_future":"spdisplays_metal4"`))
	if detection.Overall != DetectionStatusPartiallyCapable {
		t.Fatalf("overall = %q, want the tolerance match to answer (partially_capable)", detection.Overall)
	}
}

// The evidence rule: the detection always carries what the node ran and
// what came back, on the failing paths too — a reporter that fails records
// its failure, never an empty story.
func TestAppleMetalEvidenceIsRecordedOnEveryPath(t *testing.T) {
	t.Run("the reporter fails", func(t *testing.T) {
		provider := &AppleMetalProvider{systemProfiler: func(arguments ...string) (string, error) {
			return "system_profiler: unable to collect data", context.DeadlineExceeded
		}}
		detection := provider.Probe(context.Background())
		if detection.Overall != DetectionStatusNotPresent {
			t.Fatalf("overall = %q, want not_present (the reporter failed)", detection.Overall)
		}
		if len(detection.ProbeEvidence) != 1 {
			t.Fatalf("probe evidence = %d entries, want the failed run recorded", len(detection.ProbeEvidence))
		}
		entry := detection.ProbeEvidence[0]
		if entry.Probe != "/usr/sbin/system_profiler SPDisplaysDataType -json" {
			t.Fatalf("evidence.probe = %q", entry.Probe)
		}
		if entry.Output != "system_profiler: unable to collect data" {
			t.Fatalf("evidence.output = %q, want what the failing reporter printed", entry.Output)
		}
		if entry.Error == "" {
			t.Fatal("evidence.error is empty, want the reporter's failure text")
		}
	})

	t.Run("the hardware is usable", func(t *testing.T) {
		detection := appleDetectionWithReport(t, appleReport(`"spdisplays_mtlgpufamilysupport":"spdisplays_metal4"`))
		if len(detection.ProbeEvidence) != 1 {
			t.Fatalf("probe evidence = %d entries, want the successful run recorded", len(detection.ProbeEvidence))
		}
		if detection.ProbeEvidence[0].Output == "" || detection.ProbeEvidence[0].Error != "" {
			t.Fatalf("evidence = %+v, want the raw report and no error", detection.ProbeEvidence[0])
		}
		if !strings.Contains(detection.ProbeEvidence[0].Output, `"spdisplays_mtlgpufamilysupport":"spdisplays_metal4"`) {
			t.Fatalf("evidence.output = %q, want the raw report the node read", detection.ProbeEvidence[0].Output)
		}
	})
}

// The evidence is bounded and redacted by the shared capture rule, so a
// pathological report cannot bloat the detection.
func TestAppleMetalEvidenceIsBounded(t *testing.T) {
	huge := appleReport(`"spdisplays_mtlgpufamilysupport":"spdisplays_metal4","spdisplays_padding":"` +
		strings.Repeat("x", probeevidence.OutputLimit+4096) + `"`)
	detection := appleDetectionWithReport(t, huge)
	if len(detection.ProbeEvidence) != 1 {
		t.Fatalf("probe evidence = %d entries", len(detection.ProbeEvidence))
	}
	if length := len([]rune(detection.ProbeEvidence[0].Output)); length > probeevidence.OutputLimit {
		t.Fatalf("evidence output = %d runes, want at most %d", length, probeevidence.OutputLimit)
	}
}
