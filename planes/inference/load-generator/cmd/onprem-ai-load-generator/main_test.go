package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestTheWorkloadsAreListedAsJSONLines(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--list-workloads"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var record struct {
			Type     string `json:"type"`
			Workload string `json:"workload"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil || record.Type != "workload" {
			t.Fatalf("line %q: %v", line, err)
		}
		ids = append(ids, record.Workload)
	}
	if strings.Join(ids, " ") != "coding-greedy/1.0.0 coding-sampled/1.0.0 decide-image/1.0.1 decide-text/1.0.1 embed-text-indexing/1.0.0 embed-text-indexing/1.1.0 embed-text-query/1.0.0 max-decode/1.0.0 max-decode/1.1.0 max-decode/1.2.0 max-prefill/1.0.0 mixed-load/1.0.0 mixed-load/1.1.0 mixed-load/1.2.0 ocr-pages/1.0.0 ocr-pages/1.1.0" {
		t.Fatalf("listed %v", ids)
	}
}

func TestAMissingOrUnknownSettingIsAnErrorRecord(t *testing.T) {
	cases := map[string]struct {
		arguments []string
		reason    string
	}{
		"no endpoint":         {[]string{"--workload", "mixed-load/1.0.0"}, "--base-url is required"},
		"no workload":         {[]string{"--base-url", "http://inference:8080/v1"}, "--workload is required"},
		"unknown workload":    {[]string{"--base-url", "http://inference:8080/v1", "--workload", "mixed-load/9.0.0"}, "mixed-load/9.0.0"},
		"unknown among known": {[]string{"--base-url", "http://inference:8080/v1", "--workload", "embed-text-query/1.0.0,embed-text/1.0.0"}, "embed-text-indexing/1.0.0"},
		"a stray argument":    {[]string{"--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.0.0", "extra"}, "unexpected arguments"},
		"a coding workload without its prompts": {
			[]string{"--base-url", "http://inference:8080/v1", "--workload", "coding-greedy/1.0.0"},
			"--prompts",
		},
		"a level that is not a number": {
			[]string{"--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.1.0", "--concurrency", "1,x"},
			"--concurrency",
		},
		"levels out of order": {
			[]string{"--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.1.0", "--concurrency", "16,4"},
			"strictly increasing",
		},
		"a level above the limit": {
			[]string{"--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.1.0", "--concurrency", "1,8192"},
			"from 1 to 4096",
		},
		"requests per level without levels": {
			[]string{"--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.1.0", "--requests-per-level", "8"},
			"needs chosen concurrency levels",
		},
		"too few requests per level": {
			[]string{"--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.1.0", "--concurrency", "1,16", "--requests-per-level", "2"},
			"at least 4",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(testCase.arguments, &stdout, &stderr); code != 1 {
				t.Fatalf("exit %d", code)
			}
			var record struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &record); err != nil || record.Type != "error" ||
				!strings.Contains(record.Message, testCase.reason) {
				t.Fatalf("stdout %q (%v), want an error record naming %q", stdout.String(), err, testCase.reason)
			}
		})
	}
}

func TestAnAnswerConverterGivenAsTextIsWrittenToAFileOfItsOwn(t *testing.T) {
	source := "def to_markdown(answer):\n    return answer\n"
	written, err := writeAnswerConverter(source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(written) }()
	content, err := os.ReadFile(written)
	if err != nil || string(content) != source || !strings.HasSuffix(written, ".py") {
		t.Fatalf("file %s holds %q (%v)", written, content, err)
	}
	// The file and its text are one setting: naming both is refused before any request.
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"--base-url", "http://127.0.0.1:1/v1", "--workload", "ocr-pages/1.1.0", "--pages", "/nowhere",
		"--ocr-checker", "/nowhere/score.py", "--ocr-answer-converter", "/card/x.py", "--ocr-answer-converter-source", source,
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stdout.String(), "never both") {
		t.Fatalf("exit %d: %s", code, stdout.String())
	}
}

func TestConcurrencyLevelsAreReadAsACommaSeparatedList(t *testing.T) {
	levels, err := parseConcurrency(" 1, 16,64 ,256 ")
	if err != nil || len(levels) != 4 || levels[0] != 1 || levels[3] != 256 {
		t.Fatalf("parseConcurrency = %v, %v", levels, err)
	}
	if levels, err := parseConcurrency(""); err != nil || levels != nil {
		t.Fatalf("an empty --concurrency chooses no levels: %v, %v", levels, err)
	}
}

func TestTheClientHoldsAConnectionForTheHighestChosenLevel(t *testing.T) {
	if got := connectionsFor([]int{1, 4096}); got != 4096 {
		t.Fatalf("connections for a chosen 4096: %d", got)
	}
	if got := connectionsFor(nil); got < 1024 {
		t.Fatalf("connections without chosen levels %d are below the workloads' highest level", got)
	}
}

func TestTheClientKeepsAConnectionOpenForEveryRequestInFlight(t *testing.T) {
	client := newHTTPClient(1024)
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport %T", client.Transport)
	}
	if transport.MaxIdleConnsPerHost != 1024 || transport.MaxIdleConns != 1024 || transport.MaxConnsPerHost != 0 {
		t.Fatalf("idle %d per host %d, at most %d per host", transport.MaxIdleConns, transport.MaxIdleConnsPerHost, transport.MaxConnsPerHost)
	}
	if client.Timeout != 0 {
		t.Fatalf("a client timeout of %s would cut a long streamed answer", client.Timeout)
	}
}
