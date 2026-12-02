// onprem-ai-load-generator measures one OpenAI-compatible endpoint with
// versioned workloads (WORKLOADS.md): chat completions workloads, embeddings
// workloads, OCR workloads (one page image per chat completion, read
// from the page set named with --pages; a full pass is scored by the checker
// named with --ocr-checker), and decision workloads (one typed
// decision per request to the Decisions API, read from the case set named
// with --cases). For each workload it raises the concurrency along
// the workload's ladder until the throughput stops growing, and writes one
// JSON object per line on stdout (start, calibration, one per finished
// level, full-pass for a workload that makes one, end; not-run for a workload the
// model cannot take; or error).
// Human progress goes to stderr. SIGTERM and SIGINT stop a run, which still
// writes its end record.
//
// The inference node runs it as a replica job next to a replica; it is a
// plain program and runs anywhere else the same way.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/onprem-ai/platform/planes/inference/load-generator/internal/ladder"
	"github.com/onprem-ai/platform/planes/inference/load-generator/internal/openai"
)

// version is set at build time: -ldflags "-X main.version=<image tag>", the
// tag release/built-once-images.sh names for this image.
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-load-generator", flag.ContinueOnError)
	flags.SetOutput(stderr)
	baseURL := flags.String("base-url", "", "The endpoint's OpenAI-compatible base URL, ending in /v1")
	apiKey := flags.String("api-key", "", "Sent as a bearer token; empty sends none")
	model := flags.String("model", "", "The model to request; empty takes the first one the endpoint lists")
	workloads := flags.String("workload", "", "The versioned workloads to measure, comma-separated, in this order: "+strings.Join(ladder.AllWorkloadIDs(), ", "))
	maxContext := flags.Int("max-context-tokens", 0, "The model's context length. A chat prompt that would not fit with the longest answer is shortened; an embeddings workload whose inputs are longer is not run (a not-run record says why). 0: no limit")
	requestTimeout := flags.Duration("request-timeout", 10*time.Minute, "The longest one request may take")
	pages := flags.String("pages", "", "The directory of the page images an OCR workload reads: one JPEG per page and a SHA256SUMS file, the set the workload pins")
	cases := flags.String("cases", "", "The directory of the case set a decision workload reads. Each workload reads one file of it, the file it pins by sha256: decide-text reads text-cases.jsonl, decide-image reads image-cases.jsonl; a workload never opens the other's file. Only read: a file that differs from its pin stops the run before any request. Required for a decision workload, ignored by the others")
	ocrChecker := flags.String("ocr-checker", "", "The program that scores the full pass of an OCR workload that makes one (ocr-pages/1.1.0): the olmOCR-Bench checker, /opt/ocr-checker/score.py in the OCR load generator image. The run starts it once, after the full pass, as <program> --answers <directory> --result <file>, on the page texts it wrote under the system temporary directory, reads the score from the result file into its full-pass record, and removes the texts when the checker ends, whether it scored or failed. A checker that fails does not fail the run: the record keeps its reason, and no score is low enough to fail one. Required for such a workload, ignored by the others")
	ocrPrompt := flags.String("ocr-prompt", "", "The text every request of an OCR workload sends after its page image, in the same user message, for a model that reads a page only when it is asked in its own words (its task tokens, or a sentence such as 'OCR:'). The workload's start record repeats it as prompt. Left out or empty: every request holds the page image and no text. A workload of another kind ignores it. The workload's id stays the same with any prompt, so read the start record before comparing two runs: with different prompts they sent different requests")
	ocrAnswerConverter := flags.String("ocr-answer-converter", "", "A Python file of the model's deploy profile that defines to_markdown(answer: str) -> str, for a model that answers pages in a format of its own (layout HTML, formulas in tags) and not in the Markdown the checker reads. The checker calls it once for every answered page of the full pass and scores its answer in place of the page's text. Only read. A converter that cannot be loaded, or fails on a page, gives no score: the full-pass record keeps the page and the reason. Empty: the page texts are scored as the model answered them. Ignored by a workload without a full pass")
	ocrAnswerConverterSource := flags.String("ocr-answer-converter-source", "", "The text of the Python file --ocr-answer-converter would name, for a run that cannot mount the file: the control plane passes the converter of the model's deploy profile (benchmarks/ocr-answer-to-markdown.py) this way. The program writes the text to a file under the system temporary directory, gives that file to the checker, and removes it when the run ends. Give this or --ocr-answer-converter, never both")
	prompts := flags.String("prompts", "", "The directory of the prompt set a coding workload reads: prompts.jsonl and a SHA256SUMS file, the set the workload pins. Only read: a set that differs stops the run before any request. Required for a coding workload, ignored by the others")
	concurrency := flags.String("concurrency", "", fmt.Sprintf("Measure exactly these concurrency levels, comma-separated and increasing (1 to %d), instead of each workload's ladder: every level runs, no plateau ends the run, and the end record's stop reason is %s. Empty: each workload's own ladder", ladder.MaxChosenConcurrency, ladder.StopRequestedLevels))
	requestsPerLevel := flags.Int("requests-per-level", 0, fmt.Sprintf("With --concurrency: the requests each level's figures come from (at least %d) instead of the workload's max(min requests, 2 x concurrency). Every level still keeps all its requests in flight; fewer finish it sooner, with rougher percentiles. 0: the workload's own", ladder.MinChosenRequestsPerLevel))
	listWorkloads := flags.Bool("list-workloads", false, "Write every workload's definition, one JSON object per line, and exit")
	showVersion := flags.Bool("version", false, "Write the version and exit")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	emitter := ladder.NewEmitter(stdout)
	fail := func(message string) int {
		if err := emitter.EmitError(message); err != nil {
			_, _ = fmt.Fprintln(stderr, message)
		}
		return 1
	}
	switch {
	case *showVersion:
		if _, err := fmt.Fprintln(stdout, version); err != nil {
			return 1
		}
		return 0
	case *listWorkloads:
		for _, id := range ladder.AllWorkloadIDs() {
			var record any
			if workload, ok := ladder.EmbeddingWorkloads[id]; ok {
				record = ladder.EmbeddingWorkloadRecordOf(workload)
			} else if workload, ok := ladder.OCRWorkloads[id]; ok {
				record = ladder.OCRWorkloadRecordOf(workload)
			} else if workload, ok := ladder.DecisionWorkloads[id]; ok {
				record = ladder.DecisionWorkloadRecordOf(workload)
			} else {
				record = ladder.WorkloadRecordOf(ladder.Workloads[id])
			}
			if err := emitter.Emit(record); err != nil {
				_, _ = fmt.Fprintln(stderr, err)
				return 1
			}
		}
		return 0
	case flags.NArg() > 0:
		return fail(fmt.Sprintf("unexpected arguments %q: every setting is a flag (-h lists them)", flags.Args()))
	case *baseURL == "":
		return fail("--base-url is required: the endpoint's OpenAI-compatible base URL, such as http://inference:8080/v1")
	case *workloads == "":
		return fail("--workload is required: one or more of " + strings.Join(ladder.AllWorkloadIDs(), ", "))
	}
	chosenLevels, err := parseConcurrency(*concurrency)
	if err != nil {
		return fail(err.Error())
	}
	if chosenLevels == nil {
		if err := ladder.ValidateRequestsPerLevelAlone(*requestsPerLevel); err != nil {
			return fail("--requests-per-level: " + err.Error())
		}
	} else if err := ladder.ValidateChosenLevels(chosenLevels, *requestsPerLevel); err != nil {
		return fail("--concurrency: " + err.Error())
	}
	if *ocrAnswerConverter != "" && *ocrAnswerConverterSource != "" {
		return fail("--ocr-answer-converter and --ocr-answer-converter-source both name the model's answer converter: give the file or its text, never both")
	}
	if *ocrAnswerConverterSource != "" {
		written, err := writeAnswerConverter(*ocrAnswerConverterSource)
		if err != nil {
			return fail(fmt.Sprintf("could not write the answer converter given with --ocr-answer-converter-source to a file: %v", err))
		}
		// The file is scratch: the run's own copy of the text it was given.
		defer func() { _ = os.Remove(written) }()
		*ocrAnswerConverter = written
	}
	// Every workload is read before any request is sent, so a typo fails
	// the run at once, not after an hour of measuring the others.
	var runs []workloadRun
	for _, id := range strings.Split(*workloads, ",") {
		id = strings.TrimSpace(id)
		if ladder.IsOCRWorkload(id) {
			config, err := ladder.OCRConfigFor(id, *pages, *ocrChecker, *ocrAnswerConverter, *requestTimeout, version)
			if err != nil {
				return fail(err.Error())
			}
			config.Prompt = *ocrPrompt
			if chosenLevels != nil {
				config.ChooseLevels(chosenLevels, *requestsPerLevel)
			}
			runs = append(runs, workloadRun{ocr: &config})
			continue
		}
		if ladder.IsDecisionWorkload(id) {
			config, err := ladder.DecisionConfigFor(id, *cases, *requestTimeout, version)
			if err != nil {
				return fail(err.Error())
			}
			if chosenLevels != nil {
				config.ChooseLevels(chosenLevels, *requestsPerLevel)
			}
			runs = append(runs, workloadRun{decisions: &config})
			continue
		}
		if ladder.IsEmbeddingWorkload(id) {
			config, err := ladder.EmbeddingConfigFor(id, *maxContext, *requestTimeout, version)
			if err != nil {
				return fail(err.Error())
			}
			if chosenLevels != nil {
				config.ChooseLevels(chosenLevels, *requestsPerLevel)
			}
			runs = append(runs, workloadRun{embeddings: &config})
			continue
		}
		config, err := ladder.ConfigFor(id, *maxContext, *prompts, *requestTimeout, version)
		if err != nil {
			return fail(err.Error())
		}
		if chosenLevels != nil {
			config.ChooseLevels(chosenLevels, *requestsPerLevel)
		}
		runs = append(runs, workloadRun{chat: &config})
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := &openai.Client{BaseURL: *baseURL, APIKey: *apiKey, HTTP: newHTTPClient(connectionsFor(chosenLevels))}
	served := *model
	if served == "" {
		discovered, err := client.FirstModel(ctx)
		if err != nil {
			return fail(fmt.Sprintf("could not read the served model from %s/models: %v", strings.TrimRight(*baseURL, "/"), err))
		}
		served = discovered
	}
	for _, workload := range runs {
		if ctx.Err() != nil {
			break
		}
		if err := workload.run(ctx, client, served, emitter, stderr); err != nil {
			return fail(err.Error())
		}
	}
	return 0
}

// writeAnswerConverter writes an answer converter's text to a file of its
// own under the system temporary directory, readable by the checker the run
// starts, and answers the file's path.
func writeAnswerConverter(source string) (string, error) {
	file, err := os.CreateTemp("", "ocr-answer-converter-*.py")
	if err != nil {
		return "", err
	}
	if _, err := file.WriteString(source); err != nil {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

// parseConcurrency reads --concurrency: comma-separated levels, blanks
// around each allowed. Empty chooses no levels (nil). The levels' order and
// range are checked by ladder.ValidateChosenLevels.
func parseConcurrency(value string) ([]int, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parts := strings.Split(value, ",")
	levels := make([]int, 0, len(parts))
	for _, part := range parts {
		level, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return nil, fmt.Errorf("--concurrency %q: %q is not a whole number; write the levels as 1,16,64,256", value, strings.TrimSpace(part))
		}
		levels = append(levels, level)
	}
	return levels, nil
}

// connectionsFor is the connections the HTTP client keeps open: one per
// request in flight at the highest level any workload or the chosen levels
// reach.
func connectionsFor(chosenLevels []int) int {
	connections := ladder.HighestConcurrency()
	if len(chosenLevels) > 0 {
		connections = max(connections, chosenLevels[len(chosenLevels)-1])
	}
	return connections
}

// newHTTPClient is the client every request goes through. Every lane keeps
// its connection open between requests: the default transport keeps only 2
// idle connections per host, so at a level of hundreds of requests in flight
// almost every request would open a new connection, which costs time inside
// the measurement and leaves the engine's server with connections closed
// under it. No client timeout: each request carries its own deadline, and a
// streamed answer may take minutes.
func newHTTPClient(concurrency int) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = concurrency
	transport.MaxIdleConnsPerHost = concurrency
	transport.MaxConnsPerHost = 0
	return &http.Client{Transport: transport}
}

// workloadRun is one workload of the run: exactly one of its kinds.
type workloadRun struct {
	chat       *ladder.Config
	embeddings *ladder.EmbeddingConfig
	ocr        *ladder.OCRConfig
	decisions  *ladder.DecisionConfig
}

func (workload workloadRun) run(ctx context.Context, client *openai.Client, model string, emitter *ladder.Emitter, progress io.Writer) error {
	if workload.ocr != nil {
		config := *workload.ocr
		config.Model = model
		if err := config.Validate(); err != nil {
			return err
		}
		runner := &ladder.OCRRunner{Client: client, Config: config, Emitter: emitter, Progress: progress}
		return runner.Run(ctx)
	}
	if workload.decisions != nil {
		config := *workload.decisions
		config.Model = model
		if err := config.Validate(); err != nil {
			return err
		}
		runner := &ladder.DecisionRunner{Client: client, Config: config, Emitter: emitter, Progress: progress}
		return runner.Run(ctx)
	}
	if workload.embeddings != nil {
		config := *workload.embeddings
		config.Model = model
		if err := config.Validate(); err != nil {
			return err
		}
		runner := &ladder.EmbeddingRunner{Client: client, Config: config, Emitter: emitter, Progress: progress}
		return runner.Run(ctx)
	}
	config := *workload.chat
	config.Model = model
	if err := config.Validate(); err != nil {
		return err
	}
	runner := &ladder.Runner{Client: client, Config: config, Emitter: emitter, Progress: progress}
	return runner.Run(ctx)
}
