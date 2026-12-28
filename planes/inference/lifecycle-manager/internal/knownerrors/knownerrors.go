// Package knownerrors is the inference node's copy of the known errors
// (contracts/error-codes/known-errors.yaml): every failure code a replica can
// report, with the evidence its error report carries and the engine log lines
// that decide it. The copy is embedded, so a node always holds the list it was
// built with. contracts/gen/generate.sh known-errors writes the copy; a test
// fails when it differs from the contract.
package knownerrors

import (
	_ "embed"
	"fmt"
	"regexp"
	"slices"

	"go.yaml.in/yaml/v4"
)

// The evidence keys an entry may name. Each is a key of the error report's
// context; the contract file describes what each one holds.
const (
	EngineErrorLine              = "engine_error_line"
	LogOutput                    = "log_output"
	GPUMemoryAtFailure           = "gpu_memory_at_failure"
	OtherReplicasOnGPUsAtFailure = "other_replicas_on_gpus_at_failure"
	EngineCommand                = "engine_command"
	ImageReference               = "image_reference"
	WaitingReplicas              = "waiting_replicas"
	DownloadSource               = "download_source"
	DownloadHTTPResponse         = "download_http_response"
	DownloadProgress             = "download_progress"
	ProxyInUse                   = "proxy_in_use"
	DiskSpace                    = "disk_space"
	LatestCause                  = "latest_cause"
	ImagePullProgress            = "image_pull_progress"
	DockerDiskSpace              = "docker_disk_space"
	RegistrySignIn               = "registry_sign_in"
	GPUMemoryHolders             = "gpu_memory_holders"
	ContainerState               = "container_state"
	ContainerEvents              = "container_events"
	LastStatus                   = "last_status"
	HostMemoryAtFailure          = "host_memory_at_failure"
	PreviousBootKernelLines      = "previous_boot_kernel_lines"
	MachineRestartStreak         = "machine_restart_streak"
	OutOfMemoryKillLines         = "out_of_memory_kill_lines"
	PanicOnOutOfMemory           = "vm_panic_on_oom"
	PreviousProcessLogReadError  = "previous_process_log_read_error"
	classExpected                = "expected"
	classUnexpected              = "unexpected"
)

// evidenceKeys is every key an entry may name, in the contract's order.
var evidenceKeys = []string{
	EngineErrorLine, LogOutput, GPUMemoryAtFailure, OtherReplicasOnGPUsAtFailure,
	EngineCommand, ImageReference,
	WaitingReplicas, DownloadSource, DownloadHTTPResponse, DownloadProgress, ProxyInUse, DiskSpace, LatestCause, ImagePullProgress, DockerDiskSpace, RegistrySignIn, GPUMemoryHolders, ContainerState, ContainerEvents, LastStatus, HostMemoryAtFailure, PreviousBootKernelLines, MachineRestartStreak,
	OutOfMemoryKillLines, PanicOnOutOfMemory, PreviousProcessLogReadError,
}

//go:embed known-errors.yaml
var knownErrorsYAML []byte

// entry is one known error.
type entry struct {
	Code     string
	Headline string
	Class    string
	Evidence []string
	// EngineLogLines are the compiled patterns, in the file's order, of every
	// engine the entry names.
	EngineLogLines []*regexp.Regexp
}

type fileEntry struct {
	Code           string              `yaml:"code"`
	Headline       string              `yaml:"headline"`
	Class          string              `yaml:"class"`
	Evidence       []string            `yaml:"evidence"`
	EngineLogLines map[string][]string `yaml:"engine_log_lines"`
}

type file struct {
	Entries []fileEntry `yaml:"errors"`
}

// entries is the parsed list, in the file's order. A copy that does not parse
// or breaks a rule stops the program at start: it is built in, so no operator
// action could fix it, and a test catches it first.
var entries = mustParse(knownErrorsYAML)

func mustParse(data []byte) []entry {
	parsed, err := parse(data)
	if err != nil {
		panic("knownerrors: the embedded contracts/error-codes/known-errors.yaml is invalid: " + err.Error())
	}
	return parsed
}

func parse(data []byte) ([]entry, error) {
	var document file
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	seen := map[string]bool{}
	parsed := make([]entry, 0, len(document.Entries))
	for _, raw := range document.Entries {
		if raw.Code == "" || raw.Headline == "" {
			return nil, fmt.Errorf("an entry has no code or no headline: %+v", raw)
		}
		if seen[raw.Code] {
			return nil, fmt.Errorf("code %q is listed twice", raw.Code)
		}
		seen[raw.Code] = true
		if raw.Class != classExpected && raw.Class != classUnexpected {
			return nil, fmt.Errorf("code %q has class %q; want expected or unexpected", raw.Code, raw.Class)
		}
		for _, key := range raw.Evidence {
			if !slices.Contains(evidenceKeys, key) {
				return nil, fmt.Errorf("code %q names evidence %q, which is not an evidence key", raw.Code, key)
			}
		}
		entry := entry{Code: raw.Code, Headline: raw.Headline, Class: raw.Class, Evidence: raw.Evidence}
		engines := make([]string, 0, len(raw.EngineLogLines))
		for engine := range raw.EngineLogLines {
			engines = append(engines, engine)
		}
		slices.Sort(engines)
		for _, engine := range engines {
			for _, pattern := range raw.EngineLogLines[engine] {
				compiled, err := regexp.Compile(pattern)
				if err != nil {
					return nil, fmt.Errorf("code %q, engine %q: pattern %q does not compile: %w", raw.Code, engine, pattern, err)
				}
				entry.EngineLogLines = append(entry.EngineLogLines, compiled)
			}
		}
		parsed = append(parsed, entry)
	}
	return parsed, nil
}

// lookup is the entry for a code; ok is false for a code the list does not
// hold.
func lookup(code string) (found entry, ok bool) {
	for _, candidate := range entries {
		if candidate.Code == code {
			return candidate, true
		}
	}
	return entry{}, false
}

// Evidence is the evidence keys a code's error report carries; known is false
// for a code the list does not hold.
func Evidence(code string) (keys []string, known bool) {
	found, ok := lookup(code)
	if !ok {
		return nil, false
	}
	return slices.Clone(found.Evidence), true
}

// CodeForStartLog is the code a start failure reports when its engine's log
// matches an entry's engine log lines: entries in the file's order, the first
// match wins. ok is false when no line matches; the failure then keeps its own
// code.
func CodeForStartLog(logText string) (code string, ok bool) {
	for _, entry := range entries {
		for _, pattern := range entry.EngineLogLines {
			if pattern.MatchString(logText) {
				return entry.Code, true
			}
		}
	}
	return "", false
}
