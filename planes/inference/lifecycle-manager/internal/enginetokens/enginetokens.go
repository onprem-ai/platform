// Package enginetokens reads how many tokens each inference service replica's
// engine processed, from the engine's own metrics: the prompt tokens it
// computed, the ones its prefix cache answered, and the tokens it generated.
//
// The engine counts every request, also one whose client gave up before the
// answer, which the API gateway cannot count: it learns a request's tokens
// only from a finished answer.
//
// The reads run on their own timer and hold no lock while they wait. An engine
// answers its metrics late when it is busy, and neither the node's metrics
// exposition nor its status observation may wait for that.
package enginetokens

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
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

// Counts are one engine's token counts since it started. A count the engine
// does not state is nil: absent, never zero.
type Counts struct {
	// PromptComputed and PromptCached add up to every prompt token the
	// engine took in.
	PromptComputed *float64
	PromptCached   *float64
	Generated      *float64
}

// Reading is one replica's engine and its last counts.
type Reading struct {
	Engine reconciliation.ReplicaEngineAddress
	Counts Counts
}

// Reader reads the engines on a timer and keeps their last counts.
type Reader struct {
	engines    func() []reconciliation.ReplicaEngineAddress
	httpClient *http.Client
	logger     *slog.Logger

	mu       sync.Mutex
	readings map[string]Reading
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
// that round is absent: its last counts are no longer a reading.
func (r *Reader) Readings() []Reading {
	r.mu.Lock()
	defer r.mu.Unlock()
	readings := make([]Reading, 0, len(r.readings))
	for _, reading := range r.readings {
		readings = append(readings, reading)
	}
	sort.Slice(readings, func(i, j int) bool {
		return readings[i].Engine.InferenceServiceReplicaID < readings[j].Engine.InferenceServiceReplicaID
	})
	return readings
}

// readAll reads every engine at the same time and keeps what answered. Every
// result is wanted, so a failed read cancels no other (errgroup would).
func (r *Reader) readAll(ctx context.Context) {
	engines := r.engines()
	counts := make([]Counts, len(engines))
	failures := make([]error, len(engines))
	var waitGroup sync.WaitGroup
	for index, engine := range engines {
		waitGroup.Go(func() { counts[index], failures[index] = r.read(ctx, engine.Address) })
	}
	waitGroup.Wait()
	if ctx.Err() != nil {
		return
	}

	readings := make(map[string]Reading, len(engines))
	failing := map[string]bool{}
	for index, engine := range engines {
		replicaID := engine.InferenceServiceReplicaID
		if failures[index] == nil {
			readings[replicaID] = Reading{Engine: engine, Counts: counts[index]}
			continue
		}
		failing[replicaID] = true
		if !r.failing[replicaID] {
			r.logger.Warn("could not read the engine's token counts; they are missing from the metrics until a read succeeds",
				"replica_id", replicaID, "routing_model_id", engine.RoutingModelID,
				"error", redaction.RedactSensitiveText(failures[index].Error(), 1000))
		}
	}
	// Only this function writes both maps, and only one round runs at a time.
	r.failing = failing
	r.mu.Lock()
	r.readings = readings
	r.mu.Unlock()
}

func (r *Reader) read(ctx context.Context, address string) (Counts, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	target := "http://" + address + "/metrics"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return Counts{}, fmt.Errorf("GET %s: %w", target, err)
	}
	response, err := r.httpClient.Do(request)
	if err != nil {
		return Counts{}, err // names the method and the address already
	}
	// Nothing actionable remains: the body is read or abandoned.
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		answer, err := io.ReadAll(io.LimitReader(response.Body, maximumErrorAnswerBytes))
		if err != nil {
			return Counts{}, fmt.Errorf("GET %s returned HTTP %d and its answer could not be read: %w", target, response.StatusCode, err)
		}
		return Counts{}, fmt.Errorf("GET %s returned HTTP %d: %s", target, response.StatusCode, strings.TrimSpace(string(answer)))
	}
	counts, err := parseCounts(io.LimitReader(response.Body, maximumExpositionBytes))
	if err != nil {
		return Counts{}, fmt.Errorf("GET %s: reading the metrics failed: %w", target, err)
	}
	return counts, nil
}

// The families the counts come from. Each is counted while a request runs.
// The engines' per-request totals (SGLang's prompt_tokens_total,
// cached_tokens_total and generation_tokens_total) are not used: they count a
// request only when it finishes.
const (
	vllmPromptLookedUp       = "vllm:prefix_cache_queries_total"
	vllmPromptCached         = "vllm:prefix_cache_hits_total"
	vllmPromptCachedExternal = "vllm:external_prefix_cache_hits_total"
	vllmPrompt               = "vllm:prompt_tokens_total"
	vllmGenerated            = "vllm:generation_tokens_total"
	sglangPrefill            = "sglang:prefill_effective_tokens_total"
	sglangRealtime           = "sglang:realtime_tokens_total"
)

// parseCounts reads one engine's counts from its Prometheus exposition.
func parseCounts(exposition io.Reader) (Counts, error) {
	sums := map[string]float64{}
	scanner := bufio.NewScanner(exposition)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		if key, value, ok := countOf(scanner.Text()); ok {
			sums[key] += value
		}
	}
	if err := scanner.Err(); err != nil {
		return Counts{}, err
	}
	stated := func(key string) *float64 {
		if value, ok := sums[key]; ok {
			return &value
		}
		return nil
	}

	counts := Counts{Generated: stated(vllmGenerated)}
	if lookedUp := stated(vllmPromptLookedUp); lookedUp != nil {
		cached := sums[vllmPromptCached] + sums[vllmPromptCachedExternal]
		computed := *lookedUp - cached
		if *lookedUp == 0 {
			// With prefix caching off vLLM looks nothing up, and computes
			// every prompt token.
			computed = sums[vllmPrompt]
		}
		counts.PromptCached, counts.PromptComputed = &cached, &computed
	}
	// The effective counter leaves out prompts computed again after the engine
	// interrupted a request. Not every SGLang release states it; the realtime
	// counter's split is the same but for those.
	if input := stated(sglangPrefill + " input"); input != nil {
		cached := sums[sglangPrefill+" device_hit"] + sums[sglangPrefill+" host_hit"] + sums[sglangPrefill+" storage_hit"]
		counts.PromptCached, counts.PromptComputed = &cached, input
	} else if computed := stated(sglangRealtime + " prefill_compute"); computed != nil {
		cached := sums[sglangRealtime+" prefill_cache"]
		counts.PromptCached, counts.PromptComputed = &cached, computed
	}
	if decoded := stated(sglangRealtime + " decode"); decoded != nil {
		counts.Generated = decoded
	}
	return counts, nil
}

// countOf returns the sum one exposition line adds to: the family's name,
// with its mode for a family that has one. ok is false for every line the
// counts do not use.
func countOf(line string) (key string, value float64, ok bool) {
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
	switch name {
	case vllmPromptLookedUp, vllmPromptCached, vllmPromptCachedExternal, vllmPrompt, vllmGenerated:
		key = name
	case sglangPrefill, sglangRealtime:
		// Every rank of one tensor or pipeline parallel group states the
		// same tokens: only the first rank's are counted.
		if rank := labelValue(labels, "tp_rank"); rank != "" && rank != "0" {
			return "", 0, false
		}
		if rank := labelValue(labels, "pp_rank"); rank != "" && rank != "0" {
			return "", 0, false
		}
		key = name + " " + labelValue(labels, "mode")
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

// labelValue returns one label's value, "" when the line has no such label.
// It reads only labels whose values the engine chooses itself (a rank, a
// mode), which hold no escaped character.
func labelValue(labels, name string) string {
	_, rest, found := strings.Cut(","+labels, ","+name+`="`)
	if !found {
		return ""
	}
	value, _, _ := strings.Cut(rest, `"`)
	return value
}
