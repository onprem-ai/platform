package ladder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/load-generator/internal/openai"
)

// maxCheckerFailureCharacters bounds the end of the checker's output a
// failure keeps: its last lines hold the reason.
const maxCheckerFailureCharacters = 2000

// OCRFullPassRecord reports an OCR workload's full pass: every page of the
// set sent once, at one concurrency, and the accuracy of the answers' texts
// as the olmOCR-Bench checker scores them. A failed request does not end the
// pass: its page has no text, so every test of it fails, and the record
// keeps the first failure's reason.
type OCRFullPassRecord struct {
	Type           string  `json:"type"`
	Concurrency    int     `json:"concurrency"`
	WindowSeconds  float64 `json:"window_seconds"`
	Requests       int     `json:"requests"`
	RequestsFailed int     `json:"requests_failed"`
	// PagesTruncated counts the pass's answers that stopped at the answer
	// limit: their text may be cut, and the checker scores what is there.
	PagesTruncated int `json:"pages_truncated"`
	// PagesPerMinute is the pass's answered pages per minute of it, its
	// start and its end included: below the best level's figure.
	PagesPerMinute *float64 `json:"pages_per_minute"`
	// Accuracy is the checker's result; null when no page was answered, and
	// when the checker could not score (AccuracyFailure says why).
	Accuracy *OCRAccuracy `json:"accuracy"`
	// AccuracyFailure is why the checker gave no result, with the end of its
	// output; null when it scored or was not started.
	AccuracyFailure *string `json:"accuracy_failure"`
	FirstFailure    *string `json:"first_failure"`
}

// OCRAccuracy is how right a full pass's page texts are, as the olmOCR-Bench
// checker scores them.
type OCRAccuracy struct {
	// Score is the mean of the groups' scores, from 0 to 1: the score
	// olmOCR-Bench publishes, so it compares with published results.
	Score float64 `json:"score"`
	// Groups are the checker's groups, sorted by name: one per test
	// definition file, and "baseline".
	Groups []OCRAccuracyGroup `json:"groups"`
}

// OCRAccuracyGroup is the accuracy of one group of tests.
type OCRAccuracyGroup struct {
	Name string `json:"name"`
	// Tests is how many tests the group holds.
	Tests int `json:"tests"`
	// Score is the share of the group's tests that pass, from 0 to 1.
	Score float64 `json:"score"`
}

// ocrAnswer is one page of a full pass, as the lane that sent it saw it.
type ocrAnswer struct {
	truncated bool
	failure   error
	text      string
}

// answerFileOf is where the checker reads a page's text: the page's path in
// the set with the name the checker's own runner reads (one PDF page, one
// repeat).
func answerFileOf(page ocrPage) string {
	return strings.TrimSuffix(page.Path, ".jpg") + "_pg1_repeat1.md"
}

// testedPageOf is a page as the checker's test definitions name it: the PDF
// the page image was rendered from.
func testedPageOf(page ocrPage) string {
	return strings.TrimSuffix(page.Path, ".jpg") + ".pdf"
}

// fullPass sends every page of the set once, `concurrency` at a time, in the
// set's order, writes every answer's text where the checker reads it, and
// has the checker score them. A failed request does not stop it. When ctx is
// cancelled the lanes stop and the record is not to be used. An error is a
// defect of the run's own files, never a failed request or a checker that
// could not score: those are in the record.
func (runner *OCRRunner) fullPass(ctx context.Context, concurrency int, pages ocrPageSet) (OCRFullPassRecord, error) {
	answers := make([]ocrAnswer, len(pages.pages))
	var (
		mu   sync.Mutex
		next int
	)
	started := time.Now()
	// A WaitGroup with lanes, not errgroup: a failure is data, and every
	// other page is still sent.
	var group sync.WaitGroup
	for range concurrency {
		group.Add(1)
		go func() {
			defer group.Done()
			for {
				mu.Lock()
				index := next
				next++
				mu.Unlock()
				if index >= len(pages.pages) || ctx.Err() != nil {
					return
				}
				answers[index] = runner.readAndKeep(ctx, pages.pages[index])
			}
		}()
	}
	group.Wait()
	window := time.Since(started).Seconds()
	record := OCRFullPassRecord{Type: "full-pass", Concurrency: concurrency}
	if ctx.Err() != nil {
		// Pages were left unsent: there is no pass to report or to score.
		return record, nil
	}
	record.WindowSeconds = math.Round(window*100) / 100
	record.Requests = len(answers)
	for _, answer := range answers {
		switch {
		case answer.failure != nil:
			record.RequestsFailed++
			if record.FirstFailure == nil {
				record.FirstFailure = ptr(answer.failure.Error())
			}
		case answer.truncated:
			record.PagesTruncated++
		}
	}
	answered := record.Requests - record.RequestsFailed
	if answered == 0 || window <= 0 {
		return record, nil
	}
	record.PagesPerMinute = roundTo(ptr(float64(answered)/window*60), 1)

	directory, err := os.MkdirTemp("", "ocr-full-pass-")
	if err != nil {
		return record, fmt.Errorf("workload %s could not make a directory for the full pass's page texts: %w", runner.Config.Workload, err)
	}
	// The texts are scratch: the record holds what the run keeps of them.
	defer func() { _ = os.RemoveAll(directory) }()
	if err := writeAnswers(directory, pages.pages, answers); err != nil {
		return record, fmt.Errorf("workload %s could not write the full pass's page texts: %w", runner.Config.Workload, err)
	}
	if runner.Progress != nil {
		// Progress is for a person watching; a lost line changes no record.
		_, _ = fmt.Fprintf(runner.Progress, "full pass sent: scoring %d page texts with the olmOCR-Bench checker\n", answered)
	}
	accuracy, err := runChecker(ctx, runner.Config.CheckerPath, directory, runner.Config.AnswerConverterPath)
	if ctx.Err() != nil {
		return record, nil
	}
	if err != nil {
		record.AccuracyFailure = ptr(err.Error())
		return record, nil
	}
	record.Accuracy = accuracy
	return record, nil
}

// readAndKeep sends one page and keeps its answer's text.
func (runner *OCRRunner) readAndKeep(ctx context.Context, page ocrPage) ocrAnswer {
	requestCtx, cancel := context.WithTimeout(ctx, runner.Config.RequestTimeout)
	defer cancel()
	temperature, topP := runner.Config.Temperature, runner.Config.TopP
	answer := ocrAnswer{}
	result, err := runner.Client.Stream(requestCtx, openai.Request{
		Model:       runner.Config.Model,
		ImageURL:    page.DataURL,
		Prompt:      runner.Config.Prompt,
		MaxTokens:   runner.Config.MaxTokens,
		Temperature: &temperature,
		TopP:        &topP,
		KeepContent: true,
	})
	if err != nil {
		answer.failure = fmt.Errorf("page %s: %w", page.Path, err)
		return answer
	}
	answer.truncated = result.FinishReason == "length"
	answer.text = result.Content
	return answer
}

// writeAnswers writes pages.txt (every page of the set, as the test
// definitions name it) and one text file per answered page.
func writeAnswers(directory string, pages []ocrPage, answers []ocrAnswer) error {
	var listing strings.Builder
	for index, page := range pages {
		listing.WriteString(testedPageOf(page))
		listing.WriteString("\n")
		if answers[index].failure != nil {
			continue
		}
		target := filepath.Join(directory, filepath.FromSlash(answerFileOf(page)))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(answers[index].text), 0o600); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(directory, "pages.txt"), []byte(listing.String()), 0o600)
}

// runChecker starts the checker program on a directory of page texts and
// reads its result: `<checker> --answers <directory> --result <file>`, and
// `--converter <file>` when the model has an answer converter. An error
// names what the checker did and ends with the end of its output.
func runChecker(ctx context.Context, checkerPath, directory, answerConverterPath string) (*OCRAccuracy, error) {
	resultFile := filepath.Join(directory, "result.json")
	arguments := []string{"--answers", directory, "--result", resultFile}
	if answerConverterPath != "" {
		arguments = append(arguments, "--converter", answerConverterPath)
	}
	command := exec.CommandContext(ctx, checkerPath, arguments...) //nolint:gosec // the checker is the program the run was started with (--ocr-checker)
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	if err := command.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("the checker %s exited with status %d: %s", checkerPath, exit.ExitCode(), outputEnd(output.String(), maxCheckerFailureCharacters))
		}
		return nil, fmt.Errorf("the checker %s could not be started: %w", checkerPath, err)
	}
	raw, err := os.ReadFile(resultFile)
	if err != nil {
		return nil, fmt.Errorf("the checker %s ended without writing its result (%v): %s", checkerPath, err, outputEnd(output.String(), maxCheckerFailureCharacters))
	}
	var result struct {
		Score  *float64 `json:"score"`
		Groups []struct {
			Name  string   `json:"name"`
			Tests int      `json:"tests"`
			Score *float64 `json:"score"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("the checker %s wrote a result that is not JSON (%v): %s", checkerPath, err, outputEnd(string(raw), 200))
	}
	if result.Score == nil || len(result.Groups) == 0 {
		return nil, fmt.Errorf("the checker %s wrote a result without a score or without groups: %s", checkerPath, outputEnd(string(raw), 200))
	}
	accuracy := &OCRAccuracy{Score: *result.Score, Groups: make([]OCRAccuracyGroup, 0, len(result.Groups))}
	for _, group := range result.Groups {
		if group.Name == "" || group.Tests <= 0 || group.Score == nil {
			return nil, fmt.Errorf("the checker %s wrote a group without its name, tests or score: %s", checkerPath, outputEnd(string(raw), 200))
		}
		accuracy.Groups = append(accuracy.Groups, OCRAccuracyGroup{Name: group.Name, Tests: group.Tests, Score: *group.Score})
	}
	return accuracy, nil
}

// outputEnd is the last `limit` characters of text, on one line, marked when
// shortened: a program's last lines hold why it stopped.
func outputEnd(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return fmt.Sprintf("(the first %d characters left out) ... %s", len(runes)-limit, string(runes[len(runes)-limit:]))
}
