package ladder

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/load-generator/internal/openai"
)

// checkerScript is a checker program for a test: a shell script that answers
// two groups, "baseline" and "pages" (whose tests are the page texts it was
// given), and copies pages.txt, the first page text and that text's name
// beside its result, so the test can read what the run wrote.
const checkerScript = `#!/bin/sh
set -eu
[ "$1" = --answers ] && [ "$3" = --result ]
answers="$2"
result="$4"
kept="$(dirname "$0")/kept"
shift 4
echo "$*" > "$kept/more-arguments"
cp "$answers/pages.txt" "$kept/pages.txt"
texts=$(find "$answers" -name '*_pg1_repeat1.md' | wc -l)
first=$(find "$answers" -name '*_pg1_repeat1.md' | sort | head -1)
echo "$first" > "$kept/first-name"
cat "$first" > "$kept/first-text"
printf '{"score": 0.75, "tests": %d, "groups": [{"name": "baseline", "tests": 2, "score": 1.0}, {"name": "pages", "tests": %d, "score": 0.5}]}\n' "$texts" "$texts" > "$result"
`

// failingCheckerScript is a checker that cannot score: it writes its reason
// to standard error and exits with status 3.
const failingCheckerScript = `#!/bin/sh
echo loading tests
echo 'the browser could not be started: no usable sandbox' >&2
exit 3
`

// writeChecker writes a checker program and answers its path and the
// directory it copies what it read into.
func writeChecker(t *testing.T, script string) (checker, kept string) {
	t.Helper()
	directory := t.TempDir()
	kept = filepath.Join(directory, "kept")
	if err := os.Mkdir(kept, 0o755); err != nil {
		t.Fatal(err)
	}
	checker = filepath.Join(directory, "checker.sh")
	if err := os.WriteFile(checker, []byte(script), 0o700); err != nil { //nolint:gosec // a test's own program, run by the test
		t.Fatal(err)
	}
	return checker, kept
}

func fullPassConfig(directory, digest, checker string) OCRConfig {
	config := ocrConfig(directory, digest, 10)
	config.Workload = "ocr-pages/1.1.0"
	config.FullPass = true
	config.CheckerPath = checker
	return config
}

func TestAnOCRFullPassSendsEveryPageOnceAndHasTheCheckerScoreTheTexts(t *testing.T) {
	directory, digest := writePageSet(t, 10)
	checker, kept := writeChecker(t, checkerScript)
	engine := &fakeOCREngine{truncateEvery: 5}
	records, err := runOCR(t, engine, fullPassConfig(directory, digest, checker))
	if err != nil {
		t.Fatal(err)
	}
	if recordTypes(records) != "start,level,level,level,full-pass,end" {
		t.Fatalf("records %v", recordTypes(records))
	}
	if records[0]["full_pass"] != true {
		t.Fatalf("start %v", records[0])
	}
	pass := records[4]
	if pass["requests"].(float64) != 10 || pass["requests_failed"].(float64) != 0 || pass["first_failure"] != nil || pass["accuracy_failure"] != nil {
		t.Fatalf("full pass %v", pass)
	}
	if _, ok := pass["pages_per_minute"].(float64); !ok {
		t.Fatalf("full pass %v lacks pages_per_minute", pass)
	}
	accuracy := pass["accuracy"].(map[string]any)
	groups := accuracy["groups"].([]any)
	pages := groups[1].(map[string]any)
	if accuracy["score"].(float64) != 0.75 || len(groups) != 2 || pages["name"] != "pages" || pages["tests"].(float64) != 10 || pages["score"].(float64) != 0.5 {
		t.Fatalf("accuracy %v", accuracy)
	}
	// The checker read every page of the set as the test definitions name it,
	// and every answered page's text under the name its runner reads.
	listed, err := os.ReadFile(filepath.Join(kept, "pages.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if names := strings.Fields(string(listed)); len(names) != 10 || !strings.Contains(string(listed), "tables/page-001.pdf\n") {
		t.Fatalf("pages.txt %q", listed)
	}
	first, err := os.ReadFile(filepath.Join(kept, "first-name"))
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(first)), "arxiv_math/page-000_pg1_repeat1.md") {
		t.Fatalf("the first page text is named %q (%v)", first, err)
	}
	if text, err := os.ReadFile(filepath.Join(kept, "first-text")); err != nil || string(text) != "page text" {
		t.Fatalf("page text %q (%v)", text, err)
	}
	// The pass's last 10 requests are the 10 pages, each once.
	engine.mu.Lock()
	defer engine.mu.Unlock()
	seen := map[string]bool{}
	for _, image := range engine.images[len(engine.images)-10:] {
		seen[image] = true
	}
	if len(seen) != 10 {
		t.Fatalf("the full pass sent %d distinct pages of 10", len(seen))
	}
}

func TestTheCheckerIsGivenTheModelsAnswerConverterOnlyWhenTheRunNamesOne(t *testing.T) {
	directory, digest := writePageSet(t, 10)
	checker, kept := writeChecker(t, checkerScript)
	if _, err := runOCR(t, &fakeOCREngine{}, fullPassConfig(directory, digest, checker)); err != nil {
		t.Fatal(err)
	}
	if more, err := os.ReadFile(filepath.Join(kept, "more-arguments")); err != nil || strings.TrimSpace(string(more)) != "" {
		t.Fatalf("the checker was given %q without a converter (%v)", more, err)
	}
	config := fullPassConfig(directory, digest, checker)
	config.AnswerConverterPath = "/card/to_markdown.py"
	if _, err := runOCR(t, &fakeOCREngine{}, config); err != nil {
		t.Fatal(err)
	}
	if more, err := os.ReadFile(filepath.Join(kept, "more-arguments")); err != nil || strings.TrimSpace(string(more)) != "--converter /card/to_markdown.py" {
		t.Fatalf("the checker was given %q (%v)", more, err)
	}
}

func TestACheckerThatCannotScoreLeavesTheLevelsAndThePassWithItsReason(t *testing.T) {
	directory, digest := writePageSet(t, 10)
	checker, _ := writeChecker(t, failingCheckerScript)
	records, err := runOCR(t, &fakeOCREngine{}, fullPassConfig(directory, digest, checker))
	if err != nil {
		t.Fatal(err)
	}
	if recordTypes(records) != "start,level,level,level,full-pass,end" {
		t.Fatalf("records %v", recordTypes(records))
	}
	pass, end := records[4], records[5]
	failure, _ := pass["accuracy_failure"].(string)
	if pass["accuracy"] != nil || !strings.Contains(failure, "exited with status 3") ||
		!strings.Contains(failure, "the browser could not be started: no usable sandbox") || !strings.Contains(failure, checker) {
		t.Fatalf("full pass %v", pass)
	}
	if pass["requests"].(float64) != 10 || end["stop_reason"] != StopMaxConcurrency {
		t.Fatalf("full pass %v, end %v", pass, end)
	}

	missing := filepath.Join(t.TempDir(), "no-checker")
	records, err = runOCR(t, &fakeOCREngine{}, fullPassConfig(directory, digest, missing))
	if err != nil {
		t.Fatal(err)
	}
	if failure, _ := records[4]["accuracy_failure"].(string); !strings.Contains(failure, "could not be started") || !strings.Contains(failure, missing) {
		t.Fatalf("full pass %v", records[4])
	}
}

func TestAFailedPageInTheFullPassHasNoTextAndThePassGoesOn(t *testing.T) {
	directory, digest := writePageSet(t, 10)
	checker, _ := writeChecker(t, checkerScript)
	config := fullPassConfig(directory, digest, checker)
	// One level of 4 requests after 1 warm-up request, then the pass: the
	// engine fails from the 9th request on, inside the pass.
	config.Levels, config.MeasureThrough = []int{1}, 1
	records, err := runOCR(t, &fakeOCREngine{failAfter: 8}, config)
	if err != nil {
		t.Fatal(err)
	}
	if recordTypes(records) != "start,level,full-pass,end" {
		t.Fatalf("records %v", recordTypes(records))
	}
	pass := records[2]
	failed := pass["requests_failed"].(float64)
	reason, _ := pass["first_failure"].(string)
	if pass["requests"].(float64) != 10 || failed == 0 || failed == 10 || !strings.Contains(reason, "page ") || !strings.Contains(reason, "the image is too large") {
		t.Fatalf("full pass %v", pass)
	}
	// The checker was given a text for every answered page only.
	pages := pass["accuracy"].(map[string]any)["groups"].([]any)[1].(map[string]any)
	if pages["tests"].(float64) != 10-failed {
		t.Fatalf("the checker read %v page texts with %v failed pages of 10", pages["tests"], failed)
	}
}

func TestAnOCRWorkloadWithoutAFullPassAndARunAtChosenLevelsMakeNone(t *testing.T) {
	directory, digest := writePageSet(t, 10)
	records, err := runOCR(t, &fakeOCREngine{}, ocrConfig(directory, digest, 10))
	if err != nil {
		t.Fatal(err)
	}
	if recordTypes(records) != "start,level,level,level,end" || records[0]["full_pass"] != false {
		t.Fatalf("records %v, start %v", recordTypes(records), records[0])
	}
	checker, _ := writeChecker(t, checkerScript)
	config := fullPassConfig(directory, digest, checker)
	config.ChooseLevels([]int{2}, 4)
	records, err = runOCR(t, &fakeOCREngine{}, config)
	if err != nil {
		t.Fatal(err)
	}
	if recordTypes(records) != "start,level,end" {
		t.Fatalf("records %v", recordTypes(records))
	}
}

func TestAnOCRWorkloadWithAFullPassNeedsItsChecker(t *testing.T) {
	if _, err := OCRConfigFor("ocr-pages/1.1.0", "/benchmark-files", "", "", time.Minute, "test"); err == nil ||
		!strings.Contains(err.Error(), "--ocr-checker") || !strings.Contains(err.Error(), "ocr-pages/1.0.0") {
		t.Fatalf("error %v", err)
	}
	config, err := OCRConfigFor("ocr-pages/1.1.0", "/benchmark-files", "/opt/ocr-checker/score.py", "/card/to_markdown.py", time.Minute, "test")
	if err != nil || !config.FullPass || config.CheckerPath != "/opt/ocr-checker/score.py" || config.AnswerConverterPath != "/card/to_markdown.py" {
		t.Fatalf("config %+v, error %v", config, err)
	}
	earlier, err := OCRConfigFor("ocr-pages/1.0.0", "/benchmark-files", "", "", time.Minute, "test")
	if err != nil || earlier.FullPass {
		t.Fatalf("config %+v, error %v", earlier, err)
	}
}

func TestOCRPages110IsVersion100WithTheFullPass(t *testing.T) {
	// Its requests and its ladder are 1.0.0's, so its levels compare.
	later, first := OCRWorkloads["ocr-pages/1.1.0"], OCRWorkloads["ocr-pages/1.0.0"]
	if !later.FullPass || first.FullPass {
		t.Fatalf("full pass: 1.1.0 %v, 1.0.0 %v", later.FullPass, first.FullPass)
	}
	later.ID, later.Represents, later.FullPass = first.ID, first.Represents, false
	laterJSON, err := json.Marshal(later)
	if err != nil {
		t.Fatal(err)
	}
	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if string(laterJSON) != string(firstJSON) {
		t.Fatalf("ocr-pages/1.1.0 differs from 1.0.0 in more than its full pass:\n%s\n%s", laterJSON, firstJSON)
	}
}

func TestAStreamedAnswersTextIsKeptOnlyWhenAsked(t *testing.T) {
	server := httptest.NewServer(&fakeOCREngine{})
	defer server.Close()
	client := &openai.Client{BaseURL: server.URL + "/v1"}
	kept, err := client.Stream(context.Background(), openai.Request{Model: "m", ImageURL: "data:image/jpeg;base64,AAAA", MaxTokens: 8, KeepContent: true})
	if err != nil || kept.Content != "page text" {
		t.Fatalf("content %q, error %v", kept.Content, err)
	}
	dropped, err := client.Stream(context.Background(), openai.Request{Model: "m", ImageURL: "data:image/jpeg;base64,AAAA", MaxTokens: 8})
	if err != nil || dropped.Content != "" {
		t.Fatalf("content %q, error %v", dropped.Content, err)
	}
}

func TestAnOCRRunSendsTheModelsPromptAfterEveryPageImageOnlyWhenItHasOne(t *testing.T) {
	directory, digest := writePageSet(t, 10)
	engine := &fakeOCREngine{}
	records, err := runOCR(t, engine, ocrConfig(directory, digest, 10))
	if err != nil {
		t.Fatal(err)
	}
	if _, named := records[0]["prompt"]; named || len(engine.texts) != 0 {
		t.Fatalf("a run without a prompt sent %d texts; start %v", len(engine.texts), records[0])
	}
	checker, _ := writeChecker(t, checkerScript)
	config := fullPassConfig(directory, digest, checker)
	config.Prompt = "<predict_classes><output_markdown>"
	engine = &fakeOCREngine{}
	records, err = runOCR(t, engine, config)
	if err != nil {
		t.Fatal(err)
	}
	if records[0]["prompt"] != "<predict_classes><output_markdown>" {
		t.Fatalf("start %v", records[0])
	}
	// Every request of the levels and of the full pass carried it.
	if len(engine.texts) != int(engine.requests.Load()) || engine.texts[0] != "<predict_classes><output_markdown>" {
		t.Fatalf("%d of %d requests carried the prompt", len(engine.texts), engine.requests.Load())
	}
}
