package ladder

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// An EmbeddingWorkload is one versioned way of measuring a replica's
// embeddings endpoint (POST /v1/embeddings): the modality and length of
// every input, how many inputs one request carries, and the ladder. One id
// fixes all of it, so two results of one id sent the same inputs; results
// compare when name and major version match, as for the text generation
// workloads.
//
// Every request asks for the model's full vector as a JSON list of floats
// (no dimensions, encoding_format float): a model trained for shorter
// vectors still computes the full one and cuts it, so the full vector is
// the largest answer to send and the one every model can give. No input
// carries an instruction prefix.
//
// A definition never changes without its version; the test
// TestEveryEmbeddingWorkloadDefinitionIsPinned fails when one does.
type EmbeddingWorkload struct {
	// ID is name/major.minor.patch, for example embed-text-query/1.0.0.
	ID         string
	Represents string
	// Modality is what one input is: "text".
	Modality string
	// InputTokens is one input's length in the engine's own tokens, its
	// special tokens included.
	InputTokens      int
	InputsPerRequest int

	Levels                     []int
	MeasureThrough             int
	MinRequests                int
	PlateauGainPercent         float64
	StopAfterLevelsWithoutGain int
}

// EmbeddingModalityText is a text input.
const EmbeddingModalityText = "text"

// EmbeddingWorkloads are every embeddings workload this tool measures, by ID.
var EmbeddingWorkloads = map[string]EmbeddingWorkload{
	"embed-text-query/1.0.0": {
		ID:                         "embed-text-query/1.0.0",
		Represents:                 "a user's search question embedded before the search: one input of one or two sentences per request; its latency is the user's wait",
		Modality:                   EmbeddingModalityText,
		InputTokens:                32,
		InputsPerRequest:           1,
		Levels:                     ladderV1,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	"embed-text-indexing/1.0.0": {
		ID:                         "embed-text-indexing/1.0.0",
		Represents:                 "documents loaded into a vector store: batches of 32 chunks of 512 tokens per request; its inputs per second is the loading speed",
		Modality:                   EmbeddingModalityText,
		InputTokens:                512,
		InputsPerRequest:           32,
		Levels:                     embeddingIndexingLadderV1,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	// 1.1.0 is 1.0.0 with chunks of 500 tokens: 512 is the whole context of
	// many embedding models, and the calibration sizes the inputs only to a
	// few tokens, so 512-token chunks came out longer than such a context.
	// The inputs differ by 2 percent, so 1.1.0 compares with 1.0.0.
	"embed-text-indexing/1.1.0": {
		ID:                         "embed-text-indexing/1.1.0",
		Represents:                 "documents loaded into a vector store: batches of 32 chunks of 500 tokens per request; its inputs per second is the loading speed",
		Modality:                   EmbeddingModalityText,
		InputTokens:                500,
		InputsPerRequest:           32,
		Levels:                     embeddingIndexingLadderV1,
		MeasureThrough:             32,
		MinRequests:                20,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
}

// The ladder of every embed-text-indexing version.
var embeddingIndexingLadderV1 = []int{1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64}

// EmbeddingWorkloadIDs are every embeddings workload ID, sorted.
func EmbeddingWorkloadIDs() []string {
	ids := make([]string, 0, len(EmbeddingWorkloads))
	for id := range EmbeddingWorkloads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// AllWorkloadIDs are every workload ID of every kind, sorted.
func AllWorkloadIDs() []string {
	ids := append(WorkloadIDs(), EmbeddingWorkloadIDs()...)
	ids = append(ids, OCRWorkloadIDs()...)
	ids = append(ids, DecisionWorkloadIDs()...)
	sort.Strings(ids)
	return ids
}

// UnknownWorkloadError names the workloads this tool measures.
func UnknownWorkloadError(id string) error {
	return fmt.Errorf("unknown workload %q; this load generator measures %s", id, strings.Join(AllWorkloadIDs(), ", "))
}

// EmbeddingConfig holds every setting of one embeddings ladder run.
type EmbeddingConfig struct {
	Workload                   string
	Model                      string
	Modality                   string
	InputTokens                int
	InputsPerRequest           int
	Levels                     []int
	MeasureThrough             int
	MinRequests                int
	PlateauGainPercent         float64
	StopAfterLevelsWithoutGain int
	// LevelsChosen and RequestsPerLevel: as in Config (ChooseLevels).
	LevelsChosen     bool
	RequestsPerLevel int
	RequestTimeout   time.Duration
	ToolVersion      string
	// NotRunReason, when set, says why the workload cannot run on this
	// model; the runner writes it as a not-run record and sends nothing.
	NotRunReason string
}

// EmbeddingConfigFor builds the run's settings from a workload. An input
// longer than maxContextTokens (when above 0) is never cut: a cut input
// would be another workload under the same id, so the workload is not run
// and says why.
func EmbeddingConfigFor(id string, maxContextTokens int, requestTimeout time.Duration, toolVersion string) (EmbeddingConfig, error) {
	workload, ok := EmbeddingWorkloads[id]
	if !ok {
		return EmbeddingConfig{}, UnknownWorkloadError(id)
	}
	config := EmbeddingConfig{
		Workload:                   workload.ID,
		Modality:                   workload.Modality,
		InputTokens:                workload.InputTokens,
		InputsPerRequest:           workload.InputsPerRequest,
		Levels:                     workload.Levels,
		MeasureThrough:             workload.MeasureThrough,
		MinRequests:                workload.MinRequests,
		PlateauGainPercent:         workload.PlateauGainPercent,
		StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
		RequestTimeout:             requestTimeout,
		ToolVersion:                toolVersion,
	}
	if maxContextTokens > 0 && workload.InputTokens > maxContextTokens {
		config.NotRunReason = fmt.Sprintf("its inputs of %d tokens are longer than the model's context of %d tokens", workload.InputTokens, maxContextTokens)
	}
	return config, nil
}

// Validate refuses settings the ladder cannot run with: a defect of a
// workload definition, named with the workload.
func (config EmbeddingConfig) Validate() error {
	problem := ""
	switch {
	case config.Modality != EmbeddingModalityText:
		problem = fmt.Sprintf("its modality %q is not %q", config.Modality, EmbeddingModalityText)
	case config.InputTokens <= 0:
		problem = fmt.Sprintf("its input length %d is not above 0", config.InputTokens)
	case config.InputsPerRequest <= 0:
		problem = fmt.Sprintf("its inputs per request %d is not above 0", config.InputsPerRequest)
	case len(config.Levels) == 0:
		problem = "it has no concurrency levels"
	case config.MeasureThrough < 0:
		problem = fmt.Sprintf("its always-measured concurrency %d is negative", config.MeasureThrough)
	case config.MinRequests <= 0:
		problem = fmt.Sprintf("its smallest sample %d is not above 0", config.MinRequests)
	case config.PlateauGainPercent < 0:
		problem = fmt.Sprintf("its plateau gain %g percent is negative", config.PlateauGainPercent)
	case config.StopAfterLevelsWithoutGain <= 0:
		problem = fmt.Sprintf("its levels without gain %d is not above 0", config.StopAfterLevelsWithoutGain)
	case config.RequestTimeout <= 0:
		problem = fmt.Sprintf("its request timeout %s is not above 0", config.RequestTimeout)
	}
	if problem != "" {
		return fmt.Errorf("workload %s cannot run: %s", config.Workload, problem)
	}
	return nil
}

// EmbeddingWorkloadRecord is one embeddings workload as --list-workloads
// writes it.
type EmbeddingWorkloadRecord struct {
	Type                       string  `json:"type"`
	Endpoint                   string  `json:"endpoint"`
	Workload                   string  `json:"workload"`
	Represents                 string  `json:"represents"`
	Modality                   string  `json:"modality"`
	InputTokens                int     `json:"input_tokens"`
	InputsPerRequest           int     `json:"inputs_per_request"`
	EncodingFormat             string  `json:"encoding_format"`
	Levels                     []int   `json:"levels"`
	MeasureThrough             int     `json:"measure_through"`
	MinRequests                int     `json:"min_requests"`
	PlateauOn                  string  `json:"plateau_on"`
	PlateauGainPercent         float64 `json:"plateau_gain_percent"`
	StopAfterLevelsWithoutGain int     `json:"stop_after_levels_without_gain"`
}

// EmbeddingWorkloadRecordOf is a workload's definition as one JSON line.
func EmbeddingWorkloadRecordOf(workload EmbeddingWorkload) EmbeddingWorkloadRecord {
	return EmbeddingWorkloadRecord{
		Type:                       "workload",
		Endpoint:                   EndpointEmbeddings,
		Workload:                   workload.ID,
		Represents:                 workload.Represents,
		Modality:                   workload.Modality,
		InputTokens:                workload.InputTokens,
		InputsPerRequest:           workload.InputsPerRequest,
		EncodingFormat:             "float",
		Levels:                     workload.Levels,
		MeasureThrough:             workload.MeasureThrough,
		MinRequests:                workload.MinRequests,
		PlateauOn:                  "inputs_per_second",
		PlateauGainPercent:         workload.PlateauGainPercent,
		StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
	}
}

// The endpoints a workload sends its requests to, relative to the base URL's
// host, as records name them (endpoint).
const (
	EndpointChatCompletions = "/v1/chat/completions"
	EndpointEmbeddings      = "/v1/embeddings"
	EndpointDecisions       = "/v1/decisions"
)
