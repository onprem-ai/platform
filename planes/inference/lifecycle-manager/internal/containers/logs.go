package containers

import (
	"encoding/binary"
	"strings"
)

// ContainerLogLimitBytes is how many bytes of one container log this process
// will hold: evidence, not prose, so the redactor's 32 KiB text cap would
// throw the tail away.
const ContainerLogLimitBytes = 32 * 1024 * 1024

// LogStream is which of a container's two output streams one log line
// arrived on. Docker's multiplexed non-TTY framing tags every frame with
// its stream, so a decode can carry the origin beside the text instead of
// flattening the two streams together. The empty value is a line with no
// stream origin: a TTY container's log is raw text, unframed, so no tag
// exists to carry.
type LogStream string

const (
	// LogStreamStdout is the container's standard output.
	LogStreamStdout LogStream = "stdout"
	// LogStreamStderr is the container's standard error.
	LogStreamStderr LogStream = "stderr"
	// LogStreamUnspecified is a line the framing did not tag: a TTY
	// container's raw text.
	LogStreamUnspecified LogStream = ""
)

// LogLine is one line of a container's log with the stream it arrived on.
// The text carries no trailing newline: a line is a line.
type LogLine struct {
	Stream LogStream
	Text   string
}

// DecodeDockerLogs decodes Docker's multiplexed non-TTY log framing, or
// returns the payload as text when it is not multiplexed. Every reader of
// /containers/{id}/logs goes through this so operators never see the
// 8-byte stream headers in front of every line.
// frameWalk walks the multiplexed framing, returning the byte offset one
// past the last COMPLETE frame and whether the payload ended exactly on a
// frame boundary. The frame size is carried as int64: on a 32-bit GOARCH a
// uint32 frame size cast to int can go negative, and a negative end offset
// slices this process into a panic.
func frameWalk(payload []byte) (completeThrough int, complete bool) {
	offset := 0
	for offset+8 <= len(payload) && (payload[offset] == 0 || payload[offset] == 1 || payload[offset] == 2) {
		size := int64(binary.BigEndian.Uint32(payload[offset+4 : offset+8]))
		end := int64(offset) + 8 + size
		if end > int64(len(payload)) {
			// The frame is torn: its declared size runs past the payload,
			// which is what a bounded read cutting mid-stream produces.
			return offset, false
		}
		offset = int(end)
	}
	return offset, offset == len(payload)
}

// looksFramed reports whether the payload begins like the multiplexed
// non-TTY framing: a stream-type byte of 0-2. A TTY log is raw text (no
// framing), and control bytes essentially never open log text, so the
// first byte decides which shape this payload is.
func looksFramed(payload []byte) bool {
	return len(payload) >= 8 && (payload[0] == 0 || payload[0] == 1 || payload[0] == 2)
}

// TrimToCompleteFrames cuts a bounded payload at the last complete frame
// boundary: a limit or window cut can land mid-frame, and a decoder fed a
// torn frame once returned the RAW framed bytes as if they were text — the
// 8-byte binary headers this package's own collector says an operator must
// never see. A payload that is not framed (a TTY log's raw text) is
// returned as-is: any cut of plain text is a text cut.
func TrimToCompleteFrames(payload []byte) []byte {
	if !looksFramed(payload) {
		return payload
	}
	completeThrough, complete := frameWalk(payload)
	if complete {
		return payload
	}
	return payload[:completeThrough]
}

// DecodeDockerLogs decodes Docker's multiplexed non-TTY log framing, or
// returns the payload as text when it is not multiplexed. Every reader of
// /containers/{id}/logs goes through this so operators never see the
// binary framing. A torn tail frame — what a bounded read cutting
// mid-stream produces — is decoded away: the complete frames' text is the
// answer, never the raw framed bytes.
func DecodeDockerLogs(payload []byte) string {
	if !looksFramed(payload) {
		// Not multiplexed: Docker sends raw text for a TTY container's
		// log, and the payload is the log.
		return string(payload)
	}
	output := make([]byte, 0, len(payload))
	completeThrough, _ := frameWalk(payload)
	// A torn tail frame's bytes are dropped, never handed to an operator
	// as raw framing: the read that produced the tear is bounded (a limit
	// or a window), and the next read — the follower's, or the error
	// report's — starts where this one's complete frames ended.
	offset := 0
	for offset < completeThrough {
		size := int64(binary.BigEndian.Uint32(payload[offset+4 : offset+8]))
		end := int64(offset) + 8 + size
		output = append(output, payload[offset+8:end]...)
		offset = int(end)
	}
	return string(output)
}

// DecodeDockerLogLines decodes the same framing into one LogLine per line
// of output, each tagged with the stream its frame arrived on; a payload
// that is not framed (a TTY container's raw text) becomes lines with no
// stream origin. Empty lines are dropped — Docker's own trailing newline
// is not the engine's silence — and a torn tail frame is dropped exactly
// as DecodeDockerLogs drops it.
func DecodeDockerLogLines(payload []byte) []LogLine {
	if !looksFramed(payload) {
		return logLinesOfSegment(payload, LogStreamUnspecified)
	}
	completeThrough, _ := frameWalk(payload)
	var lines []LogLine
	offset := 0
	for offset < completeThrough {
		size := int64(binary.BigEndian.Uint32(payload[offset+4 : offset+8]))
		end := int64(offset) + 8 + size
		lines = append(lines, logLinesOfSegment(payload[offset+8:end], logStreamOfFrame(payload[offset]))...)
		offset = int(end)
	}
	return lines
}

// logStreamOfFrame maps a frame's stream-type byte to the stream it names:
// Docker writes 1 for stdout and 2 for stderr; any other value (0 is
// reserved for stdin, which a log never carries) is an origin this decode
// does not claim.
func logStreamOfFrame(streamType byte) LogStream {
	switch streamType {
	case 1:
		return LogStreamStdout
	case 2:
		return LogStreamStderr
	default:
		return LogStreamUnspecified
	}
}

// logLinesOfSegment splits one frame's — or a raw text payload's — bytes
// into lines, dropping empty ones and trimming the carriage return a
// Windows CRLF pair leaves behind.
func logLinesOfSegment(segment []byte, stream LogStream) []LogLine {
	var lines []LogLine
	for _, line := range strings.Split(string(segment), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		lines = append(lines, LogLine{Stream: stream, Text: line})
	}
	return lines
}
