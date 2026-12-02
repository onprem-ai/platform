// Package consolelog produces one console log stream per operation run and
// carries it on the management stream as ConsoleLogChunk payloads
// (docs/proposals/console-log-streaming.md; the contract's "Console log
// streams" section in contracts/management.md).
//
// One Producer is one run of one operation: a fresh, node-minted
// console_log_stream_id; lines redacted at emit, coalesced per the bounds
// below, sequenced from 1 with no coordination (the stream's only producer is
// this process); a terminal chunk that ends the stream exactly once. The
// producer never blocks the operation it observes: when the management stream
// cannot take a chunk, the chunk waits in a bounded send window and is
// re-offered oldest-first before anything newer -- the control plane
// deduplicates by sequence, so a re-offered chunk is a no-op there, not a
// duplicate -- and a chunk the window had to evict is counted in the next
// chunk's omitted_line_count, so a gap is a visible fact, never a silent
// hole.
//
// Every chunk names the process its lines came from (output_source) when the
// operation runs more than one: a line written with WriteFrom carries its
// source, and the producer starts a new chunk whenever the source changes, so
// all lines of one chunk share it.
//
// The full redacted text is also written to a log file (Options.LogPath),
// ANSI-stripped, a line with an output source prefixed "[source] ": that file
// is the console log archive's source and the local CLI's copy -- an operator
// on the node reads the operation's whole output there even when nothing was
// ever streamed. A followed stream writes no file (Options.WithoutLogFile): it
// observes a log the container engine or the engine process capture already
// keeps, and it is never archived.
package consolelog

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// The bounds mirror the control plane's (control_plane/console_logs/domain.py)
// with the same rationale: no operator can act on these numbers, and the
// control plane enforces them again as defense in depth, so a defective
// producer cannot push unbounded bytes through the live path.
const (
	// lineMaximumCodePoints is the live line limit: one redacted console
	// line in a chunk at its cap, cut with "...".
	lineMaximumCodePoints = redaction.DefaultDetailLineLimit
	// archiveLineMaximumCodePoints is the log file's line limit: the file is
	// the console log archive, the one place an operator reads a long line
	// whole (an engine's start-up line with its memory figures is longer
	// than a chunk's line). A followed container log arrives in pieces of at
	// most 64 KiB, so a line from it is never cut here.
	archiveLineMaximumCodePoints = 64 * 1024
	// chunkMaximumLines is the coalescing bound: lines in one chunk.
	chunkMaximumLines = 64
	// chunkMaximumBytes is the coalescing bound: the chunk's lines together.
	chunkMaximumBytes = 32 * 1024
	// defaultFlushInterval is the time bound: how long a line may wait for
	// company before it travels alone. The only designed wait in the live
	// path.
	defaultFlushInterval = 250 * time.Millisecond
)

// sendWindowChunks is the bounded window of undelivered chunks retained for
// re-offer after a management-stream redial. Beyond it, the oldest chunk is
// dropped and its lines counted as omitted. A variable, not a constant, only
// so this package's own tests can shrink it; nothing outside the package
// writes it.
var sendWindowChunks = 128

// ansiPattern matches the CSI escape sequences a console carries (colors and
// cursor moves); the live chunks keep them -- the operator's terminal renders
// them natively -- and the log file strips them, because the archive is plain
// text by contract.
var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

// Send delivers one chunk to the management stream. It returns whether the
// chunk was accepted for delivery. It must not block unboundedly -- the
// management stream's outbound queue is bounded, and a full or ending queue
// answers false so the operation it observes keeps running -- and it must not
// call back into this producer, whose mutex is held while it runs.
type Send func(chunk *platformv1.ConsoleLogChunk) bool

// Options configures one producer. InferenceNodeID, ConsoleLogSource, and
// Send are required, and so is LogPath unless WithoutLogFile says the stream
// writes no file; the rest have defaults.
type Options struct {
	InferenceNodeID    string
	ConsoleLogSource   platformv1.ConsoleLogSource
	OperationReference string
	Send               Send
	// LogPath is where the full redacted, ANSI-stripped text is written. Its
	// parent directory must exist; the caller (the operation's wiring) owns
	// that, because only it knows the node's data-directory layout.
	LogPath string
	// WithoutLogFile declares a stream that writes no log file: a followed
	// stream, which observes output another component already keeps and is
	// never archived. It is an explicit choice, never the fallback of an
	// empty LogPath, so a deployment stream that forgot its path still fails
	// loudly. LogPath must be empty when it is set.
	WithoutLogFile bool
	// ConsoleLogStreamID is the stream's id, when the caller has already
	// minted one it needs to know before construction (a log file named by
	// the stream id, a registry that must name it). Empty mints a fresh id
	// here.
	ConsoleLogStreamID string
	// FlushInterval is the coalescing time bound. Default 250 ms; tests
	// shrink it.
	FlushInterval time.Duration
	Logger        *slog.Logger
}

// Producer is one console log stream. Safe for concurrent use.
type Producer struct {
	options            Options
	consoleLogStreamID string
	log                *slog.Logger
	file               *os.File
	fileWriter         *bufio.Writer
	mu                 sync.Mutex
	lines              []string
	linesBytes         int
	// linesOutputSource is the output source every coalesced line shares;
	// a line from another source flushes the chunk first.
	linesOutputSource string
	sequence          uint64
	finished          bool
	omittedLines      uint32
	pending           []*platformv1.ConsoleLogChunk
	flusherStarted    bool
	stopFlusher       chan struct{}
	flusherDone       chan struct{}
}

// NewProducer creates one console log stream for one operation run. The
// console_log_stream_id is minted here, fresh per run, so a new run is a new
// stream and no side ever detects a rewritten log.
func NewProducer(options Options) (*Producer, error) {
	if options.InferenceNodeID == "" {
		return nil, errors.New("a console log producer needs the inference node's id")
	}
	if options.ConsoleLogSource == platformv1.ConsoleLogSource_CONSOLE_LOG_SOURCE_UNSPECIFIED {
		return nil, errors.New("a console log producer needs a console log source other than unspecified")
	}
	if options.Send == nil {
		return nil, errors.New("a console log producer needs a Send function")
	}
	if options.WithoutLogFile && options.LogPath != "" {
		return nil, fmt.Errorf(
			"a console log producer without a log file was given the log path %s; set one or the other",
			options.LogPath,
		)
	}
	if !options.WithoutLogFile && options.LogPath == "" {
		return nil, errors.New(
			"a console log producer needs a log path: the full log file is the archive's source and the local CLI's copy",
		)
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if options.FlushInterval <= 0 {
		options.FlushInterval = defaultFlushInterval
	}
	consoleLogStreamID := options.ConsoleLogStreamID
	if consoleLogStreamID == "" {
		consoleLogStreamID = uuid.NewString()
	}
	producer := &Producer{
		options:            options,
		consoleLogStreamID: consoleLogStreamID,
		log:                logger,
		stopFlusher:        make(chan struct{}),
		flusherDone:        make(chan struct{}),
	}
	if options.WithoutLogFile {
		return producer, nil
	}
	file, err := os.OpenFile(options.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening the console log file %s failed: %w", options.LogPath, err)
	}
	producer.file = file
	producer.fileWriter = bufio.NewWriter(file)
	return producer, nil
}

// ID is the console log stream's id, for the wiring that names the stream in
// the operation's own records.
func (p *Producer) ID() string {
	return p.consoleLogStreamID
}

// Write adds one console line with no output source: the operation's own
// line, or the output of an operation that runs one process. It is
// WriteFrom("", line).
func (p *Producer) Write(line string) {
	p.WriteFrom("", line)
}

// WriteFrom adds one console line that came from the named output source (a
// container's name from the deploy profile, or "engine" for a direct
// process). A line from another source than the coalesced ones flushes them
// first, so every chunk carries exactly one output_source. The line is
// redacted here, at emit, because a secret that reaches the buffer has
// already outlived the cheapest moment to remove it. The log file keeps the
// redacted line whole (up to the archive's line bound); the chunk carries it
// cut at the live line bound. Writing after Finish is a
// producer-side defect: it is logged with its complete reason and reaches
// neither a chunk nor the log file -- the run's record closed with the
// stream, and the warning is the trace.
func (p *Producer) WriteFrom(outputSource, line string) {
	whole := redaction.RedactSensitiveDetailLine(line, archiveLineMaximumCodePoints)
	redacted := liveLine(whole)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished {
		p.log.Warn(
			"a console line arrived after the console log stream finished",
			"console_log_stream_id", p.consoleLogStreamID,
			"output_source", outputSource,
			"line", redacted,
		)
		return
	}
	p.writeFileLine(outputSource, whole)
	if len(p.lines) > 0 && p.linesOutputSource != outputSource {
		p.flushLocked(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED)
	}
	p.linesOutputSource = outputSource
	p.lines = append(p.lines, redacted)
	p.linesBytes += len(redacted)
	if len(p.lines) >= chunkMaximumLines || p.linesBytes >= chunkMaximumBytes {
		p.flushLocked(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED)
	}
	p.startFlusherLocked()
}

// Writer adapts the producer to a process's stdout or stderr: every write is
// split into lines and each line is written. Close carries a trailing partial
// line -- the last line of a process's output often has no newline, and a
// hole in the archive is exactly what this package refuses to make -- so the
// wiring closes the writer before it finishes the producer.
func (p *Producer) Writer() io.WriteCloser {
	return &lineWriter{producer: p}
}

// Finish ends the stream exactly once: the coalesced remainder becomes the
// terminal chunk -- or, when nothing is coalesced, a bare terminal chunk with
// no lines, which the contract allows -- the log file is flushed, synced, and
// closed, and the flusher stops. A terminal chunk the management stream
// cannot take is logged with its complete reason and stays in the send
// window, but no flush follows a finish, so a terminal chunk lost here leaves
// the stream open on the control plane: it ends a deployment stream as
// interrupted only after this node process has died and the node reconnects,
// and nothing closes the stream while this process lives. The log file keeps
// the whole run regardless. An unspecified
// outcome is a caller's defect: it is logged and recorded as interrupted,
// because a stream that finished must finish, whatever the caller said.
func (p *Producer) Finish(outcome platformv1.ConsoleLogStreamOutcome) {
	if outcome == platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED {
		p.log.Warn(
			"finishing a console log stream with an unspecified outcome; recording it as interrupted",
			"console_log_stream_id", p.consoleLogStreamID,
		)
		outcome = platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED
	}
	p.mu.Lock()
	if p.finished {
		p.mu.Unlock()
		return
	}
	p.finished = true
	terminalDelivered := p.flushLocked(outcome)
	if !terminalDelivered {
		p.log.Warn(
			"the terminal chunk of this console log stream was not taken by the management "+
				"stream; the control plane keeps the stream open while this process runs, "+
				"and the log file keeps the whole run",
			"console_log_stream_id", p.consoleLogStreamID,
			"outcome", outcome.String(),
			"final_sequence", p.sequence,
		)
	}
	p.sendLogFileLocked()
	closeFile := p.file
	p.file = nil
	p.fileWriter = nil
	stopFlusher := p.stopFlusher
	flusherStarted := p.flusherStarted
	p.mu.Unlock()
	if closeFile != nil {
		if err := closeFile.Close(); err != nil {
			p.log.Error(
				"closing the console log file failed",
				"console_log_stream_id", p.consoleLogStreamID,
				"log_path", p.options.LogPath,
				"error", err,
			)
		}
	}
	close(stopFlusher)
	if flusherStarted {
		<-p.flusherDone
	}
}

// flushLocked builds and offers one chunk from the coalesced lines, carrying
// the outcome when one was given, and reports whether the chunk was taken by
// the management stream. Called with the mutex held, by Write on the line and
// byte bounds, by the flusher on the time bound, and by Finish for the
// terminal chunk. A chunk with no lines is built only when it carries an
// outcome or an omitted-line count, so a quiet producer never sends an empty
// nothing-happened chunk mid-run.
func (p *Producer) flushLocked(outcome platformv1.ConsoleLogStreamOutcome) bool {
	hasOutcome := outcome != platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED
	if len(p.lines) == 0 && p.omittedLines == 0 && !hasOutcome {
		return true
	}
	p.sequence++
	chunk := &platformv1.ConsoleLogChunk{
		ConsoleLogStreamId: p.consoleLogStreamID,
		InferenceNodeId:    p.options.InferenceNodeID,
		ConsoleLogSource:   p.options.ConsoleLogSource,
		OperationReference: p.options.OperationReference,
		Sequence:           p.sequence,
		Lines:              p.lines,
		StreamStarted:      p.sequence == 1,
		OmittedLineCount:   p.omittedLines,
	}
	if len(p.lines) > 0 {
		chunk.OutputSource = p.linesOutputSource
	}
	if hasOutcome {
		chunk.StreamFinished = outcome
	}
	p.lines = nil
	p.linesBytes = 0
	p.omittedLines = 0
	return p.offerLocked(chunk)
}

// offerLocked hands one chunk to the management stream, re-offering the send
// window oldest-first before it: the control plane deduplicates by sequence,
// so a re-offered chunk after a redial is a no-op there, not a duplicate. A
// chunk the stream cannot take joins the window; a chunk the window must
// evict is dropped and its lines counted as omitted on the next chunk.
// Returns whether the offered chunk itself was taken.
func (p *Producer) offerLocked(chunk *platformv1.ConsoleLogChunk) bool {
	for len(p.pending) > 0 {
		if !p.options.Send(p.pending[0]) {
			break
		}
		p.pending = p.pending[1:]
	}
	if p.options.Send(chunk) {
		return true
	}
	p.pending = append(p.pending, chunk)
	for len(p.pending) > sendWindowChunks {
		evicted := p.pending[0]
		p.pending = p.pending[1:]
		// The count is the evicted chunk's own lines, bounded by the chunk
		// bound at build time; no slice this process can hold is long enough
		// for the conversion to overflow.
		p.omittedLines += uint32(len(evicted.GetLines())) //nolint:gosec // bounded by chunkMaximumLines at build time
		p.log.Warn(
			"the console log send window dropped a chunk the management stream could not take",
			"console_log_stream_id", p.consoleLogStreamID,
			"sequence", evicted.GetSequence(),
			"dropped_lines", len(evicted.GetLines()),
			"window_chunks", sendWindowChunks,
		)
	}
	return false
}

// startFlusherLocked starts the time-bound flusher once, with the first line.
func (p *Producer) startFlusherLocked() {
	if p.flusherStarted {
		return
	}
	p.flusherStarted = true
	go p.runFlusher()
}

func (p *Producer) runFlusher() {
	defer close(p.flusherDone)
	ticker := time.NewTicker(p.options.FlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			p.mu.Lock()
			if len(p.lines) > 0 {
				p.flushLocked(platformv1.ConsoleLogStreamOutcome_CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED)
			}
			p.mu.Unlock()
		case <-p.stopFlusher:
			return
		}
	}
}

// writeFileLine appends one redacted, ANSI-stripped line to the log file,
// prefixed "[source] " when it came from a named output source, so the plain
// text archive still says whose output each line is. Write errors are logged
// with their complete reason and never fail the operation: the live path is
// unaffected, and the file's next write or its close surfaces a persistent
// failure.
func (p *Producer) writeFileLine(outputSource, line string) {
	if p.fileWriter == nil {
		return
	}
	plain := ansiPattern.ReplaceAllString(line, "")
	if outputSource != "" {
		plain = "[" + outputSource + "] " + plain
	}
	if _, err := p.fileWriter.WriteString(plain + "\n"); err != nil {
		p.log.Error(
			"writing the console log file failed",
			"console_log_stream_id", p.consoleLogStreamID,
			"log_path", p.options.LogPath,
			"error", err,
		)
	}
}

// sendLogFileLocked flushes the buffered writer and syncs the file. Called
// with the mutex held.
func (p *Producer) sendLogFileLocked() {
	if p.fileWriter == nil || p.file == nil {
		return
	}
	if err := p.fileWriter.Flush(); err != nil {
		p.log.Error(
			"flushing the console log file failed",
			"console_log_stream_id", p.consoleLogStreamID,
			"log_path", p.options.LogPath,
			"error", err,
		)
	}
	if err := p.file.Sync(); err != nil {
		p.log.Error(
			"syncing the console log file failed",
			"console_log_stream_id", p.consoleLogStreamID,
			"log_path", p.options.LogPath,
			"error", err,
		)
	}
}

// lineWriter is the producer's io.WriteCloser face for a process's output.
type lineWriter struct {
	producer *Producer
	carry    strings.Builder
}

func (w *lineWriter) Write(data []byte) (int, error) {
	w.carry.Write(data)
	for {
		text := w.carry.String()
		index := strings.IndexByte(text, '\n')
		if index < 0 {
			break
		}
		line := strings.TrimSuffix(text[:index], "\r")
		remaining := text[index+1:]
		w.carry.Reset()
		w.carry.WriteString(remaining)
		w.producer.Write(line)
	}
	return len(data), nil
}

// Close carries a trailing partial line, so the last line of a process's
// output reaches the stream and the log file even without its newline. It
// does not finish the producer: the wiring owns Finish.
func (w *lineWriter) Close() error {
	if w.carry.Len() > 0 {
		line := w.carry.String()
		w.carry.Reset()
		w.producer.Write(line)
	}
	return nil
}

// liveLine is a redacted line as a chunk carries it: cut to the live line
// bound, the cut marked with "...". The archive keeps the whole line.
func liveLine(redacted string) string {
	runes := []rune(redacted)
	if len(runes) <= lineMaximumCodePoints {
		return redacted
	}
	return string(runes[:lineMaximumCodePoints-3]) + "..."
}
