package errorreports

import (
	"slices"
	"strings"
	"testing"
)

func TestNewestLinesKeepTheEndWithinTheBound(t *testing.T) {
	lines := []string{"aaaa", "bbbb", "cccc"}
	// Each line counts its newline: two lines are ten characters.
	if kept := NewestLines(lines, 10); !slices.Equal(kept, []string{"bbbb", "cccc"}) {
		t.Fatalf("kept = %q", kept)
	}
	if kept := NewestLines(lines, 2); !slices.Equal(kept, []string{"cccc"}) {
		t.Fatalf("kept = %q, want the newest line whatever its length", kept)
	}
	if kept := NewestLines(nil, 10); len(kept) != 0 {
		t.Fatalf("kept = %q", kept)
	}
}

func TestALogTailSaysHowManyLinesItLeftOutAndKeepsALongLinesEnd(t *testing.T) {
	lines := []string{strings.Repeat("x", 100), "the cause"}
	if tail := LogTail(lines, 100); tail != "... 1 earlier lines are in the error report package\nthe cause" {
		t.Fatalf("tail = %q", tail)
	}
	if tail := LogTail([]string{strings.Repeat("x", 200) + "END"}, 100); !strings.HasSuffix(tail, "END") ||
		len(tail) != 100-logTailMarkerRoom {
		t.Fatalf("tail = %q, want the line's end within the room", tail)
	}
}
