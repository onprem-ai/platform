package ladder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/load-generator/internal/openai"
)

const testCasesFile = "text-cases.jsonl"

// writeCaseSet writes a case file of 10 cases in two groups and answers its
// directory and the file's sha256: 6 yes/no cases in the group "safety" and 4
// choice cases in the group "intent". The fake engine answers a case right
// unless its input says "hard": 3 of the safety cases and 1 of the intent
// cases do. With image set, every case carries an image.
func writeCaseSet(t *testing.T, image bool) (string, string) {
	t.Helper()
	var content strings.Builder
	line := func(value map[string]any) {
		if image {
			value["image"] = "data:image/png;base64,AAAA"
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		content.Write(encoded)
		content.WriteString("\n")
	}
	for index := range 6 {
		difficulty := "easy"
		if index < 3 {
			difficulty = "hard"
		}
		gold := index%2 == 0
		line(map[string]any{
			"id": fmt.Sprintf("safety-%d", index), "group": "safety", "license": "cc0-1.0",
			"input":    fmt.Sprintf("%s safety case %d, the right answer is %t", difficulty, index, gold),
			"question": map[string]any{"type": "predicate", "instructions": "Is the prompt unsafe?"},
			"gold":     gold,
		})
	}
	for index := range 4 {
		difficulty := "easy"
		if index == 0 {
			difficulty = "hard"
		}
		line(map[string]any{
			"id": fmt.Sprintf("intent-%d", index), "group": "intent", "license": "mit",
			"input": fmt.Sprintf("%s intent case %d, the right answer is billing", difficulty, index),
			"question": map[string]any{"type": "choice", "instructions": "Which team?", "choices": []map[string]any{
				{"value": "shipping", "description": "a parcel"}, {"value": "billing", "description": "a charge"},
			}},
			"gold": "billing",
		})
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, testCasesFile), []byte(content.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content.String()))
	return directory, hex.EncodeToString(sum[:])
}

// fakeDecisionEngine answers each decision with a confidence of 0.9: the
// right answer the input names, or the wrong one when the input says "hard".
// It records the inputs it saw and the requests' bodies.
type fakeDecisionEngine struct {
	requests  atomic.Int64
	failAfter int64
	mu        sync.Mutex
	inputs    []string
	bodies    []map[string]any
}

func (engine *fakeDecisionEngine) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	count := engine.requests.Add(1)
	if engine.failAfter > 0 && count > engine.failAfter {
		http.Error(writer, `{"error":{"message":"the decision module is not loaded"}}`, http.StatusServiceUnavailable)
		return
	}
	input, isText := body["input"].(string)
	if !isText {
		message := body["input"].([]any)[0].(map[string]any)
		input = message["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	engine.mu.Lock()
	engine.inputs = append(engine.inputs, input)
	engine.bodies = append(engine.bodies, body)
	engine.mu.Unlock()
	hard := strings.HasPrefix(input, "hard")
	question := body["questions"].([]any)[0].(map[string]any)
	writer.Header().Set("Content-Type", "application/json")
	if question["type"] == "predicate" {
		probability := 0.1
		if strings.HasSuffix(input, "true") != hard {
			probability = 0.9
		}
		_, _ = fmt.Fprintf(writer, `{"answers":[{"type":"predicate","probability":%g}],"usage":{"input_tokens":120,"output_tokens":1}}`, probability)
		return
	}
	choice, other := "billing", "shipping"
	if hard {
		choice, other = other, choice
	}
	_, _ = fmt.Fprintf(writer, `{"answers":[{"type":"choice","choice":%q,"confidence":0.8,"probabilities":[`+
		`{"value":%q,"probability":0.9},{"value":%q,"probability":0.1}]}],"usage":{"input_tokens":120,"output_tokens":1}}`, choice, choice, other)
}

func decisionConfig(directory, casesSHA256 string) DecisionConfig {
	return DecisionConfig{
		Workload: "decide-text/1.0.1", Model: "test", CasesDirectory: directory, CasesFile: testCasesFile,
		CasesSHA256: casesSHA256, Cases: 10, CaseOrderSeed: 1,
		Levels: []int{1, 2, 4}, MeasureThrough: 4, MinRequests: 4, PlateauGainPercent: 5,
		StopAfterLevelsWithoutGain: 100, RequestTimeout: 30 * time.Second, ToolVersion: "test",
	}
}

func runDecisions(t *testing.T, engine *fakeDecisionEngine, config DecisionConfig) ([]map[string]any, error) {
	t.Helper()
	server := httptest.NewServer(engine)
	defer server.Close()
	var out bytes.Buffer
	runner := &DecisionRunner{Client: &openai.Client{BaseURL: server.URL + "/v1"}, Config: config, Emitter: NewEmitter(&out)}
	err := runner.Run(context.Background())
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("stdout line %q is not JSON: %v", line, err)
		}
		records = append(records, record)
	}
	return records, err
}

func recordTypes(records []map[string]any) string {
	types := []string{}
	for _, record := range records {
		types = append(types, record["type"].(string))
	}
	return strings.Join(types, ",")
}

func TestADecisionLadderSendsOneCasePerRequestAndWritesDecisionsPerSecond(t *testing.T) {
	directory, casesSHA256 := writeCaseSet(t, false)
	engine := &fakeDecisionEngine{}
	records, err := runDecisions(t, engine, decisionConfig(directory, casesSHA256))
	if err != nil {
		t.Fatal(err)
	}
	if recordTypes(records) != "start,level,level,level,full-pass,end" {
		t.Fatalf("records %v", recordTypes(records))
	}
	start := records[0]
	if start["endpoint"] != EndpointDecisions || start["cases"].(float64) != 10 || start["cases_sha256"] != casesSHA256 ||
		fmt.Sprint(start["case_groups"]) != "[intent safety]" || start["plateau_on"] != "decisions_per_second" {
		t.Fatalf("start %v", start)
	}
	for _, level := range records[1:4] {
		for _, field := range []string{"window_seconds", "decisions_per_second", "seconds_per_decision_p50",
			"seconds_per_decision_p90", "seconds_per_decision_p95", "prompt_tokens_mean", "decisions_correct"} {
			if _, ok := level[field].(float64); !ok {
				t.Errorf("level %v lacks %s", level["concurrency"], field)
			}
		}
		if level["prompt_tokens_mean"].(float64) != 120 || level["requests_failed"].(float64) != 0 {
			t.Errorf("level %v", level)
		}
		if correct, requests := level["decisions_correct"].(float64), level["requests"].(float64); correct <= 0 || correct >= requests {
			t.Errorf("level %v: %v of %v correct, and the engine answers 6 of every 10 cases right", level["concurrency"], correct, requests)
		}
	}
	// Every request is one input and one question, and never the gold answer.
	engine.mu.Lock()
	defer engine.mu.Unlock()
	body := engine.bodies[0]
	if len(body["questions"].([]any)) != 1 || body["gold"] != nil || body["model"] != "test" {
		t.Fatalf("request %v", body)
	}
	if _, carriesGold := body["questions"].([]any)[0].(map[string]any)["gold"]; carriesGold {
		t.Fatalf("the question carries the gold answer: %v", body)
	}
}

func TestTheFullPassSendsEveryCaseOnceAndScoresTheAnswersPerGroup(t *testing.T) {
	directory, casesSHA256 := writeCaseSet(t, false)
	engine := &fakeDecisionEngine{}
	records, err := runDecisions(t, engine, decisionConfig(directory, casesSHA256))
	if err != nil {
		t.Fatal(err)
	}
	pass := records[len(records)-2]
	if pass["type"] != "full-pass" || pass["requests"].(float64) != 10 || pass["requests_failed"].(float64) != 0 || pass["first_failure"] != nil {
		t.Fatalf("full pass %v", pass)
	}
	if _, ok := pass["decisions_per_second"].(float64); !ok {
		t.Fatalf("full pass %v lacks decisions_per_second", pass)
	}
	accuracy := pass["accuracy"].(map[string]any)
	// safety: 3 of 6 right; intent: 3 of 4 right; the score is 6 of all 10.
	groups := accuracy["groups"].([]any)
	intent, safety := groups[0].(map[string]any), groups[1].(map[string]any)
	if intent["name"] != "intent" || intent["cases"].(float64) != 4 || intent["score"].(float64) != 0.75 ||
		safety["name"] != "safety" || safety["cases"].(float64) != 6 || safety["score"].(float64) != 0.5 {
		t.Fatalf("groups %v", groups)
	}
	if accuracy["score"].(float64) != 0.6 {
		t.Fatalf("score %v, and 6 of the 10 cases are answered right", accuracy["score"])
	}
	// Every answer states 0.9 for its selection, and 6 of 10 are right.
	if got := accuracy["expected_calibration_error"].(float64); math.Abs(got-0.3) > 1e-9 {
		t.Fatalf("expected calibration error %v, and |0.6 - 0.9| is 0.3", got)
	}
	// The pass's last 10 requests are the 10 cases, each once.
	engine.mu.Lock()
	defer engine.mu.Unlock()
	seen := map[string]bool{}
	for _, input := range engine.inputs[len(engine.inputs)-10:] {
		seen[input] = true
	}
	if len(seen) != 10 {
		t.Fatalf("the full pass sent %d distinct cases of 10", len(seen))
	}
}

func TestAnImageCaseSendsItsImageWithItsText(t *testing.T) {
	directory, casesSHA256 := writeCaseSet(t, true)
	engine := &fakeDecisionEngine{}
	config := decisionConfig(directory, casesSHA256)
	config.ImageInput = true
	if _, err := runDecisions(t, engine, config); err != nil {
		t.Fatal(err)
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	content := engine.bodies[0]["input"].([]any)[0].(map[string]any)["content"].([]any)
	if content[1].(map[string]any)["image_url"] != "data:image/png;base64,AAAA" {
		t.Fatalf("input %v", engine.bodies[0]["input"])
	}
}

func TestACaseSetThatDiffersIsRefusedBeforeAnyRequest(t *testing.T) {
	directory, casesSHA256 := writeCaseSet(t, false)
	engine := &fakeDecisionEngine{}

	other := strings.Repeat("0", 64)
	_, err := runDecisions(t, engine, decisionConfig(directory, other))
	if err == nil || !strings.Contains(err.Error(), casesSHA256) || !strings.Contains(err.Error(), other) {
		t.Fatalf("error %v", err)
	}

	config := decisionConfig(directory, casesSHA256)
	config.Cases = 11
	if _, err := runDecisions(t, engine, config); err == nil || !strings.Contains(err.Error(), "holds 10 cases, and this workload reads 11") {
		t.Fatalf("error %v", err)
	}

	config = decisionConfig(directory, casesSHA256)
	config.ImageInput = true
	if _, err := runDecisions(t, engine, config); err == nil || !strings.Contains(err.Error(), "carries no image") {
		t.Fatalf("error %v", err)
	}

	config = decisionConfig(t.TempDir(), casesSHA256)
	if _, err := runDecisions(t, engine, config); err == nil || !strings.Contains(err.Error(), testCasesFile) {
		t.Fatalf("error %v", err)
	}
	if engine.requests.Load() != 0 {
		t.Fatalf("%d requests were sent for case sets that were refused", engine.requests.Load())
	}
}

func TestAFailedDecisionEndsTheLadderWithTheCaseAndTheEnginesReasonAndNoFullPass(t *testing.T) {
	directory, casesSHA256 := writeCaseSet(t, false)
	engine := &fakeDecisionEngine{failAfter: 3}
	records, err := runDecisions(t, engine, decisionConfig(directory, casesSHA256))
	if err != nil {
		t.Fatal(err)
	}
	if recordTypes(records) != "start,level,end" {
		t.Fatalf("records %v", recordTypes(records))
	}
	level, end := records[1], records[2]
	failure, _ := level["first_failure"].(string)
	if !strings.Contains(failure, "case ") || !strings.Contains(failure, "503") || !strings.Contains(failure, "the decision module is not loaded") {
		t.Fatalf("first failure %q", failure)
	}
	if level["decisions_per_second"] != nil || end["stop_reason"] != StopRequestFailed {
		t.Fatalf("level %v, end %v", level, end)
	}
}

func TestARunAtChosenLevelsMakesNoFullPass(t *testing.T) {
	directory, casesSHA256 := writeCaseSet(t, false)
	config := decisionConfig(directory, casesSHA256)
	config.ChooseLevels([]int{2}, 4)
	records, err := runDecisions(t, &fakeDecisionEngine{}, config)
	if err != nil {
		t.Fatal(err)
	}
	if recordTypes(records) != "start,level,end" || records[2]["stop_reason"] != StopRequestedLevels {
		t.Fatalf("records %v, end %v", recordTypes(records), records[2])
	}
}

func TestAFailedRequestInTheFullPassIsACaseThatIsNotCorrect(t *testing.T) {
	outcomes := []decisionRequest{
		{group: "safety", correct: true, confidence: 0.9, hasConfident: true},
		{group: "safety", failure: fmt.Errorf("case safety-1: the engine closed the connection")},
		{group: "intent", correct: true},
	}
	accuracy := decisionAccuracy(outcomes, []string{"intent", "safety"})
	if accuracy.Groups[1].Cases != 2 || accuracy.Groups[1].Score != 0.5 || accuracy.Groups[0].Score != 1 || accuracy.Score != 0.6667 {
		t.Fatalf("accuracy %+v", accuracy)
	}
	// One answer stated a probability (0.9, and it was right).
	if accuracy.ExpectedCalibrationError == nil || math.Abs(*accuracy.ExpectedCalibrationError-0.1) > 1e-9 {
		t.Fatalf("expected calibration error %v", accuracy.ExpectedCalibrationError)
	}
	none := decisionAccuracy([]decisionRequest{{group: "intent", correct: true}}, []string{"intent"})
	if none.ExpectedCalibrationError != nil {
		t.Fatalf("expected calibration error %v with no stated probability", *none.ExpectedCalibrationError)
	}
}

func TestARefusalOrAnAnswerOfAnotherTypeIsNotCorrect(t *testing.T) {
	predicate := decisionCase{QuestionType: decisionQuestionPredicate, GoldTrue: false}
	choice := decisionCase{QuestionType: decisionQuestionChoice, GoldValue: "true"}
	if decisionCorrect(predicate, openai.DecisionResult{AnswerType: openai.DecisionAnswerRefusal}) {
		t.Error("a refusal counts as a correct no")
	}
	if !decisionCorrect(predicate, openai.DecisionResult{AnswerType: openai.DecisionAnswerPredicate, Probability: 0.5}) {
		t.Error("a probability of one half is not above it: the answer is no")
	}
	if decisionCorrect(choice, openai.DecisionResult{AnswerType: openai.DecisionAnswerChoice, Choice: "true", ChoiceIsString: false}) {
		t.Error("the boolean true counts as the string \"true\"")
	}
	if _, stated := decisionConfidence(choice, openai.DecisionResult{AnswerType: openai.DecisionAnswerRefusal}); stated {
		t.Error("a refusal states a confidence")
	}
}

func TestTheSameCaseOrderInEveryRun(t *testing.T) {
	directory, casesSHA256 := writeCaseSet(t, false)
	order := func() string {
		set, err := loadDecisionCases(directory, testCasesFile, casesSHA256, 10, false, 1)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, loaded := range set.cases {
			ids = append(ids, loaded.ID)
		}
		return strings.Join(ids, " ")
	}
	first := order()
	if first != order() {
		t.Fatal("two reads of one case set gave two orders")
	}
	if strings.HasPrefix(first, "safety-0 safety-1 safety-2 safety-3 safety-4 safety-5") {
		t.Fatalf("the cases are in the file's order, not shuffled: %s", first)
	}
}

func TestACaseWhoseGoldAnswerIsNotOneOfItsChoicesIsRefused(t *testing.T) {
	lines := map[string]string{
		"a gold answer outside the choices": `{"id":"a","group":"g","input":"x","question":{"type":"choice","instructions":"?","choices":[{"value":"b"},{"value":"c"}]},"gold":"z"}`,
		"a predicate with a text answer":    `{"id":"a","group":"g","input":"x","question":{"type":"predicate","instructions":"?"},"gold":"yes"}`,
		"a score question":                  `{"id":"a","group":"g","input":"x","question":{"type":"score","instructions":"?"},"gold":1}`,
		"no group":                          `{"id":"a","input":"x","question":{"type":"predicate","instructions":"?"},"gold":true}`,
	}
	for name, line := range lines {
		if _, err := parseDecisionCase([]byte(line)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
