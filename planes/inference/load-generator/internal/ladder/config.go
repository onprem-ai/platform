// Package ladder measures one OpenAI-compatible endpoint at a ladder of
// concurrency levels and reports each level as one machine-readable record.
//
// At every level the runner keeps exactly `concurrency` requests in flight,
// measures inside a steady-state window, and derives prefill and decode
// throughput and the latency percentiles from the engine's own token counts.
// The ladder stops when throughput no longer grows (a plateau), when time to
// first token exceeds a limit, when a request fails, or at its last level.
// Every setting comes from a versioned workload (workloads.go, WORKLOADS.md).
package ladder

import (
	"fmt"
	"time"
)

// Levels is the default concurrency ladder, cut at Config.MaxConcurrency; a
// workload carries its own.
var Levels = []int{1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64, 80, 96, 112, 128}

// PlateauOn names the throughput that decides whether a level gained.
type PlateauOn string

const (
	PlateauOnPrefill PlateauOn = "prefill"
	PlateauOnDecode  PlateauOn = "decode"
	PlateauOnBoth    PlateauOn = "both"
)

// ParsePlateauOn validates a plateau measure.
func ParsePlateauOn(value string) (PlateauOn, error) {
	switch PlateauOn(value) {
	case PlateauOnPrefill, PlateauOnDecode, PlateauOnBoth:
		return PlateauOn(value), nil
	}
	return "", fmt.Errorf("plateau measure %q is not prefill, decode or both", value)
}

// Stop reasons reported in the end record.
const (
	StopPlateau        = "plateau"
	StopRequestFailed  = "request-failed"
	StopTTFTLimit      = "time-to-first-token-limit"
	StopMaxConcurrency = "max-concurrency"
	StopCancelled      = "cancelled"
)

// Config holds every setting of one ladder run.
type Config struct {
	// Workload is the versioned workload ID the settings come from.
	Workload string
	Model    string
	// PromptTokens is the target prompt length in the engine's token count.
	PromptTokens int
	// AnswerTokens is the max_tokens of every measured request.
	AnswerTokens int
	// PromptTokensMax, when above PromptTokens, makes every request draw its
	// prompt length from PromptTokens to PromptTokensMax, log-uniformly: as
	// many short prompts per doubling of length as long ones.
	PromptTokensMax int
	// AnswerTokensMin, when above zero and below AnswerTokens, makes every
	// request draw its answer length from AnswerTokensMin to AnswerTokens,
	// log-uniformly.
	AnswerTokensMin int
	// Seed seeds the drawn lengths: two runs with one seed send the same
	// lengths in the same order.
	Seed int64
	// IgnoreEOS sends "ignore_eos": true, so every answer is AnswerTokens long.
	IgnoreEOS bool
	// Levels is the ladder; nil is Levels.
	Levels []int
	// MeasureThrough is the highest level that is always measured.
	MeasureThrough int
	MaxConcurrency int
	// MinRequests is the smallest sample a level measures; a level measures
	// at least 2 x concurrency requests whatever it is.
	MinRequests int
	PlateauOn   PlateauOn
	// PlateauGainPercent is the improvement over the best earlier level that
	// counts as a gain.
	PlateauGainPercent float64
	// StopAfterLevelsWithoutGain is the number of levels in a row without a
	// gain that ends the ladder once MeasureThrough is reached.
	StopAfterLevelsWithoutGain int
	// MaxTTFTP90 ends the ladder, once MeasureThrough is reached, when a
	// level's p90 time to first token exceeds it. Zero disables the limit.
	MaxTTFTP90 time.Duration
	// LevelsChosen is set by ChooseLevels: Levels are the run's chosen levels,
	// every one is measured, and no plateau, always-measured or time to first
	// token rule ends the run (its stop reason is requested-levels).
	LevelsChosen bool
	// RequestsPerLevel, when above 0 (ChooseLevels), is every level's sample
	// instead of max(MinRequests, 2 x concurrency).
	RequestsPerLevel int
	RequestTimeout   time.Duration
	ToolVersion      string
	// PromptSet, when set, sends the prompts of a pinned prompt set instead
	// of random words, without ignore_eos (PromptSetWorkload).
	PromptSet *PromptSetConfig
	// NotRunReason, when set, says why the workload cannot run on this
	// model; the runner writes it as a not-run record and sends nothing.
	NotRunReason string
}

// PromptSetConfig is the prompt set of one ladder run: where the job sees it
// and the workload's settings for it.
type PromptSetConfig struct {
	// Directory holds the set's prompts.jsonl and SHA256SUMS (--prompts).
	Directory        string
	SHA256SumsDigest string
	Prompts          int
	OrderSeed        int64
	Temperature      float64
	TopP             float64
}

// Validate refuses settings the ladder cannot run with: a defect of a
// workload definition, named with the workload.
func (config Config) Validate() error {
	problem := ""
	switch {
	case config.PromptSet != nil && config.PromptSet.Directory == "":
		problem = "it names no prompt set directory"
	case config.PromptSet != nil && len(config.PromptSet.SHA256SumsDigest) != 64:
		problem = fmt.Sprintf("its prompt set digest %q is not a sha256", config.PromptSet.SHA256SumsDigest)
	case config.PromptSet != nil && config.PromptSet.Prompts <= 0:
		problem = fmt.Sprintf("its prompt count %d is not above 0", config.PromptSet.Prompts)
	case config.PromptSet != nil && config.IgnoreEOS:
		problem = "it asks to ignore the end of sequence, and a prompt set's answers end where the model ends them"
	case config.PromptSet == nil && config.PromptTokens <= 0:
		problem = fmt.Sprintf("its prompt length %d is not above 0", config.PromptTokens)
	case config.AnswerTokens <= 0:
		problem = fmt.Sprintf("its answer length %d is not above 0", config.AnswerTokens)
	case config.MaxConcurrency < Levels[0]:
		problem = fmt.Sprintf("its highest concurrency %d is below %d", config.MaxConcurrency, Levels[0])
	case config.MeasureThrough < 0:
		problem = fmt.Sprintf("its always-measured concurrency %d is negative", config.MeasureThrough)
	case config.PromptTokensMax != 0 && config.PromptTokensMax < config.PromptTokens:
		problem = fmt.Sprintf("its longest prompt %d is below the shortest %d", config.PromptTokensMax, config.PromptTokens)
	case config.AnswerTokensMin < 0 || config.AnswerTokensMin > config.AnswerTokens:
		problem = fmt.Sprintf("its shortest answer %d is not from 0 to the longest %d", config.AnswerTokensMin, config.AnswerTokens)
	case config.MinRequests <= 0:
		problem = fmt.Sprintf("its smallest sample %d is not above 0", config.MinRequests)
	case config.PlateauGainPercent < 0:
		problem = fmt.Sprintf("its plateau gain %g percent is negative", config.PlateauGainPercent)
	case config.StopAfterLevelsWithoutGain <= 0:
		problem = fmt.Sprintf("its levels without gain %d is not above 0", config.StopAfterLevelsWithoutGain)
	case config.MaxTTFTP90 < 0:
		problem = fmt.Sprintf("its time to first token limit %s is negative", config.MaxTTFTP90)
	case config.RequestTimeout <= 0:
		problem = fmt.Sprintf("its request timeout %s is not above 0", config.RequestTimeout)
	}
	if problem == "" {
		if _, err := ParsePlateauOn(string(config.PlateauOn)); err != nil {
			problem = err.Error()
		}
	}
	if problem != "" {
		return fmt.Errorf("workload %s cannot run: %s", config.Workload, problem)
	}
	return nil
}

// Ladder returns the levels up to and including MaxConcurrency.
func (config Config) Ladder() []int {
	ladder := config.Levels
	if ladder == nil {
		ladder = Levels
	}
	levels := make([]int, 0, len(ladder))
	for _, level := range ladder {
		if level <= config.MaxConcurrency {
			levels = append(levels, level)
		}
	}
	return levels
}

// MixedLengths reports whether requests draw their lengths from a range.
func (config Config) MixedLengths() bool {
	return config.PromptTokensMax > config.PromptTokens ||
		(config.AnswerTokensMin > 0 && config.AnswerTokensMin < config.AnswerTokens)
}
