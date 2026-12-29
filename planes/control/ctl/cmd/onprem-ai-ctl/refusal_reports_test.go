package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
)

// Every failure a machine command prints writes an error report and ends with
// its file on its own line, then what to do with it: an install that stops on
// a customer's machine leaves support the file, not only what was copied from
// the terminal. An expected refusal's report carries the refusal's own code.
func TestEveryFailureEndsWithTheFileOfItsErrorReport(t *testing.T) {
	for name, scenario := range map[string]struct {
		err      error
		wantCode string
	}{
		"an expected refusal": {
			controlplane.Expected("semanage-missing", "semanage is not installed.\nFix: sudo dnf install policycoreutils-python-utils"),
			"semanage-missing",
		},
		"an expected refusal in the message layout": {
			controlplane.ExpectedLayout("podman-socket-not-started", controlplane.OperatorMessage{
				What: "Podman does not answer.", Cause: []string{"its socket is not started"},
				Fix: []string{"sudo systemctl enable --now podman.socket"},
			}),
			"podman-socket-not-started",
		},
		"a defect": {errors.New("___probe___ broken invariant"), "unexpected-exception"},
	} {
		t.Run(name, func(t *testing.T) {
			environment := testControlPlaneEnvironment(t, httptest.NewServer(http.NotFoundHandler()))
			var stderr bytes.Buffer

			if code := machineResult(scenario.err, "onprem-ai-ctl install", environment, &stderr); code != 1 {
				t.Fatalf("a failure exits 1, got %d", code)
			}

			store, _ := environment.errorReports()
			kept, err := store.List()
			if err != nil || len(kept) != 1 {
				t.Fatalf("one error report, got %d (%v):\n%s", len(kept), err, stderr.String())
			}
			if got := kept[0].Report.Error.Code; got != scenario.wantCode {
				t.Errorf("the report's code is %q, want %q", got, scenario.wantCode)
			}
			archive := store.ArchivePath(kept[0].Report.ErrorReportID)
			// The Context line comes last: what support needs when the text
			// on the screen is all that reaches them.
			want := "\nReport:  " + archive + "\n         send this file to support\nContext: " + scenario.wantCode + ", "
			if !strings.Contains(stderr.String(), want) || !strings.HasSuffix(stderr.String(), " UTC, "+testMachineFacts+"\n") {
				t.Errorf("want the output to end with %q, a moment and the machine, got:\n%s", want, stderr.String())
			}
			if got := kept[0].Report.Error.Context["machine"]; got != testMachineFacts {
				t.Errorf("the report's error context does not keep the machine's facts: %v", kept[0].Report.Error.Context)
			}
			if _, err := zip.OpenReader(archive); err != nil {
				t.Errorf("the named file is not the report's zip: %v", err)
			}
		})
	}
}
