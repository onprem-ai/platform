// Package enginemetrics reads what each inference service replica's engine
// states about itself, from the engine's own metrics: the tokens it computed,
// took from its prefix cache and generated, how full its KV cache is and how
// much it holds, the requests it runs and queues, its preemptions, and its
// speculative decoding.
//
// The engine counts every request, also one whose client gave up before the
// answer, which the API gateway cannot count: it learns a request's tokens
// only from a finished answer.
//
// The reads run on their own timer and hold no lock while they wait. An engine
// answers its metrics late when it is busy, and neither the node's metrics
// exposition nor its status observation may wait for that.
package enginemetrics

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

const (
	// readInterval is how often every engine is read: a rate over one minute
	// rests on six reads.
	readInterval = 10 * time.Second
	// readTimeout is how long one engine has to answer; below the interval,
	// so one round is over before the next begins.
	readTimeout = 5 * time.Second
	// maximumExpositionBytes bounds one engine's answer.
	maximumExpositionBytes = 4 << 20
	// maximumErrorAnswerBytes bounds what a refusal's log line quotes.
	maximumErrorAnswerBytes = 300
)

// Figures are what one engine states about itself. A figure the engine does
// not state is nil: absent, never zero. The counts run since the engine
// started.
type Figures struct {
	// PromptComputed and PromptCached add up to every prompt token the
	// engine took in.
	PromptComputed *float64
	PromptCached   *float64
	Generated      *float64

	// KVCacheUtilization is the share of the KV cache in use, 0 to 1.
	KVCacheUtilization    *float64
	KVCacheCapacityTokens *float64

	RequestsRunning *float64
	RequestsWaiting *float64
	// Preemptions counts requests the engine stopped and put back into its
	// queue because its KV cache was full.
	Preemptions *float64

	// DraftTokens are the tokens speculative decoding proposed;
	// AcceptedDraftTokens the ones of them the model accepted.
	DraftTokens         *float64
	AcceptedDraftTokens *float64
}

// Reading is one replica's engine and its last figures.
type Reading struct {
	Engine  reconciliation.ReplicaEngineAddress
	Figures Figures
}

// ReadFailures is how many reads of one replica's engine failed since this
// process first read it.
type ReadFailures struct {
	Engine reconciliation.ReplicaEngineAddress
	Total  uint64
}

// Reader reads the engines on a timer and keeps their last figures.
type Reader struct {
	engines    func() []reconciliation.ReplicaEngineAddress
	httpClient *http.Client
	logger     *slog.Logger

	mu       sync.Mutex
	readings map[string]Reading
	// readFailures holds an entry for every replica of the last round, also
	// one whose reads never failed.
	readFailures map[string]ReadFailures
	// failing holds the replicas whose last read failed, so a streak of
	// failures is logged once.
	failing map[string]bool
}

// NewReader creates a reader of the engines the given getter names.
func NewReader(engines func() []reconciliation.ReplicaEngineAddress, logger *slog.Logger) *Reader {
	return &Reader{engines: engines, httpClient: &http.Client{}, logger: logger}
}

// Run reads every engine now and then once per interval, until ctx ends.
func (r *Reader) Run(ctx context.Context) {
	ticker := time.NewTicker(readInterval)
	defer ticker.Stop()
	for {
		r.readAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Readings returns the last round's readings, sorted by replica so an
// exposition built from them is byte-stable. An engine that did not answer
// that round is absent: its last figures are no longer a reading.
func (r *Reader) Readings() []Reading {
	r.mu.Lock()
	defer r.mu.Unlock()
	return sortedByReplica(r.readings)
}

// ReadFailures returns the failed reads of every replica of the last round,
// sorted by replica.
func (r *Reader) ReadFailures() []ReadFailures {
	r.mu.Lock()
	defer r.mu.Unlock()
	return sortedByReplica(r.readFailures)
}

func sortedByReplica[V any](byReplica map[string]V) []V {
	values := make([]V, 0, len(byReplica))
	for _, replicaID := range slices.Sorted(maps.Keys(byReplica)) {
		values = append(values, byReplica[replicaID])
	}
	return values
}

// readAll reads every engine at the same time and keeps what answered. Every
// result is wanted, so a failed read cancels no other (errgroup would).
func (r *Reader) readAll(ctx context.Context) {
	engines := r.engines()
	figures := make([]Figures, len(engines))
	failures := make([]error, len(engines))
	var waitGroup sync.WaitGroup
	for index, engine := range engines {
		waitGroup.Go(func() { figures[index], failures[index] = r.read(ctx, engine.Address) })
	}
	waitGroup.Wait()
	if ctx.Err() != nil {
		return
	}

	readings := make(map[string]Reading, len(engines))
	readFailures := make(map[string]ReadFailures, len(engines))
	failing := map[string]bool{}
	for index, engine := range engines {
		replicaID := engine.InferenceServiceReplicaID
		failed := ReadFailures{Engine: engine, Total: r.readFailures[replicaID].Total}
		if failures[index] == nil {
			readings[replicaID] = Reading{Engine: engine, Figures: figures[index]}
			readFailures[replicaID] = failed
			continue
		}
		failed.Total++
		readFailures[replicaID] = failed
		failing[replicaID] = true
		if !r.failing[replicaID] {
			r.logger.Warn("could not read the engine's metrics; its figures are missing from the metrics until a read succeeds",
				"replica_id", replicaID, "routing_model_id", engine.RoutingModelID,
				"error", redaction.RedactSensitiveText(failures[index].Error(), 1000))
		}
	}
	// Only this function writes the maps, and only one round runs at a time.
	r.failing = failing
	r.mu.Lock()
	r.readings = readings
	r.readFailures = readFailures
	r.mu.Unlock()
}

func (r *Reader) read(ctx context.Context, address string) (Figures, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	target := "http://" + address + "/metrics"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return Figures{}, fmt.Errorf("GET %s: %w", target, err)
	}
	response, err := r.httpClient.Do(request)
	if err != nil {
		return Figures{}, err // names the method and the address already
	}
	// Nothing actionable remains: the body is read or abandoned.
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		answer, err := io.ReadAll(io.LimitReader(response.Body, maximumErrorAnswerBytes))
		if err != nil {
			return Figures{}, fmt.Errorf("GET %s returned HTTP %d and its answer could not be read: %w", target, response.StatusCode, err)
		}
		return Figures{}, fmt.Errorf("GET %s returned HTTP %d: %s", target, response.StatusCode, strings.TrimSpace(string(answer)))
	}
	figures, err := parseFigures(io.LimitReader(response.Body, maximumExpositionBytes))
	if err != nil {
		return Figures{}, fmt.Errorf("GET %s: reading the metrics failed: %w", target, err)
	}
	return figures, nil
}

// The families the figures come from, by the engines' own names. The token
// counts run while a request runs. The engines' per-request totals (SGLang's
// prompt_tokens_total, cached_tokens_total and generation_tokens_total) are
// not used: they count a request only when it finishes.
//
//nolint:gosec // G101 reads "tokens" as credentials; these are metric names about a language model's tokens
const (
	vllmPromptLookedUp       = "vllm:prefix_cache_queries_total"
	vllmPromptCached         = "vllm:prefix_cache_hits_total"
	vllmPromptCachedExternal = "vllm:external_prefix_cache_hits_total"
	vllmPrompt               = "vllm:prompt_tokens_total"
	vllmGenerated            = "vllm:generation_tokens_total"
	vllmKVCacheUsage         = "vllm:kv_cache_usage_perc"
	// vllmGPUCacheUsage is the name older vLLM releases give the same gauge.
	vllmGPUCacheUsage       = "vllm:gpu_cache_usage_perc"
	vllmCacheConfig         = "vllm:cache_config_info"
	vllmRequestsRunning     = "vllm:num_requests_running"
	vllmRequestsWaiting     = "vllm:num_requests_waiting"
	vllmPreemptions         = "vllm:num_preemptions_total"
	vllmDraftTokens         = "vllm:spec_decode_num_draft_tokens_total"
	vllmAcceptedDraftTokens = "vllm:spec_decode_num_accepted_tokens_total"

	sglangPrefill         = "sglang:prefill_effective_tokens_total"
	sglangRealtime        = "sglang:realtime_tokens_total"
	sglangKVCacheUsage    = "sglang:token_usage"
	sglangKVCacheCapacity = "sglang:max_total_num_tokens"
	sglangRequestsRunning = "sglang:num_running_reqs"
	sglangRequestsWaiting = "sglang:num_queue_reqs"
	sglangPreemptions     = "sglang:num_retracted_requests_total"
)

// samples are one exposition's values of the families above. An engine that
// runs several schedulers (data parallel) states a line for each: a count is
// their sum, and the KV cache's share and size are the first one's.
type samples struct {
	sums   map[string]float64
	firsts map[string]float64
}

// sum returns the sum of the first of the families the engine states.
func (s samples) sum(families ...string) *float64 { return firstStated(s.sums, families) }

// first returns the first line of the first of the families the engine states.
func (s samples) first(families ...string) *float64 { return firstStated(s.firsts, families) }

func firstStated(values map[string]float64, families []string) *float64 {
	for _, family := range families {
		if value, ok := values[family]; ok {
			return &value
		}
	}
	return nil
}

// parseFigures reads one engine's figures from its Prometheus exposition.
func parseFigures(exposition io.Reader) (Figures, error) {
	stated := samples{sums: map[string]float64{}, firsts: map[string]float64{}}
	scanner := bufio.NewScanner(exposition)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		key, value, ok := sampleOf(scanner.Text())
		if !ok {
			continue
		}
		if _, seen := stated.firsts[key]; !seen {
			stated.firsts[key] = value
		}
		stated.sums[key] += value
	}
	if err := scanner.Err(); err != nil {
		return Figures{}, err
	}

	figures := Figures{
		KVCacheUtilization:    stated.first(vllmKVCacheUsage, vllmGPUCacheUsage, sglangKVCacheUsage),
		KVCacheCapacityTokens: stated.first(vllmCacheConfig, sglangKVCacheCapacity),
		RequestsRunning:       stated.sum(vllmRequestsRunning, sglangRequestsRunning),
		RequestsWaiting:       stated.sum(vllmRequestsWaiting, sglangRequestsWaiting),
		Preemptions:           stated.sum(vllmPreemptions, sglangPreemptions),
		// SGLang states no count of drafted or accepted tokens, only a ratio
		// over its last few steps.
		DraftTokens:         stated.sum(vllmDraftTokens),
		AcceptedDraftTokens: stated.sum(vllmAcceptedDraftTokens),
	}
	readTokens(stated, &figures)
	return figures, nil
}

// readTokens fills in the token figures.
func readTokens(stated samples, figures *Figures) {
	sums := stated.sums
	figures.Generated = stated.sum(vllmGenerated)
	if lookedUp := stated.sum(vllmPromptLookedUp); lookedUp != nil {
		cached := sums[vllmPromptCached] + sums[vllmPromptCachedExternal]
		computed := *lookedUp - cached
		if *lookedUp == 0 {
			// With prefix caching off vLLM looks nothing up, and computes
			// every prompt token.
			computed = sums[vllmPrompt]
		}
		figures.PromptCached, figures.PromptComputed = &cached, &computed
	}
	// The effective counter leaves out prompts computed again after the engine
	// interrupted a request. Not every SGLang release states it; the realtime
	// counter's split is the same but for those.
	if input := stated.sum(sglangPrefill + " input"); input != nil {
		cached := sums[sglangPrefill+" device_hit"] + sums[sglangPrefill+" host_hit"] + sums[sglangPrefill+" storage_hit"]
		figures.PromptCached, figures.PromptComputed = &cached, input
	} else if computed := stated.sum(sglangRealtime + " prefill_compute"); computed != nil {
		cached := sums[sglangRealtime+" prefill_cache"]
		figures.PromptCached, figures.PromptComputed = &cached, computed
	}
	if decoded := stated.sum(sglangRealtime + " decode"); decoded != nil {
		figures.Generated = decoded
	}
}

// sampleOf returns the value one exposition line states and its key: the
// family's name, with its mode for a family that has one. ok is false for
// every line the figures do not use.
func sampleOf(line string) (key string, value float64, ok bool) {
	name, rest, labeled := strings.Cut(line, "{")
	labels := ""
	if labeled {
		end := strings.LastIndexByte(rest, '}')
		if end < 0 {
			return "", 0, false
		}
		labels, rest = rest[:end], rest[end+1:]
	} else {
		name, rest, _ = strings.Cut(line, " ")
	}
	// Every rank of one tensor or pipeline parallel group states the same
	// figures: only the first rank's are read.
	for _, rank := range []string{"tp_rank", "pp_rank"} {
		if value := labelValue(labels, rank); value != "" && value != "0" {
			return "", 0, false
		}
	}
	switch name {
	case vllmPromptLookedUp, vllmPromptCached, vllmPromptCachedExternal, vllmPrompt, vllmGenerated,
		vllmKVCacheUsage, vllmGPUCacheUsage, vllmRequestsRunning, vllmRequestsWaiting, vllmPreemptions,
		vllmDraftTokens, vllmAcceptedDraftTokens,
		sglangKVCacheUsage, sglangKVCacheCapacity, sglangRequestsRunning, sglangRequestsWaiting, sglangPreemptions:
		key = name
	case sglangPrefill, sglangRealtime:
		key = name + " " + labelValue(labels, "mode")
	case vllmCacheConfig:
		capacity, stated := vllmCacheCapacity(labels)
		return name, capacity, stated
	default:
		return "", 0, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", 0, false
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return "", 0, false
	}
	return key, value, true
}

// vllmCacheCapacity returns the KV cache's size in tokens from the labels of
// vLLM's cache configuration. The stated size goes first: num_gpu_blocks times
// block_size, all an older vLLM states, is too large for a model whose layers
// keep several caches, which share the blocks. ok is false until vLLM sized
// its cache; num_gpu_blocks is the word None until then.
func vllmCacheCapacity(labels string) (tokens float64, ok bool) {
	blocks, err := strconv.ParseUint(labelValue(labels, "num_gpu_blocks"), 10, 64)
	if err != nil {
		return 0, false
	}
	if size, err := strconv.ParseUint(labelValue(labels, "kv_cache_size_tokens"), 10, 64); err == nil {
		return float64(size), true
	}
	blockSize, err := strconv.ParseUint(labelValue(labels, "block_size"), 10, 64)
	if err != nil {
		return 0, false
	}
	return float64(blocks) * float64(blockSize), true
}

// labelValue returns one label's value, "" when the line has no such label.
// It reads only labels whose values the engine chooses itself (a rank, a
// mode, a cache size), which hold no escaped character.
func labelValue(labels, name string) string {
	_, rest, found := strings.Cut(","+labels, ","+name+`="`)
	if !found {
		return ""
	}
	value, _, _ := strings.Cut(rest, `"`)
	return value
}
