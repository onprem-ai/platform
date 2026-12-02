package engines

import (
	"context"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
)

func TestEveryNativeEngineIsRegistered(t *testing.T) {
	registered := RegisteredEngines()
	want := []string{
		"INFERENCE_ENGINE_LLAMA_SERVER",
		"INFERENCE_ENGINE_MLX_LM",
		"INFERENCE_ENGINE_OLLAMA",
		"INFERENCE_ENGINE_OMLX",
	}
	if len(registered) != len(want) {
		t.Fatalf("registered engines = %v, want exactly %v", registered, want)
	}
	for index, name := range want {
		if registered[index] != name {
			t.Fatalf("registered engines = %v, want %v", registered, want)
		}
	}
	for _, name := range want {
		provider, err := ProviderForEngine(name)
		if err != nil {
			t.Fatalf("ProviderForEngine(%q) error = %v", name, err)
		}
		if provider.EngineName() != name {
			t.Fatalf("engine name = %q, want %q", provider.EngineName(), name)
		}
	}
}

func TestContainerPathEnginesAreRefusedWithTheReason(t *testing.T) {
	for _, name := range []string{"INFERENCE_ENGINE_VLLM", "INFERENCE_ENGINE_SGLANG"} {
		_, err := ProviderForEngine(name)
		if err == nil {
			t.Fatalf("%s was accepted as a direct-process engine", name)
		}
		// The refusal carries the complete reason: where this engine
		// belongs, and what this node runs instead.
		for _, want := range []string{"Linux datacenter engine", "model container", "plain node processes", "macOS"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s refusal = %q, want it to carry %q", name, err.Error(), want)
			}
		}
	}
}

func TestUnknownEnginesAreRefusedWithTheRegisteredList(t *testing.T) {
	_, err := ProviderForEngine("INFERENCE_ENGINE_UNSPECIFIED")
	if err == nil {
		t.Fatal("an unspecified engine was accepted")
	}
	if !strings.Contains(err.Error(), "INFERENCE_ENGINE_LLAMA_SERVER") {
		t.Fatalf("refusal = %q, want the registered list", err.Error())
	}
}

func TestRegisterRefusesASecondAdapterForOneEngine(t *testing.T) {
	defer func() {
		if recovered := recover(); recovered == nil {
			t.Fatal("registering a second adapter for one engine did not panic")
		}
	}()
	register(&stubAdapter{engineName: "INFERENCE_ENGINE_LLAMA_SERVER"})
}

// stubAdapter is a differently-typed adapter for an already-registered
// engine, which register must refuse.
type stubAdapter struct{ engineName string }

func (s *stubAdapter) EngineName() string { return s.engineName }
func (s *stubAdapter) Discover(ctx context.Context) (discovery.EngineDiscovery, error) {
	return discovery.EngineDiscovery{}, nil
}
func (s *stubAdapter) BuildLaunchArguments(specArgs []string, port uint32, modelWeightPath, version string) []string {
	return nil
}
func (s *stubAdapter) EnvironmentVariables(gpuUUIDs []string) map[string]string { return nil }
