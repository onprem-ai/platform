package ladder

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// An OCRWorkload is one versioned way of measuring a replica's OCR speed:
// one page image per request to the chat completions endpoint
// (POST /v1/chat/completions, the page as an image_url data URL, no text),
// the answer settings, the pages, the order they are sent in, and the ladder.
// One id fixes all of it, so two results of one id sent the same pages; results
// compare when name and major version match, as for the other workloads.
//
// The pages are read from a directory the job mounts read-only (--pages):
// one JPEG per page under its category's directory, and a SHA256SUMS file
// listing every page. The workload pins the sha256 of that SHA256SUMS, and a
// directory whose SHA256SUMS differs is refused before any request is sent,
// so every run of one id reads the same bytes.
//
// A workload with a full pass sends, after its ladder, every page of the set
// once at the plateau concurrency, keeps every answer's text, and has the
// olmOCR-Bench checker score the texts (--ocr-checker): the accuracy.
//
// A definition never changes without its version; the test
// TestEveryOCRWorkloadDefinitionIsPinned fails when one does.
type OCRWorkload struct {
	// ID is name/major.minor.patch, for example ocr-pages/1.0.0.
	ID         string
	Represents string
	// PagesSHA256SumsDigest is the sha256 of the page set's SHA256SUMS file.
	PagesSHA256SumsDigest string
	// Pages is how many page images the set holds.
	Pages int
	// The answer settings every request sends.
	MaxTokens   int
	Temperature float64
	TopP        float64
	// PageOrderSeed shuffles the pages once into the order every run sends
	// them in; each request takes the next page, wrapping after the last.
	PageOrderSeed int64

	Levels                     []int
	MeasureThrough             int
	MinRequests                int
	PlateauGainPercent         float64
	StopAfterLevelsWithoutGain int
	// FullPass says the workload makes a full pass after its ladder and
	// scores it. Left out of a definition without one, so the definitions
	// released before it keep their pinned form.
	FullPass bool `json:",omitempty"`
}

// The ladder of every ocr-pages version: the text workloads' 1.1.0 ladder
// to 512, since a small OCR model on one GPU still gains above 128.
var ocrPagesLadderV1 = []int{1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64, 80, 96, 112, 128, 160, 192, 256, 384, 512}

// OCRWorkloads are every OCR workload this tool measures, by ID.
var OCRWorkloads = map[string]OCRWorkload{
	"ocr-pages/1.0.0": {
		ID: "ocr-pages/1.0.0",
		Represents: "documents read page by page: the 1,403 pages of olmOCR-Bench, one page image per request, " +
			"each answered with its text; concurrency 1 is one user waiting for one document, the plateau a batch job",
		PagesSHA256SumsDigest:      OCRPagesV1SHA256SumsDigest,
		Pages:                      1403,
		MaxTokens:                  3100,
		Temperature:                0.2,
		TopP:                       0.9,
		PageOrderSeed:              1,
		Levels:                     ocrPagesLadderV1,
		MeasureThrough:             32,
		MinRequests:                100,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
	},
	// 1.1.0: the requests and the ladder of 1.0.0, then the full pass. Its
	// levels compare with 1.0.0's.
	"ocr-pages/1.1.0": {
		ID: "ocr-pages/1.1.0",
		Represents: "documents read page by page: the 1,403 pages of olmOCR-Bench, one page image per request, " +
			"each answered with its text; concurrency 1 is one user waiting for one document, the plateau a batch job; " +
			"then every page once, scored by the olmOCR-Bench checker",
		PagesSHA256SumsDigest:      OCRPagesV1SHA256SumsDigest,
		Pages:                      1403,
		MaxTokens:                  3100,
		Temperature:                0.2,
		TopP:                       0.9,
		PageOrderSeed:              1,
		Levels:                     ocrPagesLadderV1,
		MeasureThrough:             32,
		MinRequests:                100,
		PlateauGainPercent:         5,
		StopAfterLevelsWithoutGain: 2,
		FullPass:                   true,
	},
}

// OCRWorkloadIDs are every OCR workload ID, sorted.
func OCRWorkloadIDs() []string {
	ids := make([]string, 0, len(OCRWorkloads))
	for id := range OCRWorkloads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// IsOCRWorkload reports whether id names an OCR workload.
func IsOCRWorkload(id string) bool {
	_, ok := OCRWorkloads[strings.TrimSpace(id)]
	return ok
}

// OCRConfig holds every setting of one OCR ladder run.
type OCRConfig struct {
	Workload                   string
	Model                      string
	PagesDirectory             string
	PagesSHA256SumsDigest      string
	Pages                      int
	MaxTokens                  int
	Temperature                float64
	TopP                       float64
	PageOrderSeed              int64
	Levels                     []int
	MeasureThrough             int
	MinRequests                int
	PlateauGainPercent         float64
	StopAfterLevelsWithoutGain int
	// FullPass: the workload makes a full pass after its ladder, scored by
	// the program at CheckerPath. A run at chosen levels makes none.
	FullPass    bool
	CheckerPath string
	// Prompt, when set, is the text every request sends after its page
	// image (--ocr-prompt): the model's own way of being asked for a page's
	// text. Empty: the page image alone, as the workload defines it.
	Prompt string
	// AnswerConverterPath, when set, is a Python file of the model's deploy
	// profile that turns the model's own answer format into the Markdown the
	// checker reads (--ocr-answer-converter). The checker applies it to
	// every answered page before it scores.
	AnswerConverterPath string
	// LevelsChosen and RequestsPerLevel: as in Config (ChooseLevels).
	LevelsChosen     bool
	RequestsPerLevel int
	RequestTimeout   time.Duration
	ToolVersion      string
}

// OCRConfigFor builds the run's settings from a workload, the directory its
// pages are mounted at, the checker program that scores a full pass
// (--ocr-checker), and the model's answer converter, when it has one
// (--ocr-answer-converter). A workload without a full pass ignores both.
func OCRConfigFor(id, pagesDirectory, checkerPath, answerConverterPath string, requestTimeout time.Duration, toolVersion string) (OCRConfig, error) {
	workload, ok := OCRWorkloads[id]
	if !ok {
		return OCRConfig{}, UnknownWorkloadError(id)
	}
	if pagesDirectory == "" {
		return OCRConfig{}, fmt.Errorf("workload %s reads page images: name their directory with --pages", id)
	}
	if workload.FullPass && checkerPath == "" {
		return OCRConfig{}, fmt.Errorf("workload %s scores its full pass with the olmOCR-Bench checker: name the checker program with --ocr-checker "+
			"(the OCR load generator image carries it at /opt/ocr-checker/score.py; the image without it measures ocr-pages/1.0.0, which makes no full pass)", id)
	}
	return OCRConfig{
		Workload:                   workload.ID,
		PagesDirectory:             pagesDirectory,
		PagesSHA256SumsDigest:      workload.PagesSHA256SumsDigest,
		Pages:                      workload.Pages,
		MaxTokens:                  workload.MaxTokens,
		Temperature:                workload.Temperature,
		TopP:                       workload.TopP,
		PageOrderSeed:              workload.PageOrderSeed,
		Levels:                     workload.Levels,
		MeasureThrough:             workload.MeasureThrough,
		MinRequests:                workload.MinRequests,
		PlateauGainPercent:         workload.PlateauGainPercent,
		StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
		FullPass:                   workload.FullPass,
		CheckerPath:                checkerPath,
		AnswerConverterPath:        answerConverterPath,
		RequestTimeout:             requestTimeout,
		ToolVersion:                toolVersion,
	}, nil
}

// Validate refuses settings the ladder cannot run with: a defect of a
// workload definition, named with the workload.
func (config OCRConfig) Validate() error {
	problem := ""
	switch {
	case config.PagesDirectory == "":
		problem = "it names no page directory"
	case len(config.PagesSHA256SumsDigest) != 64:
		problem = fmt.Sprintf("its page set digest %q is not a sha256", config.PagesSHA256SumsDigest)
	case config.Pages <= 0:
		problem = fmt.Sprintf("its page count %d is not above 0", config.Pages)
	case config.MaxTokens <= 0:
		problem = fmt.Sprintf("its answer limit %d is not above 0", config.MaxTokens)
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

// OCRWorkloadRecord is one OCR workload as --list-workloads writes it.
type OCRWorkloadRecord struct {
	Type                       string  `json:"type"`
	Endpoint                   string  `json:"endpoint"`
	Workload                   string  `json:"workload"`
	Represents                 string  `json:"represents"`
	PagesSHA256SumsDigest      string  `json:"pages_sha256sums_digest"`
	Pages                      int     `json:"pages"`
	MaxTokens                  int     `json:"max_tokens"`
	Temperature                float64 `json:"temperature"`
	TopP                       float64 `json:"top_p"`
	PageOrderSeed              int64   `json:"page_order_seed"`
	Levels                     []int   `json:"levels"`
	MeasureThrough             int     `json:"measure_through"`
	MinRequests                int     `json:"min_requests"`
	PlateauOn                  string  `json:"plateau_on"`
	PlateauGainPercent         float64 `json:"plateau_gain_percent"`
	StopAfterLevelsWithoutGain int     `json:"stop_after_levels_without_gain"`
	// FullPass: the workload makes a full pass after its ladder, scored by
	// the olmOCR-Bench checker.
	FullPass bool `json:"full_pass"`
}

// OCRWorkloadRecordOf is a workload's definition as one JSON line.
func OCRWorkloadRecordOf(workload OCRWorkload) OCRWorkloadRecord {
	return OCRWorkloadRecord{
		Type:                       "workload",
		Endpoint:                   EndpointChatCompletions,
		Workload:                   workload.ID,
		Represents:                 workload.Represents,
		PagesSHA256SumsDigest:      workload.PagesSHA256SumsDigest,
		Pages:                      workload.Pages,
		MaxTokens:                  workload.MaxTokens,
		Temperature:                workload.Temperature,
		TopP:                       workload.TopP,
		PageOrderSeed:              workload.PageOrderSeed,
		Levels:                     workload.Levels,
		MeasureThrough:             workload.MeasureThrough,
		MinRequests:                workload.MinRequests,
		PlateauOn:                  "pages_per_minute",
		PlateauGainPercent:         workload.PlateauGainPercent,
		StopAfterLevelsWithoutGain: workload.StopAfterLevelsWithoutGain,
		FullPass:                   workload.FullPass,
	}
}
