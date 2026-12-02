// The engine-provider seam: what one direct-process engine looks like to
// the executor, and the registry that maps contract engine names to
// adapters.

package engines

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
)

// EngineProvider is one inference engine the node runs as a direct process.
// Implementations live in their own subpackages (llamacpp, mlxlm, omlx,
// ollama) and are registered in register.go.
type EngineProvider interface {
	// EngineName returns the contract enum name this provider serves, for
	// example "INFERENCE_ENGINE_LLAMA_SERVER".
	EngineName() string

	// Discover finds the engine's launch command on this node and the
	// installed version: the command slice with its fixed prefix arguments
	// (for example ["python3", "-m", "mlx_lm.server"]), and the engine's
	// own version string, empty when the engine does not report one.
	// Adapters pick their argument layout by that version. The answer
	// carries its probe evidence — what the node ran and what came back —
	// on every path, including the refusal.
	Discover(ctx context.Context) (discovery.EngineDiscovery, error)

	// BuildLaunchArguments constructs the engine's full argument list: the
	// node's injected resources (the port, the host, the mapped model-weight
	// path) in the engine's own flag spelling — chosen by the version
	// Discover reported — followed by the spec's args (engine-specific
	// flags from the control plane).
	BuildLaunchArguments(specArgs []string, port uint32, modelWeightPath, version string) []string

	// EnvironmentVariables returns the engine-specific environment. The
	// native engines need no GPU-visibility variables (Apple Metal is used
	// automatically); this hook exists for engines with real requirements.
	EnvironmentVariables(gpuUUIDs []string) map[string]string
}

// workingDirectoryProvider is implemented by engines whose local model path
// must be relative to the process's working directory — mlx_lm.server
// documents local paths that way. The executor launches the process with
// the returned directory; "" keeps the node's own.
type workingDirectoryProvider interface {
	WorkingDirectory(modelWeightPath string) string
}

// launchEnvironmentProvider is implemented by engines configured through
// environment variables rather than flags — Ollama listens where
// OLLAMA_HOST says. The executor merges the result into the launch
// environment.
type launchEnvironmentProvider interface {
	LaunchEnvironment(hostAddress string, port uint32) map[string]string
}

// modelPreparer is implemented by delegated host runtimes that serve
// nothing until a model is registered through their local API after the
// server socket answers — Ollama. The executor waits for the port, then
// calls this; the engine serves the node's mapped weight directory only.
type modelPreparer interface {
	PrepareModel(ctx context.Context, hostAddress string, port uint32, modelWeightPath string) error
}

// registryMutex guards the provider registry.
var registryMutex sync.Mutex

// registry maps contract engine names to their adapters.
var registry = map[string]EngineProvider{}

// register installs one engine adapter. Registering an engine twice with
// different adapters is refused: which adapter serves a contract name is a
// one-answer question.
func register(provider EngineProvider) {
	if provider == nil || provider.EngineName() == "" {
		panic("engines.register: an adapter must carry a non-empty contract engine name")
	}
	registryMutex.Lock()
	defer registryMutex.Unlock()
	name := provider.EngineName()
	if existing, ok := registry[name]; ok && fmt.Sprintf("%T", existing) != fmt.Sprintf("%T", provider) {
		panic(fmt.Sprintf("engines.register: %s already has adapter %T", name, existing))
	}
	registry[name] = provider
}

// RegisteredEngines lists every registered engine name, sorted.
func RegisteredEngines() []string {
	registryMutex.Lock()
	defer registryMutex.Unlock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// directProcessRefusals names the contract engines that are container-path
// engines and must never be launched as native processes. The message is
// the complete reason an operator needs, in operator terms: where this
// engine belongs, and what this node runs instead.
var directProcessRefusals = map[string]string{
	"INFERENCE_ENGINE_VLLM":   "vLLM is a Linux datacenter engine and belongs in a model container on an inference node with GPU containers; this node starts engines as plain node processes, for hosts without GPU containers, chiefly macOS",
	"INFERENCE_ENGINE_SGLANG": "SGLang is a Linux datacenter engine and belongs in a model container on an inference node with GPU containers; this node starts engines as plain node processes, for hosts without GPU containers, chiefly macOS",
}

// AnyRegisteredProvider returns one registered adapter, for callers that
// need an engine handle without an engine identity of their own — the
// adoption path builds an observe-only executor whose provider is never
// consulted: an adopted replica is never launched through it, and a
// restart goes through the ordinary diff with the real spec and its real
// engine. False means no engine is registered at all.
func AnyRegisteredProvider() (EngineProvider, bool) {
	names := RegisteredEngines()
	if len(names) == 0 {
		return nil, false
	}
	registryMutex.Lock()
	provider := registry[names[0]]
	registryMutex.Unlock()
	return provider, true
}

// ProviderForEngine returns the registered adapter for a contract engine
// name. A container-path engine is refused with the reason above — that is
// a design rule, not a missing registration.
func ProviderForEngine(engineName string) (EngineProvider, error) {
	registryMutex.Lock()
	provider, registered := registry[engineName]
	registryMutex.Unlock()
	if registered {
		return provider, nil
	}
	if reason, refused := directProcessRefusals[engineName]; refused {
		return nil, fmt.Errorf("inference engine %s cannot be started as a plain node process on this inference node: %s", engineName, reason)
	}
	registeredEngines := RegisteredEngines()
	return nil, fmt.Errorf("unsupported inference engine %q; the engines this node can start as plain node processes are %v. Choose one of those engines, or deploy this service to an inference node that runs model containers", engineName, registeredEngines)
}
