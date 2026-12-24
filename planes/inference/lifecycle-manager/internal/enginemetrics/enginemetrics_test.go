package enginemetrics

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

func requireFigure(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got != want {
		if got == nil {
			t.Fatalf("%s is absent, want %v", name, want)
		}
		t.Fatalf("%s = %v, want %v", name, *got, want)
	}
}

func parse(t *testing.T, exposition string) Figures {
	t.Helper()
	figures, err := parseFigures(strings.NewReader(exposition))
	if err != nil {
		t.Fatalf("parseFigures() error = %v", err)
	}
	return figures
}

// Hits of an external cache tier are prompt tokens the engine did not
// compute, the same as its own hits, and every data-parallel engine figures
// for itself.
func TestVLLMPromptTokensAreSplitIntoComputedAndCached(t *testing.T) {
	figures := parse(t, `# TYPE vllm:prefix_cache_queries_total counter
vllm:prefix_cache_queries_total{engine="0",model_name="m"} 1000.0
vllm:prefix_cache_queries_total{engine="1",model_name="m"} 500.0
vllm:prefix_cache_hits_total{engine="0",model_name="m"} 600.0
vllm:prefix_cache_hits_total{engine="1",model_name="m"} 100.0
vllm:external_prefix_cache_hits_total{engine="0",model_name="m"} 50.0
vllm:prompt_tokens_total{engine="0",model_name="m"} 990.0
vllm:generation_tokens_total{engine="0",model_name="m"} 1.5e+03
`)
	requireFigure(t, "PromptCached", figures.PromptCached, 750)
	requireFigure(t, "PromptComputed", figures.PromptComputed, 750)
	requireFigure(t, "Generated", figures.Generated, 1500)
}

// With prefix caching off, vLLM looks nothing up: its lookup counter stays
// zero while prompts run, and every prompt token is computed.
func TestVLLMWithoutPrefixCachingComputesEveryPromptToken(t *testing.T) {
	figures := parse(t, `vllm:prefix_cache_queries_total{engine="0"} 0.0
vllm:prefix_cache_hits_total{engine="0"} 0.0
vllm:prompt_tokens_total{engine="0"} 985016.0
`)
	requireFigure(t, "PromptCached", figures.PromptCached, 0)
	requireFigure(t, "PromptComputed", figures.PromptComputed, 985016)
}

// Every rank of one tensor-parallel group states the same tokens, so only
// the first rank figures; data-parallel ranks serve different requests.
func TestSGLangPromptTokensAreSplitIntoComputedAndCached(t *testing.T) {
	figures := parse(t, `sglang:prefill_effective_tokens_total{dp_rank="0",mode="input",tp_rank="0"} 300.0
sglang:prefill_effective_tokens_total{dp_rank="0",mode="input",tp_rank="1"} 300.0
sglang:prefill_effective_tokens_total{dp_rank="1",mode="input",tp_rank="0"} 100.0
sglang:prefill_effective_tokens_total{dp_rank="0",mode="device_hit",tp_rank="0"} 700.0
sglang:prefill_effective_tokens_total{dp_rank="0",mode="host_hit",tp_rank="0"} 20.0
sglang:prefill_effective_tokens_total{dp_rank="0",mode="storage_hit",tp_rank="0"} 3.0
sglang:realtime_tokens_total{dp_rank="0",mode="prefill_compute",tp_rank="0"} 400.0
sglang:realtime_tokens_total{dp_rank="0",mode="decode",tp_rank="0"} 42.0
`)
	requireFigure(t, "PromptCached", figures.PromptCached, 723)
	requireFigure(t, "PromptComputed", figures.PromptComputed, 400)
	requireFigure(t, "Generated", figures.Generated, 42)
}

// An SGLang that does not state the effective counter states the same split in
// its realtime counter (the lines are a 0.5.17 engine's own).
func TestSGLangWithoutTheEffectiveCounterStatesTheSplitInTheRealtimeOne(t *testing.T) {
	figures := parse(t, `sglang:realtime_tokens_total{engine_type="unified",mode="prefill_compute",model_name="m",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 10801.0
sglang:realtime_tokens_total{engine_type="unified",mode="decode",model_name="m",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 2539.0
sglang:realtime_tokens_total{engine_type="unified",mode="prefill_cache",model_name="m",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 10274.0
`)
	requireFigure(t, "PromptCached", figures.PromptCached, 10274)
	requireFigure(t, "PromptComputed", figures.PromptComputed, 10801)
	requireFigure(t, "Generated", figures.Generated, 2539)
}

// SGLang writes a mode only once it counted something: prompts computed and no
// cache line yet is a cache that answered nothing, which is known.
func TestSGLangBeforeItsFirstCacheHitHasAKnownZero(t *testing.T) {
	figures := parse(t, `sglang:realtime_tokens_total{mode="prefill_compute",tp_rank="0"} 12.0
`)
	requireFigure(t, "PromptCached", figures.PromptCached, 0)
	requireFigure(t, "PromptComputed", figures.PromptComputed, 12)
}

// The lines are a vLLM 0.34 engine's own, two data-parallel engines: the
// request figures add up, the cache's share and size are the first engine's.
func TestVLLMStatesItsKVCacheAndRequestFigures(t *testing.T) {
	figures := parse(t, `vllm:num_requests_running{engine="0",model_name="m"} 3.0
vllm:num_requests_running{engine="1",model_name="m"} 2.0
vllm:num_requests_waiting{engine="0",model_name="m"} 7.0
vllm:num_requests_waiting_by_reason{engine="0",model_name="m",reason="capacity"} 7.0
vllm:kv_cache_usage_perc{engine="0",model_name="m"} 0.25
vllm:kv_cache_usage_perc{engine="1",model_name="m"} 0.75
vllm:num_preemptions_total{engine="0",model_name="m"} 689.0
vllm:num_preemptions_created{engine="0",model_name="m"} 1.7e+09
vllm:spec_decode_num_draft_tokens_total{engine="0",model_name="m"} 700.0
vllm:spec_decode_num_accepted_tokens_total{engine="0",model_name="m"} 400.0
vllm:cache_config_info{block_size="16",cache_dtype="fp8",engine="0",kv_cache_size_tokens="9596",mamba_block_size="None",num_gpu_blocks="32768",num_gpu_blocks_override="None"} 1.0
`)
	requireFigure(t, "RequestsRunning", figures.RequestsRunning, 5)
	requireFigure(t, "RequestsWaiting", figures.RequestsWaiting, 7)
	requireFigure(t, "KVCacheUtilization", figures.KVCacheUtilization, 0.25)
	requireFigure(t, "KVCacheCapacityTokens", figures.KVCacheCapacityTokens, 9596)
	requireFigure(t, "Preemptions", figures.Preemptions, 689)
	requireFigure(t, "DraftTokens", figures.DraftTokens, 700)
	requireFigure(t, "AcceptedDraftTokens", figures.AcceptedDraftTokens, 400)
}

func TestVLLMWithoutAStatedCacheSizeHasItsBlocksTimesTheirSize(t *testing.T) {
	figures := parse(t, `vllm:gpu_cache_usage_perc 0.5
vllm:cache_config_info{block_size="16",num_gpu_blocks="1000"} 1.0
`)
	requireFigure(t, "KVCacheUtilization", figures.KVCacheUtilization, 0.5)
	requireFigure(t, "KVCacheCapacityTokens", figures.KVCacheCapacityTokens, 16000)
}

// Before vLLM profiled its memory it states the word None: no size yet.
func TestVLLMBeforeItSizedItsCacheHasNoCapacity(t *testing.T) {
	figures := parse(t, `vllm:cache_config_info{block_size="16",kv_cache_size_tokens="0",num_gpu_blocks="None"} 1.0
`)
	if figures.KVCacheCapacityTokens != nil {
		t.Fatalf("KVCacheCapacityTokens = %v, want absent", *figures.KVCacheCapacityTokens)
	}
}

func TestSGLangStatesItsKVCacheAndRequestFigures(t *testing.T) {
	figures := parse(t, `sglang:num_running_reqs{model_name="m",tp_rank="0"} 4.0
sglang:num_running_reqs{model_name="m",tp_rank="1"} 4.0
sglang:num_queue_reqs{model_name="m",tp_rank="0"} 1.0
sglang:token_usage{model_name="m",tp_rank="0"} 0.31
sglang:max_total_num_tokens{model_name="m",tp_rank="0"} 120000.0
sglang:num_retracted_requests_total{model_name="m",tp_rank="0"} 2.0
`)
	requireFigure(t, "RequestsRunning", figures.RequestsRunning, 4)
	requireFigure(t, "RequestsWaiting", figures.RequestsWaiting, 1)
	requireFigure(t, "KVCacheUtilization", figures.KVCacheUtilization, 0.31)
	requireFigure(t, "KVCacheCapacityTokens", figures.KVCacheCapacityTokens, 120000)
	requireFigure(t, "Preemptions", figures.Preemptions, 2)
	if figures.DraftTokens != nil || figures.AcceptedDraftTokens != nil {
		t.Fatalf("figures = %+v, want no draft tokens: SGLang states none", figures)
	}
}

func TestAnEngineThatStatesNoFigureHasNone(t *testing.T) {
	figures := parse(t, "http_requests_total{handler=\"/v1/embeddings\"} 12.0\nvllm:prefix_cache_queries_total NaN\n")
	if figures != (Figures{}) {
		t.Fatalf("figures = %+v, want every figure absent, never zero", figures)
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
	requireFigure(t, "PromptCached", readings[0].Figures.PromptCached, 4)

	if failures := reader.ReadFailures(); len(failures) != 1 || failures[0].Total != 0 {
		t.Fatalf("ReadFailures() = %+v, want the replica with none", failures)
	}

	healthy = false
	reader.readAll(context.Background())
	reader.readAll(context.Background())
	if readings := reader.Readings(); len(readings) != 0 {
		t.Fatalf("Readings() = %+v, want none: an old count is not a reading", readings)
	}
	if failures := reader.ReadFailures(); len(failures) != 1 || failures[0].Total != 2 {
		t.Fatalf("ReadFailures() = %+v, want 2 of the one replica", failures)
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

// A replica that left takes its failure count with it.
func TestAReplicaThatLeftHasNoReadFailures(t *testing.T) {
	engines := []reconciliation.ReplicaEngineAddress{engineAt("___probe___replica", "gone")}
	reader := NewReader(func() []reconciliation.ReplicaEngineAddress { return engines }, slog.New(slog.DiscardHandler))
	reader.httpClient = &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
	reader.readAll(t.Context())
	engines = nil
	reader.readAll(t.Context())
	if failures := reader.ReadFailures(); len(failures) != 0 {
		t.Fatalf("ReadFailures() = %+v, want none", failures)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (r roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return r(request) }
