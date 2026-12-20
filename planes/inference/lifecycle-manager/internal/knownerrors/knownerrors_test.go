package knownerrors

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The embedded copy is the contract byte for byte: a change to the contract
// without contracts/gen/generate.sh known-errors fails here.
func TestTheEmbeddedCopyIsTheContract(t *testing.T) {
	contract, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "contracts", "error-codes", "known-errors.yaml"))
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	if !bytes.Equal(contract, knownErrorsYAML) {
		t.Fatal("internal/knownerrors/known-errors.yaml differs from contracts/error-codes/known-errors.yaml; run contracts/gen/generate.sh known-errors")
	}
}

func TestTheListParsesAndHoldsTheReplicaCodes(t *testing.T) {
	for _, code := range []string{
		"inference-service-replica-gpu-out-of-memory",
		"inference-service-replica-engine-log-declared-failure",
		"inference-service-replica-health-check-timeout",
		"gpu-vram-drain-timeout",
	} {
		entry, ok := lookup(code)
		if !ok {
			t.Fatalf("lookup(%q) found nothing", code)
		}
		if entry.Headline == "" {
			t.Fatalf("%q has no headline", code)
		}
	}
	if _, ok := lookup("___probe___-not-a-code"); ok {
		t.Fatal("Lookup found an entry for a code the list does not hold")
	}
}

// Every engine log pattern is pinned by a real line an engine printed, so a
// pattern that stops matching its engine's wording fails here.
func TestEveryEngineLogLineMatchesARealLine(t *testing.T) {
	realLines := map[string]string{
		"vLLM, free memory below the share at start": "ValueError: Free memory on device (12.4/139.8 GiB) on startup is less than desired GPU memory utilization (0.92, 128.6 GiB). Decrease GPU memory utilization or reduce GPU memory used by other processes.",
		"vLLM, no KV cache blocks":                   "ValueError: No available memory for the cache blocks. Try increasing `gpu_memory_utilization`",
		"vLLM, KV cache too large":                   "ValueError: 4.0 GiB KV cache is needed, which is larger than the available KV cache memory (1.2 GiB).",
		"PyTorch allocator":                          "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 20.00 MiB",
		"CUDA runtime":                               "RuntimeError: CUDA error: out of memory",
		"CUDA allocation":                            "RuntimeError: cudaErrorMemoryAllocation",
		"SGLang, mem-fraction-static":                "RuntimeError: Not enough memory. Please try to increase --mem-fraction-static.",
		"SGLang, no memory for the KV cache":         "ValueError: no GPU memory left for the KV cache",
		"SGLang, no memory for the state cache":      "RuntimeError: Not enough GPU memory for hybrid (mamba/linear-attention) state cache.",
	}
	for name, line := range realLines {
		code, ok := CodeForStartLog("loading weights\n" + line)
		if !ok || code != "inference-service-replica-gpu-out-of-memory" {
			t.Errorf("%s: CodeForStartLog = %q, %v; want the out-of-memory code", name, code, ok)
		}
	}
	gpuOutOfMemory, _ := lookup("inference-service-replica-gpu-out-of-memory")
	for _, pattern := range gpuOutOfMemory.EngineLogLines {
		matched := false
		for _, line := range realLines {
			if pattern.MatchString(line) {
				matched = true
			}
		}
		if !matched {
			t.Errorf("pattern %q matches none of the real lines; add the line it was written for", pattern)
		}
	}
}

func TestAStartLogWithoutAKnownLineHasNoCode(t *testing.T) {
	for _, text := range []string{"", "loading weights", "(EngineCore pid=124) ERROR [core.py:1795] EngineCore failed to start."} {
		if code, ok := CodeForStartLog(text); ok {
			t.Fatalf("CodeForStartLog(%q) = %q; want no code", text, code)
		}
	}
}

func TestTheParserRefusesABrokenList(t *testing.T) {
	for name, document := range map[string]string{
		"duplicate code":   "errors:\n- {code: a, headline: A, class: expected}\n- {code: a, headline: A, class: expected}\n",
		"unknown class":    "errors:\n- {code: a, headline: A, class: sometimes}\n",
		"unknown evidence": "errors:\n- {code: a, headline: A, class: expected, evidence: [the_weather]}\n",
		"no headline":      "errors:\n- {code: a, class: expected}\n",
		"bad pattern":      "errors:\n- {code: a, headline: A, class: expected, engine_log_lines: {vllm: ['(']}}\n",
	} {
		if _, err := parse([]byte(document)); err == nil {
			t.Errorf("%s: parse accepted it", name)
		}
	}
}
