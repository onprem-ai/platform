// Package discovery is the engine discovery answer's shape: the launch
// command, the engine's own version spelling, and the probe evidence of
// how both were read — what the node ran and what came back, always,
// including on the refusal paths. It is a leaf beside the engines package
// because the engines package registers the adapters (register.go imports
// them), so the adapters must not import the engines package back; the
// answer's shape is the one thing both sides share.
package discovery

import (
	"strconv"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// EngineDiscovery is one engine's discovery answer.
type EngineDiscovery struct {
	// Command is the launch command slice with its fixed prefix arguments
	// (for example ["python3", "-m", "mlx_lm.server"]).
	Command []string
	// Version is the engine's own version spelling, empty when the engine
	// does not report one.
	Version string
	// ProbeEvidence is what the node ran to find this engine and what came
	// back — one entry per probe, in the order the adapter ran them; it is
	// populated on the refusal paths too.
	ProbeEvidence []probeevidence.Evidence
}

// RefusedError is one engine discovery's refusal with the probe evidence
// that explains it. The adapters return their refusal with the evidence in
// the discovery answer; a launch keeps only the error and drops the answer,
// so the refusal is wrapped here and the evidence rides the error to
// whichever failure surface reports the launch (the error report's
// context), instead of being dropped with the answer at the launch
// boundary.
type RefusedError struct {
	// Refusal is the adapter's refusal itself: the operator-facing text
	// with the install step.
	Refusal error
	// Evidence is what the node probed to find the engine and what came
	// back — one entry per probe, in the order the adapter ran them.
	Evidence []probeevidence.Evidence
}

func (e *RefusedError) Error() string { return e.Refusal.Error() }
func (e *RefusedError) Unwrap() error { return e.Refusal }

// ContextEntries renders the evidence as the failure context's entries:
// one entry per probe, in the order the adapter ran them, each carrying
// what ran and what came back — the transparency record an operator reads
// beside the refusal itself. The entries are keyed by position, because the
// context is a map and the probes are a list.
func (e *RefusedError) ContextEntries() map[string]string {
	entries := make(map[string]string, len(e.Evidence))
	for index, evidence := range e.Evidence {
		entry := evidence.Probe + ": " + evidence.Output
		if evidence.Error != "" {
			entry += " (error: " + evidence.Error + ")"
		}
		entries["probe_evidence_"+strconv.Itoa(index+1)] = entry
	}
	return entries
}
