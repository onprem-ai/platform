package ladder

import (
	"context"
	"fmt"
	"io"
	"math"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/load-generator/internal/openai"
)

// OCRRunner runs one OCR ladder against one endpoint.
type OCRRunner struct {
	Client  *openai.Client
	Config  OCRConfig
	Emitter *Emitter
	// Progress receives one human line per level; nil discards them.
	Progress io.Writer
}

// OCRStartRecord opens one OCR workload and repeats every setting of it,
// with the categories the pages are in.
type OCRStartRecord struct {
	Type                       string   `json:"type"`
	Endpoint                   string   `json:"endpoint"`
	Workload                   string   `json:"workload"`
	ToolVersion                string   `json:"tool_version"`
	Model                      string   `json:"model"`
	PagesSHA256SumsDigest      string   `json:"pages_sha256sums_digest"`
	Pages                      int      `json:"pages"`
	PageCategories             []string `json:"page_categories"`
	MaxTokens                  int      `json:"max_tokens"`
	Temperature                float64  `json:"temperature"`
	TopP                       float64  `json:"top_p"`
	PageOrderSeed              int64    `json:"page_order_seed"`
	Ladder                     []int    `json:"ladder"`
	MeasureThrough             int      `json:"measure_through"`
	MinRequests                int      `json:"min_requests"`
	PlateauOn                  string   `json:"plateau_on"`
	PlateauGainPercent         float64  `json:"plateau_gain_percent"`
	StopAfterLevelsWithoutGain int      `json:"stop_after_levels_without_gain"`
	// FullPass: the workload makes a full pass after its ladder.
	FullPass bool `json:"full_pass"`
	// Prompt is the text every request sent after its page image; absent
	// when the run sent the page image alone.
	Prompt string `json:"prompt,omitempty"`
	// LevelsChosen and RequestsPerLevel: as in StartRecord.
	LevelsChosen     bool `json:"levels_chosen,omitempty"`
	RequestsPerLevel int  `json:"requests_per_level,omitempty"`
}

// OCRLevelRecord reports one finished concurrency level of an OCR workload.
// One request is one page. A figure is null when the level could not
// measure it (a failed level measures none).
type OCRLevelRecord struct {
	Type           string   `json:"type"`
	Concurrency    int      `json:"concurrency"`
	WindowSeconds  *float64 `json:"window_seconds"`
	Requests       int      `json:"requests"`
	RequestsFailed int      `json:"requests_failed"`
	// PagesTruncated counts the sample's answers that stopped at the answer
	// limit (finish_reason "length"): finished pages whose text may be cut.
	PagesTruncated int `json:"pages_truncated"`
	// PagesPerMinute is the pages answered inside the window per minute.
	PagesPerMinute *float64 `json:"pages_per_minute"`
	// SecondsPerPage is one page's cost to a caller, from sending it to its
	// whole answer, over the level's sample.
	SecondsPerPageP50 *float64 `json:"seconds_per_page_p50"`
	SecondsPerPageP90 *float64 `json:"seconds_per_page_p90"`
	SecondsPerPageP95 *float64 `json:"seconds_per_page_p95"`
	TTFTSecondsP50    *float64 `json:"time_to_first_token_seconds_p50"`
	TTFTSecondsP95    *float64 `json:"time_to_first_token_seconds_p95"`
	// The lengths served, in the engine's tokens: the prompt is almost all
	// the page image.
	PromptTokensMean     *float64 `json:"prompt_tokens_mean"`
	CompletionTokensMean *float64 `json:"completion_tokens_mean"`
	DurationSeconds      float64  `json:"duration_seconds"`
	FirstFailure         *string  `json:"first_failure"`
}

// ocrLevel is a finished level with the figure the plateau rule reads.
type ocrLevel struct {
	record         OCRLevelRecord
	pagesPerMinute float64
	failed         bool
}

// ocrRequest is one page request of a level, as the lane that sent it saw it.
type ocrRequest struct {
	sentAt    time.Time
	firstAt   time.Time
	endedAt   time.Time
	prompt    int
	answer    int
	truncated bool
	failure   error
	counted   bool
}

// Run writes the workload's records: start, one per level, and end. The
// pages are read and checked before the first request; a page set that is
// missing or differs is returned as the run's error. A request that fails
// inside a level ends the ladder with stop reason request-failed; a
// cancelled ctx ends it with stop reason cancelled.
func (runner *OCRRunner) Run(ctx context.Context) error {
	config := runner.Config
	pages, err := loadOCRPages(config.PagesDirectory, config.PagesSHA256SumsDigest, config.Pages, config.PageOrderSeed)
	if err != nil {
		return fmt.Errorf("workload %s cannot run: %w", config.Workload, err)
	}
	if err := runner.Emitter.Emit(OCRStartRecord{
		Type:                       "start",
		Endpoint:                   EndpointChatCompletions,
		Workload:                   config.Workload,
		ToolVersion:                config.ToolVersion,
		Model:                      config.Model,
		PagesSHA256SumsDigest:      config.PagesSHA256SumsDigest,
		Pages:                      len(pages.pages),
		PageCategories:             pages.categories,
		MaxTokens:                  config.MaxTokens,
		Temperature:                config.Temperature,
		TopP:                       config.TopP,
		PageOrderSeed:              config.PageOrderSeed,
		Ladder:                     config.Levels,
		MeasureThrough:             config.MeasureThrough,
		MinRequests:                config.MinRequests,
		PlateauOn:                  "pages_per_minute",
		PlateauGainPercent:         config.PlateauGainPercent,
		StopAfterLevelsWithoutGain: config.StopAfterLevelsWithoutGain,
		FullPass:                   config.FullPass,
		Prompt:                     config.Prompt,
		LevelsChosen:               config.LevelsChosen,
		RequestsPerLevel:           config.RequestsPerLevel,
	}); err != nil {
		return err
	}
	// The next page every request takes, across levels: each level draws
	// from every category, the same way in every run.
	cursor := &pageCursor{pages: pages.pages}
	var levels []ocrLevel
	levelsWithoutGain := 0
	for _, concurrency := range config.Levels {
		level, err := runner.measureLevel(ctx, concurrency, cursor)
		if ctx.Err() != nil {
			return runner.end(StopCancelled, nil)
		}
		if err != nil {
			return err
		}
		if emitErr := runner.Emitter.Emit(level.record); emitErr != nil {
			return emitErr
		}
		runner.progress(level)
		if level.failed {
			return runner.end(StopRequestFailed, nil)
		}
		if config.LevelsChosen {
			continue
		}
		gained := len(levels) == 0 || level.pagesPerMinute > bestPagesPerMinute(levels)*(1+config.PlateauGainPercent/100)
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
			plateau := ocrPlateau(levels)
			return runner.passThenEnd(ctx, plateau, pages, StopPlateau, &plateau)
		}
	}
	if config.LevelsChosen {
		return runner.end(StopRequestedLevels, nil)
	}
	return runner.passThenEnd(ctx, ocrPlateau(levels), pages, StopMaxConcurrency, nil)
}

// passThenEnd makes the workload's full pass at `concurrency`, when it has
// one, writes its record, and ends the workload with the reason its ladder
// stopped for.
func (runner *OCRRunner) passThenEnd(ctx context.Context, concurrency int, pages ocrPageSet, reason string, plateau *int) error {
	if !runner.Config.FullPass {
		return runner.end(reason, plateau)
	}
	record, err := runner.fullPass(ctx, concurrency, pages)
	if ctx.Err() != nil {
		return runner.end(StopCancelled, nil)
	}
	if err != nil {
		return err
	}
	if err := runner.Emitter.Emit(record); err != nil {
		return err
	}
	if runner.Progress != nil {
		score := "none"
		if record.Accuracy != nil {
			score = fmt.Sprintf("%.4f", record.Accuracy.Score)
		}
		// Progress is for a person watching; a lost line changes no record.
		_, _ = fmt.Fprintf(runner.Progress, "full pass at concurrency %d: %d pages, %d requests failed, accuracy %s\n",
			record.Concurrency, record.Requests, record.RequestsFailed, score)
	}
	return runner.end(reason, plateau)
}

func (runner *OCRRunner) end(reason string, plateau *int) error {
	return runner.Emitter.Emit(EndRecord{Type: "end", StopReason: reason, PlateauConcurrency: plateau})
}

func (runner *OCRRunner) progress(level ocrLevel) {
	if runner.Progress == nil {
		return
	}
	// Progress is for a person watching; a lost line changes no record.
	_, _ = fmt.Fprintf(runner.Progress, "concurrency %d: %.1f pages/min, seconds per page p50 %.2f, %d truncated, %d/%d requests failed\n",
		level.record.Concurrency, level.pagesPerMinute, valueOr(level.record.SecondsPerPageP50),
		level.record.PagesTruncated, level.record.RequestsFailed, level.record.Requests)
}

func bestPagesPerMinute(levels []ocrLevel) float64 {
	best := 0.0
	for _, level := range levels {
		best = math.Max(best, level.pagesPerMinute)
	}
	return best
}

// ocrPlateau is the lowest level whose pages per minute reaches 95 percent
// of the workload's best.
func ocrPlateau(levels []ocrLevel) int {
	best := bestPagesPerMinute(levels)
	for _, level := range levels {
		if level.pagesPerMinute >= best*plateauShare {
			return level.record.Concurrency
		}
	}
	return levels[len(levels)-1].record.Concurrency
}

// pageCursor hands out the pages in order, wrapping after the last.
type pageCursor struct {
	mu    sync.Mutex
	pages []ocrPage
	next  int
}

func (cursor *pageCursor) take() ocrPage {
	cursor.mu.Lock()
	defer cursor.mu.Unlock()
	page := cursor.pages[cursor.next]
	cursor.next = (cursor.next + 1) % len(cursor.pages)
	return page
}

// read sends one page and reads its answer to its end.
func (runner *OCRRunner) read(ctx context.Context, page ocrPage) (openai.Result, error) {
	requestCtx, cancel := context.WithTimeout(ctx, runner.Config.RequestTimeout)
	defer cancel()
	temperature, topP := runner.Config.Temperature, runner.Config.TopP
	return runner.Client.Stream(requestCtx, openai.Request{
		Model:       runner.Config.Model,
		ImageURL:    page.DataURL,
		Prompt:      runner.Config.Prompt,
		MaxTokens:   runner.Config.MaxTokens,
		Temperature: &temperature,
		TopP:        &topP,
	})
}

// measureLevel measures one concurrency level at a constant concurrency, as
// the other workloads do: `concurrency` lanes each send a page and the next
// one the moment it is answered; the window starts once every lane finished
// its first page, and the level's sample is the first
// max(MinRequests, 2 x concurrency) pages sent after it. A failed request
// ends the level.
func (runner *OCRRunner) measureLevel(ctx context.Context, concurrency int, cursor *pageCursor) (ocrLevel, error) {
	config := runner.Config
	started := time.Now()
	sample := sampleSize(config.MinRequests, config.RequestsPerLevel, concurrency)

	var (
		mu           sync.Mutex
		requests     []ocrRequest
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
				page := cursor.take()
				sentAt := time.Now()
				result, err := runner.read(ctx, page)
				record := ocrRequest{sentAt: sentAt, counted: counted, failure: err}
				if err == nil && !result.UsageReported {
					record.failure = fmt.Errorf("the answer to page %s carried no usage, so its tokens cannot be counted", page.Path)
				}
				if err != nil {
					record.failure = fmt.Errorf("page %s: %w", page.Path, err)
				}
				if record.failure == nil {
					record.firstAt = result.FirstTokenAt
					record.endedAt = result.EndedAt
					record.prompt = result.PromptTokens
					record.answer = result.CompletionTokens
					record.truncated = result.FinishReason == "length"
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
		return ocrLevel{}, ctx.Err()
	}

	record := OCRLevelRecord{Type: "level", Concurrency: concurrency}
	for _, request := range requests {
		if !request.counted {
			continue
		}
		record.Requests++
		if request.failure != nil {
			record.RequestsFailed++
		} else if request.truncated {
			record.PagesTruncated++
		}
	}
	if failed {
		record.RequestsFailed = max(record.RequestsFailed, 1)
		record.FirstFailure = ptr(firstFailure.Error())
	} else {
		figures := computeOCRWindow(requests, windowStart, windowEnd)
		record.WindowSeconds = ptr(math.Round(figures.windowSeconds*100) / 100)
		record.PagesPerMinute = roundTo(figures.pagesPerMinute, 1)
		record.SecondsPerPageP50 = roundTo(figures.secondsPerPage[0], 3)
		record.SecondsPerPageP90 = roundTo(figures.secondsPerPage[1], 3)
		record.SecondsPerPageP95 = roundTo(figures.secondsPerPage[2], 3)
		record.TTFTSecondsP50 = roundTo(figures.ttft[0], 3)
		record.TTFTSecondsP95 = roundTo(figures.ttft[2], 3)
		record.PromptTokensMean = roundTo(figures.promptMean, 1)
		record.CompletionTokensMean = roundTo(figures.completionMean, 1)
	}
	record.DurationSeconds = math.Round(time.Since(started).Seconds()*100) / 100
	return ocrLevel{record: record, pagesPerMinute: valueOr(record.PagesPerMinute), failed: failed}, nil
}

type ocrWindowFigures struct {
	windowSeconds  float64
	pagesPerMinute *float64
	secondsPerPage [3]*float64
	ttft           [3]*float64
	promptMean     *float64
	completionMean *float64
}

// computeOCRWindow derives a level's figures from every request it sent and
// its measurement window [start, end). A page counts when its answer ended
// inside the window, whichever lane sent it; the per-page figures come from
// the level's sample.
func computeOCRWindow(requests []ocrRequest, start, end time.Time) ocrWindowFigures {
	figures := ocrWindowFigures{}
	length := end.Sub(start).Seconds()
	if length <= 0 {
		return figures
	}
	figures.windowSeconds = length
	answered := 0
	var latencies, ttfts, prompts, answers []float64
	for _, request := range requests {
		if request.failure != nil {
			continue
		}
		if !request.endedAt.Before(start) && request.endedAt.Before(end) {
			answered++
		}
		if !request.counted {
			continue
		}
		latencies = append(latencies, request.endedAt.Sub(request.sentAt).Seconds())
		if !request.firstAt.IsZero() {
			ttfts = append(ttfts, request.firstAt.Sub(request.sentAt).Seconds())
		}
		prompts = append(prompts, float64(request.prompt))
		answers = append(answers, float64(request.answer))
	}
	figures.pagesPerMinute = ptr(float64(answered) / length * 60)
	for index, p := range percentiles {
		figures.secondsPerPage[index] = nearestRank(latencies, p)
		figures.ttft[index] = nearestRank(ttfts, p)
	}
	figures.promptMean, _ = meanAndStddev(prompts)
	figures.completionMean, _ = meanAndStddev(answers)
	return figures
}
