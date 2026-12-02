package managementstream

// The startup replay's failure reporting, pinned to its four
// replay sites: each reconciler that fails
// while restoring the persisted revision is logged in full — redacted, with
// its own wording — and recorded as one unexpected-exception error report
// whose site names the domain, the replay operation, and the revision.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// recordingSiteRecorder records every site-reported failure.
type recordingSiteRecorder struct {
	mu    sync.Mutex
	sites []Site
	errs  []error
}

func (r *recordingSiteRecorder) record(_ context.Context, err error, site Site) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sites = append(r.sites, site)
	r.errs = append(r.errs, err)
	return ""
}

func (r *recordingSiteRecorder) recorded() ([]Site, []error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Site(nil), r.sites...), append([]error(nil), r.errs...)
}

// TestReplayFailuresAreLoggedRedactedAndReported is the table over the
// four report sites: the domain, the operation, the involved
// revision, and the log wording are each pinned here.
func TestReplayFailuresAreLoggedRedactedAndReported(t *testing.T) {
	cases := []struct {
		reconciler       replayReconciler
		domain           string
		operation        string
		involvedRevision bool
		logMessage       string
	}{
		{
			reconciler:       ReplayMetricsForwarding,
			domain:           "inference-nodes",
			operation:        "replay persisted desired state revision 7",
			involvedRevision: true,
			logMessage:       "could not restore metrics forwarding from the persisted desired state",
		},
		{
			reconciler:       ReplayModelWeights,
			domain:           "model-weights",
			operation:        "replay persisted desired state revision 7",
			involvedRevision: true,
			logMessage:       "could not resume model weight downloads from the persisted desired state",
		},
		{
			reconciler:       ReplayModelImages,
			domain:           "model-images",
			operation:        "replay persisted desired state revision 7",
			involvedRevision: true,
			logMessage:       "could not resume model image pulls from the persisted desired state",
		},
		{
			reconciler:       ReplayInferenceServiceReplicas,
			domain:           "inference-services",
			operation:        "replay persisted desired state revision 7",
			involvedRevision: true,
			logMessage:       "could not restore inference service replicas from the persisted desired state",
		},
	}

	for _, testCase := range cases {
		t.Run(string(testCase.reconciler), func(t *testing.T) {
			recorder := &recordingSiteRecorder{}
			replayLog := &logRecorder{}
			client := New(testSettings("replay-node"), nil, nil, slog.New(replayLog))
			client.SetUnexpectedExceptionSiteRecorder(recorder.record)

			client.ReportReplayFailure(context.Background(), testCase.reconciler, 7,
				fmt.Errorf("the persisted endpoint was refused: bearer sekret-token-789"))

			sites, errs := recorder.recorded()
			if len(sites) != 1 {
				t.Fatalf("reported sites = %v, want exactly one report per replay failure", sites)
			}
			if sites[0].Domain != testCase.domain {
				t.Fatalf("the report's domain = %q, want %q", sites[0].Domain, testCase.domain)
			}
			if sites[0].Operation != testCase.operation {
				t.Fatalf("the report's operation = %q, want %q", sites[0].Operation, testCase.operation)
			}
			if testCase.involvedRevision {
				if sites[0].InvolvedObjectIDs["desired_state_revision"] != "7" {
					t.Fatalf("the report's involved ids = %v, want the revision 7 it was replaying",
						sites[0].InvolvedObjectIDs)
				}
			} else if len(sites[0].InvolvedObjectIDs) != 0 {
				t.Fatalf("the report's involved ids = %v, want none (the site's own spelling)",
					sites[0].InvolvedObjectIDs)
			}
			if errs[0] == nil || !strings.Contains(errs[0].Error(), "persisted endpoint was refused") {
				t.Fatalf("the reported error = %v, want the reconciler's own reason whole", errs[0])
			}

			replayLog.mu.Lock()
			logText := replayLog.String()
			replayLog.mu.Unlock()
			if !strings.Contains(logText, testCase.logMessage) {
				t.Fatalf("the replay log = %q, want the pinned wording %q", logText, testCase.logMessage)
			}
			if strings.Contains(logText, "sekret-token-789") || !strings.Contains(logText, "[REDACTED]") {
				t.Fatalf("the replay log = %q, want the failure's reason redacted in full", logText)
			}
		})
	}
}

// TestAReplayFailureWithoutARecorderIsStillLoggedInFull: a client built
// without the error-report machinery logs the failure and the startup
// continues — the report is added, never required.
func TestAReplayFailureWithoutARecorderIsStillLoggedInFull(t *testing.T) {
	replayLog := &logRecorder{}
	client := New(testSettings("replay-node"), nil, nil, slog.New(replayLog))

	client.ReportReplayFailure(context.Background(), ReplayModelWeights, 3,
		errors.New("the download queue could not be opened"))

	replayLog.mu.Lock()
	logText := replayLog.String()
	replayLog.mu.Unlock()
	if !strings.Contains(logText, "could not resume model weight downloads") ||
		!strings.Contains(logText, "download queue could not be opened") {
		t.Fatalf("the replay log = %q, want the failure logged in full", logText)
	}
}

// TestAReconcilerThatRestoredItsStateReportsNothing: a nil failure is a
// reconciler that restored its state — no log line, no error report.
func TestAReconcilerThatRestoredItsStateReportsNothing(t *testing.T) {
	recorder := &recordingSiteRecorder{}
	replayLog := &logRecorder{}
	client := New(testSettings("replay-node"), nil, nil, slog.New(replayLog))
	client.SetUnexpectedExceptionSiteRecorder(recorder.record)

	client.ReportReplayFailure(context.Background(), ReplayModelImages, 7, nil)

	if sites, _ := recorder.recorded(); len(sites) != 0 {
		t.Fatalf("reported sites = %v, want none for a restored reconciler", sites)
	}
	replayLog.mu.Lock()
	logText := replayLog.String()
	replayLog.mu.Unlock()
	if strings.Contains(logText, "persisted desired state") {
		t.Fatalf("the replay log = %q, want nothing for a restored reconciler", logText)
	}
}
