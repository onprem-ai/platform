//go:build !windows

// The launch boundary's tests: a discovery refusal's evidence rides the
// error out of the launch (the failure surface that reports the launch
// reads what the node probed and what came back), and a launch that failed
// or was cancelled stops its engine to completion on a fresh context the
// launch's own cancellation cannot cut.

package engines

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// refusingProvider is an engine provider whose discovery refuses with the
// evidence the test names, so a launch through it never spawns anything.
type refusingProvider struct {
	refusal  error
	evidence []probeevidence.Evidence
}

func (p *refusingProvider) EngineName() string { return "INFERENCE_ENGINE_TEST" }

func (p *refusingProvider) Discover(context.Context) (discovery.EngineDiscovery, error) {
	return discovery.EngineDiscovery{ProbeEvidence: p.evidence}, p.refusal
}

func (p *refusingProvider) BuildLaunchArguments(specArgs []string, port uint32, modelWeightPath, version string) []string {
	return specArgs
}

func (p *refusingProvider) EnvironmentVariables(gpuUUIDs []string) map[string]string { return nil }

// TestADiscoveryRefusalsEvidenceRidesTheLaunchError pins the evidence ride:
// a launch keeps only the error (the discovery answer is dropped at the
// launch boundary), so the refusal is wrapped with the evidence it was
// answered with, and the failure surface that reports the launch reads it
// off the error instead of losing it.
func TestADiscoveryRefusalsEvidenceRidesTheLaunchError(t *testing.T) {
	refusal := errors.New("could not find the test engine: the test-engine command is not on PATH")
	evidence := []probeevidence.Evidence{
		{Probe: "locate test-engine on this machine's PATH", Output: "", Error: "not found"},
		{Probe: "test-engine --version", Output: "0.0.0-test", Error: ""},
	}
	executor := NewExecutor(DefaultExecutorConfig(), &refusingProvider{refusal: refusal, evidence: evidence}, nil)

	err := executor.Launch(context.Background(), nil, 0, "", nil, nil)
	if err == nil {
		t.Fatalf("Launch() = nil, want the discovery refusal")
	}
	var refused *discovery.RefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("Launch() = %v, want a discovery refusal carrying its evidence", err)
	}
	if refused.Error() != refusal.Error() {
		t.Errorf("the refused error = %q, want the adapter's refusal %q", refused.Error(), refusal.Error())
	}
	if !errors.Is(err, refusal) {
		t.Errorf("errors.Is(launch error, refusal) = false, want the refusal to unwrap to itself")
	}
	if len(refused.Evidence) != len(evidence) {
		t.Fatalf("the refused error carries %d evidence entries, want %d", len(refused.Evidence), len(evidence))
	}
	entries := refused.ContextEntries()
	want := map[string]string{
		"probe_evidence_1": "locate test-engine on this machine's PATH:  (error: not found)",
		"probe_evidence_2": "test-engine --version: 0.0.0-test",
	}
	for key, value := range want {
		if entries[key] != value {
			t.Errorf("the evidence entry %q = %q, want %q", key, entries[key], value)
		}
	}
}

// slowProvider is an engine provider that launches this test binary as its
// engine: the child ignores SIGTERM and dies only on SIGKILL, which is the
// engine whose failed-launch cleanup must run to its kill. It also prepares
// a model, so the launch waits for the port before it can fail.
type slowProvider struct{}

func (p *slowProvider) EngineName() string { return "INFERENCE_ENGINE_TEST_SLOW" }

func (p *slowProvider) Discover(context.Context) (discovery.EngineDiscovery, error) {
	return discovery.EngineDiscovery{
		Command: []string{os.Args[0]},
		Version: "0.0.0-test",
	}, nil
}

// BuildLaunchArguments rebuilds the engine's fixed prefix (the helper test
// filter) ahead of the spec's arguments, the way every real adapter does:
// the executor keeps only the discovered command's head and takes the rest
// of the command line from here.
func (p *slowProvider) BuildLaunchArguments(specArgs []string, port uint32, modelWeightPath, version string) []string {
	return append([]string{"-test.run=^TestEngineChildThatIgnoresSIGTERM$"}, specArgs...)
}

func (p *slowProvider) EnvironmentVariables(gpuUUIDs []string) map[string]string { return nil }

func (p *slowProvider) PrepareModel(ctx context.Context, hostAddress string, port uint32, modelWeightPath string) error {
	return errors.New("the test engine never gets a model")
}

// TestACancelledLaunchStillStopsItsEngineToCompletion pins the cleanup's
// context: the launch ends cancelled while its engine is settled enough to
// survive SIGTERM, and the stop after it runs on a fresh context the
// cancellation cannot cut, so the engine is killed instead of left running
// with a SIGTERM delivered and no kill behind it.
func TestACancelledLaunchStillStopsItsEngineToCompletion(t *testing.T) {
	config := DefaultExecutorConfig()
	config.StopTimeoutSeconds = 0.5
	config.ModelPrepareTimeoutSeconds = 5
	executor := NewExecutor(config, &slowProvider{}, nil)

	// The cancellation arrives during the model-prepare wait, after the
	// spawned engine has settled its signal disposition, so the cleanup's
	// stop meets a live engine that survives SIGTERM — exactly the engine
	// whose cleanup must run to its kill.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	err := executor.Launch(ctx, nil, 0, "", map[string]string{"TEST_ENGINE_CHILD": "1"}, nil)
	if err == nil {
		t.Fatalf("Launch() = nil, want the failure the cancellation causes")
	}
	testwait.Eventually(t, func() bool { return !executor.Running() },
		"the engine that ignores SIGTERM to be killed by the cancelled launch's cleanup")
	if code := executor.ExitCode(); code == nil {
		t.Fatalf("the engine's exit code was not recorded after the cleanup killed it")
	} else if *code == 0 {
		t.Errorf("the engine's exit code = 0, want a kill's exit")
	}
}

// TestEngineChildThatIgnoresSIGTERM is not a test: it is the engine child
// the launch tests spawn, alive through SIGTERM and dead only on SIGKILL.
// A normal test run skips it.
func TestEngineChildThatIgnoresSIGTERM(t *testing.T) {
	if os.Getenv("TEST_ENGINE_CHILD") != "1" {
		return
	}
	signal.Ignore(syscall.SIGTERM)
	for {
		time.Sleep(time.Hour)
	}
}
