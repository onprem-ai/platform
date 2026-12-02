package ladder

import (
	"strings"
	"testing"
)

// levelsOf is the concurrency of every level record, in order.
func levelsOf(records []map[string]any) []int {
	levels := []int{}
	for _, record := range records {
		if record["type"] == "level" {
			levels = append(levels, int(record["concurrency"].(float64)))
		}
	}
	return levels
}

func endOf(t *testing.T, records []map[string]any) map[string]any {
	t.Helper()
	end := records[len(records)-1]
	if end["type"] != "end" {
		t.Fatalf("the last record is %v, not the end record", end)
	}
	return end
}

func sameLevels(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}

func TestChosenLevelsMeasureExactlyThoseLevelsWithoutAnyStopRule(t *testing.T) {
	engine := &fakeEngine{prompts: make(chan string, 1)}
	config := baseConfig()
	// Without chosen levels these settings end the ladder after its first
	// levels: every level is always measured only through 1, and one level
	// without a gain is a plateau.
	config.MeasureThrough = 1
	config.StopAfterLevelsWithoutGain = 1
	config.ChooseLevels([]int{1, 3, 6}, 0)
	records := run(t, engine, config)

	if got := levelsOf(records); !sameLevels(got, []int{1, 3, 6}) {
		t.Fatalf("measured levels %v, want [1 3 6]", got)
	}
	start := records[0]
	if ladder := start["ladder"].([]any); len(ladder) != 3 || ladder[2].(float64) != 6 {
		t.Fatalf("the start record's ladder %v does not name the chosen levels", start["ladder"])
	}
	if start["levels_chosen"] != true {
		t.Fatalf("the start record does not say the levels were chosen: %v", start)
	}
	end := endOf(t, records)
	if end["stop_reason"] != StopRequestedLevels {
		t.Fatalf("stop reason %v, want %s", end["stop_reason"], StopRequestedLevels)
	}
	if _, ok := end["plateau_concurrency"]; ok && end["plateau_concurrency"] != nil {
		t.Fatalf("a run with chosen levels reports no plateau, got %v", end["plateau_concurrency"])
	}
}

func TestRequestsPerLevelIsEveryLevelsSample(t *testing.T) {
	engine := &fakeEngine{prompts: make(chan string, 1)}
	config := baseConfig()
	// MinRequests 4 and 2 x concurrency would give 4 and 12; 5 replaces both.
	config.ChooseLevels([]int{1, 6}, 5)
	records := run(t, engine, config)

	for _, record := range records {
		if record["type"] == "level" && record["requests"].(float64) != 5 {
			t.Fatalf("level %v sampled %v requests, want 5", record["concurrency"], record["requests"])
		}
	}
	if records[0]["requests_per_level"].(float64) != 5 {
		t.Fatalf("the start record does not name the sample size: %v", records[0])
	}
}

func TestAFailedRequestStillEndsARunWithChosenLevels(t *testing.T) {
	engine := &fakeEngine{prompts: make(chan string, 1), failAfter: 3}
	config := baseConfig()
	config.ChooseLevels([]int{2, 4}, 0)
	records := run(t, engine, config)

	if end := endOf(t, records); end["stop_reason"] != StopRequestFailed {
		t.Fatalf("stop reason %v, want %s", end["stop_reason"], StopRequestFailed)
	}
}

func TestChosenLevelsOfAnEmbeddingsWorkload(t *testing.T) {
	engine := &fakeEmbeddingEngine{dimensions: 8, inputs: make(chan string, 1), batchSizes: make(chan int, 1)}
	config := embeddingConfig()
	config.MeasureThrough = 1
	config.StopAfterLevelsWithoutGain = 1
	config.ChooseLevels([]int{1, 5}, 6)
	records := runEmbeddings(t, engine, config)

	if got := levelsOf(records); !sameLevels(got, []int{1, 5}) {
		t.Fatalf("measured levels %v, want [1 5]", got)
	}
	for _, record := range records {
		if record["type"] == "level" && record["requests"].(float64) != 6 {
			t.Fatalf("level %v sampled %v requests, want 6", record["concurrency"], record["requests"])
		}
	}
	if end := endOf(t, records); end["stop_reason"] != StopRequestedLevels {
		t.Fatalf("stop reason %v, want %s", end["stop_reason"], StopRequestedLevels)
	}
	if records[0]["levels_chosen"] != true {
		t.Fatalf("the start record does not say the levels were chosen: %v", records[0])
	}
}

func TestChosenLevelsOfAnOCRWorkload(t *testing.T) {
	directory, digest := writePageSet(t, 10)
	engine := &fakeOCREngine{}
	config := ocrConfig(directory, digest, 10)
	config.MeasureThrough = 1
	config.StopAfterLevelsWithoutGain = 1
	config.ChooseLevels([]int{1, 3}, 4)
	records, err := runOCR(t, engine, config)
	if err != nil {
		t.Fatal(err)
	}

	if got := levelsOf(records); !sameLevels(got, []int{1, 3}) {
		t.Fatalf("measured levels %v, want [1 3]", got)
	}
	if end := endOf(t, records); end["stop_reason"] != StopRequestedLevels {
		t.Fatalf("stop reason %v, want %s", end["stop_reason"], StopRequestedLevels)
	}
	if records[0]["levels_chosen"] != true {
		t.Fatalf("the start record does not say the levels were chosen: %v", records[0])
	}
}

func TestChosenLevelsAreRefusedUnlessTheyCanRun(t *testing.T) {
	cases := []struct {
		levels           []int
		requestsPerLevel int
		saying           string
	}{
		{nil, 0, "at least one"},
		{[]int{}, 0, "at least one"},
		{[]int{0, 4}, 0, "from 1 to 4096"},
		{[]int{1, 4097}, 0, "from 1 to 4096"},
		{[]int{16, 4}, 0, "increasing"},
		{[]int{4, 4}, 0, "increasing"},
		{[]int{1, 16}, 3, "at least 4"},
		{[]int{1, 16}, -1, "at least 4"},
	}
	for _, testCase := range cases {
		err := ValidateChosenLevels(testCase.levels, testCase.requestsPerLevel)
		if err == nil || !strings.Contains(err.Error(), testCase.saying) {
			t.Errorf("ValidateChosenLevels(%v, %d) = %v, want an error saying %q",
				testCase.levels, testCase.requestsPerLevel, err, testCase.saying)
		}
	}
	for _, valid := range [][]int{{1}, {1, 16, 64, 256}, {4096}} {
		if err := ValidateChosenLevels(valid, 0); err != nil {
			t.Errorf("ValidateChosenLevels(%v, 0) = %v, want nil", valid, err)
		}
	}
	if err := ValidateChosenLevels([]int{1, 16}, 4); err != nil {
		t.Errorf("4 requests per level are allowed: %v", err)
	}
}

func TestRequestsPerLevelNeedsChosenLevels(t *testing.T) {
	err := ValidateRequestsPerLevelAlone(8)
	if err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("requests per level without chosen levels: %v, want an error naming the concurrency levels", err)
	}
	if err := ValidateRequestsPerLevelAlone(0); err != nil {
		t.Fatalf("no requests per level needs nothing: %v", err)
	}
}
