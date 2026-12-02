package ladder

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/load-generator/internal/openai"
)

// The calibration's two input lengths, in words: short enough that both fit
// the 512-token context many embedding models have, far enough apart that
// the line through them gives the tokens per word and the fixed tokens every
// input carries (its unique start, the model's special tokens).
const (
	embeddingCalibrationShortWords = 8
	embeddingCalibrationLongWords  = 64
)

// EmbeddingRunner runs one embeddings ladder against one endpoint.
type EmbeddingRunner struct {
	Client  *openai.Client
	Config  EmbeddingConfig
	Emitter *Emitter
	// Progress receives one human line per level; nil discards them.
	Progress io.Writer
}

// EmbeddingStartRecord opens one embeddings workload and repeats every
// setting of it.
type EmbeddingStartRecord struct {
	Type                       string  `json:"type"`
	Endpoint                   string  `json:"endpoint"`
	Workload                   string  `json:"workload"`
	ToolVersion                string  `json:"tool_version"`
	Model                      string  `json:"model"`
	Modality                   string  `json:"modality"`
	InputTokens                int     `json:"input_tokens"`
	InputsPerRequest           int     `json:"inputs_per_request"`
	EncodingFormat             string  `json:"encoding_format"`
	Ladder                     []int   `json:"ladder"`
	MeasureThrough             int     `json:"measure_through"`
	MinRequests                int     `json:"min_requests"`
	PlateauOn                  string  `json:"plateau_on"`
	PlateauGainPercent         float64 `json:"plateau_gain_percent"`
	StopAfterLevelsWithoutGain int     `json:"stop_after_levels_without_gain"`
	// LevelsChosen and RequestsPerLevel: as in StartRecord.
	LevelsChosen     bool `json:"levels_chosen,omitempty"`
	RequestsPerLevel int  `json:"requests_per_level,omitempty"`
}

// EmbeddingCalibrationRecord reports how the engine counts the random-word
// inputs, and the length every measured input is given.
type EmbeddingCalibrationRecord struct {
	Type string `json:"type"`
	// The two calibration inputs, in words and in the engine's tokens.
	ShortWords  int `json:"short_words"`
	ShortTokens int `json:"short_tokens"`
	LongWords   int `json:"long_words"`
	LongTokens  int `json:"long_tokens"`
	// WordsPerInput is the words every measured input is given, and
	// InputTokens what the engine counted for one such input.
	WordsPerInput int `json:"words_per_input"`
	InputTokens   int `json:"input_tokens"`
}

// EmbeddingLevelRecord reports one finished concurrency level of an
// embeddings workload. A figure is null when the level could not measure it
// (a failed level measures none).
type EmbeddingLevelRecord struct {
	Type           string   `json:"type"`
	Concurrency    int      `json:"concurrency"`
	WindowSeconds  *float64 `json:"window_seconds"`
	Requests       int      `json:"requests"`
	RequestsFailed int      `json:"requests_failed"`
	// InputsPerSecond is the inputs of the requests answered inside the
	// window, a batch counted input by input, per second of it.
	InputsPerSecond *float64 `json:"inputs_per_second"`
	// InputTokensPerSecond is those requests' tokens as the engine counted
	// them (usage.prompt_tokens), per second of the window.
	InputTokensPerSecond     *float64 `json:"input_tokens_per_second"`
	RequestLatencySecondsP50 *float64 `json:"request_latency_seconds_p50"`
	RequestLatencySecondsP90 *float64 `json:"request_latency_seconds_p90"`
	RequestLatencySecondsP95 *float64 `json:"request_latency_seconds_p95"`
	DurationSeconds          float64  `json:"duration_seconds"`
	FirstFailure             *string  `json:"first_failure"`
}

// EmbeddingEndRecord closes one embeddings workload.
type EmbeddingEndRecord struct {
	Type               string `json:"type"`
	StopReason         string `json:"stop_reason"`
	PlateauConcurrency *int   `json:"plateau_concurrency"`
	// VectorDimensions is the length of the vectors the engine answered;
	// null when no request was answered.
	VectorDimensions *int `json:"vector_dimensions"`
}

// NotRunRecord says a workload was not measured, and why. It stands in for
// the workload's start to end records.
type NotRunRecord struct {
	Type     string `json:"type"`
	Workload string `json:"workload"`
	Reason   string `json:"reason"`
}

// embeddingLevel is a finished level with the figure the plateau rule reads.
type embeddingLevel struct {
	record          EmbeddingLevelRecord
	inputsPerSecond float64
	failed          bool
}

// embeddingRequest is one embeddings request of a level, as the lane that
// sent it saw it.
type embeddingRequest struct {
	sentAt   time.Time
	endedAt  time.Time
	inputs   int
	tokens   int
	failure  error
	counted  bool
	vectorOf int
}

// Run writes the workload's records: not-run when it cannot run on this
// model; else start, calibration, one per level, and end. A fatal error
// before the first level is returned (the caller writes the error record);
// a request that fails inside a level ends the ladder with stop reason
// request-failed and returns nil. A cancelled ctx ends it with stop reason
// cancelled.
func (runner *EmbeddingRunner) Run(ctx context.Context) error {
	config := runner.Config
	if config.NotRunReason != "" {
		return runner.Emitter.Emit(NotRunRecord{Type: "not-run", Workload: config.Workload, Reason: config.NotRunReason})
	}
	if err := runner.Emitter.Emit(EmbeddingStartRecord{
		Type:                       "start",
		Endpoint:                   EndpointEmbeddings,
		Workload:                   config.Workload,
		ToolVersion:                config.ToolVersion,
		Model:                      config.Model,
		Modality:                   config.Modality,
		InputTokens:                config.InputTokens,
		InputsPerRequest:           config.InputsPerRequest,
		EncodingFormat:             "float",
		Ladder:                     config.Levels,
		MeasureThrough:             config.MeasureThrough,
		MinRequests:                config.MinRequests,
		PlateauOn:                  "inputs_per_second",
		PlateauGainPercent:         config.PlateauGainPercent,
		StopAfterLevelsWithoutGain: config.StopAfterLevelsWithoutGain,
		LevelsChosen:               config.LevelsChosen,
		RequestsPerLevel:           config.RequestsPerLevel,
	}); err != nil {
		return err
	}
	words, dimensions, err := runner.calibrate(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return runner.end(StopCancelled, nil, nil)
		}
		return err
	}
	var levels []embeddingLevel
	levelsWithoutGain := 0
	for _, concurrency := range config.Levels {
		level, levelDimensions, err := runner.measureLevel(ctx, concurrency, words)
		if ctx.Err() != nil {
			return runner.end(StopCancelled, nil, dimensions)
		}
		if err != nil {
			return err
		}
		if levelDimensions != nil {
			dimensions = levelDimensions
		}
		if emitErr := runner.Emitter.Emit(level.record); emitErr != nil {
			return emitErr
		}
		runner.progress(level)
		if level.failed {
			return runner.end(StopRequestFailed, nil, dimensions)
		}
		if config.LevelsChosen {
			continue
		}
		gained := len(levels) == 0 || gainsOver(level.inputsPerSecond, levels, config.PlateauGainPercent)
		levels = append(levels, level)
		if gained {
			levelsWithoutGain = 0
		} else {
			levelsWithoutGain++
		}
		if concurrency < config.MeasureThrough {
			continue
		}
		if levelsWithoutGain >= config.StopAfterLevelsWithoutGain {
			plateau := embeddingPlateau(levels)
			return runner.end(StopPlateau, &plateau, dimensions)
		}
	}
	if config.LevelsChosen {
		return runner.end(StopRequestedLevels, nil, dimensions)
	}
	return runner.end(StopMaxConcurrency, nil, dimensions)
}

func (runner *EmbeddingRunner) end(reason string, plateau, dimensions *int) error {
	return runner.Emitter.Emit(EmbeddingEndRecord{Type: "end", StopReason: reason, PlateauConcurrency: plateau, VectorDimensions: dimensions})
}

func (runner *EmbeddingRunner) progress(level embeddingLevel) {
	if runner.Progress == nil {
		return
	}
	// Progress is for a person watching; a lost line changes no record.
	latency := valueOr(level.record.RequestLatencySecondsP50)
	_, _ = fmt.Fprintf(runner.Progress, "concurrency %d: %.1f inputs/s, request latency p50 %.3f s, %d/%d requests failed\n",
		level.record.Concurrency, level.inputsPerSecond, latency, level.record.RequestsFailed, level.record.Requests)
}

// gainsOver reports whether a rate beats every earlier level's by more than
// the gain percentage.
func gainsOver(rate float64, earlier []embeddingLevel, gainPercent float64) bool {
	best := 0.0
	for _, previous := range earlier {
		best = math.Max(best, previous.inputsPerSecond)
	}
	return rate > best*(1+gainPercent/100)
}

// embeddingPlateau is the lowest level whose inputs per second reaches 95
// percent of the workload's best.
func embeddingPlateau(levels []embeddingLevel) int {
	best := 0.0
	for _, level := range levels {
		best = math.Max(best, level.inputsPerSecond)
	}
	for _, level := range levels {
		if level.inputsPerSecond >= best*plateauShare {
			return level.record.Concurrency
		}
	}
	return levels[len(levels)-1].record.Concurrency
}

// calibrate sizes the inputs in the engine's tokens: two inputs of
// different word counts give the tokens per word and the tokens every input
// carries whatever its length; a third input of the computed word count
// confirms the length the measured inputs have. It answers the words per
// input and the vector length.
func (runner *EmbeddingRunner) calibrate(ctx context.Context) (int, *int, error) {
	count := func(words int) (int, int, error) {
		result, err := runner.embed(ctx, words, 1)
		if err != nil {
			return 0, 0, fmt.Errorf("the calibration request of %d words failed: %w", words, err)
		}
		if !result.UsageReported {
			return 0, 0, errors.New("the calibration request's answer carried no usage.prompt_tokens, so the inputs cannot be sized in the engine's tokens")
		}
		return result.PromptTokens, result.VectorDimensions, nil
	}
	shortTokens, _, err := count(embeddingCalibrationShortWords)
	if err != nil {
		return 0, nil, err
	}
	longTokens, _, err := count(embeddingCalibrationLongWords)
	if err != nil {
		return 0, nil, err
	}
	if longTokens <= shortTokens {
		return 0, nil, fmt.Errorf("the engine counted %d tokens for %d words and %d tokens for %d words, so the inputs cannot be sized in its tokens",
			shortTokens, embeddingCalibrationShortWords, longTokens, embeddingCalibrationLongWords)
	}
	perWord := float64(longTokens-shortTokens) / float64(embeddingCalibrationLongWords-embeddingCalibrationShortWords)
	fixed := float64(shortTokens) - perWord*float64(embeddingCalibrationShortWords)
	words := max(1, int(math.Round((float64(runner.Config.InputTokens)-fixed)/perWord)))
	inputTokens, dimensions, err := count(words)
	if err != nil {
		return 0, nil, err
	}
	if err := runner.Emitter.Emit(EmbeddingCalibrationRecord{
		Type:          "calibration",
		ShortWords:    embeddingCalibrationShortWords,
		ShortTokens:   shortTokens,
		LongWords:     embeddingCalibrationLongWords,
		LongTokens:    longTokens,
		WordsPerInput: words,
		InputTokens:   inputTokens,
	}); err != nil {
		return 0, nil, err
	}
	return words, &dimensions, nil
}

// embed sends one request of `inputs` inputs of `words` random words each.
// Every input starts with text no other input sent, so no cache answers any
// of it.
func (runner *EmbeddingRunner) embed(ctx context.Context, words, inputs int) (openai.EmbeddingsResult, error) {
	texts := make([]string, inputs)
	for index := range texts {
		unique := make([]byte, 8)
		if _, err := rand.Read(unique); err != nil {
			return openai.EmbeddingsResult{}, fmt.Errorf("could not make a unique input start: %w", err)
		}
		texts[index] = hex.EncodeToString(unique) + " " + randomWords(words)
	}
	requestCtx, cancel := context.WithTimeout(ctx, runner.Config.RequestTimeout)
	defer cancel()
	return runner.Client.Embed(requestCtx, openai.EmbeddingsRequest{Model: runner.Config.Model, Inputs: texts})
}

// measureLevel measures one concurrency level at a constant concurrency, as
// the text workloads do (Runner.measureLevel): `concurrency` lanes each send
// a request and the next one the moment it ends; the window starts once
// every lane finished its first request, and the level's sample is the first
// max(MinRequests, 2 x concurrency) requests sent after it. A failed request
// ends the level. It answers the vector length the level's answers had.
func (runner *EmbeddingRunner) measureLevel(ctx context.Context, concurrency, words int) (embeddingLevel, *int, error) {
	config := runner.Config
	started := time.Now()
	sample := sampleSize(config.MinRequests, config.RequestsPerLevel, concurrency)

	var (
		mu           sync.Mutex
		requests     []embeddingRequest
		lanesWarm    = make([]bool, concurrency)
		warmLanes    int
		windowStart  time.Time
		windowEnd    time.Time
		countedSent  int
		countedEnded int
		failed       bool
		firstFailure error
		done         bool
	)
	next := func() (send bool, counted bool) {
		if failed || done {
			return false, false
		}
		if !windowStart.IsZero() && countedSent < sample {
			countedSent++
			return true, true
		}
		return true, false
	}
	// A WaitGroup with lanes, not errgroup: a failure is data, and the other
	// lanes' running requests finish so their figures stay whole.
	var group sync.WaitGroup
	for lane := range concurrency {
		group.Add(1)
		go func() {
			defer group.Done()
			for {
				mu.Lock()
				send, counted := next()
				mu.Unlock()
				if !send || ctx.Err() != nil {
					return
				}
				sentAt := time.Now()
				result, err := runner.embed(ctx, words, config.InputsPerRequest)
				record := embeddingRequest{sentAt: sentAt, inputs: config.InputsPerRequest, counted: counted, failure: err}
				if err == nil && !result.UsageReported {
					record.failure = errors.New("the answer carried no usage.prompt_tokens, so its inputs' tokens cannot be counted")
				}
				if record.failure == nil {
					record.endedAt = result.EndedAt
					record.tokens = result.PromptTokens
					record.vectorOf = result.VectorDimensions
				}
				mu.Lock()
				requests = append(requests, record)
				if record.failure != nil && ctx.Err() == nil {
					if !failed {
						firstFailure = record.failure
					}
					failed = true
				}
				if !lanesWarm[lane] {
					lanesWarm[lane] = true
					warmLanes++
					if warmLanes == concurrency {
						windowStart = time.Now()
					}
				}
				if counted {
					countedEnded++
					if countedEnded == sample {
						done = true
						windowEnd = time.Now()
					}
				}
				mu.Unlock()
			}
		}()
	}
	group.Wait()
	if ctx.Err() != nil {
		return embeddingLevel{}, nil, ctx.Err()
	}

	record := EmbeddingLevelRecord{Type: "level", Concurrency: concurrency}
	var dimensions *int
	for _, request := range requests {
		if request.failure == nil && request.vectorOf > 0 {
			dimensions = ptr(request.vectorOf)
		}
		if !request.counted {
			continue
		}
		record.Requests++
		if request.failure != nil {
			record.RequestsFailed++
		}
	}
	if failed {
		record.RequestsFailed = max(record.RequestsFailed, 1)
		record.FirstFailure = ptr(firstFailure.Error())
	} else {
		figures := computeEmbeddingWindow(requests, windowStart, windowEnd)
		record.WindowSeconds = ptr(math.Round(figures.windowSeconds*100) / 100)
		record.InputsPerSecond = roundTo(figures.inputsPerSecond, 2)
		record.InputTokensPerSecond = roundTo(figures.inputTokensPerSecond, 1)
		record.RequestLatencySecondsP50 = roundTo(figures.latency[0], 4)
		record.RequestLatencySecondsP90 = roundTo(figures.latency[1], 4)
		record.RequestLatencySecondsP95 = roundTo(figures.latency[2], 4)
	}
	record.DurationSeconds = math.Round(time.Since(started).Seconds()*100) / 100
	return embeddingLevel{record: record, inputsPerSecond: valueOr(record.InputsPerSecond), failed: failed}, dimensions, nil
}

type embeddingWindowFigures struct {
	windowSeconds        float64
	inputsPerSecond      *float64
	inputTokensPerSecond *float64
	latency              [3]*float64
}

// computeEmbeddingWindow derives a level's figures from every request it
// sent and its measurement window [start, end). An embeddings answer arrives
// whole, so a request's inputs and tokens count when it is answered: the
// requests answered inside the window, whichever lane sent them and when,
// divided by the window's length. The latencies come from the level's
// sample.
func computeEmbeddingWindow(requests []embeddingRequest, start, end time.Time) embeddingWindowFigures {
	figures := embeddingWindowFigures{}
	length := end.Sub(start).Seconds()
	if length <= 0 {
		return figures
	}
	figures.windowSeconds = length
	inputs, tokens := 0, 0
	var latencies []float64
	for _, request := range requests {
		if request.failure != nil {
			continue
		}
		if !request.endedAt.Before(start) && request.endedAt.Before(end) {
			inputs += request.inputs
			tokens += request.tokens
		}
		if request.counted {
			latencies = append(latencies, request.endedAt.Sub(request.sentAt).Seconds())
		}
	}
	figures.inputsPerSecond = ptr(float64(inputs) / length)
	figures.inputTokensPerSecond = ptr(float64(tokens) / length)
	for index, p := range percentiles {
		figures.latency[index] = nearestRank(latencies, p)
	}
	return figures
}

// IsEmbeddingWorkload reports whether id names an embeddings workload.
func IsEmbeddingWorkload(id string) bool {
	_, ok := EmbeddingWorkloads[strings.TrimSpace(id)]
	return ok
}
