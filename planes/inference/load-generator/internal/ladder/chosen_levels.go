package ladder

import "fmt"

// MaxChosenConcurrency is the highest concurrency a run may choose: the
// HTTP client keeps one connection open per request in flight.
const MaxChosenConcurrency = 4096

// MinChosenRequestsPerLevel is the smallest sample a run may choose per
// level: fewer requests give no percentile worth reading.
const MinChosenRequestsPerLevel = 4

// StopRequestedLevels ends a run that measured every level it was given
// (--concurrency): no plateau was looked for.
const StopRequestedLevels = "requested-levels"

// ValidateChosenLevels refuses chosen levels the runner cannot measure, and
// a chosen sample that is too small. requestsPerLevel 0 keeps each
// workload's own sample.
func ValidateChosenLevels(levels []int, requestsPerLevel int) error {
	if len(levels) == 0 {
		return fmt.Errorf("the chosen concurrency levels must name at least one level")
	}
	for index, level := range levels {
		if level < 1 || level > MaxChosenConcurrency {
			return fmt.Errorf("the chosen concurrency level %d is not from 1 to %d", level, MaxChosenConcurrency)
		}
		if index > 0 && level <= levels[index-1] {
			return fmt.Errorf("the chosen concurrency levels %v are not strictly increasing: write each level once, lowest first", levels)
		}
	}
	if requestsPerLevel != 0 && requestsPerLevel < MinChosenRequestsPerLevel {
		return fmt.Errorf("the requests per level %d must be at least %d", requestsPerLevel, MinChosenRequestsPerLevel)
	}
	return nil
}

// ValidateRequestsPerLevelAlone refuses a sample size without chosen levels:
// a full ladder's sample is part of its versioned workload.
func ValidateRequestsPerLevelAlone(requestsPerLevel int) error {
	if requestsPerLevel != 0 {
		return fmt.Errorf("requests per level %d needs chosen concurrency levels: a workload's own ladder always measures its own sample", requestsPerLevel)
	}
	return nil
}

// sampleSize is a level's sample: the chosen requests per level, or the
// workload's max(minRequests, 2 x concurrency).
func sampleSize(minRequests, requestsPerLevel, concurrency int) int {
	if requestsPerLevel > 0 {
		return requestsPerLevel
	}
	return max(minRequests, 2*concurrency)
}

// ChooseLevels replaces the workload's ladder with exactly these levels and,
// when requestsPerLevel is above 0, every level's sample. The run measures
// every level in order and stops only for a failed request or a
// cancellation. Validate the arguments with ValidateChosenLevels first.
func (config *Config) ChooseLevels(levels []int, requestsPerLevel int) {
	config.Levels = levels
	config.MaxConcurrency = levels[len(levels)-1]
	config.LevelsChosen = true
	config.RequestsPerLevel = requestsPerLevel
}

// ChooseLevels is Config.ChooseLevels for an embeddings workload.
func (config *EmbeddingConfig) ChooseLevels(levels []int, requestsPerLevel int) {
	config.Levels = levels
	config.LevelsChosen = true
	config.RequestsPerLevel = requestsPerLevel
}

// ChooseLevels is Config.ChooseLevels for an OCR workload.
func (config *OCRConfig) ChooseLevels(levels []int, requestsPerLevel int) {
	config.Levels = levels
	config.LevelsChosen = true
	config.RequestsPerLevel = requestsPerLevel
}
