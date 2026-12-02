// Package omlx is the oMLX adapter: the oMLX multi-model OpenAI-compatible
// server run as a supervised native process on Apple Silicon.
//
// THE DIRECTORY MAPPING. oMLX discovers models from SUBDIRECTORIES of
// --model-dir (each holding a config.json and safetensors), so this adapter
// maps the PARENT of the node's weight directory: the node's directory is
// one of the subdirectories oMLX finds there. oMLX's LRU-based memory
// management owns how much of what it found stays loaded. The
// --no-hf-cache flag keeps discovery to that local directory only: oMLX
// must not go looking in a Hugging Face cache, and it never downloads —
// the node's model-weight loop is the only thing that fetches weights.
//
// Version awareness: discovery asks `omlx --version` and records what it
// says. The argument layout below matches every oMLX release this adapter
// knows; a release that changes a spelling gets a new row in
// layoutForVersion.
package omlx

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// Provider serves INFERENCE_ENGINE_OMLX.
type Provider struct{}

// New creates the provider.
func New() *Provider { return &Provider{} }

// EngineName is the contract enum name.
func (p *Provider) EngineName() string { return "INFERENCE_ENGINE_OMLX" }

// argumentLayout is one oMLX version's flag spelling.
type argumentLayout struct {
	serveSubcommand string
	modelDirFlag    string
	noHFCacheFlag   string
	hostFlag        string
	portFlag        string
}

// layouts maps a version string to its layout; defaultLayout serves every
// version not listed.
var layouts = map[string]argumentLayout{}

var defaultLayout = argumentLayout{
	serveSubcommand: "serve",
	modelDirFlag:    "--model-dir",
	noHFCacheFlag:   "--no-hf-cache",
	hostFlag:        "--host",
	portFlag:        "--port",
}

func layoutForVersion(version string) argumentLayout {
	if layout, ok := layouts[version]; ok {
		return layout
	}
	return defaultLayout
}

// Discover finds the omlx command and its version, refusing with the
// install step when the command is not there. Every probe is captured as
// evidence, on the refusal path too.
func (p *Provider) Discover(ctx context.Context) (discovery.EngineDiscovery, error) {
	var evidence []probeevidence.Evidence
	path, err := lookPath("omlx")
	evidence = append(evidence, probeevidence.Capture(
		"locate omlx on this machine's PATH", path, err))
	if err != nil {
		return discovery.EngineDiscovery{ProbeEvidence: evidence}, fmt.Errorf("could not find the " +
			"oMLX engine: the omlx command is not on PATH; install oMLX on this node and put " +
			"its omlx command on PATH, then run `onprem-ai-node doctor` to confirm")
	}
	versionOutput, versionErr := runOutput(ctx, []string{path, "--version"})
	evidence = append(evidence, probeevidence.CaptureCommand(
		path+" --version", []byte(versionOutput), versionErr))
	return discovery.EngineDiscovery{
		Command:       []string{path},
		Version:       parseVersion(versionOutput),
		ProbeEvidence: evidence,
	}, nil
}

// BuildLaunchArguments maps the node's resources into omlx serve's flags:
// the weight directory's PARENT as --model-dir (oMLX discovers the node's
// directory as one of its subdirectories), --no-hf-cache to keep discovery
// local, the loopback host, the assigned port, then the spec's own flags.
func (p *Provider) BuildLaunchArguments(specArgs []string, port uint32, modelWeightPath, version string) []string {
	layout := layoutForVersion(version)
	args := []string{
		layout.serveSubcommand,
		layout.modelDirFlag, filepath.Dir(modelWeightPath),
		layout.noHFCacheFlag,
		layout.hostFlag, "127.0.0.1",
		layout.portFlag, fmt.Sprintf("%d", port),
	}
	return append(args, specArgs...)
}

// EnvironmentVariables returns nil: oMLX needs none — Metal is automatic.
func (p *Provider) EnvironmentVariables(gpuUUIDs []string) map[string]string { return nil }

// versionPattern captures the version token after a "version" word
// ("omlx version is 0.9.2"), skipping the filler word.
var versionPattern = regexp.MustCompile(`version\S*[:\s]+(?:is\s+)?(\S+)`)

// parseVersion reads the version out of a --version answer, empty when the
// command does not report one.
func parseVersion(output string) string {
	if match := versionPattern.FindStringSubmatch(output); len(match) > 1 {
		return match[1]
	}
	return ""
}

// The seams, injectable for tests. runOutput returns the combined output
// even on failure — the probe evidence records what a failing command
// printed, never only the fact that it failed — and carries the caller's
// context, so a hung probe dies with it instead of hanging the launch past
// its phase's time.
var (
	lookPath  = exec.LookPath
	runOutput = func(ctx context.Context, command []string) (string, error) {
		output, err := exec.CommandContext(ctx, command[0], command[1:]...).CombinedOutput() //nolint:gosec // the engine launcher builds a fixed command from configured paths (the discovered engine binary and its --version argument), by design
		return string(output), err
	}
)

// SetSeamsForTest swaps the discovery seams and returns a restore function.
func SetSeamsForTest(look func(name string) (string, error), output func(ctx context.Context, command []string) (string, error)) func() {
	originalLookPath, originalRunOutput := lookPath, runOutput
	lookPath, runOutput = look, output
	return func() { lookPath, runOutput = originalLookPath, originalRunOutput }
}
