// Package ollama is the Ollama adapter — a DELEGATED HOST RUNTIME, not a
// supervised single-model server: `ollama serve` listens where OLLAMA_HOST
// says and serves nothing until a model is registered through its local
// API, so this adapter both launches the server (the executor supervises
// the process) and registers the node's model (PrepareModel, which the
// executor calls once the port answers).
//
// THE NO-DOWNLOAD RULE. Ollama pulls from its own registry when asked to —
// this adapter never asks. The mapped weight directory must contain
// exactly one GGUF file (Ollama serves GGUF); PrepareModel registers it
// through /api/create from the local file path, which is Ollama's
// documented import route and fetches nothing.
//
// Version awareness, by capability probing: Ollama changed /api/create's
// request shape across releases (older releases took a Modelfile text in
// the "modelfile" field; current releases take structured fields with
// "from"). Rather than guess a cutoff, PrepareModel sends the Modelfile
// shape first — the documented import path — and, when the installed
// version rejects that field, retries with the structured shape and
// remembers which one it speaks. The discovered version string is recorded
// alongside, so an operator can see which shape was chosen for what.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// Provider serves INFERENCE_ENGINE_OLLAMA.
type Provider struct {
	// rememberedCreateShape caches which /api/create request shape the
	// installed Ollama speaks: "modelfile" or "from". Empty means not
	// probed yet.
	rememberedCreateShape string

	mu sync.Mutex
}

// New creates the provider.
func New() *Provider { return &Provider{} }

// EngineName is the contract enum name.
func (p *Provider) EngineName() string { return "INFERENCE_ENGINE_OLLAMA" }

// Discover finds the ollama command and its version, refusing with the
// install step when the command is not there. Every probe is captured as
// evidence, on the refusal path too.
func (p *Provider) Discover(ctx context.Context) (discovery.EngineDiscovery, error) {
	var evidence []probeevidence.Evidence
	path, err := lookPath("ollama")
	evidence = append(evidence, probeevidence.Capture(
		"locate ollama on this machine's PATH", path, err))
	if err != nil {
		return discovery.EngineDiscovery{ProbeEvidence: evidence}, fmt.Errorf("could not find the " +
			"Ollama engine: the ollama command is not on PATH; install Ollama on this node " +
			"(https://ollama.com/download) and put its ollama command on PATH, then run " +
			"`onprem-ai-node doctor` to confirm")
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

// BuildLaunchArguments maps the node's resources into ollama's arguments:
// the serve subcommand, then the spec's own flags. The listen address is
// an environment variable (LaunchEnvironment), not a flag.
func (p *Provider) BuildLaunchArguments(specArgs []string, port uint32, modelWeightPath, version string) []string {
	args := []string{"serve"}
	return append(args, specArgs...)
}

// LaunchEnvironment points ollama serve at the node's assigned loopback
// port: OLLAMA_HOST is how Ollama is told where to listen.
func (p *Provider) LaunchEnvironment(hostAddress string, port uint32) map[string]string {
	return map[string]string{"OLLAMA_HOST": fmt.Sprintf("%s:%d", hostAddress, port)}
}

// EnvironmentVariables returns nil: Ollama needs no GPU-visibility variables.
func (p *Provider) EnvironmentVariables(gpuUUIDs []string) map[string]string { return nil }

// PrepareModel registers the mapped weight directory's single GGUF file
// with the running Ollama server, from the local path only. The model name
// is derived from the directory name so an operator can recognize it.
func (p *Provider) PrepareModel(ctx context.Context, hostAddress string, port uint32, modelWeightPath string) error {
	ggufPath, err := singleGGUF(modelWeightPath)
	if err != nil {
		return err
	}
	modelName := modelNameForDirectory(modelWeightPath)
	baseURL := fmt.Sprintf("http://%s:%d", hostAddress, port)

	p.mu.Lock()
	shape := p.rememberedCreateShape
	p.mu.Unlock()

	if shape == "" || shape == "modelfile" {
		modelfileErr := p.createModel(ctx, baseURL, map[string]any{
			"model":     modelName,
			"modelfile": fmt.Sprintf("FROM %s", ggufPath),
			"stream":    false,
		})
		if modelfileErr == nil {
			p.mu.Lock()
			p.rememberedCreateShape = "modelfile"
			p.mu.Unlock()
			return nil
		}
		if shape == "modelfile" {
			return modelfileErr
		}
		// The installed version may have dropped the modelfile field;
		// probe the structured shape before failing.
		structuredErr := p.createModel(ctx, baseURL, map[string]any{
			"model":  modelName,
			"from":   ggufPath,
			"stream": false,
		})
		if structuredErr == nil {
			p.mu.Lock()
			p.rememberedCreateShape = "from"
			p.mu.Unlock()
			return nil
		}
		return fmt.Errorf(
			"registering the model with Ollama failed with both request shapes this adapter knows: "+
				"Modelfile shape: %s; structured shape: %s",
			modelfileErr.Error(), structuredErr.Error())
	}
	return p.createModel(ctx, baseURL, map[string]any{
		"model":  modelName,
		"from":   ggufPath,
		"stream": false,
	})
}

// createModel posts one /api/create request and reads the response to
// completion, carrying Ollama's complete reason on failure.
func (p *Provider) createModel(ctx context.Context, baseURL string, request map[string]any) error {
	payload, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("could not encode the Ollama create request: %w", err)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/create", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("could not build the Ollama create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	response, err := createHTTPClient().Do(httpRequest)
	if err != nil {
		return fmt.Errorf("the Ollama server did not answer the create request: %w", err)
	}
	// Nothing actionable remains: a read-only handle's close failure has no
	// operator consequence.
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode >= 400 {
		return fmt.Errorf("Ollama /api/create returned HTTP %d: %s", //nolint:staticcheck // the message begins with the engine's proper name ("Ollama"), deliberately capitalized in operator-facing text
			response.StatusCode, strings.TrimSpace(string(body)))
	}
	// The non-streaming response is one status object; the streaming one is
	// a line of status objects. Either way, the last status must say
	// success.
	var status struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(lastJSONLine(body)), &status); err != nil {
		return fmt.Errorf("Ollama /api/create returned a malformed status response: %s", //nolint:staticcheck // the message begins with the engine's proper name ("Ollama"), deliberately capitalized in operator-facing text
			strings.TrimSpace(string(body)))
	}
	if status.Status != "success" {
		return fmt.Errorf("Ollama /api/create ended with status %q: %s", //nolint:staticcheck // the message begins with the engine's proper name ("Ollama"), deliberately capitalized in operator-facing text
			status.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// singleGGUF finds the one GGUF file in the mapped weight directory; Ollama
// serves GGUF, so zero or several is a complete, actionable refusal.
func singleGGUF(modelWeightPath string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(modelWeightPath, "*.gguf"))
	if err != nil {
		return "", fmt.Errorf("could not look for the GGUF file in %q: %w", modelWeightPath, err)
	}
	if len(matches) == 0 {
		return "", fmt.Errorf(
			"the mapped model weight directory %q contains no .gguf file; Ollama serves GGUF models, so this engine cannot serve that directory",
			modelWeightPath)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf(
			"the mapped model weight directory %q contains %d .gguf files (%s); Ollama registers one model per directory, so exactly one file must be present",
			modelWeightPath, len(matches), strings.Join(matches, ", "))
	}
	return matches[0], nil
}

// modelNameForDirectory derives an Ollama-legal model name from the mapped
// directory's name.
func modelNameForDirectory(modelWeightPath string) string {
	base := filepath.Base(filepath.Clean(modelWeightPath))
	sanitized := regexp.MustCompile(`[^a-z0-9.\-]+`).ReplaceAllString(strings.ToLower(base), "-")
	sanitized = strings.Trim(sanitized, "-.")
	if sanitized == "" {
		return "onprem-ai-model"
	}
	return sanitized
}

// lastJSONLine returns the last non-empty line of a streamed response.
func lastJSONLine(body []byte) []byte {
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	for index := len(lines) - 1; index >= 0; index-- {
		if strings.TrimSpace(lines[index]) != "" {
			return []byte(lines[index])
		}
	}
	return body
}

// versionPattern captures the version token after a "version" word, as
// `ollama --version` prints it ("ollama version is 0.x.y"), skipping the
// filler word the CLI inserts ("is").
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
	createHTTPClient = func() *http.Client { return &http.Client{} }
)

// SetSeamsForTest swaps the discovery seams and returns a restore function.
func SetSeamsForTest(look func(name string) (string, error), output func(ctx context.Context, command []string) (string, error)) func() {
	originalLookPath, originalRunOutput := lookPath, runOutput
	lookPath, runOutput = look, output
	return func() { lookPath, runOutput = originalLookPath, originalRunOutput }
}

// SetHTTPClientForTest swaps the API client seam and returns a restore
// function. The client's Transport receives every /api/create request.
func SetHTTPClientForTest(client *http.Client) func() {
	original := createHTTPClient
	createHTTPClient = func() *http.Client { return client }
	return func() { createHTTPClient = original }
}
