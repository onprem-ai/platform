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

// calibrationBins is how many equal-width bins of the answers' confidence the
// expected calibration error is computed over.
const calibrationBins = 10

// DecisionRunner runs one decision ladder against one endpoint, then the
// workload's full pass.
type DecisionRunner struct {
	Client  *openai.Client
	Config  DecisionConfig
	Emitter *Emitter
	// Progress receives one human line per level; nil discards them.
	Progress io.Writer
}

// DecisionStartRecord opens one decision workload and repeats every setting
// of it, with the groups the cases are in.
type DecisionStartRecord struct {
	Type                       string   `json:"type"`
	Endpoint                   string   `json:"endpoint"`
	Workload                   string   `json:"workload"`
	ToolVersion                string   `json:"tool_version"`
	Model                      string   `json:"model"`
	CasesFile                  string   `json:"cases_file"`
	CasesSHA256                string   `json:"cases_sha256"`
	Cases                      int      `json:"cases"`
	CaseGroups                 []string `json:"case_groups"`
	ImageInput                 bool     `json:"image_input"`
	CaseOrderSeed              int64    `json:"case_order_seed"`
	Ladder                     []int    `json:"ladder"`
	MeasureThrough             int      `json:"measure_through"`
	MinRequests                int      `json:"min_requests"`
	PlateauOn                  string   `json:"plateau_on"`
	PlateauGainPercent         float64  `json:"plateau_gain_percent"`
	StopAfterLevelsWithoutGain int      `json:"stop_after_levels_without_gain"`
	// LevelsChosen and RequestsPerLevel: as in StartRecord.
	LevelsChosen     bool `json:"levels_chosen,omitempty"`
	RequestsPerLevel int  `json:"requests_per_level,omitempty"`
}

// DecisionLevelRecord reports one finished concurrency level of a decision
// workload. One request is one decision. A figure is null when the level
// could not measure it (a failed level measures none).
type DecisionLevelRecord struct {
	Type           string   `json:"type"`
	Concurrency    int      `json:"concurrency"`
	WindowSeconds  *float64 `json:"window_seconds"`
	Requests       int      `json:"requests"`
	RequestsFailed int      `json:"requests_failed"`
	// DecisionsCorrect counts the sample's answers that equal their case's
	// gold answer. A refusal is an answer that is not correct.
	DecisionsCorrect int `json:"decisions_correct"`
	// DecisionsPerSecond is the decisions answered inside the window per
	// second of it.
	DecisionsPerSecond *float64 `json:"decisions_per_second"`
	// SecondsPerDecision is one decision's cost to a caller, from sending
	// it to its answer, over the level's sample.
	SecondsPerDecisionP50 *float64 `json:"seconds_per_decision_p50"`
	SecondsPerDecisionP90 *float64 `json:"seconds_per_decision_p90"`
	SecondsPerDecisionP95 *float64 `json:"seconds_per_decision_p95"`
	// PromptTokensMean is the mean length of a request in the engine's
	// tokens (usage.input_tokens); null when the engine reported none.
	PromptTokensMean *float64 `json:"prompt_tokens_mean"`
	DurationSeconds  float64  `json:"duration_seconds"`
	FirstFailure     *string  `json:"first_failure"`
}

// DecisionFullPassRecord reports the workload's full pass: every case of the
// set sent once, at one concurrency, and the accuracy of the answers. A
// failed request does not end the pass: its case counts as not correct, and
// the record keeps the first failure's reason.
type DecisionFullPassRecord struct {
	Type           string  `json:"type"`
	Concurrency    int     `json:"concurrency"`
	WindowSeconds  float64 `json:"window_seconds"`
	Requests       int     `json:"requests"`
	RequestsFailed int     `json:"requests_failed"`
	// DecisionsPerSecond is the pass's answered decisions per second of it,
	// its start and its end included: below the best level's figure.
	DecisionsPerSecond *float64          `json:"decisions_per_second"`
	Accuracy           *DecisionAccuracy `json:"accuracy"`
	FirstFailure       *string           `json:"first_failure"`
}

// DecisionAccuracy is how right a full pass's answers are.
type DecisionAccuracy struct {
	// Score is the share of the set's cases answered with their gold
	// answer, from 0 to 1: the same kind of figure as a level's
	// decisions_correct over its requests.
	Score float64 `json:"score"`
	// ExpectedCalibrationError says how far the answers' stated confidence
	// is from their share of correct answers, over all cases together in 10
	// equal-width bins of the confidence: 0 when a stated 80 percent is
	// right 80 percent of the time. Null when no answer stated a
	// probability for its selection.
	ExpectedCalibrationError *float64 `json:"expected_calibration_error"`
	// Groups are the set's groups, sorted by name.
	Groups []DecisionAccuracyGroup `json:"groups"`
}

// DecisionAccuracyGroup is the accuracy of one group of cases.
type DecisionAccuracyGroup struct {
	Name string `json:"name"`
	// Cases is how many cases the group holds, answered or not.
	Cases int `json:"cases"`
	// Score is the share of the group's cases answered with their gold
	// answer.
	Score float64 `json:"score"`
}

// decisionLevel is a finished level with the figure the plateau rule reads.
type decisionLevel struct {
	record             DecisionLevelRecord
	decisionsPerSecond float64
	failed             bool
}

// decisionRequest is one decision of a level, as the lane that sent it saw it.
type decisionRequest struct {
	sentAt       time.Time
	endedAt      time.Time
	tokens       int
	tokensKnown  bool
	correct      bool
	failure      error
	counted      bool
	confidence   float64
	hasConfident bool
	group        string
}

// Run writes the workload's records: start, one per level, the full pass,
// and end. The cases are read and checked before the first request; a case
// file that is missing or differs is returned as the run's error. A request
// that fails inside a level ends the ladder with stop reason request-failed;
// a cancelled ctx ends it with stop reason cancelled. A ladder that ended at
// its plateau or its last level is followed by the full pass; a run at
// chosen levels makes none.
func (runner *DecisionRunner) Run(ctx context.Context) error {
	config := runner.Config
	cases, err := loadDecisionCases(config.CasesDirectory, config.CasesFile, config.CasesSHA256, config.Cases, config.ImageInput, config.CaseOrderSeed)
	if err != nil {
		return fmt.Errorf("workload %s cannot run: %w", config.Workload, err)
	}
	if err := runner.Emitter.Emit(DecisionStartRecord{
		Type:                       "start",
		Endpoint:                   EndpointDecisions,
		Workload:                   config.Workload,
		ToolVersion:                config.ToolVersion,
		Model:                      config.Model,
		CasesFile:                  config.CasesFile,
		CasesSHA256:                config.CasesSHA256,
		Cases:                      len(cases.cases),
		CaseGroups:                 cases.groups,
		ImageInput:                 config.ImageInput,
		CaseOrderSeed:              config.CaseOrderSeed,
		Ladder:                     config.Levels,
		MeasureThrough:             config.MeasureThrough,
		MinRequests:                config.MinRequests,
		PlateauOn:                  "decisions_per_second",
		PlateauGainPercent:         config.PlateauGainPercent,
		StopAfterLevelsWithoutGain: config.StopAfterLevelsWithoutGain,
		LevelsChosen:               config.LevelsChosen,
		RequestsPerLevel:           config.RequestsPerLevel,
	}); err != nil {
		return err
	}
	// The next case every request takes, across levels: each level draws
	// from every group, the same way in every run.
	cursor := &caseCursor{cases: cases.cases}
	var levels []decisionLevel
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
		gained := len(levels) == 0 || level.decisionsPerSecond > bestDecisionsPerSecond(levels)*(1+config.PlateauGainPercent/100)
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
			plateau := decisionPlateau(levels)
			return runner.passThenEnd(ctx, plateau, cases, StopPlateau, &plateau)
		}
	}
	if config.LevelsChosen {
		return runner.end(StopRequestedLevels, nil)
	}
	return runner.passThenEnd(ctx, decisionPlateau(levels), cases, StopMaxConcurrency, nil)
}

// passThenEnd makes the full pass at `concurrency`, writes its record, and
// ends the workload with the reason its ladder stopped for.
func (runner *DecisionRunner) passThenEnd(ctx context.Context, concurrency int, cases decisionCaseSet, reason string, plateau *int) error {
	record := runner.fullPass(ctx, concurrency, cases)
	if ctx.Err() != nil {
		return runner.end(StopCancelled, nil)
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
		_, _ = fmt.Fprintf(runner.Progress, "full pass at concurrency %d: %d cases, %d requests failed, accuracy %s\n",
			record.Concurrency, record.Requests, record.RequestsFailed, score)
	}
	return runner.end(reason, plateau)
}

func (runner *DecisionRunner) end(reason string, plateau *int) error {
	return runner.Emitter.Emit(EndRecord{Type: "end", StopReason: reason, PlateauConcurrency: plateau})
}

func (runner *DecisionRunner) progress(level decisionLevel) {
	if runner.Progress == nil {
		return
	}
	// Progress is for a person watching; a lost line changes no record.
	_, _ = fmt.Fprintf(runner.Progress, "concurrency %d: %.1f decisions/s, seconds per decision p50 %.3f, %d/%d correct, %d requests failed\n",
		level.record.Concurrency, level.decisionsPerSecond, valueOr(level.record.SecondsPerDecisionP50),
		level.record.DecisionsCorrect, level.record.Requests, level.record.RequestsFailed)
}

func bestDecisionsPerSecond(levels []decisionLevel) float64 {
	best := 0.0
	for _, level := range levels {
		best = math.Max(best, level.decisionsPerSecond)
	}
	return best
}

// decisionPlateau is the lowest level whose decisions per second reaches 95
// percent of the workload's best.
func decisionPlateau(levels []decisionLevel) int {
	best := bestDecisionsPerSecond(levels)
	for _, level := range levels {
		if level.decisionsPerSecond >= best*plateauShare {
			return level.record.Concurrency
		}
	}
	return levels[len(levels)-1].record.Concurrency
}

// caseCursor hands out the cases in order, wrapping after the last.
type caseCursor struct {
	mu    sync.Mutex
	cases []decisionCase
	next  int
}

func (cursor *caseCursor) take() decisionCase {
	cursor.mu.Lock()
	defer cursor.mu.Unlock()
	taken := cursor.cases[cursor.next]
	cursor.next = (cursor.next + 1) % len(cursor.cases)
	return taken
}

// decide sends one case and scores its answer.
func (runner *DecisionRunner) decide(ctx context.Context, sent decisionCase) decisionRequest {
	requestCtx, cancel := context.WithTimeout(ctx, runner.Config.RequestTimeout)
	defer cancel()
	record := decisionRequest{sentAt: time.Now(), group: sent.Group}
	result, err := runner.Client.Decide(requestCtx, openai.DecisionRequest{
		Model:    runner.Config.Model,
		Input:    sent.Input,
		ImageURL: sent.Image,
		Question: sent.Question,
	})
	if err != nil {
		record.failure = fmt.Errorf("case %s: %w", sent.ID, err)
		return record
	}
	record.endedAt = result.EndedAt
	record.tokens, record.tokensKnown = result.InputTokens, result.UsageReported
	record.correct = decisionCorrect(sent, result)
	record.confidence, record.hasConfident = decisionConfidence(sent, result)
	return record
}

// decisionCorrect reports whether an answer equals its case's gold answer:
// a predicate's probability is above one half exactly when the gold answer is
// true; a choice selected the gold value. An answer of another type than the
// question (a refusal) is not correct.
func decisionCorrect(sent decisionCase, result openai.DecisionResult) bool {
	switch sent.QuestionType {
	case decisionQuestionPredicate:
		return result.AnswerType == openai.DecisionAnswerPredicate && (result.Probability > 0.5) == sent.GoldTrue
	case decisionQuestionChoice:
		return result.AnswerType == openai.DecisionAnswerChoice && result.ChoiceIsString && result.Choice == sent.GoldValue
	}
	return false
}

// decisionConfidence is the probability an answer states for its own
// selection: a predicate's probability of the side it is on, a choice's
// probability of the selected value. False when the answer states none.
func decisionConfidence(sent decisionCase, result openai.DecisionResult) (float64, bool) {
	switch {
	case sent.QuestionType == decisionQuestionPredicate && result.AnswerType == openai.DecisionAnswerPredicate:
		return math.Max(result.Probability, 1-result.Probability), true
	case sent.QuestionType == decisionQuestionChoice && result.AnswerType == openai.DecisionAnswerChoice && result.ChoiceProbabilityKnown:
		return result.ChoiceProbability, true
	}
	return 0, false
}

// measureLevel measures one concurrency level at a constant concurrency, as
// the other workloads do: `concurrency` lanes each send a case and the next
// one the moment it is answered; the window starts once every lane finished
// its first case, and the level's sample is the first
// max(MinRequests, 2 x concurrency) cases sent after it. A failed request
// ends the level.
func (runner *DecisionRunner) measureLevel(ctx context.Context, concurrency int, cursor *caseCursor) (decisionLevel, error) {
	config := runner.Config
	started := time.Now()
	sample := sampleSize(config.MinRequests, config.RequestsPerLevel, concurrency)

	var (
		mu           sync.Mutex
		requests     []decisionRequest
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
				record := runner.decide(ctx, cursor.take())
				record.counted = counted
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
		return decisionLevel{}, ctx.Err()
	}

	record := DecisionLevelRecord{Type: "level", Concurrency: concurrency}
	for _, request := range requests {
		if !request.counted {
			continue
		}
		record.Requests++
		if request.failure != nil {
			record.RequestsFailed++
		} else if request.correct {
			record.DecisionsCorrect++
		}
	}
	if failed {
		record.RequestsFailed = max(record.RequestsFailed, 1)
		record.FirstFailure = ptr(firstFailure.Error())
	} else {
		figures := computeDecisionWindow(requests, windowStart, windowEnd)
		record.WindowSeconds = ptr(math.Round(figures.windowSeconds*100) / 100)
		record.DecisionsPerSecond = roundTo(figures.decisionsPerSecond, 2)
		record.SecondsPerDecisionP50 = roundTo(figures.secondsPerDecision[0], 4)
		record.SecondsPerDecisionP90 = roundTo(figures.secondsPerDecision[1], 4)
		record.SecondsPerDecisionP95 = roundTo(figures.secondsPerDecision[2], 4)
		record.PromptTokensMean = roundTo(figures.promptMean, 1)
	}
	record.DurationSeconds = math.Round(time.Since(started).Seconds()*100) / 100
	return decisionLevel{record: record, decisionsPerSecond: valueOr(record.DecisionsPerSecond), failed: failed}, nil
}

type decisionWindowFigures struct {
	windowSeconds      float64
	decisionsPerSecond *float64
	secondsPerDecision [3]*float64
	promptMean         *float64
}

// computeDecisionWindow derives a level's figures from every request it sent
// and its measurement window [start, end). A decision counts when its answer
// ended inside the window, whichever lane sent it; the per-decision figures
// come from the level's sample.
func computeDecisionWindow(requests []decisionRequest, start, end time.Time) decisionWindowFigures {
	figures := decisionWindowFigures{}
	length := end.Sub(start).Seconds()
	if length <= 0 {
		return figures
	}
	figures.windowSeconds = length
	answered := 0
	var latencies, prompts []float64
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
		if request.tokensKnown {
			prompts = append(prompts, float64(request.tokens))
		}
	}
	figures.decisionsPerSecond = ptr(float64(answered) / length)
	for index, p := range percentiles {
		figures.secondsPerDecision[index] = nearestRank(latencies, p)
	}
	figures.promptMean, _ = meanAndStddev(prompts)
	return figures
}

// fullPass sends every case of the set once, `concurrency` at a time, in the
// set's order, and scores the answers. A failed request does not stop it.
// When ctx is cancelled the lanes stop and the record is not to be used.
func (runner *DecisionRunner) fullPass(ctx context.Context, concurrency int, cases decisionCaseSet) DecisionFullPassRecord {
	outcomes := make([]decisionRequest, len(cases.cases))
	var (
		mu   sync.Mutex
		next int
	)
	started := time.Now()
	// A WaitGroup with lanes, not errgroup: a failure is data, and every
	// other case is still sent.
	var group sync.WaitGroup
	for range concurrency {
		group.Add(1)
		go func() {
			defer group.Done()
			for {
				mu.Lock()
				index := next
				next++
				mu.Unlock()
				if index >= len(cases.cases) || ctx.Err() != nil {
					return
				}
				outcomes[index] = runner.decide(ctx, cases.cases[index])
			}
		}()
	}
	group.Wait()
	window := time.Since(started).Seconds()
	if ctx.Err() != nil {
		// Cases were left unsent: there is no pass to report or to score.
		return DecisionFullPassRecord{Type: "full-pass", Concurrency: concurrency}
	}

	record := DecisionFullPassRecord{
		Type:          "full-pass",
		Concurrency:   concurrency,
		WindowSeconds: math.Round(window*100) / 100,
		Requests:      len(outcomes),
	}
	for _, outcome := range outcomes {
		if outcome.failure == nil {
			continue
		}
		record.RequestsFailed++
		if record.FirstFailure == nil {
			record.FirstFailure = ptr(outcome.failure.Error())
		}
	}
	if answered := record.Requests - record.RequestsFailed; answered > 0 && window > 0 {
		record.DecisionsPerSecond = roundTo(ptr(float64(answered)/window), 2)
		record.Accuracy = decisionAccuracy(outcomes, cases.groups)
	}
	return record
}

// decisionAccuracy scores a full pass: the share of correct answers over
// all cases and per group (a failed request is a case that is not correct),
// and the expected calibration error over every answer that stated a
// probability for its selection.
func decisionAccuracy(outcomes []decisionRequest, groups []string) *DecisionAccuracy {
	type count struct{ cases, correct int }
	byGroup := map[string]*count{}
	for _, name := range groups {
		byGroup[name] = &count{}
	}
	type bin struct {
		answers, correct int
		confidence       float64
	}
	var bins [calibrationBins]bin
	confident := 0
	for _, outcome := range outcomes {
		group := byGroup[outcome.group]
		group.cases++
		if outcome.failure != nil {
			continue
		}
		if outcome.correct {
			group.correct++
		}
		if !outcome.hasConfident {
			continue
		}
		index := min(int(outcome.confidence*calibrationBins), calibrationBins-1)
		bins[index].answers++
		bins[index].confidence += outcome.confidence
		if outcome.correct {
			bins[index].correct++
		}
		confident++
	}
	accuracy := &DecisionAccuracy{Groups: make([]DecisionAccuracyGroup, 0, len(groups))}
	cases, correct := 0, 0
	for _, name := range groups {
		group := byGroup[name]
		score := float64(group.correct) / float64(group.cases)
		cases += group.cases
		correct += group.correct
		accuracy.Groups = append(accuracy.Groups, DecisionAccuracyGroup{Name: name, Cases: group.cases, Score: math.Round(score*10000) / 10000})
	}
	accuracy.Score = math.Round(float64(correct)/float64(cases)*10000) / 10000
	if confident > 0 {
		calibrationError := 0.0
		for _, filled := range bins {
			if filled.answers == 0 {
				continue
			}
			share := float64(filled.answers) / float64(confident)
			calibrationError += share * math.Abs(float64(filled.correct)/float64(filled.answers)-filled.confidence/float64(filled.answers))
		}
		accuracy.ExpectedCalibrationError = ptr(math.Round(calibrationError*10000) / 10000)
	}
	return accuracy
}
