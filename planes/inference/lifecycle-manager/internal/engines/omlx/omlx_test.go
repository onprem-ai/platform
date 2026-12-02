package omlx

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

func withSeams(t *testing.T, found bool, versionOutput string) {
	t.Helper()
	restore := SetSeamsForTest(func(name string) (string, error) {
		if name == "omlx" && found {
			return "/opt/homebrew/bin/omlx", nil
		}
		return "", os.ErrNotExist
	}, func(ctx context.Context, command []string) (string, error) {
		return versionOutput, nil
	})
	t.Cleanup(restore)
}

func TestDiscoverReportsTheCommandAndVersion(t *testing.T) {
	withSeams(t, true, "omlx version is 0.9.2")
	answer, err := New().Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	command, version := answer.Command, answer.Version
	if !reflect.DeepEqual(command, []string{"/opt/homebrew/bin/omlx"}) {
		t.Fatalf("command = %v", command)
	}
	if version != "0.9.2" {
		t.Fatalf("version = %q", version)
	}
	if len(answer.ProbeEvidence) != 2 {
		t.Fatalf("probe evidence = %d entries, want 2 (the PATH lookup and the --version run)", len(answer.ProbeEvidence))
	}
	if answer.ProbeEvidence[1].Probe != "/opt/homebrew/bin/omlx --version" {
		t.Fatalf("evidence[1].probe = %q", answer.ProbeEvidence[1].Probe)
	}
	if answer.ProbeEvidence[1].Output != "omlx version is 0.9.2" {
		t.Fatalf("evidence[1].output = %q", answer.ProbeEvidence[1].Output)
	}
}

func TestDiscoverRefusesAnAbsentEngine(t *testing.T) {
	withSeams(t, false, "")
	_, err := New().Discover(context.Background())
	if err == nil || !strings.Contains(err.Error(), "omlx") {
		t.Fatalf("error = %v, want the engine named", err)
	}
}

func TestBuildLaunchArgumentsMapsTheParentDirectoryAndStaysLocal(t *testing.T) {
	args := New().BuildLaunchArguments(
		[]string{"--memory-guard", "safe"},
		9123, "/data/model-weights/onprem-ai/model-a", "0.9.2",
	)
	want := []string{
		"serve",
		// The PARENT: oMLX discovers models from subdirectories of
		// --model-dir, so the node's directory is one of them.
		"--model-dir", "/data/model-weights/onprem-ai",
		// --no-hf-cache keeps discovery to that local directory: oMLX
		// must not go looking in a Hugging Face cache.
		"--no-hf-cache",
		"--host", "127.0.0.1",
		"--port", "9123",
		"--memory-guard", "safe",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
}

func TestEnvironmentVariablesAreNone(t *testing.T) {
	if env := New().EnvironmentVariables([]string{"GPU-1"}); env != nil {
		t.Fatalf("env = %v, want none (Metal is automatic)", env)
	}
}

// TestTheVersionProbeCarriesTheDiscoveryContext pins the probe's own
// bound: the version subprocess runs under the caller's context, so a
// cancelled discovery never starts it and a hung one dies with the
// context instead of hanging the launch past its phase's time.
func TestTheVersionProbeCarriesTheDiscoveryContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	output, err := runOutput(ctx, []string{os.Args[0], "-test.run=^TestNeverReachedHelper$"})
	if err == nil {
		t.Fatalf("the version probe with a cancelled context ran anyway (output %q)", output)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the version probe with a cancelled context = %v, want the context's own refusal", err)
	}
	if strings.TrimSpace(output) != "" {
		t.Errorf("the version probe with a cancelled context printed %q, want nothing", output)
	}
}
