package errorreports

import (
	"fmt"
	"strings"
)

// logTailMarkerRoom is the room LogTail keeps for its marker line, so the
// marker and the lines stay within the bound together.
const logTailMarkerRoom = 80

// NewestLines is the newest lines that fit within maxCharacters together,
// each counted with its newline, oldest first: the crop of a log or a
// kernel's evidence keeps the end, because the newest lines hold the cause.
// It keeps at least the newest line, whatever its length.
func NewestLines(lines []string, maxCharacters int) []string {
	kept, used := 0, 0
	for index := len(lines) - 1; index >= 0; index-- {
		length := len([]rune(lines[index])) + 1
		if used+length > maxCharacters && kept > 0 {
			break
		}
		used += length
		kept++
	}
	return lines[len(lines)-kept:]
}

// LogTail is the log tail an error report carries: the newest lines within
// maxCharacters, the end of a single line too long for them, and a first
// line saying how many earlier lines were left out. The node's one crop of
// a log (DEVELOPMENT.md, "A log keeps its end").
func LogTail(lines []string, maxCharacters int) string {
	room := maxCharacters - logTailMarkerRoom
	tail := NewestLines(lines, room)
	if len(tail) == 1 {
		tail = []string{TailOfCharacters(tail[0], room)}
	}
	text := strings.Join(tail, "\n")
	if left := len(lines) - len(tail); left > 0 {
		text = fmt.Sprintf("... %d earlier lines are in the error report package\n", left) + text
	}
	return text
}

// TailOfCharacters keeps the last n characters of s: a log quote is its
// end, the cause.
func TailOfCharacters(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[len(runes)-n:])
}
