package ladder

import (
	"fmt"
	"sort"
	"time"
)

// A workload is one versioned way of measuring a replica: its request
// shapes, its ladder, and the size of each level's sample. Two results are
// comparable when their workloads share a name and a major version.
//
// Versioning, semantic:
//   - major: results no longer compare (other lengths, distribution, seed,
//     figure definitions, sample size, measurement method);
//   - minor: results still compare at the levels and series both versions
//     have (more levels on the ladder, a new series);
//   - patch: a fix that changes no figure.
//
// A definition here never changes without its version. The test
// TestEveryWorkloadDefinitionIsPinned fails when one does.
type Workload struct {
	// ID is name/major.minor.patch, for example mixed-load/1.0.0.
	ID string
	// What the workload stands for, for people.
	Represents string

	PromptTokens    int
	PromptTokensMax int
	AnswerTokensMin int
	AnswerTokens    int
	// Distribution of drawn lengths when a range is set.
	Distribution string
	Seed         int64
	IgnoreEOS    bool

	Levels                     []int
	MeasureThrough             int
	MinRequests                int
	PlateauOn                  PlateauOn
	PlateauGainPercent         float64
	StopAfterLevelsWithoutGain int

	// PromptSet, when set, makes every request send the next prompt of a
	// pinned prompt set instead of random words, answered to its natural end
	// (AnswerTokens is then the answer limit). Omitted from the definition
	// when nil, so the digests of the workloads without one stay as released.
	PromptSet *PromptSetWorkload `json:",omitempty"`
}

// A PromptSetWorkload is the prompt set part of a workload: which prompts,
// their order, and how they are answered.
type PromptSetWorkload struct {
	// SHA256SumsDigest is the sha256 of the set's SHA256SUMS file; a set
	// whose SHA256SUMS differs is refused before any request is sent.
	SHA256SumsDigest string
	// Prompts is how many prompts the set holds.
	Prompts int
	// OrderSeed shuffles the prompts once into the order every run sends
	// them in; each request takes the next one.
	OrderSeed int64
	// The answer settings every request sends.
	Temperature float64
	TopP        float64
	// MinContextTokens is the context a model needs for the longest prompt
	// and the longest answer; a smaller one does not run the workload.
	MinContextTokens int
}

// codingPromptSetV1 is the prompt set every coding 1.x workload reads.
func codingPromptSetV1(temperature, topP float64) *PromptSetWorkload {
	return &PromptSetWorkload{
		SHA256SumsDigest: CodingPromptsV1SHA256SumsDigest,
		Prompts:          10000,
		OrderSeed:        1,
		Temperature:      temperature,
		TopP:             topP,
		MinContextTokens: 12288,
	}
}

// The ladder every version 1.0 workload climbs.
var ladderV1 = []int{1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64, 80, 96, 112, 128}

// ladderV11 is ladderV1 continued past 128 for replicas that still gain
// there; the plateau rule still stops a replica that saturates earlier.
var ladderV11 = []int{1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64, 80, 96, 112, 128, 160, 192, 256, 384, 512, 768, 1024}

// ladderV12 is ladderV11 continued past 1024 for replicas on the largest
// nodes that still gain there. A level keeps the sample rule, so 4096 sends
// 8,192 requests: only a replica that has not reached its plateau climbs that
// far.
var ladderV12 = []int{1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64, 80, 96, 112, 128, 160, 192, 256, 384, 512, 768, 1024, 1536, 2048, 3072, 4096}

// Workloads are every workload this tool measures, by ID.
var Workloads = map[string]Workload{
	"max-prefill/1.0.0": {
		ID:                         "max-prefill/1.0.0",
		Represents:                 "long prompts with short answers: the replica's prefill capacity",
		PromptTokens:               8192,
		AnswerTokens:               64,
		IgnoreEOS:                  true,
		Levels:                     ladderV1,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnPrefill,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	"max-decode/1.0.0": {
		ID:                         "max-decode/1.0.0",
		Represents:                 "short prompts with long answers: the replica's decode capacity",
		PromptTokens:               256,
		AnswerTokens:               1024,
		IgnoreEOS:                  true,
		Levels:                     ladderV1,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnDecode,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	"max-decode/1.1.0": {
		ID:                         "max-decode/1.1.0",
		Represents:                 "short prompts with long answers: the replica's decode capacity",
		PromptTokens:               256,
		AnswerTokens:               1024,
		IgnoreEOS:                  true,
		Levels:                     ladderV11,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnDecode,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	"mixed-load/1.1.0": {
		ID:                         "mixed-load/1.1.0",
		Represents:                 "real traffic: short and long requests batched together",
		PromptTokens:               128,
		PromptTokensMax:            8192,
		AnswerTokensMin:            64,
		AnswerTokens:               1024,
		Distribution:               "log-uniform",
		Seed:                       1,
		IgnoreEOS:                  true,
		Levels:                     ladderV11,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnBoth,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	"max-decode/1.2.0": {
		ID:                         "max-decode/1.2.0",
		Represents:                 "short prompts with long answers: the replica's decode capacity",
		PromptTokens:               256,
		AnswerTokens:               1024,
		IgnoreEOS:                  true,
		Levels:                     ladderV12,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnDecode,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	"mixed-load/1.2.0": {
		ID:                         "mixed-load/1.2.0",
		Represents:                 "real traffic: short and long requests batched together",
		PromptTokens:               128,
		PromptTokensMax:            8192,
		AnswerTokensMin:            64,
		AnswerTokens:               1024,
		Distribution:               "log-uniform",
		Seed:                       1,
		IgnoreEOS:                  true,
		Levels:                     ladderV12,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnBoth,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	"coding-greedy/1.0.0": {
		ID: "coding-greedy/1.0.0",
		Represents: "a coding assistant: real requests to edit a file, write code or discuss pasted code, " +
			"answered at temperature 0 to their natural end; at temperature 0 every speculative decoding " +
			"setting of one model answers the same tokens, so their speeds compare exactly",
		AnswerTokens:               4096,
		Levels:                     ladderV11,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnDecode,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
		PromptSet:                  codingPromptSetV1(0, 1),
	},
	"coding-sampled/1.0.0": {
		ID: "coding-sampled/1.0.0",
		Represents: "a coding assistant: the prompts of coding-greedy, sampled at temperature 0.7 and top_p 0.95 " +
			"as clients usually ask; drafted tokens are accepted less often than at temperature 0",
		AnswerTokens:               4096,
		Levels:                     ladderV11,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnDecode,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
		PromptSet:                  codingPromptSetV1(0.7, 0.95),
	},
	"mixed-load/1.0.0": {
		ID:                         "mixed-load/1.0.0",
		Represents:                 "real traffic: short and long requests batched together",
		PromptTokens:               128,
		PromptTokensMax:            8192,
		AnswerTokensMin:            64,
		AnswerTokens:               1024,
		Distribution:               "log-uniform",
		Seed:                       1,
		IgnoreEOS:                  true,
		Levels:                     ladderV1,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauOn:                  PlateauOnBoth,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
}

// HighestConcurrency is the most requests any workload keeps in flight: the
// HTTP client keeps that many connections to the endpoint open.
func HighestConcurrency() int {
	highest := 0
	for _, workload := range Workloads {
		highest = max(highest, workload.Levels[len(workload.Levels)-1])
	}
	for _, workload := range EmbeddingWorkloads {
		highest = max(highest, workload.Levels[len(workload.Levels)-1])
	}
	for _, workload := range OCRWorkloads {
		highest = max(highest, workload.Levels[len(workload.Levels)-1])
	}
	for _, workload := range DecisionWorkloads {
		highest = max(highest, workload.Levels[len(workload.Levels)-1])
	}
	return highest
}

// WorkloadIDs are every workload ID, sorted.
func WorkloadIDs() []string {
	ids := make([]string, 0, len(Workloads))
	for id := range Workloads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ConfigFor builds the run's settings from a workload. maxContextTokens, when
// above 0, shortens the random-word prompts to fit the model's context (the
// longest answer and a margin for the chat template stay free); the start
// record reports the lengths used. A prompt set is never shortened: a model
// whose context is below the set's MinContextTokens does not run the
// workload (a not-run record says why). promptsDirectory is where a prompt
// set workload reads its prompts (--prompts); the other workloads ignore it.
func ConfigFor(id string, maxContextTokens int, promptsDirectory string, requestTimeout time.Duration, toolVersion string) (Config, error) {
	workload, ok := Workloads[id]
	if !ok {
		return Config{}, UnknownWorkloadError(id)
	}
	if set := workload.PromptSet; set != nil {
		if promptsDirectory == "" {
			return Config{}, fmt.Errorf("workload %s reads a prompt set: name its directory with --prompts", id)
		}
		config := Config{
			Workload:                   workload.ID,
			AnswerTokens:               workload.AnswerTokens,
			Levels:                     workload.Levels,
			MeasureThrough:             workload.MeasureThrough,
			MaxConcurrency:             workload.Levels[len(workload.Levels)-1],
			MinRequests:                workload.MinRequests,
			PlateauOn:                  workload.PlateauOn,
			PlateauGainPercent:         workload.PlateauGainPercent,
			StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
			RequestTimeout:             requestTimeout,
			ToolVersion:                toolVersion,
			PromptSet: &PromptSetConfig{
				Directory:        promptsDirectory,
				SHA256SumsDigest: set.SHA256SumsDigest,
				Prompts:          set.Prompts,
				OrderSeed:        set.OrderSeed,
				Temperature:      set.Temperature,
				TopP:             set.TopP,
			},
		}
		if maxContextTokens > 0 && maxContextTokens < set.MinContextTokens {
			config.NotRunReason = fmt.Sprintf("the model's context of %d tokens is below the %d tokens the longest prompt "+
				"of this workload needs with its longest answer (%d tokens)", maxContextTokens, set.MinContextTokens, workload.AnswerTokens)
		}
		return config, nil
	}
	config := Config{
		Workload:                   workload.ID,
		PromptTokens:               workload.PromptTokens,
		PromptTokensMax:            workload.PromptTokensMax,
		AnswerTokensMin:            workload.AnswerTokensMin,
		AnswerTokens:               workload.AnswerTokens,
		Seed:                       workload.Seed,
		IgnoreEOS:                  workload.IgnoreEOS,
		Levels:                     workload.Levels,
		MeasureThrough:             workload.MeasureThrough,
		MaxConcurrency:             workload.Levels[len(workload.Levels)-1],
		MinRequests:                workload.MinRequests,
		PlateauOn:                  workload.PlateauOn,
		PlateauGainPercent:         workload.PlateauGainPercent,
		StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
		RequestTimeout:             requestTimeout,
		ToolVersion:                toolVersion,
	}
	if maxContextTokens > 0 {
		room := max(64, maxContextTokens-workload.AnswerTokens-256)
		config.PromptTokens = min(config.PromptTokens, room)
		if config.PromptTokensMax > 0 {
			config.PromptTokensMax = max(config.PromptTokens, min(config.PromptTokensMax, room))
		}
	}
	return config, nil
}

// WorkloadRecord is one workload as --list-workloads writes it.
type WorkloadRecord struct {
	Type       string `json:"type"`
	Endpoint   string `json:"endpoint"`
	Workload   string `json:"workload"`
	Represents string `json:"represents"`
	// PromptTokens is absent for a prompt set workload: its prompts are the
	// set's own lengths.
	PromptTokens               int     `json:"prompt_tokens,omitempty"`
	PromptTokensMax            int     `json:"prompt_tokens_max,omitempty"`
	AnswerTokensMin            int     `json:"answer_tokens_min,omitempty"`
	AnswerTokens               int     `json:"answer_tokens"`
	Distribution               string  `json:"distribution,omitempty"`
	Seed                       int64   `json:"seed,omitempty"`
	IgnoreEOS                  bool    `json:"ignore_eos"`
	Levels                     []int   `json:"levels"`
	MeasureThrough             int     `json:"measure_through"`
	MinRequests                int     `json:"min_requests"`
	PlateauOn                  string  `json:"plateau_on"`
	PlateauGainPercent         float64 `json:"plateau_gain_percent"`
	StopAfterLevelsWithoutGain int     `json:"stop_after_levels_without_gain"`
	// The prompt set of a prompt set workload; absent for the others.
	PromptsSHA256SumsDigest string   `json:"prompts_sha256sums_digest,omitempty"`
	Prompts                 int      `json:"prompts,omitempty"`
	PromptOrderSeed         int64    `json:"prompt_order_seed,omitempty"`
	Temperature             *float64 `json:"temperature,omitempty"`
	TopP                    *float64 `json:"top_p,omitempty"`
	MinContextTokens        int      `json:"min_context_tokens,omitempty"`
}

// WorkloadRecordOf is a workload's definition as one JSON line.
func WorkloadRecordOf(workload Workload) WorkloadRecord {
	record := workloadRecordWithoutPromptSet(workload)
	if set := workload.PromptSet; set != nil {
		record.PromptsSHA256SumsDigest = set.SHA256SumsDigest
		record.Prompts = set.Prompts
		record.PromptOrderSeed = set.OrderSeed
		record.Temperature = ptr(set.Temperature)
		record.TopP = ptr(set.TopP)
		record.MinContextTokens = set.MinContextTokens
	}
	return record
}

func workloadRecordWithoutPromptSet(workload Workload) WorkloadRecord {
	return WorkloadRecord{
		Type:                       "workload",
		Endpoint:                   EndpointChatCompletions,
		Workload:                   workload.ID,
		Represents:                 workload.Represents,
		PromptTokens:               workload.PromptTokens,
		PromptTokensMax:            workload.PromptTokensMax,
		AnswerTokensMin:            workload.AnswerTokensMin,
		AnswerTokens:               workload.AnswerTokens,
		Distribution:               workload.Distribution,
		Seed:                       workload.Seed,
		IgnoreEOS:                  workload.IgnoreEOS,
		Levels:                     workload.Levels,
		MeasureThrough:             workload.MeasureThrough,
		MinRequests:                workload.MinRequests,
		PlateauOn:                  string(workload.PlateauOn),
		PlateauGainPercent:         workload.PlateauGainPercent,
		StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
	}
}
