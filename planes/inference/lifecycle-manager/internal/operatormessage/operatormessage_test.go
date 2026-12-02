package operatormessage

import (
	"encoding/json"
	"testing"
)

func TestTheMessageIsLaidOutInItsKeywordColumn(t *testing.T) {
	message := Message{
		What:  "Docker could not reach platform.registry.onprem.ai.",
		Cause: []string{"connection reset by peer", "Docker has no proxy."},
		Fix:   []string{"Set Docker's proxy", "systemctl restart docker"},
	}.WithDetail("Setting", "vm.panic_on_oom = 1").WithDetail("Largest process in memory", "python3 (pid 2210)").WithDetail("Empty", "")
	message.Report = "er-7f3a21"
	want := "Docker could not reach platform.registry.onprem.ai.\n" +
		"Cause:   connection reset by peer\n" +
		"         Docker has no proxy.\n" +
		"Setting: vm.panic_on_oom = 1\n" +
		"Largest process in memory: python3 (pid 2210)\n" +
		"Fix:     1. Set Docker's proxy\n" +
		"         2. systemctl restart docker\n" +
		"Report:  er-7f3a21"
	if got := message.String(); got != want {
		t.Fatalf("message =\n%s\nwant\n%s", got, want)
	}
}

func TestLinesNestUnderAPrefix(t *testing.T) {
	lines := Message{What: "Not trusted.", Cause: []string{"expired"}, Fix: []string{"Replace it"}}.Lines("  Not trusted: ")
	want := []string{
		"  Not trusted: Not trusted.",
		"               Cause:   expired",
		"               Fix:     1. Replace it",
	}
	if len(lines) != len(want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	for index := range want {
		if lines[index] != want[index] {
			t.Fatalf("line %d = %q, want %q", index, lines[index], want[index])
		}
	}
}

// TestTheJSONOfAMessageIsWhatCauseFix: the doctor's JSON rows are messages;
// one without a report answers only its three parts, its detail lines too.
func TestTheJSONOfAMessageIsWhatCauseFix(t *testing.T) {
	encoded, err := json.Marshal(Message{What: "w", Cause: []string{"c"}, Fix: []string{"f"}}.WithDetail("Setting", "s"))
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"what":"w","cause":["c"],"fix":["f"]}` {
		t.Fatalf("json = %s", encoded)
	}
}
