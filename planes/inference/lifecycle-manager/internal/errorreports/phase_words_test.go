package errorreports

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// controlPlanePhaseWordsFile holds PHASE_WORDS, the operator words the
// control plane shows for each replica phase.
var controlPlanePhaseWordsFile = filepath.Join("..", "..", "..", "..", "..",
	"planes", "control", "backend", "control_plane", "replica_deploy_stages.py")

// phaseWordsEntry is one `    NAME: "words",` line of PHASE_WORDS.
var phaseWordsEntry = regexp.MustCompile(`^\s+([A-Z_]+): "([^"]+)",$`)

// TestTheStartingPhaseWordsAreTheControlPlanes: an operator reads one
// phase's words on the Deployments page and in a machine restart's error
// report, so the node uses the control plane's words for every starting
// phase, never words of its own.
func TestTheStartingPhaseWordsAreTheControlPlanes(t *testing.T) {
	source, err := os.ReadFile(controlPlanePhaseWordsFile)
	if err != nil {
		t.Fatal(err)
	}
	_, block, found := strings.Cut(string(source), "PHASE_WORDS: dict[str, str] = {\n")
	if !found {
		t.Fatalf("%s holds no PHASE_WORDS", controlPlanePhaseWordsFile)
	}
	block, _, _ = strings.Cut(block, "\n}")
	controlPlane := map[string]string{}
	for _, line := range strings.Split(block, "\n") {
		match := phaseWordsEntry.FindStringSubmatch(line)
		if match == nil {
			t.Fatalf("PHASE_WORDS line %q is not `NAME: \"words\",`; the test reads that shape", line)
		}
		controlPlane[match[1]] = match[2]
	}
	for phase, words := range startingPhaseWords {
		if controlPlane[phase] != words {
			t.Errorf("phase %s: the node says %q, the control plane's PHASE_WORDS %q", phase, words, controlPlane[phase])
		}
	}
}

func TestTheStartingPhasesArePendingUpToModelStarting(t *testing.T) {
	for _, phase := range []string{"PENDING", "DEPENDENCIES_BLOCKED", "DRAINING_VRAM", "MODEL_STARTING"} {
		if !IsStartingPhase(replicaPhasePrefix + phase) {
			t.Fatalf("%s is not a starting phase", phase)
		}
	}
	for _, phase := range []string{"READY", "FAILED", "STOPPING", "STOPPED", "UNSPECIFIED"} {
		if IsStartingPhase(replicaPhasePrefix + phase) {
			t.Fatalf("%s is a starting phase", phase)
		}
	}
	if IsStartingPhase("PENDING") {
		t.Fatal("a phase without the contract's prefix is a starting phase")
	}
}
