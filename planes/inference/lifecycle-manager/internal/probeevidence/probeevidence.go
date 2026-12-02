// Package probeevidence is the transparency record of one detection probe:
// what the node ran and what came back. Every detection — every hardware
// provider gate and every engine presence check — carries one entry per
// probe it ran, always, so an operator comparing a verdict against reality
// reads the exact raw answer the node read, never a guess about what some
// command would print.
package probeevidence

import (
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// OutputLimit bounds a probe's captured output. It matches the
// transparency-record bound of docs/architecture/hardware-detection.md (16 KiB): enough for a
// full system_profiler hardware report or an nvidia-smi query answer,
// never an unbounded dump.
const OutputLimit = 16000

// ErrorLimit bounds a probe's failure text. Command failures are short
// ("exit status 1", "permission denied"), and a bounded failure still names
// the refusal.
const ErrorLimit = 2000

// ProbeLimit bounds the probe description: one line naming what ran.
const ProbeLimit = 500

// Evidence is one probe's record. A probe is either a command the node ran
// (the description is its command line) or a read the node made (the kernel's
// PCI device list, a device-node listing — the description says what was
// read).
type Evidence struct {
	// Probe names what ran, as one line: the full command line for a
	// command probe ("/usr/sbin/system_profiler SPDisplaysDataType -json"),
	// or the read described as one line for a list or file probe.
	Probe string
	// Output is what came back — for a command probe its combined stdout
	// and stderr — redacted and bounded.
	Output string
	// Error is the probe's own failure text (the exit error, the permission
	// refusal); empty when the probe succeeded. A failed probe still carries
	// whatever it managed to print in Output.
	Error string
}

// Capture records one probe's outcome from its raw answer.
func Capture(probe string, output string, probeErr error) Evidence {
	return Evidence{
		Probe:  redaction.RedactSensitiveDetailLine(probe, ProbeLimit),
		Output: redaction.RedactSensitiveText(output, OutputLimit),
		Error:  errorText(probeErr),
	}
}

// CaptureCommand records one command probe's outcome from its combined
// output bytes.
func CaptureCommand(probe string, output []byte, probeErr error) Evidence {
	return Capture(probe, string(output), probeErr)
}

func errorText(probeErr error) string {
	if probeErr == nil {
		return ""
	}
	return redaction.RedactSensitiveDetailLine(probeErr.Error(), ErrorLimit)
}
