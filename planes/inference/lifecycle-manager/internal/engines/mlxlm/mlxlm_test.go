package mlxlm

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

// withSeams fixes the discovery seams: python3 found or not, and the import
// probe's outcome — its combined output and whether the import succeeded
// at all (an import that fails is the package's absence).
func withSeams(t *testing.T, pythonFound bool, importOutput string, importErr error) {
	t.Helper()
	restore := SetSeamsForTest(func(name string) (string, error) {
		if name == "python3" && pythonFound {
			return "/usr/bin/python3", nil
		}
		return "", os.ErrNotExist
	}, func(ctx context.Context, command []string) (string, error) {
		return importOutput, importErr
	})
	t.Cleanup(restore)
}

func TestDiscoverReportsTheServerModuleAndPackageVersion(t *testing.T) {
	withSeams(t, true, "0.22.0\n", nil)
	answer, err := New().Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	command, version := answer.Command, answer.Version
	if !reflect.DeepEqual(command, []string{"/usr/bin/python3", "-m", "mlx_lm.server"}) {
		t.Fatalf("command = %v", command)
	}
	if version != "0.22.0" {
		t.Fatalf("version = %q", version)
	}
	if len(answer.ProbeEvidence) != 2 {
		t.Fatalf("probe evidence = %d entries, want 2 (the PATH lookup and the import probe)", len(answer.ProbeEvidence))
	}
	if answer.ProbeEvidence[1].Probe != `/usr/bin/python3 -c "import mlx_lm; print(getattr(mlx_lm, '__version__', ''))"` {
		t.Fatalf("evidence[1].probe = %q", answer.ProbeEvidence[1].Probe)
	}
	if answer.ProbeEvidence[1].Output != "0.22.0\n" {
		t.Fatalf("evidence[1].output = %q", answer.ProbeEvidence[1].Output)
	}
}

// An installed package that reports no version is still installed: the
// engine is detected with an empty version spelling, never refused.
func TestDiscoverAcceptsAnInstalledPackageWithoutAVersion(t *testing.T) {
	withSeams(t, true, "\n", nil)
	answer, err := New().Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	version := answer.Version
	if version != "" {
		t.Fatalf("version = %q, want empty", version)
	}
}

func TestDiscoverRefusesAnAbsentPython(t *testing.T) {
	withSeams(t, false, "", nil)
	_, err := New().Discover(context.Background())
	if err == nil || !strings.Contains(err.Error(), "python3") {
		t.Fatalf("error = %v, want python3 named", err)
	}
}

// python3 present but mlx_lm not importable for it: the engine is NOT
// installed, and Discover says so with the install step instead of letting
// a launch start a python3 that would only die at import.
func TestDiscoverRefusesAnAbsentPackage(t *testing.T) {
	withSeams(t, true, "", errors.New("exit status 1"))
	_, err := New().Discover(context.Background())
	if err == nil {
		t.Fatal("Discover() accepted a python3 whose mlx_lm package is not installed")
	}
	for _, want := range []string{"mlx_lm package is not installed", "pip install mlx-lm"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to carry %q", err, want)
		}
	}
}

func TestBuildLaunchArgumentsUsesTheRelativeModelName(t *testing.T) {
	args := New().BuildLaunchArguments(
		[]string{"--max-token-size", "8192"},
		9123, "/data/model-weights/onprem-ai/model-a", "0.22.0",
	)
	// The model argument is the directory's BASE NAME, never a path a
	// server could resolve elsewhere or a hub id it could download from.
	want := []string{
		"--model", "model-a",
		"--host", "127.0.0.1",
		"--port", "9123",
		"--max-token-size", "8192",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
}

func TestWorkingDirectoryIsTheWeightDirectoryParent(t *testing.T) {
	if got := New().WorkingDirectory("/data/model-weights/onprem-ai/model-a"); got != "/data/model-weights/onprem-ai" {
		t.Fatalf("working directory = %q, want the parent so the relative model name resolves", got)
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
