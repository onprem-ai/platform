package ladder

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// A DecisionWorkload is one versioned way of measuring a replica's typed
// decisions: one case per request to the OpenAI Decisions API
// (POST /v1/decisions), each one input and one question about it (a
// predicate or a choice), the cases, the order they are sent in, and the
// ladder. One id fixes all of it, so two results of one id sent the same
// cases; results compare when name and major version match, as for the
// other workloads.
//
// The cases are read from a directory the job mounts read-only (--cases):
// one JSON object per line in the workload's case file. The workload pins the
// file's sha256, and a file that differs is refused before any request is
// sent, so every run of one id reads the same bytes. Every case carries its
// gold answer, which no request sends: the run counts the answers that equal
// it.
//
// After the ladder, the workload sends every case once at the plateau
// concurrency (the full pass) and scores the answers: the accuracy.
//
// A definition never changes without its version; the test
// TestEveryDecisionWorkloadDefinitionIsPinned fails when one does.
type DecisionWorkload struct {
	// ID is name/major.minor.patch, for example decide-text/1.0.1.
	ID         string
	Represents string
	// CasesFile is the case file's name in the case set.
	CasesFile string
	// CasesSHA256 is the sha256 of the case file.
	CasesSHA256 string
	// Cases is how many cases the file holds.
	Cases int
	// ImageInput says every case carries one image with its text.
	ImageInput bool
	// CaseOrderSeed shuffles the cases once into the order every run sends
	// them in; each request takes the next case, wrapping after the last.
	CaseOrderSeed int64

	Levels                     []int
	MeasureThrough             int
	MinRequests                int
	PlateauGainPercent         float64
	StopAfterLevelsWithoutGain int
}

// The ladder of every decision workload version: the OCR ladder to 512,
// since a decision is one short request and a small model on one GPU still
// gains above 128.
var decisionLadderV1 = []int{1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64, 80, 96, 112, 128, 160, 192, 256, 384, 512}

// DecisionWorkloads are every decision workload this tool measures, by ID.
var DecisionWorkloads = map[string]DecisionWorkload{
	"decide-text/1.0.1": {
		ID: "decide-text/1.0.1",
		Represents: "typed decisions about text: the 7,516 text cases built from JevBench (content safety, " +
			"agent safety, intent, medicine, examinations), one input and one yes/no or choice question per request; " +
			"concurrency 1 is one decision in a request path, the plateau a batch job",
		CasesFile:                  "text-cases.jsonl",
		CasesSHA256:                DecisionTextCasesV1SHA256,
		Cases:                      7516,
		CaseOrderSeed:              1,
		Levels:                     decisionLadderV1,
		MeasureThrough:             32,
		MinRequests:                200,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	"decide-image/1.0.1": {
		ID: "decide-image/1.0.1",
		Represents: "typed decisions about an image: the 751 image cases built from JevBench (science questions " +
			"with a figure, radiology images), one image with its text and one yes/no or choice question per request",
		CasesFile:                  "image-cases.jsonl",
		CasesSHA256:                DecisionImageCasesV1SHA256,
		Cases:                      751,
		ImageInput:                 true,
		CaseOrderSeed:              1,
		Levels:                     decisionLadderV1,
		MeasureThrough:             32,
		MinRequests:                200,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
}

// DecisionWorkloadIDs are every decision workload ID, sorted.
func DecisionWorkloadIDs() []string {
	ids := make([]string, 0, len(DecisionWorkloads))
	for id := range DecisionWorkloads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// IsDecisionWorkload reports whether id names a decision workload.
func IsDecisionWorkload(id string) bool {
	_, ok := DecisionWorkloads[strings.TrimSpace(id)]
	return ok
}

// DecisionConfig holds every setting of one decision ladder run.
type DecisionConfig struct {
	Workload                   string
	Model                      string
	CasesDirectory             string
	CasesFile                  string
	CasesSHA256                string
	Cases                      int
	ImageInput                 bool
	CaseOrderSeed              int64
	Levels                     []int
	MeasureThrough             int
	MinRequests                int
	PlateauGainPercent         float64
	StopAfterLevelsWithoutGain int
	// LevelsChosen and RequestsPerLevel: as in Config (ChooseLevels). A run
	// at chosen levels makes no full pass.
	LevelsChosen     bool
	RequestsPerLevel int
	RequestTimeout   time.Duration
	ToolVersion      string
}

// DecisionConfigFor builds the run's settings from a workload and the
// directory its cases are mounted at.
func DecisionConfigFor(id, casesDirectory string, requestTimeout time.Duration, toolVersion string) (DecisionConfig, error) {
	workload, ok := DecisionWorkloads[id]
	if !ok {
		return DecisionConfig{}, UnknownWorkloadError(id)
	}
	if casesDirectory == "" {
		return DecisionConfig{}, fmt.Errorf("workload %s reads decision cases: name their directory with --cases", id)
	}
	return DecisionConfig{
		Workload:                   workload.ID,
		CasesDirectory:             casesDirectory,
		CasesFile:                  workload.CasesFile,
		CasesSHA256:                workload.CasesSHA256,
		Cases:                      workload.Cases,
		ImageInput:                 workload.ImageInput,
		CaseOrderSeed:              workload.CaseOrderSeed,
		Levels:                     workload.Levels,
		MeasureThrough:             workload.MeasureThrough,
		MinRequests:                workload.MinRequests,
		PlateauGainPercent:         workload.PlateauGainPercent,
		StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
		RequestTimeout:             requestTimeout,
		ToolVersion:                toolVersion,
	}, nil
}

// ChooseLevels is Config.ChooseLevels for a decision workload.
func (config *DecisionConfig) ChooseLevels(levels []int, requestsPerLevel int) {
	config.Levels = levels
	config.LevelsChosen = true
	config.RequestsPerLevel = requestsPerLevel
}

// Validate refuses settings the ladder cannot run with: a defect of a
// workload definition, named with the workload.
func (config DecisionConfig) Validate() error {
	problem := ""
	switch {
	case config.CasesDirectory == "":
		problem = "it names no case directory"
	case config.CasesFile == "":
		problem = "it names no case file"
	case len(config.CasesSHA256) != 64:
		problem = fmt.Sprintf("its case file sha256 %q is not a sha256", config.CasesSHA256)
	case config.Cases <= 0:
		problem = fmt.Sprintf("its case count %d is not above 0", config.Cases)
	case len(config.Levels) == 0:
		problem = "it has no concurrency levels"
	case config.MinRequests <= 0:
		problem = fmt.Sprintf("its smallest sample %d is not above 0", config.MinRequests)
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

// DecisionWorkloadRecord is one decision workload as --list-workloads writes
// it.
type DecisionWorkloadRecord struct {
	Type                       string  `json:"type"`
	Endpoint                   string  `json:"endpoint"`
	Workload                   string  `json:"workload"`
	Represents                 string  `json:"represents"`
	CasesFile                  string  `json:"cases_file"`
	CasesSHA256                string  `json:"cases_sha256"`
	Cases                      int     `json:"cases"`
	ImageInput                 bool    `json:"image_input"`
	CaseOrderSeed              int64   `json:"case_order_seed"`
	Levels                     []int   `json:"levels"`
	MeasureThrough             int     `json:"measure_through"`
	MinRequests                int     `json:"min_requests"`
	PlateauOn                  string  `json:"plateau_on"`
	PlateauGainPercent         float64 `json:"plateau_gain_percent"`
	StopAfterLevelsWithoutGain int     `json:"stop_after_levels_without_gain"`
}

// DecisionWorkloadRecordOf is a workload's definition as one JSON line.
func DecisionWorkloadRecordOf(workload DecisionWorkload) DecisionWorkloadRecord {
	return DecisionWorkloadRecord{
		Type:                       "workload",
		Endpoint:                   EndpointDecisions,
		Workload:                   workload.ID,
		Represents:                 workload.Represents,
		CasesFile:                  workload.CasesFile,
		CasesSHA256:                workload.CasesSHA256,
		Cases:                      workload.Cases,
		ImageInput:                 workload.ImageInput,
		CaseOrderSeed:              workload.CaseOrderSeed,
		Levels:                     workload.Levels,
		MeasureThrough:             workload.MeasureThrough,
		MinRequests:                workload.MinRequests,
		PlateauOn:                  "decisions_per_second",
		PlateauGainPercent:         workload.PlateauGainPercent,
		StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
	}
}
