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

// writePromptSet writes a prompt set of the given prompts into a new
// directory, with its SHA256SUMS, and answers the directory and the digest a
// workload would pin.
func writePromptSet(t *testing.T, prompts []setPrompt) (string, string) {
	t.Helper()
	directory := t.TempDir()
	var lines bytes.Buffer
	for _, prompt := range prompts {
		line, err := json.Marshal(map[string]any{"id": prompt.ID, "kind": prompt.Kind, "prompt": prompt.Prompt, "source": "___probe___"})
		if err != nil {
			t.Fatal(err)
		}
		lines.Write(line)
		lines.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(directory, promptsFile), lines.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(lines.Bytes())
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), promptsFile)
	if err := os.WriteFile(filepath.Join(directory, sha256SumsFile), []byte(sums), 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(sums))
	return directory, hex.EncodeToString(digest[:])
}

func threePrompts() []setPrompt {
	return []setPrompt{
		{ID: "coding-00001", Kind: "edit-file", Prompt: "Here is the file `a.py`:\n\n```\nprint(1)\n```\n\nPrint 2\n\nOutput the complete updated file only, without explanation."},
		{ID: "coding-00002", Kind: "write-code", Prompt: "write a function that adds two numbers"},
		{ID: "coding-00003", Kind: "write-code", Prompt: "write a bash script that counts files"},
	}
}

func TestAPromptSetIsReadInTheSeedsOrder(t *testing.T) {
	directory, digest := writePromptSet(t, threePrompts())
	first, err := loadPromptSet(directory, digest, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := loadPromptSet(directory, digest, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	for index := range first.prompts {
		if first.prompts[index].ID != second.prompts[index].ID {
			t.Fatalf("two reads with one seed gave other orders: %v and %v", first.prompts, second.prompts)
		}
	}
	if first.kinds["edit-file"] != 1 || first.kinds["write-code"] != 2 || strings.Join(first.kindNames(), ",") != "edit-file,write-code" {
		t.Fatalf("kinds %v", first.kinds)
	}
}

func TestAnotherPromptSetIsRefusedWithBothDigests(t *testing.T) {
	directory, digest := writePromptSet(t, threePrompts())
	pinned := strings.Repeat("0", 64)
	_, err := loadPromptSet(directory, pinned, 3, 1)
	if err == nil || !strings.Contains(err.Error(), digest) || !strings.Contains(err.Error(), pinned) {
		t.Fatalf("err %v", err)
	}
}

func TestADamagedOrMiscountedPromptSetIsRefused(t *testing.T) {
	directory, digest := writePromptSet(t, threePrompts())
	if _, err := loadPromptSet(directory, digest, 4, 1); err == nil || !strings.Contains(err.Error(), "holds 3 prompts, and this workload reads 4") {
		t.Fatalf("a miscounted set answered %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, promptsFile), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPromptSet(directory, digest, 3, 1); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("a damaged set answered %v", err)
	}
	if _, err := loadPromptSet(t.TempDir(), digest, 3, 1); err == nil || !strings.Contains(err.Error(), sha256SumsFile) {
		t.Fatalf("a missing set answered %v", err)
	}
}

func TestThePromptCursorCountsWhatItSendsAgain(t *testing.T) {
	cursor := &promptCursor{prompts: threePrompts()}
	for sequence := range 5 {
		prompt, got, reused := cursor.take()
		if got != sequence || prompt.ID != threePrompts()[sequence%3].ID || reused != (sequence >= 3) {
			t.Fatalf("take %d answered %s, %d, %v", sequence, prompt.ID, got, reused)
		}
	}
}

func TestEveryTicketLineOfARunIsUniqueAndTheSameInEveryRun(t *testing.T) {
	seen := map[string]bool{}
	for sequence := range 20000 {
		line := ticketLine(sequence)
		if seen[line] {
			t.Fatalf("sequence %d repeats the line %q", sequence, line)
		}
		seen[line] = true
	}
	// A pure function of the sequence number: the first line of every run.
	if ticketLine(0) != "Ticket DEV-10001, opened by Mira from the billing team on Monday." {
		t.Fatalf("line %q", ticketLine(0))
	}
}

func TestACodingWorkloadDoesNotRunOnASmallContext(t *testing.T) {
	config, err := ConfigFor("coding-greedy/1.0.0", 8192, "/benchmark-files", time.Minute, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(config.NotRunReason, "8192") || !strings.Contains(config.NotRunReason, "12288") {
		t.Fatalf("not-run reason %q", config.NotRunReason)
	}
	var out bytes.Buffer
	runner := &Runner{Client: &openai.Client{BaseURL: "http://127.0.0.1:1/v1"}, Config: config, Emitter: NewEmitter(&out)}
	if err := runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"type":"not-run"`) {
		t.Fatalf("output %s", out.String())
	}
	fits, err := ConfigFor("coding-greedy/1.0.0", 32768, "/benchmark-files", time.Minute, "test")
	if err != nil || fits.NotRunReason != "" || fits.PromptSet == nil || fits.PromptSet.Temperature != 0 || fits.IgnoreEOS {
		t.Fatalf("config %+v, err %v", fits, err)
	}
	if _, err := ConfigFor("coding-sampled/1.0.0", 0, "", time.Minute, "test"); err == nil || !strings.Contains(err.Error(), "--prompts") {
		t.Fatalf("a coding workload without its prompts answered %v", err)
	}
}

// speculatingEngine answers every chat completion with three stream events
// of two tokens each, as an engine that accepts one drafted token per step,
// and publishes vLLM's draft counters, which grow with every answer.
type speculatingEngine struct {
	mu       sync.Mutex
	bodies   []map[string]any
	answered atomic.Int64
}

func (engine *speculatingEngine) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/metrics" {
		answered := float64(engine.answered.Load())
		_, _ = fmt.Fprintf(writer, "vllm:spec_decode_num_drafts_total{engine=\"0\"} %g\n", 3*answered)
		_, _ = fmt.Fprintf(writer, "vllm:spec_decode_num_draft_tokens_total{engine=\"0\"} %g\n", 9*answered)
		_, _ = fmt.Fprintf(writer, "vllm:spec_decode_num_accepted_tokens_total{engine=\"0\"} %g\n", 3*answered)
		return
	}
	var body map[string]any
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	engine.mu.Lock()
	engine.bodies = append(engine.bodies, body)
	engine.mu.Unlock()
	writer.Header().Set("Content-Type", "text/event-stream")
	flusher := writer.(http.Flusher)
	for range 3 {
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"ab\"}}]}\n\n")
		flusher.Flush()
	}
	_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	_, _ = fmt.Fprint(writer, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":6,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\n")
	_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
	engine.answered.Add(1)
}

func TestACodingWorkloadSendsThePromptsAndReportsTheirFigures(t *testing.T) {
	directory, digest := writePromptSet(t, threePrompts())
	engine := &speculatingEngine{}
	server := httptest.NewServer(engine)
	defer server.Close()
	config := Config{
		Workload: "coding-test/1.0.0", Model: "test", AnswerTokens: 4096,
		Levels: []int{1, 2}, MeasureThrough: 2, MaxConcurrency: 2, MinRequests: 4,
		PlateauOn: PlateauOnDecode, PlateauGainPercent: 5, StopAfterLevelsWithoutGain: 100,
		RequestTimeout: 30 * time.Second, ToolVersion: "test",
		PromptSet: &PromptSetConfig{Directory: directory, SHA256SumsDigest: digest, Prompts: 3, OrderSeed: 1, Temperature: 0, TopP: 1},
	}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runner := &Runner{Client: &openai.Client{BaseURL: server.URL + "/v1"}, Config: config, Emitter: NewEmitter(&out)}
	if err := runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		records = append(records, record)
	}
	types := []string{}
	for _, record := range records {
		types = append(types, record["type"].(string))
	}
	// No calibration: a prompt set's prompts are sent as they are.
	if strings.Join(types, ",") != "start,level,level,end" {
		t.Fatalf("records %v", types)
	}
	start := records[0]
	if start["prompts_sha256sums_digest"] != digest || start["prompts"].(float64) != 3 || start["ignore_eos"] != false {
		t.Fatalf("start %v", start)
	}
	if _, sent := start["prompt_tokens_target"]; sent {
		t.Fatalf("start %v reports a random-word prompt length", start)
	}
	if kinds := start["prompt_kinds"].(map[string]any); kinds["write-code"].(float64) != 2 {
		t.Fatalf("prompt kinds %v", kinds)
	}
	totalReused := 0.0
	for _, level := range records[1:3] {
		if level["completion_tokens_per_stream_event"].(float64) != 2 {
			t.Errorf("level %v: tokens per stream event %v", level["concurrency"], level["completion_tokens_per_stream_event"])
		}
		if level["prompt_tokens_cached"].(float64) != 0 || level["answers_truncated"].(float64) != 0 {
			t.Errorf("level %v", level)
		}
		if level["draft_acceptance_unavailable_reason"] != nil {
			t.Errorf("level %v: draft acceptance unavailable: %v", level["concurrency"], level["draft_acceptance_unavailable_reason"])
		} else if level["draft_acceptance_length"].(float64) != 2 || fmt.Sprintf("%.4f", level["draft_acceptance_rate"]) != "0.3333" {
			t.Errorf("level %v: acceptance %v, %v", level["concurrency"], level["draft_acceptance_rate"], level["draft_acceptance_length"])
		}
		if _, ok := level["decode_tokens_per_second"].(float64); !ok {
			t.Errorf("level %v lacks decode_tokens_per_second", level["concurrency"])
		}
		if level["short_answers"] != nil {
			t.Errorf("level %v counts short answers without ignore_eos", level["concurrency"])
		}
		totalReused += level["prompts_reused"].(float64)
	}
	// The run sent more requests than the set's three prompts.
	if totalReused == 0 {
		t.Fatal("no level counted a reused prompt")
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	salts := map[string]bool{}
	// Two lanes send in either order: every sequence number's line is sent once.
	lines := map[string]bool{}
	for sequence := range engine.bodies {
		lines[ticketLine(sequence)] = true
	}
	for index, body := range engine.bodies {
		if _, sent := body["ignore_eos"]; sent || body["temperature"] != 0.0 || body["top_p"] != 1.0 || body["max_tokens"] != 4096.0 {
			t.Fatalf("request %d sent %v", index, body)
		}
		salt, _ := body["cache_salt"].(string)
		if salt == "" || salts[salt] {
			t.Fatalf("request %d sent the cache salt %q, empty or sent before", index, salt)
		}
		salts[salt] = true
		content := body["messages"].([]any)[0].(map[string]any)["content"].(string)
		line, prompt, found := strings.Cut(content, "\n\n")
		if !found || !lines[line] || prompt == "" {
			t.Fatalf("request %d starts %q", index, content[:min(len(content), 80)])
		}
		delete(lines, line)
	}
}
