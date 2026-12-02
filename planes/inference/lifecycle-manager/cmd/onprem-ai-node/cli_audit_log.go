// The operator-facing `onprem-ai-node audit-log list` command — the offline
// diagnostics path of the node's audit log (docs/architecture/audit-log.md,
// "Reading it on the node"):
// an operator on a node that cannot reach the control plane at all can
// still read what happened on the machine, newest first, filtered by the
// action, the desired-state revision that caused it, and time.
//
// Like `onprem-ai-node error-reports list`, the command is read-only by design: it
// never runs the schema script or the identity upsert, so asking to look
// at a node leaves no state behind. A database or table that is not there
// means no audit record was ever written here, which is exactly what an
// empty listing says.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// auditLogLocalStateNote is printed to standard error by `list`, the
// error-reports note's own shape: the operator learns what this command
// does and does not start.
const auditLogLocalStateNote = "Listing the audit records this inference node wrote. " +
	"They stay on this inference node: the control plane does not show them. This " +
	"command reads local state and starts nothing."

// missingAuditLogTable is the database's message when the audit log's table
// has never been created — an inference node whose database has no
// inference_node_audit_log table has never written an audit record.
const missingAuditLogTable = "no such table: inference_node_audit_log"

// auditLogUsage is the usage and help text of `onprem-ai-node audit-log`.
func auditLogUsage() string {
	return "Usage: onprem-ai-node audit-log list [--filter-action ACTION] [--revision N] [--since TIME] [--limit N]\n" +
		"  Prints this inference node's audit log as JSON, newest first: every change and decision the node made,\n" +
		"  the desired-state revision that caused it, and its outcome. The records stay on this inference node:\n" +
		"  the control plane does not show them. It reads this machine only.\n" +
		"  ACTION is one of: " + audit.ActionNames() + "\n"
}

// auditLogRemovedFlags are the flags audit-log list no longer takes.
var auditLogRemovedFlags = removedFlags{"action": "use --filter-action ACTION"}

// runAuditLogCommand dispatches `onprem-ai-node audit-log …`. Usage errors —
// a --filter-action outside the closed vocabulary, an unparseable --since — are
// refused with exit 2 before the command wrapper runs, the same class as a
// malformed flag: an operator's typo is not a defect worth an error report.
func runAuditLogCommand(settings config.Settings, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, auditLogUsage())
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		_, _ = fmt.Fprint(os.Stdout, auditLogUsage())
		return 0
	case "list":
		flags := flag.NewFlagSet("onprem-ai-node audit-log list", flag.ContinueOnError)
		flags.Usage = func() {
			_, _ = fmt.Fprint(flags.Output(), auditLogUsage())
			flags.PrintDefaults()
		}
		actionFilter := flags.String("filter-action", "", "list only the records of this action: one of "+audit.ActionNames())
		revision := flags.Uint64("revision", 0, "list only the records this desired-state revision caused")
		since := flags.String("since", "", "list only the records from this time on: an RFC 3339 time (2026-09-11T14:30:00Z, "+
			"2026-09-11T16:30:00+02:00) or a date (2026-09-11, from midnight). The time zone is UTC unless the value names one")
		limit := flags.Int("limit", 50, "list at most N audit records, newest first")
		if refuseRemovedFlags("audit-log list", args[1:], auditLogRemovedFlags, os.Stderr) {
			return 2
		}
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() > 0 {
			if err == nil {
				fmt.Fprint(os.Stderr, auditLogUsage())
			}
			return 2
		}
		if *actionFilter != "" && !audit.ActionsContains(audit.Action(*actionFilter)) {
			// The closed vocabulary is contract vocabulary: a filter that
			// names an action the audit log cannot carry is a typo, and the
			// refusal lists the actions it can.
			fmt.Fprintf(os.Stderr,
				"Error: --filter-action %q names no action this inference node's audit log records; the actions are: %s\n",
				*actionFilter, audit.ActionNames())
			return 2
		}
		sinceAt, err := parseSince(*since)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error: "+err.Error())
			return 2
		}
		return runCLICommand("onprem-ai-node audit-log list", func() (int, error) {
			return auditLogList(settings, *actionFilter, *revision, sinceAt, *limit)
		})
	default:
		fmt.Fprint(os.Stderr, auditLogUsage())
		return 2
	}
}

// parseSince parses the --since filter: RFC 3339, or a bare date read as
// the start of that day in UTC. A value that is neither is refused with the two
// accepted forms, because a silently ignored time filter is exactly the
// wrong answer to "what happened since the incident".
func parseSince(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}
	if parsed, err := time.Parse("2006-01-02", value); err == nil {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf(
		"--since %q is neither an RFC 3339 time (2026-09-11T14:30:00Z) nor a "+
			"date (2026-09-11, read as midnight UTC); give one of those two forms",
		value)
}

// auditLogList prints this node's audit records, newest first, through the
// filters the operator asked for.
func auditLogList(settings config.Settings, actionFilter string, revision uint64, sinceAt time.Time, limit int) (int, error) {
	rows, err := listAuditRecordsForCLI(settings, audit.ListFilter{
		Action:   audit.Action(actionFilter),
		Revision: revision,
		Since:    sinceAt,
		Limit:    limit,
	})
	if err != nil {
		return 1, err
	}
	fmt.Fprintln(os.Stderr, auditLogLocalStateNote)
	listed := make([]cliAuditRecord, 0, len(rows))
	for _, row := range rows {
		listed = append(listed, cliAuditRecordOf(row))
	}
	if err := printJSON(map[string]any{"audit_records": listed}); err != nil {
		return 1, err
	}
	return 0, nil
}

// listAuditRecordsForCLI reads the audit log read-only: no database, or a
// database whose table was never created, reads as "no audit record was
// ever written here".
func listAuditRecordsForCLI(settings config.Settings, filter audit.ListFilter) ([]audit.Row, error) {
	if !errorReportDatabaseExists(settings.InferenceNodeDatabasePath) {
		return nil, nil
	}
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	rows, err := store.ListAuditRecords(context.Background(), filter)
	if err != nil {
		if strings.Contains(err.Error(), missingAuditLogTable) {
			return nil, nil
		}
		return nil, err
	}
	return rows, nil
}

// cliAuditRecord is the JSON an operator reads about one audit record: the
// full record shape the audit log stores, with the trigger and targets as the
// structured values they are (they were sanitized when they were written;
// the outcome reason is a machine-readable code, and the parameters are
// the stored redacted bounded snapshot).
type cliAuditRecord struct {
	DeliverySequence int64           `json:"delivery_sequence"`
	AuditLogID       string          `json:"audit_log_id"`
	OccurredAt       string          `json:"occurred_at"`
	Action           string          `json:"action"`
	Trigger          audit.Trigger   `json:"trigger"`
	Outcome          string          `json:"outcome"`
	OutcomeReason    string          `json:"outcome_reason"`
	Targets          []audit.Target  `json:"targets"`
	Parameters       json.RawMessage `json:"parameters"`
	Acknowledged     bool            `json:"acknowledged"`
}

func cliAuditRecordOf(row audit.Row) cliAuditRecord {
	var parameters json.RawMessage
	if row.Parameters != nil {
		parameters = json.RawMessage(row.Parameters)
	}
	return cliAuditRecord{
		DeliverySequence: row.DeliverySequence,
		AuditLogID:       row.AuditLogID,
		OccurredAt:       timestampISOFormat(row.OccurredAt),
		Action:           string(row.Action),
		Trigger:          row.Trigger,
		Outcome:          string(row.Outcome),
		OutcomeReason:    row.OutcomeReason,
		Targets:          row.Targets,
		Parameters:       parameters,
		Acknowledged:     row.Acknowledged,
	}
}
