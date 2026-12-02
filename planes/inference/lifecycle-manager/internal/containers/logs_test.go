package containers

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func logFrame(streamType byte, payload string) []byte {
	frame := make([]byte, 8+len(payload))
	frame[0] = streamType
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:], payload)
	return frame
}

func TestDecodeDockerLogsUnwrapsEveryMultiplexedFrame(t *testing.T) {
	payload := append(
		append(logFrame(1, "line one\n"), logFrame(1, "line two\n")...),
		logFrame(2, "warning line\n")...,
	)
	if decoded := DecodeDockerLogs(payload); decoded != "line one\nline two\nwarning line\n" {
		t.Fatalf("decoded = %q", decoded)
	}
}

func TestDecodeDockerLogsHandlesAnEmptyFrame(t *testing.T) {
	payload := append(logFrame(1, "only line\n"), logFrame(2, "")...)
	if decoded := DecodeDockerLogs(payload); decoded != "only line\n" {
		t.Fatalf("decoded = %q", decoded)
	}
}

func TestDecodeDockerLogsPassesPlainTextThrough(t *testing.T) {
	// A non-multiplexed (TTY) stream has no 8-byte headers; the first byte
	// is not a stream type, so the payload is text as-is.
	plain := "engine ready\nserving on 8080\n"
	if decoded := DecodeDockerLogs([]byte(plain)); decoded != plain {
		t.Fatalf("decoded = %q, want the payload unchanged", decoded)
	}
}

// TestDecodeDockerLogsNeverAnswersATornFrameWithTheRawFraming pins the
// defect this change fixes: a frame header promising more bytes than the
// payload carries — what a bounded read cutting mid-stream produces —
// once made the decoder return the RAW payload as the log, 8-byte binary
// stream headers and all, into "Last log output", the console-log
// follower, and error-report .log files. The decoder answers with the
// complete frames' text now, and the torn tail is dropped: the next read
// starts where the complete frames end.
func TestDecodeDockerLogsNeverAnswersATornFrameWithTheRawFraming(t *testing.T) {
	// Two complete frames, then a third whose declared size runs past the
	// payload: the bounded-read shape.
	torn := append(
		append(logFrame(1, "line one\n"), logFrame(1, "line two\n")...),
		logFrame(2, "line three tha")...,
	)
	torn = torn[:len(torn)-4] // the cut lands mid-frame
	decoded := DecodeDockerLogs(torn)
	if decoded != "line one\nline two\n" {
		t.Fatalf("decoded = %q, want the complete frames' text; the raw framing must never reach an operator", decoded)
	}
	for _, header := range []string{"\x00", "\x01", "\x02"} {
		if strings.Contains(decoded, header) {
			t.Fatalf("decoded = %q carries a binary framing header; operators must never see one", decoded)
		}
	}
}

// TestTrimToCompleteFramesMovesEveryCutToAFrameBoundary pins the read-side
// discipline: the window cut, the streaming cap, and the over-limit read
// all land at arbitrary bytes, and each moves to the last complete frame
// boundary so the decoder is never fed a torn frame in the first place.
func TestTrimToCompleteFramesMovesEveryCutToAFrameBoundary(t *testing.T) {
	payload := append(
		append(logFrame(1, "line one\n"), logFrame(1, "line two\n")...),
		logFrame(2, "line three\n")...,
	)
	// A cut mid-way through the third frame: the trim keeps the two
	// complete frames.
	cut := payload[:len(payload)-6]
	trimmed := TrimToCompleteFrames(cut)
	if decoded := DecodeDockerLogs(trimmed); decoded != "line one\nline two\n" {
		t.Fatalf("decoded = %q, want the cut moved to the last complete frame boundary", decoded)
	}
	// A cut exactly on a boundary changes nothing.
	whole := TrimToCompleteFrames(payload)
	if !bytes.Equal(whole, payload) {
		t.Fatalf("a boundary-aligned payload was modified: %d bytes became %d", len(payload), len(whole))
	}
	// A plain-text (TTY) payload is returned as-is: any cut of text is a
	// text cut.
	plain := []byte("engine ready\nserving on 8080\n")
	if trimmed := TrimToCompleteFrames(plain); !bytes.Equal(trimmed, plain) {
		t.Fatalf("a plain-text payload was modified by the frame trim")
	}
}

// TestDecodeDockerLogsSurvivesAHugeDeclaredFrameSize pins the 32-bit
// guard: the frame size arrives as uint32 (up to 4 GiB), and on a 32-bit
// GOARCH casting it to int can go negative — a negative end offset once
// sliced this process into a panic. The size is carried as int64 now, and
// a declared size past the payload is a torn frame, not a crash.
func TestDecodeDockerLogsSurvivesAHugeDeclaredFrameSize(t *testing.T) {
	huge := make([]byte, 8+len("tiny payload"))
	huge[0] = 1
	binary.BigEndian.PutUint32(huge[4:8], 0xFFFFFFFF)
	copy(huge[8:], "tiny payload")
	if decoded := DecodeDockerLogs(huge); decoded != "" {
		t.Fatalf("decoded = %q, want the empty decode of a frame that declares 4 GiB it does not carry", decoded)
	}
}

func TestDecodeDockerLogsEmptyPayloadIsEmpty(t *testing.T) {
	if decoded := DecodeDockerLogs(nil); decoded != "" {
		t.Fatalf("decoded = %q, want empty", decoded)
	}
}

// TestDecodeDockerLogLinesTagsEachLineWithItsStream pins the stream-origin
// half of the framing: every line of a frame inherits that frame's stream,
// a frame may carry several lines, and the two streams are never flattened
// together.
func TestDecodeDockerLogLinesTagsEachLineWithItsStream(t *testing.T) {
	payload := append(
		logFrame(1, "line one\nline two\n"),
		logFrame(2, "warning line\n")...,
	)
	lines := DecodeDockerLogLines(payload)
	want := []LogLine{
		{Stream: LogStreamStdout, Text: "line one"},
		{Stream: LogStreamStdout, Text: "line two"},
		{Stream: LogStreamStderr, Text: "warning line"},
	}
	if len(lines) != len(want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	for index, line := range want {
		if lines[index] != line {
			t.Fatalf("lines[%d] = %v, want %v", index, lines[index], line)
		}
	}
}

// A TTY container's raw text carries no stream origin: the lines decode
// with the unspecified stream, which a stream-narrowed pattern does not
// match.
func TestDecodeDockerLogLinesPassesPlainTextThroughUntagged(t *testing.T) {
	lines := DecodeDockerLogLines([]byte("engine ready\nserving on 8080\n"))
	want := []LogLine{
		{Stream: LogStreamUnspecified, Text: "engine ready"},
		{Stream: LogStreamUnspecified, Text: "serving on 8080"},
	}
	if len(lines) != len(want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	for index, line := range want {
		if lines[index] != line {
			t.Fatalf("lines[%d] = %v, want %v", index, lines[index], line)
		}
	}
}

// Docker's own trailing newline is not the engine's silence: empty lines
// are dropped, and the carriage return of a Windows CRLF pair is trimmed.
func TestDecodeDockerLogLinesDropsEmptyLinesAndTrimsCarriageReturns(t *testing.T) {
	lines := DecodeDockerLogLines(logFrame(2, "only line\r\n\n\n"))
	if len(lines) != 1 || lines[0].Text != "only line" || lines[0].Stream != LogStreamStderr {
		t.Fatalf("lines = %v, want one trimmed stderr line", lines)
	}
	if lines := DecodeDockerLogLines(nil); len(lines) != 0 {
		t.Fatalf("lines = %v, want none", lines)
	}
}

// A torn tail frame — what a bounded read cutting mid-stream produces —
// contributes no lines: the complete frames' lines are the answer, never a
// half-delivered one.
func TestDecodeDockerLogLinesDropsATornTailFrame(t *testing.T) {
	payload := append(
		append(logFrame(1, "line one\n"), logFrame(1, "line two\n")...),
		logFrame(2, "line three that")...,
	)
	torn := payload[:len(payload)-4]
	lines := DecodeDockerLogLines(torn)
	if len(lines) != 2 || lines[0].Text != "line one" || lines[1].Text != "line two" {
		t.Fatalf("lines = %v, want the complete frames' lines only", lines)
	}
}
