package terminalcolor

import (
	"bytes"
	"os"
	"testing"
)

// TestLinesAreColoredByHowTheyStart: progress blue, success green, errors red,
// everything else as it is; a line written in parts gets one color.
func TestLinesAreColoredByHowTheyStart(t *testing.T) {
	var out bytes.Buffer
	writer := &Writer{out: &out}
	for _, part := range []string{"==> Downloading\nplain line\nSUCC", "ESS: installed\n\nError: it failed\n", "tail"} {
		if _, err := writer.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	want := blue + "==>" + reset + " Downloading\nplain line\n" + green + "SUCCESS: installed" + reset + "\n\n" +
		red + "Error: it failed" + reset + "\ntail"
	if out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

// TestACommandStandsOutOnAPlainLine: the command a line names is cyan from
// its first word to the line's end; a colored line keeps its one color.
func TestACommandStandsOutOnAPlainLine(t *testing.T) {
	var out bytes.Buffer
	writer := &Writer{out: &out}
	if _, err := writer.Write([]byte("To move it: onprem-ai-node connect --help\nRun sudo onprem-ai-ctl doctor\nError: run sudo x\n")); err != nil {
		t.Fatal(err)
	}
	want := "To move it: " + cyan + "onprem-ai-node connect --help" + reset + "\n" +
		"Run " + cyan + "sudo onprem-ai-ctl doctor" + reset + "\n" + red + "Error: run sudo x" + reset + "\n"
	if out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

// TestNoColorOutsideATerminalOrWithNoColor: a file or pipe gets the words as
// they are, and NO_COLOR turns color off on a terminal too.
func TestNoColorOutsideATerminalOrWithNoColor(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if Wrap(file) != file {
		t.Fatal("a file was wrapped with color")
	}
	t.Setenv("NO_COLOR", "1")
	if Wrap(os.Stdout) != os.Stdout {
		t.Fatal("NO_COLOR did not turn color off")
	}
}
