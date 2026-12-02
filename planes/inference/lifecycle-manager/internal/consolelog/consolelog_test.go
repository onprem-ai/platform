// The console log producer, pinned to the contract's console log stream
// semantics: fresh identity per run, redaction at emit, coalescing bounds,
// dense sequences, the send window's re-offer and its honest omitted count,
// the terminal chunk, and the log file that keeps the whole run.
package consolelog

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

type recordingSend struct {
	mu        sync.Mutex
	delivered []*platformv1.ConsoleLogChunk
	refuse    bool
	// deliveredLatch is the gate-the-fake signal: one coalescing token per
	// chunk the send accepted, so a waiting test wakes on a chunk actually
	// landing instead of on a clock tick that hopes one did.
	deliveredLatch chan struct{}
}

func newRecordingSend() *recordingSend {
	return &recordingSend{deliveredLatch: make(chan struct{}, 1)}
}

func (s *recordingSend) send(chunk *platformv1.ConsoleLogChunk) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refuse {
		return false
	}
	s.delivered = append(s.delivered, chunk)
	select {
	case s.deliveredLatch <- struct{}{}:
	default:
	}
	return true
}

// accept models the management stream coming back: everything offered after
// it is taken.
func (s *recordingSend) accept() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse = false
}

func (s *recordingSend) chunks() []*platformv1.ConsoleLogChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*platformv1.ConsoleLogChunk(nil), s.delivered...)
}

func testOptions(t *testing.T, send *recordingSend) Options {
	t.Helper()
	return Options{
		InferenceNodeID:    "487be2ba-ef1e-453b-9d6b-9f6b75732ff5",
		ConsoleLogSource:   platformv1.ConsoleLogSource_CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE,
		OperationReference: "update-operation-1",
		Send:               send.send,
		LogPath:            filepath.Join(t.TempDir(), "console.log"),
		FlushInterval:      2 * time.Millisecond,
	}
}

func waitForChunks(t *testing.T, send *recordingSend, count int) []*platformv1.ConsoleLogChunk {
	t.Helper()
	// The wake is the send's own latch — every token means a chunk landed,
	// so the count the waiter reads after consuming one is a settled fact.
	// The deadline is the loud failure bound, never the rhythm.
	deadline := time.After(2 * time.Second)
	for {
		if chunks := send.chunks(); len(chunks) >= count {
			return chunks
		}
		select {
		case <-send.deliveredLatch:
		case <-deadline:
			t.Fatalf("timed out waiting for %d console log chunks; got %d", count, len(send.chunks()))
			return nil
		}
	}
}

func TestNewProducerNamesEveryMissingOption(t *testing.T) {
	base := testOptions(t, newRecordingSend())
	cases := []struct {
		name   string
		mutate func(options *Options)
		wantIn string
	}{
		{
			name:   "the node id",
			mutate: func(o *Options) { o.InferenceNodeID = "" },
			wantIn: "inference node's id",
		},
		{
			name:   "the source",
			mutate: func(o *Options) { o.ConsoleLogSource = platformv1.ConsoleLogSource_CONSOLE_LOG_SOURCE_UNSPECIFIED },
			wantIn: "console log source",
		},
		{
			name:   "the send function",
			mutate: func(o *Options) { o.Send = nil },
			wantIn: "Send function",
		},
		{
			name:   "the log path",
			mutate: func(o *Options) { o.LogPath = "" },
			wantIn: "log path",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			options := base
			testCase.mutate(&options)
			_, err := NewProducer(options)
			if err == nil {
				t.Fatalf("NewProducer accepted options missing %s", testCase.name)
			}
			if !strings.Contains(err.Error(), testCase.wantIn) {
				t.Fatalf("the error does not name %s: %v", testCase.name, err)
			}
		})
	}
}

func TestEveryProducerMintsAFreshStreamID(t *testing.T) {
	first, err := NewProducer(testOptions(t, newRecordingSend()))
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	first.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
	second, err := NewProducer(testOptions(t, newRecordingSend()))
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	second.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
	if first.ID() == "" || first.ID() == second.ID() {
		t.Fatalf("two runs share a console log stream id: %q and %q", first.ID(), second.ID())
	}
}

func TestLinesAreRedactedBeforeAnythingElseSeesThem(t *testing.T) {
	send := newRecordingSend()
	options := testOptions(t, send)
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	producer.Write("Authorization: Bearer secret-token-value")
	producer.Write("tcp://user:hunter2@10.0.0.1:2375 refused")
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)

	for _, chunk := range waitForChunks(t, send, 1) {
		for _, line := range chunk.GetLines() {
			if strings.Contains(line, "secret-token-value") || strings.Contains(line, "hunter2") {
				t.Fatalf("a secret crossed the management stream: %q", line)
			}
		}
	}
	archived, err := os.ReadFile(options.LogPath)
	if err != nil {
		t.Fatalf("reading the console log file: %v", err)
	}
	if strings.Contains(string(archived), "secret-token-value") || strings.Contains(string(archived), "hunter2") {
		t.Fatalf("a secret reached the console log file: %q", string(archived))
	}
	if !strings.Contains(string(archived), "refused") {
		t.Fatalf("the ordinary detail did not survive redaction: %q", string(archived))
	}
}

func TestChunksCarryTheRunIdentityAndDenseSequences(t *testing.T) {
	send := newRecordingSend()
	producer, err := NewProducer(testOptions(t, send))
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	producer.Write("Starting the update")
	producer.Write("Pulling 3 of 12 files")
	producer.Write("47% |███ | 32 MiB/s")
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)

	chunks := waitForChunks(t, send, 1)
	last := chunks[len(chunks)-1]
	if last.GetStreamStarted() {
		// The first chunk must carry it; a single-chunk run carries both.
		if len(chunks) != 1 {
			t.Fatalf("stream_started appeared on a chunk after the first")
		}
	}
	for index, chunk := range chunks {
		if chunk.GetSequence() != uint64(index+1) {
			t.Fatalf("sequences are not dense: chunk %d carries sequence %d", index, chunk.GetSequence())
		}
		if chunk.GetConsoleLogStreamId() != producer.ID() {
			t.Fatalf("a chunk names another stream: %q", chunk.GetConsoleLogStreamId())
		}
		if chunk.GetInferenceNodeId() != "487be2ba-ef1e-453b-9d6b-9f6b75732ff5" {
			t.Fatalf("a chunk names another inference node: %q", chunk.GetInferenceNodeId())
		}
		if chunk.GetConsoleLogSource() != platformv1.ConsoleLogSource_CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE {
			t.Fatalf("a chunk names another source: %v", chunk.GetConsoleLogSource())
		}
		if chunk.GetOperationReference() != "update-operation-1" {
			t.Fatalf("a chunk names another operation: %q", chunk.GetOperationReference())
		}
	}
	if last.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED {
		t.Fatalf("the last chunk is not terminal: %v", last.GetStreamFinished())
	}
	if len(chunks) > 0 && !chunks[0].GetStreamStarted() {
		t.Fatalf("the first chunk does not mark the stream started")
	}
}

func TestTheLineCountBoundFlushesMidRun(t *testing.T) {
	send := newRecordingSend()
	options := testOptions(t, send)
	// No ticker during the burst: this test pins the inline bound flush, and
	// a 2 ms tick can fire mid-burst on a slow runner -- the -race CI run
	// caught exactly that. The hour is never reached; Finish stops the
	// flusher long before.
	options.FlushInterval = time.Hour
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	for index := 0; index < chunkMaximumLines; index++ {
		producer.Write("line")
	}
	// The bound flushes inline: 64 lines are one chunk already, before any
	// ticker fires.
	if chunks := send.chunks(); len(chunks) != 1 {
		t.Fatalf("the line bound did not flush inline: %d chunks for %d lines", len(chunks), chunkMaximumLines)
	} else if len(chunks[0].GetLines()) != chunkMaximumLines {
		t.Fatalf("the chunk carries %d lines, want %d", len(chunks[0].GetLines()), chunkMaximumLines)
	}
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
}

func TestFinishEndsTheStreamExactlyOnceAndTheFileKeepsLaterLines(t *testing.T) {
	send := newRecordingSend()
	options := testOptions(t, send)
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	producer.Write("one line")
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED)
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
	producer.Write("a late line")

	terminal := 0
	for _, chunk := range waitForChunks(t, send, 1) {
		if chunk.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED {
			terminal++
			if chunk.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_FAILED {
				t.Fatalf("the second Finish changed the outcome: %v", chunk.GetStreamFinished())
			}
		}
		if len(chunk.GetLines()) > 0 && chunk.GetSequence() > 1 && chunk.GetStreamStarted() {
			t.Fatalf("a post-finish line became a chunk")
		}
	}
	if terminal != 1 {
		t.Fatalf("the stream ended %d times, want exactly 1", terminal)
	}
	// A late line reaches neither a chunk nor the file: the run's record
	// closed with the stream, and the producer's warning is the trace.
	archived, err := os.ReadFile(options.LogPath)
	if err != nil {
		t.Fatalf("reading the console log file: %v", err)
	}
	if strings.Contains(string(archived), "a late line") {
		t.Fatalf("the late line reached the closed console log file: %q", string(archived))
	}
}

func TestTheSendWindowReoffersAfterTheStreamComesBack(t *testing.T) {
	send := &recordingSend{refuse: true}
	options := testOptions(t, send)
	// No ticker in this test either: every chunk is built by the inline
	// line-count bound, so what the window holds when the stream comes back
	// is deterministic on any runner.
	options.FlushInterval = time.Hour
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	writeOneChunk := func(line string) {
		for index := 0; index < chunkMaximumLines; index++ {
			producer.Write(line)
		}
	}
	// The stream is down: two chunks are built and wait in the window.
	writeOneChunk("written while the stream was down")
	writeOneChunk("also written while the stream was down")
	if chunks := send.chunks(); len(chunks) != 0 {
		t.Fatalf("chunks were delivered while the stream was down: %d", len(chunks))
	}
	// The stream comes back: the next offer drains the window first, and
	// everything the run wrote arrives, densely sequenced and in order.
	send.accept()
	writeOneChunk("written after the stream came back")
	// Three chunks by now: the window's two re-offered ahead of the new one.
	waitForChunks(t, send, 3)
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
	chunks := waitForChunks(t, send, 4)
	var lines []string
	for index, chunk := range chunks {
		if chunk.GetSequence() != uint64(index+1) {
			t.Fatalf("the re-offer scrambled the order: chunk %d carries sequence %d", index, chunk.GetSequence())
		}
		lines = append(lines, chunk.GetLines()...)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"written while the stream was down",
		"also written while the stream was down",
		"written after the stream came back",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("the re-offer lost %q: %q", want, joined)
		}
	}
	if last := chunks[len(chunks)-1]; last.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED {
		t.Fatalf("the last chunk is not terminal: %v", last.GetStreamFinished())
	}
}

func TestTheSendWindowDropsOldestAndTheNextChunkCountsTheOmittedLines(t *testing.T) {
	// Shrunk so the eviction is three chunks away, not a hundred and
	// twenty-nine: this package's own knob, nothing outside writes it.
	originalWindow := sendWindowChunks
	sendWindowChunks = 2
	t.Cleanup(func() { sendWindowChunks = originalWindow })

	send := &recordingSend{refuse: true}
	options := testOptions(t, send)
	// No ticker anywhere in this test: every chunk is built by the inline
	// line-count bound (a full 64 lines), so chunk boundaries -- and with
	// them the eviction count -- are deterministic on any runner. The paced
	// writes this test once used let a slow -race runner coalesce two lines
	// into one chunk and change what the window evicted.
	options.FlushInterval = time.Hour
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	writeOneChunk := func(line string) {
		for index := 0; index < chunkMaximumLines; index++ {
			producer.Write(line)
		}
	}
	// Five chunks of 64 lines each, all refused: a window of two retains the
	// last two, and the first three -- 192 lines -- are dropped and counted.
	for chunkIndex := 0; chunkIndex < 5; chunkIndex++ {
		writeOneChunk("held back by the outage")
	}
	// The stream comes back: the next chunk re-offers what the window
	// retained and carries the count of the lines the window dropped.
	send.accept()
	writeOneChunk("the line after the outage")
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)

	// Two window chunks re-offered, the chunk after the outage, and the
	// terminal chunk: four delivered. Their sequences start where the window
	// kept them (the first three were evicted, never delivered -- the gap a
	// live viewer sees), and stay consecutive from there.
	chunks := waitForChunks(t, send, 4)
	var countedOmitted uint32
	for index, chunk := range chunks {
		if chunk.GetSequence() != chunks[0].GetSequence()+uint64(index) {
			t.Fatalf("the re-offer scrambled the order: chunk %d carries sequence %d after %d", index, chunk.GetSequence(), chunks[0].GetSequence())
		}
		countedOmitted += chunk.GetOmittedLineCount()
	}
	const wantOmitted = 3 * chunkMaximumLines
	if countedOmitted != wantOmitted {
		t.Fatalf("the omitted-line count is %d, want %d (the three chunks the window dropped)", countedOmitted, wantOmitted)
	}
	// The log file is the whole run regardless: six chunks' worth of lines.
	archived, err := os.ReadFile(options.LogPath)
	if err != nil {
		t.Fatalf("reading the console log file: %v", err)
	}
	if got := strings.Count(string(archived), "the line after the outage"); got != chunkMaximumLines {
		t.Fatalf("the post-outage chunk's lines reached the file %d times, want %d", got, chunkMaximumLines)
	}
	if got := strings.Count(string(archived), "held back by the outage"); got != 5*chunkMaximumLines {
		t.Fatalf("the refused chunks' lines reached the file %d times, want %d", got, 5*chunkMaximumLines)
	}
}

func TestTheLogFileKeepsTheWholeRunAnsiStripped(t *testing.T) {
	send := newRecordingSend()
	options := testOptions(t, send)
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	producer.Write("\x1b[32mOK\x1b[0m pulling the image")
	producer.Write("plain line")
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)

	chunks := waitForChunks(t, send, 1)
	firstChunkLines := strings.Join(chunks[0].GetLines(), "\n")
	if !strings.Contains(firstChunkLines, "\x1b[32m") {
		t.Fatalf("the live chunk dropped the ANSI the terminal renders natively: %q", firstChunkLines)
	}
	archived, err := os.ReadFile(options.LogPath)
	if err != nil {
		t.Fatalf("reading the console log file: %v", err)
	}
	if strings.Contains(string(archived), "\x1b") {
		t.Fatalf("the console log file kept ANSI codes: %q", string(archived))
	}
	if !strings.Contains(string(archived), "OK pulling the image") {
		t.Fatalf("the console log file lost the line's text: %q", string(archived))
	}
}

func TestWriterCarriesAProcessOutputAndItsTrailingPartialLine(t *testing.T) {
	send := newRecordingSend()
	producer, err := NewProducer(testOptions(t, send))
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	writer := producer.Writer()
	if _, err := writer.Write([]byte("first line\r\nsecond")); err != nil {
		t.Fatalf("writing process output: %v", err)
	}
	if _, err := writer.Write([]byte(" line\nthird line without newline")); err != nil {
		t.Fatalf("writing process output: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("closing the process writer: %v", err)
	}
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)

	var lines []string
	for _, chunk := range waitForChunks(t, send, 1) {
		lines = append(lines, chunk.GetLines()...)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"first line", "second line", "third line without newline"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("the process output lost %q: %q", want, joined)
		}
	}
	if strings.Contains(joined, "\r") {
		t.Fatalf("a carriage return survived into the chunk: %q", joined)
	}
}

func TestEveryChunkCarriesOneOutputSourceAndTheFileSaysWhoseLineItIs(t *testing.T) {
	send := newRecordingSend()
	options := testOptions(t, send)
	// No ticker: the chunk boundaries under test are the source changes.
	options.FlushInterval = time.Hour
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	producer.WriteFrom("vllm", "loading weights")
	producer.WriteFrom("vllm", "\x1b[32mready\x1b[0m")
	producer.WriteFrom("router", "listening on 8000")
	producer.Write("the operation's own line")
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)

	chunks := waitForChunks(t, send, 3)
	type sourcedLines struct {
		outputSource string
		lines        string
	}
	var got []sourcedLines
	for _, chunk := range chunks {
		if len(chunk.GetLines()) == 0 {
			continue
		}
		got = append(got, sourcedLines{chunk.GetOutputSource(), strings.Join(chunk.GetLines(), "|")})
	}
	want := []sourcedLines{
		{"vllm", "loading weights|\x1b[32mready\x1b[0m"},
		{"router", "listening on 8000"},
		{"", "the operation's own line"},
	}
	if len(got) != len(want) {
		t.Fatalf("chunks by output source = %q, want %q", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("chunk %d = %q, want %q", index, got[index], want[index])
		}
	}
	archived, err := os.ReadFile(options.LogPath)
	if err != nil {
		t.Fatalf("reading the console log file: %v", err)
	}
	wantFile := "[vllm] loading weights\n[vllm] ready\n[router] listening on 8000\nthe operation's own line\n"
	if string(archived) != wantFile {
		t.Fatalf("the console log file = %q, want %q", string(archived), wantFile)
	}
}

func TestASourcedLineIsRedactedInTheChunkAndTheFile(t *testing.T) {
	send := newRecordingSend()
	options := testOptions(t, send)
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	producer.WriteFrom("engine", "Authorization: Bearer secret-token-value")
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
	for _, chunk := range waitForChunks(t, send, 1) {
		for _, line := range chunk.GetLines() {
			if strings.Contains(line, "secret-token-value") {
				t.Fatalf("a secret crossed the management stream: %q", line)
			}
		}
	}
	archived, err := os.ReadFile(options.LogPath)
	if err != nil {
		t.Fatalf("reading the console log file: %v", err)
	}
	if strings.Contains(string(archived), "secret-token-value") || !strings.HasPrefix(string(archived), "[engine] ") {
		t.Fatalf("the console log file = %q, want a redacted line prefixed [engine]", string(archived))
	}
}

func TestAProducerWithoutALogFileStreamsAndWritesNoFile(t *testing.T) {
	send := newRecordingSend()
	options := testOptions(t, send)
	directory := filepath.Dir(options.LogPath)
	options.LogPath = ""
	options.WithoutLogFile = true
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	producer.WriteFrom("engine", "a followed line")
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_STOPPED)
	chunks := waitForChunks(t, send, 1)
	if last := chunks[len(chunks)-1]; last.GetStreamFinished() != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_STOPPED {
		t.Fatalf("the last chunk is not terminal STOPPED: %v", last.GetStreamFinished())
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("reading the test directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("a producer without a log file wrote %d files", len(entries))
	}
}

func TestAProducerWithoutALogFileRefusesALogPath(t *testing.T) {
	options := testOptions(t, newRecordingSend())
	options.WithoutLogFile = true
	_, err := NewProducer(options)
	if err == nil || !strings.Contains(err.Error(), options.LogPath) {
		t.Fatalf("NewProducer accepted both WithoutLogFile and a log path, or did not name the path: %v", err)
	}
}

// A line longer than a chunk's line bound travels cut with "..." on the live
// path, and the log file, the console log archive, keeps it whole: the end of
// a long engine line (its memory figures) is readable in the archive.
func TestALongLineIsCutLiveAndKeptWholeInTheLogFile(t *testing.T) {
	send := newRecordingSend()
	options := testOptions(t, send)
	producer, err := NewProducer(options)
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	long := "Free memory on device " + strings.Repeat("x", 2*lineMaximumCodePoints) +
		" Current kv cache memory in use is 6894190366 bytes"
	producer.WriteFrom("vlm", long)
	producer.Finish(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED)
	for _, chunk := range waitForChunks(t, send, 1) {
		for _, line := range chunk.GetLines() {
			if len([]rune(line)) > lineMaximumCodePoints || !strings.HasSuffix(line, "...") {
				t.Fatalf("live line = %d code points, want at most %d ending in ...",
					len([]rune(line)), lineMaximumCodePoints)
			}
		}
	}
	archived, err := os.ReadFile(options.LogPath)
	if err != nil {
		t.Fatalf("reading the console log file: %v", err)
	}
	if want := "[vlm] " + long + "\n"; string(archived) != want {
		t.Fatalf("the console log file holds %d bytes, want the whole line (%d bytes)", len(archived), len(want))
	}
}
