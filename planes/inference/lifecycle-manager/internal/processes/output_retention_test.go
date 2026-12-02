package processes

import (
	"strings"
	"testing"
)

func identityRedact(text string) string { return text }

// fragmentations are the ways one byte sequence can be split across writes.
func fragmentations(input []byte) map[string][][]byte {
	whole := [][]byte{input}
	var single [][]byte
	for i := range input {
		single = append(single, input[i:i+1])
	}
	var odd [][]byte
	for start := 0; start < len(input); {
		size := 7
		if len(odd)%3 == 1 {
			size = 1
		}
		end := min(start+size, len(input))
		odd = append(odd, input[start:end])
		start = end
	}
	return map[string][][]byte{"one write": whole, "byte per write": single, "uneven writes": odd}
}

func retain(limit int, redact func(string) string, writes [][]byte, finish bool) string {
	var retention outputRetention
	retention.reset(limit, redact)
	for _, write := range writes {
		retention.append(write)
	}
	if finish {
		retention.finish()
	}
	return retention.text()
}

func TestOutputRetentionIsIndependentOfWriteFragmentation(t *testing.T) {
	longLine := strings.Repeat("X", 6144)
	cases := []struct {
		name   string
		limit  int
		input  string
		redact func(string) string
		want   string
	}{
		{name: "empty", limit: 16, input: "", redact: identityRedact, want: ""},
		{name: "fits", limit: 16, input: "ab\ncd\n", redact: identityRedact, want: "ab\ncd\n"},
		{name: "exactly the limit", limit: 6, input: "ab\ncd\n", redact: identityRedact, want: "ab\ncd\n"},
		{name: "one byte over drops the oldest line", limit: 5, input: "ab\ncd\n", redact: identityRedact, want: "cd\n"},
		{name: "newest lines win", limit: 8, input: "l1\nl2\nl3\nl4\n", redact: identityRedact, want: "l3\nl4\n"},
		{name: "one newline-free piece larger than the limit keeps its newest bytes", limit: 2048, input: longLine, redact: identityRedact, want: longLine[len(longLine)-2048:]},
		{name: "an oversized line evicts every older line", limit: 8, input: "old\n" + strings.Repeat("Y", 20) + "\n", redact: identityRedact, want: strings.Repeat("Y", 7) + "\n"},
		{name: "a later line evicts a truncated oversized line whole", limit: 12, input: strings.Repeat("Y", 20) + "\nz\n", redact: identityRedact, want: "z\n"},
		{name: "multi-byte runes are never cut in half", limit: 5, input: "ééé", redact: identityRedact, want: "éé"},
		{name: "a token split across writes is redacted whole", limit: 64, input: "token=abcdef\nplain\n", redact: func(text string) string { return strings.ReplaceAll(text, "abcdef", "[REDACTED]") }, want: "token=[REDACTED]\nplain\n"},
		{name: "the limit applies to the redacted text", limit: 18, input: "a\ntoken=xy\n", redact: func(text string) string { return strings.ReplaceAll(text, "xy", "[REDACTED]") }, want: "token=[REDACTED]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, writes := range fragmentations([]byte(tc.input)) {
				if got := retain(tc.limit, tc.redact, writes, true); got != tc.want {
					t.Errorf("%s: retained %q, want %q", name, got, tc.want)
				}
			}
		})
	}
}

func TestOutputRetentionHoldsAnUnterminatedLineUntilFinish(t *testing.T) {
	var retention outputRetention
	retention.reset(64, identityRedact)
	retention.append([]byte("done\npart"))
	if got := retention.text(); got != "done\n" {
		t.Fatalf("text before finish = %q, want only the complete line", got)
	}
	retention.append([]byte("ial"))
	retention.finish()
	if got := retention.text(); got != "done\npartial" {
		t.Fatalf("text after finish = %q, want the completed last line", got)
	}
}

func TestOutputRetentionRedactsCompleteLinesNotFragments(t *testing.T) {
	var calls []string
	retention := outputRetention{}
	retention.reset(64, func(text string) string { calls = append(calls, text); return text })
	retention.append([]byte("Bearer abc"))
	retention.append([]byte("def\nnext"))
	if len(calls) != 1 || calls[0] != "Bearer abcdef\n" {
		t.Fatalf("redactor saw %q, want exactly the one complete line", calls)
	}
	retention.finish()
	if len(calls) != 2 || calls[1] != "next" {
		t.Fatalf("redactor saw %q after finish, want the final line as one piece", calls)
	}
}

func TestOutputRetentionBoundsThePendingLineWhileItGrows(t *testing.T) {
	var retention outputRetention
	retention.reset(8, identityRedact)
	for range 1000 {
		retention.append([]byte("abcdefgh"))
	}
	if len(retention.pending) > 8 {
		t.Fatalf("pending line grew to %d bytes past the 8-byte limit", len(retention.pending))
	}
	retention.finish()
	if got := retention.text(); got != "abcdefgh" {
		t.Fatalf("text = %q, want the newest limit bytes of the endless line", got)
	}
}
