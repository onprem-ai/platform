// The `onprem-ai-node audit-log list` command tests: newest first, the filters
// (action, revision, since, limit) composing, an unknown --filter-action refused
// with the closed vocabulary, an unparseable --since refused with the two
// accepted forms, and no database created on a node that never wrote one —
// the read-only rule the error-reports commands established.
package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
)

// runCLIAuditLogCommand runs one `onprem-ai-node audit-log` command the way main()
// dispatches it, and hands back its exit code with everything it printed.
func runCLIAuditLogCommand(
	t *testing.T, settings config.Settings, args []string,
) (exitCode int, stdout, stderr string) {
	t.Helper()
	var code int
	stdout, stderr = captureCLIOutput(t, func() {
		code = runAuditLogCommand(settings, args)
	})
	return code, stdout, stderr
}

// writeCLIAuditRecord appends one audit record the CLI lists.
func writeCLIAuditRecord(
	t *testing.T, settings config.Settings,
	action audit.Action, revision uint64, occurredAt time.Time,
) audit.PreparedRecord {
	t.Helper()
	store := openCLIStore(t, settings)
	t.Cleanup(func() { _ = store.Close() })
	recorder := audit.NewRecorder(store)
	prepared, err := recorder.Prepare(audit.Record{
		Action:     action,
		Trigger:    audit.DesiredStateRevisionTrigger(revision),
		Outcome:    audit.OutcomeSucceeded,
		OccurredAt: occurredAt,
		Targets:    []audit.Target{{Kind: audit.TargetKindModelWeight, ID: "onprem-ai/org--repo"}},
		Parameters: map[string]any{"model_weight": "org--repo"},
	})
	if err != nil {
		t.Fatalf("preparing the audit record: %v", err)
	}
	if _, err := store.AppendAuditRecord(context.Background(), prepared); err != nil {
		t.Fatalf("appending the audit record: %v", err)
	}
	return prepared
}

// cliAuditListRow is one row of `audit-log list`'s JSON output.
type cliAuditListRow struct {
	DeliverySequence int64  `json:"delivery_sequence"`
	AuditLogID       string `json:"audit_log_id"`
	Action           string `json:"action"`
	Trigger          struct {
		Kind     string `json:"kind"`
		Revision uint64 `json:"revision"`
	} `json:"trigger"`
	Outcome       string `json:"outcome"`
	OutcomeReason string `json:"outcome_reason"`
	Targets       []struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"targets"`
	Parameters json.RawMessage `json:"parameters"`
}

func TestAuditLogListIsNewestFirstAndCarriesTheRecordShape(t *testing.T) {
	settings := wiringTestSettings(t)
	morning := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)
	noon := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	writeCLIAuditRecord(t, settings, audit.ActionModelWeightAdded, 7, morning)
	writeCLIAuditRecord(t, settings, audit.ActionDownloadEnqueued, 7, morning)
	latest := writeCLIAuditRecord(t, settings, audit.ActionModelWeightRemoved, 9, noon)

	code, stdout, stderr := runCLIAuditLogCommand(t, settings, []string{"list"})
	if code != 0 {
		t.Fatalf("the list command exited %d (stderr %q), want 0", code, stderr)
	}
	if !strings.Contains(stderr, "reads local state and starts nothing") {
		t.Fatalf("the list command's note = %q, want the local-state note", stderr)
	}
	// Delivery of the node's audit records to the control plane is not built
	// (docs/architecture/audit-log.md): the note says they stay on the node.
	if !strings.Contains(stderr, "They stay on this inference node: the control plane does not show them.") ||
		strings.Contains(stderr, "reach the control plane") {
		t.Fatalf("the list command's note = %q, want it to say the records stay on this inference node", stderr)
	}
	var output struct {
		AuditRecords []cliAuditListRow `json:"audit_records"`
	}
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		t.Fatalf("the list command's output is not JSON: %v (%q)", err, stdout)
	}
	if len(output.AuditRecords) != 3 {
		t.Fatalf("the listing = %d records, want all three", len(output.AuditRecords))
	}
	newest := output.AuditRecords[0]
	if newest.Action != string(audit.ActionModelWeightRemoved) ||
		newest.AuditLogID != latest.AuditLogID ||
		newest.Trigger.Revision != 9 ||
		newest.Targets[0].ID != "onprem-ai/org--repo" {
		t.Fatalf("the newest record = %+v, want the removal with its full shape", newest)
	}
	if !strings.Contains(string(newest.Parameters), "org--repo") {
		t.Fatalf("the newest record's parameters = %s, want the stored snapshot", newest.Parameters)
	}
}

func TestAuditLogListFiltersCompose(t *testing.T) {
	settings := wiringTestSettings(t)
	morning := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)
	noon := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	writeCLIAuditRecord(t, settings, audit.ActionModelWeightAdded, 7, morning)
	writeCLIAuditRecord(t, settings, audit.ActionDownloadEnqueued, 7, noon)
	writeCLIAuditRecord(t, settings, audit.ActionReplicaTransitioned, 9, noon)

	// --revision: the join key with the control plane's ledger.
	_, stdout, _ := runCLIAuditLogCommand(t, settings, []string{"list", "--revision", "7"})
	if records := auditRecordsOf(t, stdout); len(records) != 2 {
		t.Fatalf("--revision 7 listed %d records, want the two revision 7 caused", len(records))
	}
	// --filter-action: one member of the closed vocabulary.
	_, stdout, _ = runCLIAuditLogCommand(t, settings, []string{"list", "--filter-action", "download.enqueued"})
	if records := auditRecordsOf(t, stdout); len(records) != 1 || records[0].Action != "download.enqueued" {
		t.Fatalf("--filter-action listed %v, want the one enqueue", records)
	}
	// --since: the time window, as a bare date and as RFC 3339.
	_, stdout, _ = runCLIAuditLogCommand(t, settings, []string{"list", "--since", "2026-09-11T10:00:00Z"})
	if records := auditRecordsOf(t, stdout); len(records) != 2 {
		t.Fatalf("--since listed %d records, want the two from noon", len(records))
	}
	_, stdout, _ = runCLIAuditLogCommand(t, settings, []string{"list", "--since", "2026-09-11"})
	if records := auditRecordsOf(t, stdout); len(records) != 3 {
		t.Fatalf("--since a bare date listed %d records, want all three", len(records))
	}
	// --limit: the page size.
	_, stdout, _ = runCLIAuditLogCommand(t, settings, []string{"list", "--limit", "1"})
	if records := auditRecordsOf(t, stdout); len(records) != 1 || records[0].Action != "replica.transitioned" {
		t.Fatalf("--limit listed %v, want the newest one", records)
	}
}

func TestAuditLogListRefusesAnUnknownActionWithTheVocabulary(t *testing.T) {
	settings := wiringTestSettings(t)
	code, _, stderr := runCLIAuditLogCommand(t, settings, []string{"list", "--filter-action", "download.exploded"})
	if code != 2 {
		t.Fatalf("an unknown --filter-action exited %d, want 2", code)
	}
	if !strings.Contains(stderr, "names no action this inference node's audit log records") ||
		!strings.Contains(stderr, "download.enqueued") ||
		!strings.Contains(stderr, "node.unclean-shutdown-detected") {
		t.Fatalf("the refusal = %q, want the closed vocabulary listed in it", stderr)
	}
}

func TestAuditLogListRefusesAnUnparseableSince(t *testing.T) {
	settings := wiringTestSettings(t)
	code, _, stderr := runCLIAuditLogCommand(t, settings, []string{"list", "--since", "yesterday-ish"})
	if code != 2 {
		t.Fatalf("an unparseable --since exited %d, want 2", code)
	}
	if !strings.Contains(stderr, "RFC 3339") || !strings.Contains(stderr, "2026-09-11T14:30:00Z") {
		t.Fatalf("the refusal = %q, want the two accepted forms named in it", stderr)
	}
}

// The help names where the records are: on this inference node only, because
// their delivery to the control plane is not built (docs/architecture/audit-log.md).
func TestAuditLogHelpSaysTheRecordsStayOnTheNode(t *testing.T) {
	settings := wiringTestSettings(t)
	code, stdout, _ := runCLIAuditLogCommand(t, settings, []string{"help"})
	if code != 0 {
		t.Fatalf("the help exited %d, want 0", code)
	}
	if !strings.Contains(stdout, "The records stay on this inference node") ||
		strings.Contains(stdout, "reach the control plane") {
		t.Fatalf("the help = %q, want it to say the records stay on this inference node", stdout)
	}
}

func TestAuditLogListCreatesNoDatabaseOnANodeThatNeverWroteOne(t *testing.T) {
	settings := wiringTestSettings(t)
	settings.InferenceNodeDatabasePath = filepath.Join(
		settings.InferenceNodeDataDirectory, "never-written", "inference-node.sqlite")

	code, stdout, _ := runCLIAuditLogCommand(t, settings, []string{"list"})
	if code != 0 {
		t.Fatalf("the list command exited %d, want 0", code)
	}
	if !strings.Contains(stdout, `"audit_records": []`) {
		t.Fatalf("the list command's output = %q, want an empty listing", stdout)
	}
	if _, err := os.Stat(settings.InferenceNodeDatabasePath); !os.IsNotExist(err) {
		t.Fatalf("the list command created %s, want no database", settings.InferenceNodeDatabasePath)
	}
}

func auditRecordsOf(t *testing.T, stdout string) []cliAuditListRow {
	t.Helper()
	var output struct {
		AuditRecords []cliAuditListRow `json:"audit_records"`
	}
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		t.Fatalf("the list command's output is not JSON: %v (%q)", err, stdout)
	}
	return output.AuditRecords
}
