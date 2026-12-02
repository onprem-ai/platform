// Package terminalcolor colors an install's output for a person reading it in
// a terminal: the "==>" prefix of a progress line blue (its words stay as
// they are), the success line green, error lines red, and a command to run (from "onprem-ai-" or "sudo " to the line's end)
// on any other line cyan, so it stands out from the words around it. It colors whole lines by how they start, so the commands print their
// words as they always do and never carry a color code in what they write to
// a log, a pipe or a test.
//
// Color is on only when the stream is a terminal and NO_COLOR is not set
// (https://no-color.org). The codes are the standard ANSI ones every terminal
// understands; no library is needed.
package terminalcolor

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
)

const (
	blue  = "\x1b[34m"
	green = "\x1b[32m"
	red   = "\x1b[31m"
	cyan  = "\x1b[36m"
	reset = "\x1b[0m"
)

// colorFor is the color of one line, by how it starts; "" leaves it as it is.
func colorFor(line string) string {
	trimmed := strings.TrimLeft(line, "\n")
	switch {
	case strings.HasPrefix(trimmed, "==> "):
		return blue
	case strings.HasPrefix(trimmed, "SUCCESS:"):
		return green
	case strings.HasPrefix(trimmed, "Error:"):
		return red
	}
	return ""
}

// Writer colors each complete line it is given, by how the line starts.
type Writer struct {
	out     io.Writer
	mutex   sync.Mutex
	pending []byte
}

// Wrap colors what goes to out when out is a terminal and NO_COLOR is not
// set; otherwise it answers out itself, untouched.
func Wrap(out *os.File) io.Writer {
	if os.Getenv("NO_COLOR") != "" || !isTerminal(out) {
		return out
	}
	return &Writer{out: out}
}

func isTerminal(file *os.File) bool {
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// Write colors the complete lines in data; a partial last line waits for its
// end, so a line printed in parts gets one color.
func (w *Writer) Write(data []byte) (int, error) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	w.pending = append(w.pending, data...)
	for {
		end := bytes.IndexByte(w.pending, '\n')
		if end < 0 {
			break
		}
		line := string(w.pending[:end])
		w.pending = w.pending[end+1:]
		if err := w.writeLine(line, true); err != nil {
			return len(data), err
		}
	}
	return len(data), nil
}

// Flush writes a partial last line, for a stream that ends without one.
func (w *Writer) Flush() error {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	if len(w.pending) == 0 {
		return nil
	}
	line := string(w.pending)
	w.pending = nil
	return w.writeLine(line, false)
}

func (w *Writer) writeLine(line string, newline bool) error {
	end := ""
	if newline {
		end = "\n"
	}
	color := colorFor(line)
	if color == blue {
		// Only the prefix: the progress line's words stay as they are, and a
		// command among them stands out as on any other line.
		start := strings.Index(line, "==>")
		rest := line[start+len("==>"):]
		if commandAt := commandStart(rest); commandAt >= 0 {
			rest = rest[:commandAt] + cyan + rest[commandAt:] + reset
		}
		_, err := io.WriteString(w.out, line[:start]+blue+"==>"+reset+rest+end)
		return err
	}
	if color == "" {
		// A command to run: from its first word to the end of the line.
		if start := commandStart(line); start >= 0 {
			_, err := io.WriteString(w.out, line[:start]+cyan+line[start:]+reset+end)
			return err
		}
		_, err := io.WriteString(w.out, line+end)
		return err
	}
	_, err := io.WriteString(w.out, color+line+reset+end)
	return err
}

// commandStart is where a command to run begins on a line: the platform's own
// programs, or sudo for a step that needs root; -1 when the line names none.
func commandStart(line string) int {
	start := -1
	for _, word := range []string{"sudo ", "onprem-ai-"} {
		index := strings.Index(line, word)
		if index >= 0 && (index == 0 || line[index-1] == ' ') && (start < 0 || index < start) {
			start = index
		}
	}
	return start
}
