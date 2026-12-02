// Package mlxlm is the MLX-LM adapter: the mlx_lm.server OpenAI-compatible
// server run as a supervised native process on Apple Silicon.
//
// THE NO-DOWNLOAD RULE, AND THE WORKING-DIRECTORY TRICK THAT ENFORCES IT:
// mlx_lm.server downloads from Hugging Face when it is given a repository
// id, and its own documentation says a LOCAL model path must be relative to
// the directory the server was started in. This adapter therefore never
// passes a path mlx_lm could mistake for a repository id: the executor
// launches the process with the mapped weight directory's PARENT as its
// working directory (WorkingDirectory below), and the --model argument is
// the directory's base name alone — always relative, always local, never a
// hub id, so the server can only serve what the node already placed on
// disk.
//
// Version awareness: discovery asks the installed package for its version
// (mlx_lm.__version__); the argument layout below (--model/--host/--port)
// matches every mlx_lm release this adapter knows. A release that changes
// the spelling gets a new row in layoutForVersion.
package mlxlm

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// Provider serves INFERENCE_ENGINE_MLX_LM.
type Provider struct{}

// New creates the provider.
func New() *Provider { return &Provider{} }

// EngineName is the contract enum name.
func (p *Provider) EngineName() string { return "INFERENCE_ENGINE_MLX_LM" }

// argumentLayout is one mlx_lm version's flag spelling.
type argumentLayout struct {
	modelFlag string
	hostFlag  string
	portFlag  string
}

// layouts maps a version string to its layout; defaultLayout serves every
// version not listed.
var layouts = map[string]argumentLayout{}

var defaultLayout = argumentLayout{modelFlag: "--model", hostFlag: "--host", portFlag: "--port"}

func layoutForVersion(version string) argumentLayout {
	if layout, ok := layouts[version]; ok {
		return layout
	}
	return defaultLayout
}

// Discover finds python3 and the mlx_lm package's server module, refusing
// when the package is not importable for that python3: the engine is
// installed only when the interpreter can import it, and a launch without
// it would only die at start — the refusal is the same fact, said before
// the process starts, with the install step. Every probe is captured as
// evidence, on the refusal paths too.
func (p *Provider) Discover(ctx context.Context) (discovery.EngineDiscovery, error) {
	var evidence []probeevidence.Evidence
	path, err := lookPath("python3")
	evidence = append(evidence, probeevidence.Capture(
		"locate python3 on this machine's PATH", path, err))
	if err != nil {
		return discovery.EngineDiscovery{ProbeEvidence: evidence}, fmt.Errorf("could not find the " +
			"MLX-LM engine: python3 is not on PATH; install Python 3 on this node, then run " +
			"`onprem-ai-node doctor` to confirm")
	}
	importOutput, importErr := runOutput(ctx, []string{path, "-c", mlxImportProbeArgument})
	evidence = append(evidence, probeevidence.CaptureCommand(
		mlxImportProbeCommand(path), []byte(importOutput), importErr))
	if importErr != nil {
		return discovery.EngineDiscovery{ProbeEvidence: evidence}, fmt.Errorf("could not find the " +
			"MLX-LM engine: the mlx_lm package is not installed for this python3: install it " +
			"on this node (for example `python3 -m pip install mlx-lm`), then run " +
			"`onprem-ai-node doctor` to confirm")
	}
	return discovery.EngineDiscovery{
		Command:       []string{path, "-m", "mlx_lm.server"},
		Version:       versionPattern.FindString(importOutput),
		ProbeEvidence: evidence,
	}, nil
}

// BuildLaunchArguments maps the node's resources into mlx_lm.server's
// flags: the weight directory's BASE NAME as --model (relative, per the
// working-directory rule in the package comment), the loopback host, the
// assigned port, then the spec's own flags.
func (p *Provider) BuildLaunchArguments(specArgs []string, port uint32, modelWeightPath, version string) []string {
	layout := layoutForVersion(version)
	args := []string{
		layout.modelFlag, filepath.Base(modelWeightPath),
		layout.hostFlag, "127.0.0.1",
		layout.portFlag, fmt.Sprintf("%d", port),
	}
	return append(args, specArgs...)
}

// WorkingDirectory is the mapped weight directory's parent, so the
// relative --model name resolves to the node's directory and nothing else.
func (p *Provider) WorkingDirectory(modelWeightPath string) string {
	return filepath.Dir(modelWeightPath)
}

// EnvironmentVariables returns nil: mlx_lm needs none — Metal is automatic.
func (p *Provider) EnvironmentVariables(gpuUUIDs []string) map[string]string { return nil }

// versionPattern captures a dotted version from the package's report.
var versionPattern = regexp.MustCompile(`[0-9]+[0-9A-Za-z.\-]*`)

// mlxImportProbeArgument is the import-and-version probe the adapter runs
// through the discovered interpreter: an import that fails (a non-zero
// exit) is the package's absence, and an import that prints no version is
// an installed engine that reports none.
const mlxImportProbeArgument = "import mlx_lm; print(getattr(mlx_lm, '__version__', ''))"

// mlxImportProbeCommand renders the import probe's full command line for
// the evidence record, with the -c argument quoted as it is passed.
func mlxImportProbeCommand(python string) string {
	return python + ` -c "` + mlxImportProbeArgument + `"`
}

// The seams, injectable for tests. runOutput returns the combined output
// even on failure — the probe evidence records what a failing command
// printed, never only the fact that it failed — and carries the caller's
// context, so a hung probe dies with it instead of hanging the launch past
// its phase's time.
var (
	lookPath  = exec.LookPath
	runOutput = func(ctx context.Context, command []string) (string, error) {
		output, err := exec.CommandContext(ctx, command[0], command[1:]...).CombinedOutput() //nolint:gosec // the engine launcher builds a fixed command from configured paths (the discovered interpreter and its import probe), by design
		return string(output), err
	}
)

// SetSeamsForTest swaps the discovery seams and returns a restore function.
func SetSeamsForTest(
	look func(name string) (string, error),
	output func(ctx context.Context, command []string) (string, error),
) func() {
	originalLookPath, originalRunOutput := lookPath, runOutput
	lookPath, runOutput = look, output
	return func() { lookPath, runOutput = originalLookPath, originalRunOutput }
}
