// Package enginemetrics reads the speculative decoding counters an engine
// publishes on its Prometheus endpoint (/metrics, next to /v1), so a level
// can report how many drafted tokens the engine accepted inside its window.
//
// Only vLLM publishes them as counters (vllm:spec_decode_num_drafts_total,
// vllm:spec_decode_num_draft_tokens_total,
// vllm:spec_decode_num_accepted_tokens_total), whose difference over a
// window is exact. SGLang publishes its acceptance only as gauges of the most
// recent batch, which no window can be read from, so it is not read. The
// counters count every request the engine served, not only the load
// generator's.
package enginemetrics

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// maxMetricsBytes bounds the /metrics answer read.
const maxMetricsBytes = 16 << 20

const (
	draftsCounter         = "vllm:spec_decode_num_drafts_total"
	draftTokensCounter    = "vllm:spec_decode_num_draft_tokens_total"
	acceptedTokensCounter = "vllm:spec_decode_num_accepted_tokens_total"
)

// DraftCounters are the engine's speculative decoding counters at one moment,
// each summed over its label sets (one per engine of a data-parallel replica).
type DraftCounters struct {
	// Drafts is the verification steps that checked a draft.
	Drafts float64
	// DraftTokens is the tokens the drafter proposed.
	DraftTokens float64
	// AcceptedTokens is the proposed tokens the target model accepted.
	AcceptedTokens float64
}

// Unavailable says why an engine's draft counters cannot be read: the
// engine publishes no /metrics, or publishes it without the counters (no
// speculative decoding, or another engine). It is a state, not a failure.
type Unavailable struct {
	Reason string
}

func (unavailable *Unavailable) Error() string {
	return unavailable.Reason
}

// ReadDraftCounters reads the counters from metricsURL. It answers an
// *Unavailable when the engine does not publish them, and another error when
// the endpoint could not be read.
func ReadDraftCounters(ctx context.Context, client *http.Client, metricsURL, apiKey string) (DraftCounters, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL, nil)
	if err != nil {
		return DraftCounters{}, fmt.Errorf("could not build the request for %s: %w", metricsURL, err)
	}
	if apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return DraftCounters{}, fmt.Errorf("could not read %s: %w", metricsURL, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return DraftCounters{}, &Unavailable{Reason: fmt.Sprintf("%s answered HTTP %s: the engine publishes no Prometheus metrics there", request.URL.Redacted(), response.Status)}
	}
	return parseDraftCounters(io.LimitReader(response.Body, maxMetricsBytes))
}

// parseDraftCounters reads the counters from a Prometheus text exposition.
func parseDraftCounters(exposition io.Reader) (DraftCounters, error) {
	var counters DraftCounters
	found := map[string]bool{}
	scanner := bufio.NewScanner(exposition)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := sample(line)
		if !ok {
			continue
		}
		switch name {
		case draftsCounter:
			counters.Drafts += value
		case draftTokensCounter:
			counters.DraftTokens += value
		case acceptedTokensCounter:
			counters.AcceptedTokens += value
		default:
			continue
		}
		found[name] = true
	}
	if err := scanner.Err(); err != nil {
		return DraftCounters{}, fmt.Errorf("could not read the engine's metrics: %w", err)
	}
	for _, name := range []string{draftsCounter, draftTokensCounter, acceptedTokensCounter} {
		if !found[name] {
			return DraftCounters{}, &Unavailable{Reason: fmt.Sprintf("the engine's metrics have no %s: it runs without speculative decoding, or is not vLLM", name)}
		}
	}
	return counters, nil
}

// sample splits one exposition line into its metric name and value. A
// timestamp after the value is ignored.
func sample(line string) (string, float64, bool) {
	var name, rest string
	if brace := strings.IndexByte(line, '{'); brace >= 0 {
		closing := strings.LastIndexByte(line, '}')
		if closing < brace {
			return "", 0, false
		}
		name, rest = line[:brace], line[closing+1:]
	} else if space := strings.IndexByte(line, ' '); space >= 0 {
		name, rest = line[:space], line[space:]
	} else {
		return "", 0, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", 0, false
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", 0, false
	}
	return name, value, true
}

// Acceptance is the draft acceptance between two readings: the share of
// proposed tokens the target model accepted, and the tokens one verification
// step produced (1 plus the accepted tokens per step). ok is false when no
// draft was checked between the readings.
func Acceptance(before, after DraftCounters) (rate, length float64, ok bool) {
	drafts := after.Drafts - before.Drafts
	proposed := after.DraftTokens - before.DraftTokens
	accepted := after.AcceptedTokens - before.AcceptedTokens
	if drafts <= 0 || proposed <= 0 {
		return 0, 0, false
	}
	return accepted / proposed, 1 + accepted/drafts, true
}
