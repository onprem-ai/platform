package ladder

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// StartRecord opens the output and repeats every setting of the run.
type StartRecord struct {
	Type                       string  `json:"type"`
	Endpoint                   string  `json:"endpoint"`
	Workload                   string  `json:"workload,omitempty"`
	ToolVersion                string  `json:"tool_version"`
	Model                      string  `json:"model"`
	PromptTokensTarget         int     `json:"prompt_tokens_target,omitempty"`
	PromptTokensMax            int     `json:"prompt_tokens_max,omitempty"`
	AnswerTokens               int     `json:"answer_tokens"`
	AnswerTokensMin            int     `json:"answer_tokens_min,omitempty"`
	Seed                       int64   `json:"seed,omitempty"`
	IgnoreEOS                  bool    `json:"ignore_eos"`
	Ladder                     []int   `json:"ladder"`
	MeasureThrough             int     `json:"measure_through"`
	MinRequests                int     `json:"min_requests"`
	PlateauOn                  string  `json:"plateau_on"`
	PlateauGainPercent         float64 `json:"plateau_gain_percent"`
	StopAfterLevelsWithoutGain int     `json:"stop_after_levels_without_gain"`
	MaxTTFTP90Seconds          float64 `json:"max_ttft_p90_seconds"`
	// LevelsChosen: the ladder is the run's chosen levels (--concurrency),
	// every one measured, no stop rule but a failed request.
	LevelsChosen bool `json:"levels_chosen,omitempty"`
	// RequestsPerLevel, when set, is every level's sample (--requests-per-level).
	RequestsPerLevel int `json:"requests_per_level,omitempty"`
	// The prompt set of a prompt set workload, absent for the others: its
	// digest, its prompts by kind, their order, and the answer settings.
	// Every request starts with a sentence unique to it in the run and
	// carries a random cache_salt, so no prefix cache answers its prompt.
	PromptsSHA256SumsDigest string         `json:"prompts_sha256sums_digest,omitempty"`
	Prompts                 int            `json:"prompts,omitempty"`
	PromptKinds             map[string]int `json:"prompt_kinds,omitempty"`
	PromptOrderSeed         int64          `json:"prompt_order_seed,omitempty"`
	Temperature             *float64       `json:"temperature,omitempty"`
	TopP                    *float64       `json:"top_p,omitempty"`
}

// PromptSetLevelRecord reports one finished level of a prompt set workload:
// the figures of every text generation level, and what only real prompts
// answered to their natural end can tell. A figure is null when the level
// could not measure it.
type PromptSetLevelRecord struct {
	LevelRecord
	// AnswersTruncated counts the sample's answers that stopped at the answer
	// limit (finish_reason "length").
	AnswersTruncated int `json:"answers_truncated"`
	// PromptsReused counts the sample's prompts the run had sent before: the
	// run sent more requests than the set holds.
	PromptsReused int `json:"prompts_reused"`
	// CompletionTokensPerStreamEvent is the sample's completion tokens per
	// stream event that carried output. An engine streams once per decoding
	// step, so it is about 1 without speculative decoding and about the
	// draft acceptance length with it, whatever the engine.
	CompletionTokensPerStreamEvent *float64 `json:"completion_tokens_per_stream_event"`
	// PromptTokensCached is the sample's prompt tokens the engine answered
	// from its prefix cache, as it reported them
	// (usage.prompt_tokens_details.cached_tokens); null when it reported
	// none. Near 0 shows the cache was bypassed.
	PromptTokensCached *int `json:"prompt_tokens_cached"`
	// DraftAcceptanceRate and DraftAcceptanceLength come from the engine's
	// speculative decoding counters over the window (vLLM): the share of
	// drafted tokens the model accepted, and the tokens one verification
	// step produced. They count every request the engine served in the
	// window. Null with the reason when the engine publishes no counters.
	DraftAcceptanceRate              *float64 `json:"draft_acceptance_rate"`
	DraftAcceptanceLength            *float64 `json:"draft_acceptance_length"`
	DraftAcceptanceUnavailableReason *string  `json:"draft_acceptance_unavailable_reason"`
}

// CalibrationRecord reports how the engine counts the random-word prompt.
type CalibrationRecord struct {
	Type          string  `json:"type"`
	PromptWords   int     `json:"prompt_words"`
	PromptTokens  int     `json:"prompt_tokens"`
	TokensPerWord float64 `json:"tokens_per_word"`
}

// LevelRecord reports one finished concurrency level. Every figure comes from
// the level's measurement window at a constant concurrency; a figure is null
// when the level could not measure it (a failed level measures none).
type LevelRecord struct {
	Type           string   `json:"type"`
	Concurrency    int      `json:"concurrency"`
	WindowSeconds  *float64 `json:"window_seconds"`
	Requests       int      `json:"requests"`
	RequestsFailed int      `json:"requests_failed"`
	// RequestsPerSecond is the requests completed inside the window per
	// second of it.
	RequestsPerSecond *float64 `json:"requests_per_second"`
	// The replica's throughput: tokens processed inside the window per second.
	PrefillTokensPerSecond *float64 `json:"prefill_tokens_per_second"`
	DecodeTokensPerSecond  *float64 `json:"decode_tokens_per_second"`
	// DecodeTokensPerSecondCV is the coefficient of variation of the decode
	// throughput across the window's four quarters: how steady it was.
	DecodeTokensPerSecondCV *float64 `json:"decode_tokens_per_second_cv"`
	// What one user sees, over the level's sample.
	TTFTSecondsP50           *float64 `json:"time_to_first_token_seconds_p50"`
	TTFTSecondsP90           *float64 `json:"time_to_first_token_seconds_p90"`
	TTFTSecondsP95           *float64 `json:"time_to_first_token_seconds_p95"`
	ITLSecondsP50            *float64 `json:"inter_token_latency_seconds_p50"`
	ITLSecondsP90            *float64 `json:"inter_token_latency_seconds_p90"`
	ITLSecondsP95            *float64 `json:"inter_token_latency_seconds_p95"`
	RequestLatencySecondsP50 *float64 `json:"request_latency_seconds_p50"`
	RequestLatencySecondsP90 *float64 `json:"request_latency_seconds_p90"`
	RequestLatencySecondsP95 *float64 `json:"request_latency_seconds_p95"`
	// The lengths actually served, in the engine's tokens.
	PromptTokensMean       *float64 `json:"prompt_tokens_mean"`
	PromptTokensStddev     *float64 `json:"prompt_tokens_stddev"`
	CompletionTokensMean   *float64 `json:"completion_tokens_mean"`
	CompletionTokensStddev *float64 `json:"completion_tokens_stddev"`
	// ShortAnswers counts answers shorter than they asked for. It is null
	// when ignore_eos is off, because the engine may then stop early.
	ShortAnswers    *int    `json:"short_answers"`
	DurationSeconds float64 `json:"duration_seconds"`
	FirstFailure    *string `json:"first_failure"`
}

// EndRecord closes the output.
type EndRecord struct {
	Type               string `json:"type"`
	StopReason         string `json:"stop_reason"`
	PlateauConcurrency *int   `json:"plateau_concurrency"`
}

// ErrorRecord reports a fatal error outside a level; the run ends with it.
type ErrorRecord struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Emitter writes one JSON object per line. Every record is written with one
// Write call, so an unbuffered writer such as os.Stdout delivers it at once.
type Emitter struct {
	mu  sync.Mutex
	out io.Writer
}

// NewEmitter returns an Emitter writing to out.
func NewEmitter(out io.Writer) *Emitter {
	return &Emitter{out: out}
}

// Emit writes record as one JSON line.
func (emitter *Emitter) Emit(record any) error {
	line, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode %T record: %w", record, err)
	}
	line = append(line, '\n')

	emitter.mu.Lock()
	defer emitter.mu.Unlock()
	if _, err := emitter.out.Write(line); err != nil {
		return fmt.Errorf("write %T record: %w", record, err)
	}
	if flusher, ok := emitter.out.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			return fmt.Errorf("flush %T record: %w", record, err)
		}
	}
	return nil
}

// EmitError writes an error record.
func (emitter *Emitter) EmitError(message string) error {
	return emitter.Emit(ErrorRecord{Type: "error", Message: message})
}
