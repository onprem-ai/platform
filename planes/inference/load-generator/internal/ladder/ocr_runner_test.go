package ladder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

// writePageSet writes a page set of `pages` small "JPEGs" in two categories
// and its SHA256SUMS, and answers the directory and the sha256 of SHA256SUMS.
func writePageSet(t *testing.T, pages int) (string, string) {
	t.Helper()
	directory := t.TempDir()
	var listing strings.Builder
	for index := range pages {
		category := []string{"arxiv_math", "tables"}[index%2]
		relative := fmt.Sprintf("%s/page-%03d.jpg", category, index)
		content := []byte(fmt.Sprintf("probe page %d", index))
		if err := os.MkdirAll(filepath.Join(directory, category), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, relative), content, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(content)
		fmt.Fprintf(&listing, "%s  %s\n", hex.EncodeToString(sum[:]), relative)
	}
	if err := os.WriteFile(filepath.Join(directory, sha256SumsFile), []byte(listing.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(listing.String()))
	return directory, hex.EncodeToString(digest[:])
}

// fakeOCREngine streams an answer to each page: a fixed number of tokens,
// a finish_reason of "length" for every truncateEvery-th request, and the
// usage. It records the pages it saw and the request settings.
type fakeOCREngine struct {
	requests      atomic.Int64
	truncateEvery int64
	failAfter     int64
	mu            sync.Mutex
	images        []string
	bodies        []map[string]any
	// texts are the text parts sent after a page image, one per request
	// that carried one.
	texts []string
}

func (engine *fakeOCREngine) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	count := engine.requests.Add(1)
	if engine.failAfter > 0 && count > engine.failAfter {
		http.Error(writer, `{"error":{"message":"the image is too large"}}`, http.StatusBadRequest)
		return
	}
	messages := body["messages"].([]any)
	content := messages[0].(map[string]any)["content"].([]any)
	image := content[0].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if len(content) > 1 {
		engine.mu.Lock()
		engine.texts = append(engine.texts, content[1].(map[string]any)["text"].(string))
		engine.mu.Unlock()
	}
	engine.mu.Lock()
	engine.images = append(engine.images, image)
	engine.bodies = append(engine.bodies, body)
	engine.mu.Unlock()
	finish := "stop"
	if engine.truncateEvery > 0 && count%engine.truncateEvery == 0 {
		finish = "length"
	}
	writer.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprint(writer, `data: {"choices":[{"delta":{"content":"page text"},"finish_reason":null}]}`+"\n\n")
	_, _ = fmt.Fprintf(writer, `data: {"choices":[{"delta":{},"finish_reason":%q}]}`+"\n\n", finish)
	_, _ = fmt.Fprint(writer, `data: {"choices":[],"usage":{"prompt_tokens":800,"completion_tokens":120}}`+"\n\n")
	_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
}

func ocrConfig(directory, digest string, pages int) OCRConfig {
	return OCRConfig{
		Workload: "ocr-pages/1.0.0", Model: "test", PagesDirectory: directory, PagesSHA256SumsDigest: digest,
		Pages: pages, MaxTokens: 3100, Temperature: 0.2, TopP: 0.9, PageOrderSeed: 1,
		Levels: []int{1, 2, 4}, MeasureThrough: 4, MinRequests: 4, PlateauGainPercent: 5,
		StopAfterLevelsWithoutGain: 100, RequestTimeout: 30 * time.Second, ToolVersion: "test",
	}
}

func runOCR(t *testing.T, engine *fakeOCREngine, config OCRConfig) ([]map[string]any, error) {
	t.Helper()
	server := httptest.NewServer(engine)
	defer server.Close()
	var out bytes.Buffer
	runner := &OCRRunner{Client: &openai.Client{BaseURL: server.URL + "/v1"}, Config: config, Emitter: NewEmitter(&out)}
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

func TestAnOCRLadderSendsEveryPageAsAnImageAndWritesPagesPerMinute(t *testing.T) {
	directory, digest := writePageSet(t, 10)
	engine := &fakeOCREngine{truncateEvery: 5}
	records, err := runOCR(t, engine, ocrConfig(directory, digest, 10))
	if err != nil {
		t.Fatal(err)
	}
	types := []string{}
	for _, record := range records {
		types = append(types, record["type"].(string))
	}
	if strings.Join(types, ",") != "start,level,level,level,end" {
		t.Fatalf("records %v", types)
	}
	start := records[0]
	if start["endpoint"] != EndpointChatCompletions || start["pages"].(float64) != 10 ||
		fmt.Sprint(start["page_categories"]) != "[arxiv_math tables]" || start["pages_sha256sums_digest"] != digest {
		t.Fatalf("start %v", start)
	}
	truncated := 0.0
	for _, level := range records[1:4] {
		for _, field := range []string{"window_seconds", "pages_per_minute", "seconds_per_page_p50", "seconds_per_page_p90",
			"seconds_per_page_p95", "time_to_first_token_seconds_p50", "prompt_tokens_mean", "completion_tokens_mean"} {
			if _, ok := level[field].(float64); !ok {
				t.Errorf("level %v lacks %s", level["concurrency"], field)
			}
		}
		if level["prompt_tokens_mean"].(float64) != 800 || level["completion_tokens_mean"].(float64) != 120 {
			t.Errorf("level %v", level)
		}
		truncated += level["pages_truncated"].(float64)
	}
	if truncated == 0 {
		t.Error("no level counted the answers that stopped at the answer limit")
	}
	// Every request is one page, as a data URL, with the workload's settings.
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if !strings.HasPrefix(engine.images[0], "data:image/jpeg;base64,") {
		t.Fatalf("image %q", engine.images[0])
	}
	body := engine.bodies[0]
	if body["max_tokens"].(float64) != 3100 || body["temperature"].(float64) != 0.2 || body["top_p"].(float64) != 0.9 || body["ignore_eos"] != nil {
		t.Fatalf("request %v", body)
	}
	// The pages wrap after the last: more requests than pages send every page.
	seen := map[string]bool{}
	for _, image := range engine.images {
		seen[image] = true
	}
	if len(seen) != 10 {
		t.Fatalf("%d distinct pages of 10 sent in %d requests", len(seen), len(engine.images))
	}
}

func TestTheSamePageOrderInEveryRun(t *testing.T) {
	directory, digest := writePageSet(t, 20)
	first, err := loadOCRPages(directory, digest, 20, 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := loadOCRPages(directory, digest, 20, 1)
	if err != nil {
		t.Fatal(err)
	}
	for index := range first.pages {
		if first.pages[index].Path != second.pages[index].Path {
			t.Fatalf("page %d: %s, then %s", index, first.pages[index].Path, second.pages[index].Path)
		}
	}
	if first.pages[0].Path == "arxiv_math/page-000.jpg" && first.pages[1].Path == "tables/page-001.jpg" {
		t.Fatal("the pages are not shuffled")
	}
}

func TestAPageSetThatDiffersIsRefusedBeforeAnyRequest(t *testing.T) {
	cases := map[string]struct {
		mutate func(t *testing.T, directory string) (digest string, pages int)
		reason string
	}{
		"another set": {
			mutate: func(t *testing.T, directory string) (string, int) { return strings.Repeat("0", 64), 6 },
			reason: "the pages differ from the ones the workload measures",
		},
		"a damaged page": {
			mutate: func(t *testing.T, directory string) (string, int) {
				if err := os.WriteFile(filepath.Join(directory, "tables/page-001.jpg"), []byte("changed"), 0o600); err != nil {
					t.Fatal(err)
				}
				return "", 6
			},
			reason: "the page set is damaged",
		},
		"another page count": {
			mutate: func(t *testing.T, directory string) (string, int) { return "", 7 },
			reason: "lists 6 page images, and this workload reads 7",
		},
		"no set": {
			mutate: func(t *testing.T, directory string) (string, int) {
				if err := os.Remove(filepath.Join(directory, sha256SumsFile)); err != nil {
					t.Fatal(err)
				}
				return "", 6
			},
			reason: "could not read the page set's SHA256SUMS",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			directory, digest := writePageSet(t, 6)
			mutated, pages := testCase.mutate(t, directory)
			if mutated != "" {
				digest = mutated
			}
			engine := &fakeOCREngine{}
			_, err := runOCR(t, engine, ocrConfig(directory, digest, pages))
			if err == nil || !strings.Contains(err.Error(), testCase.reason) {
				t.Fatalf("error = %v, want it to name %q", err, testCase.reason)
			}
			if engine.requests.Load() != 0 {
				t.Fatalf("%d requests were sent before the set was checked", engine.requests.Load())
			}
		})
	}
}

func TestAFailedPageEndsTheLadderWithThePageAndTheEnginesReason(t *testing.T) {
	directory, digest := writePageSet(t, 6)
	records, err := runOCR(t, &fakeOCREngine{failAfter: 3}, ocrConfig(directory, digest, 6))
	if err != nil {
		t.Fatal(err)
	}
	level, end := records[len(records)-2], records[len(records)-1]
	failure, _ := level["first_failure"].(string)
	if !strings.Contains(failure, "the image is too large") || !strings.Contains(failure, ".jpg") || end["stop_reason"] != StopRequestFailed {
		t.Fatalf("level %v, end %v", level, end)
	}
}
