package enginetokens

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

func requireCount(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got != want {
		if got == nil {
			t.Fatalf("%s is absent, want %v", name, want)
		}
		t.Fatalf("%s = %v, want %v", name, *got, want)
	}
}

func parse(t *testing.T, exposition string) Counts {
	t.Helper()
	counts, err := parseCounts(strings.NewReader(exposition))
	if err != nil {
		t.Fatalf("parseCounts() error = %v", err)
	}
	return counts
}

// Hits of an external cache tier are prompt tokens the engine did not
// compute, the same as its own hits, and every data-parallel engine counts
// for itself.
func TestVLLMPromptTokensAreSplitIntoComputedAndCached(t *testing.T) {
	counts := parse(t, `# TYPE vllm:prefix_cache_queries_total counter
vllm:prefix_cache_queries_total{engine="0",model_name="m"} 1000.0
vllm:prefix_cache_queries_total{engine="1",model_name="m"} 500.0
vllm:prefix_cache_hits_total{engine="0",model_name="m"} 600.0
vllm:prefix_cache_hits_total{engine="1",model_name="m"} 100.0
vllm:external_prefix_cache_hits_total{engine="0",model_name="m"} 50.0
vllm:prompt_tokens_total{engine="0",model_name="m"} 990.0
vllm:generation_tokens_total{engine="0",model_name="m"} 1.5e+03
`)
	requireCount(t, "PromptCached", counts.PromptCached, 750)
	requireCount(t, "PromptComputed", counts.PromptComputed, 750)
	requireCount(t, "Generated", counts.Generated, 1500)
}

// With prefix caching off, vLLM looks nothing up: its lookup counter stays
// zero while prompts run, and every prompt token is computed.
func TestVLLMWithoutPrefixCachingComputesEveryPromptToken(t *testing.T) {
	counts := parse(t, `vllm:prefix_cache_queries_total{engine="0"} 0.0
vllm:prefix_cache_hits_total{engine="0"} 0.0
vllm:prompt_tokens_total{engine="0"} 985016.0
`)
	requireCount(t, "PromptCached", counts.PromptCached, 0)
	requireCount(t, "PromptComputed", counts.PromptComputed, 985016)
}

// Every rank of one tensor-parallel group states the same tokens, so only
// the first rank counts; data-parallel ranks serve different requests.
func TestSGLangPromptTokensAreSplitIntoComputedAndCached(t *testing.T) {
	counts := parse(t, `sglang:prefill_effective_tokens_total{dp_rank="0",mode="input",tp_rank="0"} 300.0
sglang:prefill_effective_tokens_total{dp_rank="0",mode="input",tp_rank="1"} 300.0
sglang:prefill_effective_tokens_total{dp_rank="1",mode="input",tp_rank="0"} 100.0
sglang:prefill_effective_tokens_total{dp_rank="0",mode="device_hit",tp_rank="0"} 700.0
sglang:prefill_effective_tokens_total{dp_rank="0",mode="host_hit",tp_rank="0"} 20.0
sglang:prefill_effective_tokens_total{dp_rank="0",mode="storage_hit",tp_rank="0"} 3.0
sglang:realtime_tokens_total{dp_rank="0",mode="prefill_compute",tp_rank="0"} 400.0
sglang:realtime_tokens_total{dp_rank="0",mode="decode",tp_rank="0"} 42.0
`)
	requireCount(t, "PromptCached", counts.PromptCached, 723)
	requireCount(t, "PromptComputed", counts.PromptComputed, 400)
	requireCount(t, "Generated", counts.Generated, 42)
}

// An SGLang that does not state the effective counter states the same split in
// its realtime counter (the lines are a 0.5.17 engine's own).
func TestSGLangWithoutTheEffectiveCounterStatesTheSplitInTheRealtimeOne(t *testing.T) {
	counts := parse(t, `sglang:realtime_tokens_total{engine_type="unified",mode="prefill_compute",model_name="m",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 10801.0
sglang:realtime_tokens_total{engine_type="unified",mode="decode",model_name="m",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 2539.0
sglang:realtime_tokens_total{engine_type="unified",mode="prefill_cache",model_name="m",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 10274.0
`)
	requireCount(t, "PromptCached", counts.PromptCached, 10274)
	requireCount(t, "PromptComputed", counts.PromptComputed, 10801)
	requireCount(t, "Generated", counts.Generated, 2539)
}

// SGLang writes a mode only once it counted something: prompts computed and no
// cache line yet is a cache that answered nothing, which is known.
func TestSGLangBeforeItsFirstCacheHitHasAKnownZero(t *testing.T) {
	counts := parse(t, `sglang:realtime_tokens_total{mode="prefill_compute",tp_rank="0"} 12.0
`)
	requireCount(t, "PromptCached", counts.PromptCached, 0)
	requireCount(t, "PromptComputed", counts.PromptComputed, 12)
}

func TestAnEngineThatStatesNoTokenCountsHasNone(t *testing.T) {
	counts := parse(t, "http_requests_total{handler=\"/v1/embeddings\"} 12.0\nvllm:prefix_cache_queries_total NaN\n")
	if counts.PromptCached != nil || counts.PromptComputed != nil || counts.Generated != nil {
		t.Fatalf("counts = %+v, want every count absent, never zero", counts)
	}
}

func engineAt(replicaID, address string) reconciliation.ReplicaEngineAddress {
	return reconciliation.ReplicaEngineAddress{
		InferenceServiceID: "___probe___service", InferenceServiceReplicaID: replicaID,
		RoutingModelID: "___probe___model", Address: address,
	}
}

func TestAReadReplacesTheReadingsAndDropsAnEngineThatStoppedAnswering(t *testing.T) {
	healthy := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/metrics" || !healthy {
			http.Error(w, "the engine is stopping", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("vllm:prefix_cache_queries_total 10\nvllm:prefix_cache_hits_total 4\n"))
	}))
	defer server.Close()
	var log strings.Builder
	reader := NewReader(func() []reconciliation.ReplicaEngineAddress {
		return []reconciliation.ReplicaEngineAddress{engineAt("___probe___replica", strings.TrimPrefix(server.URL, "http://"))}
	}, slog.New(slog.NewTextHandler(&log, nil)))

	reader.readAll(context.Background())
	readings := reader.Readings()
	if len(readings) != 1 || readings[0].Engine.InferenceServiceReplicaID != "___probe___replica" {
		t.Fatalf("Readings() = %+v, want the one replica", readings)
	}
	requireCount(t, "PromptCached", readings[0].Counts.PromptCached, 4)

	healthy = false
	reader.readAll(context.Background())
	reader.readAll(context.Background())
	if readings := reader.Readings(); len(readings) != 0 {
		t.Fatalf("Readings() = %+v, want none: an old count is not a reading", readings)
	}
	if count := strings.Count(log.String(), "the engine is stopping"); count != 1 {
		t.Fatalf("the failure was logged %d times, want once per streak with the engine's answer:\n%s", count, log.String())
	}
}

// One engine that never answers costs its own reading only, and only until
// the read timeout.
func TestAnEngineThatNeverAnswersDoesNotHoldBackTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := NewReader(func() []reconciliation.ReplicaEngineAddress {
			return []reconciliation.ReplicaEngineAddress{engineAt("a-hanging", "hanging"), engineAt("b-answering", "answering")}
		}, slog.New(slog.DiscardHandler))
		reader.httpClient = &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
			if request.URL.Host == "hanging" {
				<-request.Context().Done()
				return nil, request.Context().Err()
			}
			recorder := httptest.NewRecorder()
			_, _ = recorder.WriteString("vllm:generation_tokens_total 7\n")
			return recorder.Result(), nil
		})}
		reader.readAll(t.Context())
		readings := reader.Readings()
		if len(readings) != 1 || readings[0].Engine.InferenceServiceReplicaID != "b-answering" {
			t.Fatalf("Readings() = %+v, want only the engine that answered", readings)
		}
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (r roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return r(request) }
