package processes

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// outputRetention keeps the newest complete lines of one child output
// stream within a byte limit. Bytes are framed into lines before redaction,
// so a secret or a multi-byte character split across two pipe reads is whole
// again before the redactor sees it, and the retained text for a byte
// sequence is the same however the reads fragmented it. The line still in
// progress is held back until its newline arrives or finish completes it; a
// line longer than the limit keeps only its newest limit bytes, and every
// older line goes with the rest of it.
//
// The type is synchronous: its owner serializes append, finish, and text.
type outputRetention struct {
	limit   int
	redact  func(string) string
	pending []byte
	lines   []string
	size    int
}

func (r *outputRetention) reset(limit int, redact func(string) string) {
	r.limit = limit
	r.redact = redact
	r.pending = nil
	r.lines = nil
	r.size = 0
}

func (r *outputRetention) append(chunk []byte) {
	for len(chunk) > 0 {
		newline := bytes.IndexByte(chunk, '\n')
		if newline < 0 {
			r.extendPending(chunk)
			return
		}
		r.extendPending(chunk[:newline+1])
		r.completePending()
		chunk = chunk[newline+1:]
	}
}

// finish completes the line in progress once the stream has ended.
func (r *outputRetention) finish() {
	if len(r.pending) > 0 {
		r.completePending()
	}
}

func (r *outputRetention) text() string { return strings.Join(r.lines, "") }

func (r *outputRetention) extendPending(part []byte) {
	r.pending = append(r.pending, part...)
	if len(r.pending) > r.limit {
		start := len(r.pending) - r.limit
		for start < len(r.pending) && !utf8.RuneStart(r.pending[start]) {
			start++
		}
		r.pending = append(r.pending[:0], r.pending[start:]...)
	}
}

func (r *outputRetention) completePending() {
	line := r.redact(string(r.pending))
	r.pending = r.pending[:0]
	if len(line) > r.limit {
		line = newestBytes(line, r.limit)
	}
	if line == "" {
		return
	}
	r.lines = append(r.lines, line)
	r.size += len(line)
	dropped := 0
	for r.size > r.limit {
		r.size -= len(r.lines[dropped])
		dropped++
	}
	if dropped > 0 {
		remaining := copy(r.lines, r.lines[dropped:])
		clear(r.lines[remaining:])
		r.lines = r.lines[:remaining]
	}
}

// newestBytes is the last limit bytes of text, starting on a rune boundary
// so the cut never leaves the tail of a multi-byte character in front.
func newestBytes(text string, limit int) string {
	start := len(text) - limit
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[start:]
}
