//go:build !windows

// The adoption gate's tests: adoption compares the pid's current start
// identity against the one its row persisted, so a pid the kernel reused
// between the manager's death and its restart is refused as a stranger,
// never adopted as a replica's engine and never signalled at stop.

package engines

import (
	"os"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
)

func TestAdoptionGatesOnTheRecordedStartIdentity(t *testing.T) {
	pid := os.Getpid()
	currentTicks, identityOK := processgroup.Identity(pid)
	if !identityOK {
		t.Fatalf("could not read this test process's start identity, so the gate below cannot be tested against it")
	}

	matching := NewExecutor(DefaultExecutorConfig(), nil, nil)
	if err := matching.Adopt(pid, currentTicks, "this test process"); err != nil {
		t.Errorf("Adopt(pid, matching ticks) = %v, want the adoption", err)
	}

	sentinel := NewExecutor(DefaultExecutorConfig(), nil, nil)
	if err := sentinel.Adopt(pid, 0, "this test process"); err != nil {
		t.Errorf("Adopt(pid, 0) = %v, want the existence-only adoption", err)
	}

	reused := NewExecutor(DefaultExecutorConfig(), nil, nil)
	err := reused.Adopt(pid, currentTicks+1, "this test process")
	if err == nil {
		t.Fatalf("Adopt(pid, differing ticks) = nil, want the reused-pid refusal")
	}
	for _, fragment := range []string{
		"now names a different process than the engine recorded for this replica",
		"the kernel reused the pid after the engine died",
	} {
		if !strings.Contains(err.Error(), fragment) {
			t.Errorf("Adopt(pid, differing ticks) = %q, want it to contain %q", err.Error(), fragment)
		}
	}
}
