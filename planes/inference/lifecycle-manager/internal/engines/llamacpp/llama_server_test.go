package llamacpp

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
		if name == "llama-server" && found {
			return "/usr/local/bin/llama-server", nil
		}
		return "", os.ErrNotExist
	}, func(ctx context.Context, command []string) (string, error) {
		return versionOutput, nil
	})
	t.Cleanup(restore)
}

func TestDiscoverReportsTheCommandAndVersion(t *testing.T) {
	withSeams(t, true, "version: b4500 (commit abc)")
	answer, err := New().Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	command, version := answer.Command, answer.Version
	if !reflect.DeepEqual(command, []string{"/usr/local/bin/llama-server"}) {
		t.Fatalf("command = %v", command)
	}
	if version != "b4500" {
		t.Fatalf("version = %q, want the b-series token", version)
	}
	if len(answer.ProbeEvidence) != 2 {
		t.Fatalf("probe evidence = %d entries, want 2 (the PATH lookup and the --version run)", len(answer.ProbeEvidence))
	}
	if answer.ProbeEvidence[0].Probe != "locate llama-server on this machine's PATH" {
		t.Fatalf("evidence[0].probe = %q", answer.ProbeEvidence[0].Probe)
	}
	if answer.ProbeEvidence[1].Probe != "/usr/local/bin/llama-server --version" {
		t.Fatalf("evidence[1].probe = %q", answer.ProbeEvidence[1].Probe)
	}
	if answer.ProbeEvidence[1].Output != "version: b4500 (commit abc)" {
		t.Fatalf("evidence[1].output = %q", answer.ProbeEvidence[1].Output)
	}
}

func TestDiscoverReportsNoVersionWhenTheBuildIsSilent(t *testing.T) {
	withSeams(t, true, "")
	answer, err := New().Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	version := answer.Version
	if version != "" {
		t.Fatalf("version = %q, want empty", version)
	}
}

func TestDiscoverRefusesAnAbsentEngine(t *testing.T) {
	withSeams(t, false, "")
	_, err := New().Discover(context.Background())
	if err == nil || !strings.Contains(err.Error(), "llama-server") {
		t.Fatalf("error = %v, want the engine named", err)
	}
}

func TestBuildLaunchArgumentsMapsTheWeightDirectory(t *testing.T) {
	args := New().BuildLaunchArguments(
		[]string{"--ctx-size", "8192"},
		9123, "/data/model-weights/onprem-ai/model-a", "b4500",
	)
	want := []string{
		"-m", "/data/model-weights/onprem-ai/model-a",
		"--host", "127.0.0.1",
		"--port", "9123",
		"--ctx-size", "8192",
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
