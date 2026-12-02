package ladder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/load-generator/internal/openai"
)

// fakeEmbeddingEngine answers embeddings: one vector of `dimensions` values
// per input, and a token count of each input's words plus 2 (the model's
// special tokens), so the calibration must find the fixed tokens to size
// inputs right. It records the inputs it saw.
type fakeEmbeddingEngine struct {
	dimensions int
	requests   atomic.Int64
	failAfter  int64
	inputs     chan string
	batchSizes chan int
}

func (engine *fakeEmbeddingEngine) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	var body struct {
		Input          []string `json:"input"`
		EncodingFormat string   `json:"encoding_format"`
	}
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil || body.EncodingFormat != "float" {
		http.Error(writer, fmt.Sprintf("bad request: %v, encoding %q", err, body.EncodingFormat), http.StatusBadRequest)
		return
	}
	count := engine.requests.Add(1)
	if engine.failAfter > 0 && count > engine.failAfter {
		http.Error(writer, `{"error":{"message":"engine out of memory"}}`, http.StatusInternalServerError)
		return
	}
	select {
	case engine.batchSizes <- len(body.Input):
	default:
	}
	tokens := 0
	vector := make([]string, engine.dimensions)
	for index := range vector {
		vector[index] = "0.5"
	}
	data := make([]string, len(body.Input))
	for index, input := range body.Input {
		select {
		case engine.inputs <- input:
		default:
		}
		tokens += len(strings.Fields(input)) + 2
		data[index] = `{"embedding":[` + strings.Join(vector, ",") + `]}`
	}
	_, _ = fmt.Fprintf(writer, `{"data":[%s],"usage":{"prompt_tokens":%d,"total_tokens":%d}}`, strings.Join(data, ","), tokens, tokens)
}

func embeddingConfig() EmbeddingConfig {
	return EmbeddingConfig{
		Workload: "embed-text-query/1.0.0", Model: "test", Modality: EmbeddingModalityText,
		InputTokens: 32, InputsPerRequest: 1, Levels: []int{1, 2, 4},
		MeasureThrough: 4, MinRequests: 4, PlateauGainPercent: 5, StopAfterLevelsWithoutGain: 100,
		RequestTimeout: 30 * time.Second, ToolVersion: "test",
	}
}

func runEmbeddings(t *testing.T, engine *fakeEmbeddingEngine, config EmbeddingConfig) []map[string]any {
	t.Helper()
	server := httptest.NewServer(engine)
	defer server.Close()
	var out bytes.Buffer
	runner := &EmbeddingRunner{Client: &openai.Client{BaseURL: server.URL + "/v1"}, Config: config, Emitter: NewEmitter(&out)}
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("stdout line %q is not JSON: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func TestAnEmbeddingsLadderWritesStartCalibrationLevelsAndEnd(t *testing.T) {
	engine := &fakeEmbeddingEngine{dimensions: 8, inputs: make(chan string, 1), batchSizes: make(chan int, 1)}
	records := runEmbeddings(t, engine, embeddingConfig())
	types := []string{}
	for _, record := range records {
		types = append(types, record["type"].(string))
	}
	if strings.Join(types, ",") != "start,calibration,level,level,level,end" {
		t.Fatalf("records %v", types)
	}
	if records[0]["endpoint"] != EndpointEmbeddings || records[0]["input_tokens"].(float64) != 32 || records[0]["encoding_format"] != "float" {
		t.Fatalf("start %v", records[0])
	}
	// 1 token per word, 2 special tokens and the 1-word unique start: 29
	// random words make the 32 tokens asked for.
	if calibration := records[1]; calibration["words_per_input"].(float64) != 29 || calibration["input_tokens"].(float64) != 32 {
		t.Fatalf("calibration %v", calibration)
	}
	for _, level := range records[2:5] {
		for _, field := range []string{"window_seconds", "inputs_per_second", "input_tokens_per_second",
			"request_latency_seconds_p50", "request_latency_seconds_p90", "request_latency_seconds_p95"} {
			if _, ok := level[field].(float64); !ok {
				t.Errorf("level %v lacks %s", level["concurrency"], field)
			}
		}
		if want := max(4, 2*int(level["concurrency"].(float64))); int(level["requests"].(float64)) != want || level["requests_failed"].(float64) != 0 {
			t.Errorf("level %v", level)
		}
		// Every input is 32 tokens, so the token rate is 32 times the input rate.
		inputs, tokens := level["inputs_per_second"].(float64), level["input_tokens_per_second"].(float64)
		if inputs <= 0 || tokens < inputs*31.9 || tokens > inputs*32.1 {
			t.Errorf("level %v: %v inputs/s and %v tokens/s", level["concurrency"], inputs, tokens)
		}
	}
	if end := records[5]; end["stop_reason"] != StopMaxConcurrency || end["vector_dimensions"].(float64) != 8 {
		t.Fatalf("end %v", end)
	}
}

func TestAnIndexingRequestCarriesItsBatchOfUniqueInputs(t *testing.T) {
	engine := &fakeEmbeddingEngine{dimensions: 4, inputs: make(chan string, 4096), batchSizes: make(chan int, 4096)}
	config := embeddingConfig()
	config.Workload, config.InputTokens, config.InputsPerRequest, config.Levels = "embed-text-indexing/1.0.0", 64, 8, []int{1, 2}
	records := runEmbeddings(t, engine, config)
	close(engine.inputs)
	close(engine.batchSizes)
	// The three calibration requests carry one input; every measured request a batch.
	sizes := map[int]int{}
	for size := range engine.batchSizes {
		sizes[size]++
	}
	if sizes[1] != 3 || sizes[8] == 0 || len(sizes) != 2 {
		t.Fatalf("batch sizes %v", sizes)
	}
	starts := map[string]bool{}
	for input := range engine.inputs {
		start := strings.Fields(input)[0]
		if starts[start] {
			t.Fatalf("two inputs start with %q", start)
		}
		starts[start] = true
	}
	// Inputs per second counts a batch input by input: 8 times the requests.
	for _, level := range records[2:4] {
		if level["inputs_per_second"].(float64) <= 0 {
			t.Fatalf("level %v", level)
		}
	}
}

func TestAnEmbeddingsWorkloadLongerThanTheContextIsNotRunAndSaysWhy(t *testing.T) {
	config, err := EmbeddingConfigFor("embed-text-indexing/1.0.0", 256, time.Minute, "test")
	if err != nil {
		t.Fatal(err)
	}
	config.Model = "test"
	engine := &fakeEmbeddingEngine{dimensions: 4}
	records := runEmbeddings(t, engine, config)
	if len(records) != 1 || records[0]["type"] != "not-run" || records[0]["workload"] != "embed-text-indexing/1.0.0" ||
		!strings.Contains(records[0]["reason"].(string), "longer than the model's context of 256 tokens") {
		t.Fatalf("records %v", records)
	}
	if engine.requests.Load() != 0 {
		t.Fatalf("a workload that was not run sent %d requests", engine.requests.Load())
	}
}

func TestAFailedEmbeddingsRequestEndsTheLadderWithItsReason(t *testing.T) {
	// The three calibration requests and level 1's succeed, then the engine fails.
	engine := &fakeEmbeddingEngine{dimensions: 4, failAfter: 3 + 4}
	records := runEmbeddings(t, engine, embeddingConfig())
	last := records[len(records)-1]
	if last["stop_reason"] != StopRequestFailed || last["vector_dimensions"].(float64) != 4 {
		t.Fatalf("end %v", last)
	}
	failure, _ := records[len(records)-2]["first_failure"].(string)
	if !strings.Contains(failure, "500") || !strings.Contains(failure, "engine out of memory") {
		t.Fatalf("the failure lost the status or the body: %q", failure)
	}
}

func TestTheEmbeddingsPlateauIsTheLowestLevelNearTheBest(t *testing.T) {
	level := func(concurrency int, rate float64) embeddingLevel {
		return embeddingLevel{record: EmbeddingLevelRecord{Concurrency: concurrency}, inputsPerSecond: rate}
	}
	earlier := []embeddingLevel{level(1, 600), level(2, 1150), level(4, 1980), level(8, 2390)}
	if gainsOver(2450, earlier, 5) {
		t.Error("2.5 percent over the best counted as a gain above 5 percent")
	}
	if plateau := embeddingPlateau(append(earlier, level(12, 2450), level(16, 2470))); plateau != 8 {
		t.Errorf("plateau %d, want 8", plateau)
	}
}

func TestTheEmbeddingsWindowCountsTheBatchesAnsweredInsideIt(t *testing.T) {
	start := time.Unix(1000, 0)
	at := func(seconds float64) time.Time { return start.Add(time.Duration(seconds * float64(time.Second))) }
	requests := []embeddingRequest{
		// Answered before the window: not counted.
		{sentAt: at(-2), endedAt: at(-1), inputs: 32, tokens: 16384},
		// Answered inside, from the sample: counted, and its latency taken.
		{sentAt: at(1), endedAt: at(3), inputs: 32, tokens: 16384, counted: true},
		// Sent before, answered inside: its throughput counts, not its latency.
		{sentAt: at(-1), endedAt: at(2), inputs: 32, tokens: 16384},
	}
	figures := computeEmbeddingWindow(requests, start, at(4))
	if *figures.inputsPerSecond != 16 || *figures.inputTokensPerSecond != 8192 || *figures.latency[0] != 2 {
		t.Fatalf("figures %v %v %v", *figures.inputsPerSecond, *figures.inputTokensPerSecond, *figures.latency[0])
	}
}
