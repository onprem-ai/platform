// The inference node's audit ledger rows: the inference_node_audit_log
// table's CRUD, in the pattern the error-report rows use — the domain
// package (internal/audit) owns the record types, this package owns the
// SQL, and the same-transaction discipline is wired through this package's
// transactions, never a separate one (docs/architecture/audit-log.md, "Same transaction as the change").

package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
)

// auditTimestampLayout parses the timestamps this table stores — the one
// spelling every persisted timestamp gets (utcISOFormat), required for the
// text-window comparison the list filters use.
const auditTimestampLayout = "2006-01-02T15:04:05.999999999-07:00"

// listAuditRecordsDefaultLimit is the list's default page when the filter
// carries none, mirroring the error-report list's default.
const listAuditRecordsDefaultLimit = 200

// RunInTransaction runs work inside one SQLite transaction on this node's
// database: every statement work issues joins it, and the transaction
// commits only when work returns nil. This is the same-transaction seam the
// audit ledger's discipline rides — a state change and the audit row that
// records it are work's statements plus one insert, and either failing
// rolls both back, so a state change without its audit row cannot commit.
//
// The store's single-writer mutex is held across the whole transaction, the
// same discipline every other transaction here uses; work must therefore
// run its statements through the tx it is handed, never through this
// store's own methods (they take the same mutex).
func (s *Store) RunInTransaction(ctx context.Context, work func(ctx context.Context, tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not begin a transaction in %s: %w", s.databasePath, err)
	}
	defer func() { _ = transaction.Rollback() }()
	if err := work(ctx, transaction); err != nil {
		return err
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("could not commit a transaction in %s: %w", s.databasePath, err)
	}
	return nil
}

// AppendAuditRecordInTransaction inserts one audit record inside the
// CALLER's transaction — the same-transaction discipline: the ledger row
// joins the state change's transaction, never a separate one. It operates
// only on the transaction it is handed (never this store's own connection
// or mutex): the single-writer serialization is the caller's
// RunInTransaction's, and the validation and redaction already happened in
// the audit package's Prepare, whose refusal is the loud write failure the
// closed vocabulary enforces.
func (s *Store) AppendAuditRecordInTransaction(ctx context.Context, tx *sql.Tx, record audit.PreparedRecord) error {
	occurredAt, err := utcISOFormat(record.OccurredAt, "occurred_at")
	if err != nil {
		return err
	}
	triggerJSON, err := json.Marshal(record.Trigger)
	if err != nil {
		return fmt.Errorf("could not serialize the audit record's trigger: %w", err)
	}
	targets := record.Targets
	if targets == nil {
		targets = []audit.Target{}
	}
	targetsJSON, err := json.Marshal(targets)
	if err != nil {
		return fmt.Errorf("could not serialize the audit record's targets: %w", err)
	}
	var parameters any
	if record.Parameters != nil {
		parameters = string(record.Parameters)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO inference_node_audit_log (
			audit_log_id, occurred_at, action, trigger_kind, trigger,
			parameters, outcome, outcome_reason, targets, acknowledged
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0)
	`, record.AuditLogID, occurredAt, string(record.Action), string(record.Trigger.Kind),
		string(triggerJSON), parameters, string(record.Outcome), record.OutcomeReason,
		string(targetsJSON)); err != nil {
		return fmt.Errorf(
			"could not append the audit record %s (action %s) to this inference node's audit log: %w",
			record.AuditLogID, record.Action, err)
	}
	return nil
}

// AppendAuditRecord appends one audit record in its own short transaction
// and returns the delivery sequence SQLite assigned — for a record whose
// state change is not a row in this database (the download queue's own
// database, an engine process, a start marker). Every record whose state
// change IS a row here joins that change's transaction instead, through
// the wiring sites' combined methods below.
func (s *Store) AppendAuditRecord(ctx context.Context, record audit.PreparedRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("could not begin appending an audit record in %s: %w", s.databasePath, err)
	}
	defer func() { _ = transaction.Rollback() }()
	if err := s.AppendAuditRecordInTransaction(ctx, transaction, record); err != nil {
		return 0, err
	}
	sequence, err := lastInsertID(transaction, "the audit record")
	if err != nil {
		return 0, err
	}
	if err := transaction.Commit(); err != nil {
		return 0, fmt.Errorf("could not commit the audit record in %s: %w", s.databasePath, err)
	}
	return sequence, nil
}

// lastInsertID reads the sequence SQLite assigned the transaction's last
// insert.
func lastInsertID(tx *sql.Tx, what string) (int64, error) {
	var sequence int64
	if err := tx.QueryRowContext(context.Background(), "SELECT last_insert_rowid()").Scan(&sequence); err != nil {
		return 0, fmt.Errorf("could not read the sequence SQLite assigned %s: %w", what, err)
	}
	return sequence, nil
}

// ListAuditRecords returns the ledger's records newest first, filtered by
// the filter's composed bounds (action, the desired-state revision a
// record's trigger names, the occurred-at window, and the newest-first
// pagination cursor), bounded by the filter's limit. The revision filter
// reads the trigger's JSON in SQL, so the join key with the control plane's
// ledger is one query — the question docs/architecture/audit-log.md names: everything one revision
// caused, newest first.
func (s *Store) ListAuditRecords(ctx context.Context, filter audit.ListFilter) ([]audit.Row, error) {
	query := strings.Builder{}
	query.WriteString(`
		SELECT delivery_sequence, audit_log_id, occurred_at, action, trigger_kind,
		       trigger, parameters, outcome, outcome_reason, targets, acknowledged
		FROM inference_node_audit_log`)
	conditions := make([]string, 0, 4)
	parameters := make([]any, 0, 4)
	if filter.Action != "" {
		conditions = append(conditions, "action = ?")
		parameters = append(parameters, string(filter.Action))
	}
	if filter.Revision != 0 {
		conditions = append(conditions, "trigger_kind = 'desired-state-revision' AND json_extract(trigger, '$.revision') = ?")
		parameters = append(parameters, filter.Revision)
	}
	if !filter.Since.IsZero() {
		sinceText, err := utcISOFormat(filter.Since, "since")
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, "occurred_at >= ?")
		parameters = append(parameters, sinceText)
	}
	if !filter.Until.IsZero() {
		untilText, err := utcISOFormat(filter.Until, "until")
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, "occurred_at <= ?")
		parameters = append(parameters, untilText)
	}
	if filter.BeforeSequence != 0 {
		conditions = append(conditions, "delivery_sequence < ?")
		parameters = append(parameters, filter.BeforeSequence)
	}
	if len(conditions) > 0 {
		query.WriteString(" WHERE ")
		query.WriteString(strings.Join(conditions, " AND "))
	}
	query.WriteString(" ORDER BY delivery_sequence DESC LIMIT ?")
	limit := filter.Limit
	if limit <= 0 {
		limit = listAuditRecordsDefaultLimit
	}
	parameters = append(parameters, limit)

	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, query.String(), parameters...)
	if err != nil {
		return nil, fmt.Errorf("could not list the audit records from %s: %w", s.databasePath, err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var records []audit.Row
	for rows.Next() {
		row, scanErr := scanAuditRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		records = append(records, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not finish listing the audit records from %s: %w", s.databasePath, err)
	}
	return records, nil
}

// scanAuditRow scans one ledger row from a row iterator (a *sql.Row and a
// *sql.Rows both satisfy what it needs).
func scanAuditRow(row interface{ Scan(dest ...any) error }) (audit.Row, error) {
	var record audit.Row
	var occurredAt, triggerJSON, targetsJSON string
	var parameters sql.NullString
	var acknowledged int
	if err := row.Scan(&record.DeliverySequence, &record.AuditLogID, &occurredAt,
		&record.Action, &record.Trigger.Kind, &triggerJSON, &parameters,
		&record.Outcome, &record.OutcomeReason, &targetsJSON, &acknowledged); err != nil {
		return audit.Row{}, fmt.Errorf("could not read an audit record row: %w", err)
	}
	if err := json.Unmarshal([]byte(triggerJSON), &record.Trigger); err != nil {
		return audit.Row{}, fmt.Errorf(
			"could not read the trigger of audit record %s: %w", record.AuditLogID, err)
	}
	if err := json.Unmarshal([]byte(targetsJSON), &record.Targets); err != nil {
		return audit.Row{}, fmt.Errorf(
			"could not read the targets of audit record %s: %w", record.AuditLogID, err)
	}
	if parameters.Valid {
		record.Parameters = []byte(parameters.String)
	}
	record.Acknowledged = acknowledged == 1
	parsed, err := time.Parse(auditTimestampLayout, occurredAt)
	if err != nil {
		return audit.Row{}, fmt.Errorf(
			"could not parse the occurred_at %q of audit record %s: %w",
			occurredAt, record.AuditLogID, err)
	}
	record.OccurredAt = parsed
	return record, nil
}

// HighestAuditSequence is the highest delivery sequence this node ever
// assigned, whatever any future retention deletes: AUTOINCREMENT keeps the
// high-water mark in sqlite_sequence, which does not lower on a delete.
func (s *Store) HighestAuditSequence(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sequence int64
	if err := s.db.QueryRowContext(
		ctx, "SELECT COALESCE(MAX(seq), 0) FROM sqlite_sequence WHERE name = 'inference_node_audit_log'",
	).Scan(&sequence); err != nil {
		return 0, fmt.Errorf("could not read the highest audit record sequence from %s: %w", s.databasePath, err)
	}
	return sequence, nil
}

// ReadAuditRecordsAbove returns every retained audit record above the
// sequence, oldest first — the delivery machinery's read. It does not
// consult `acknowledged`: that column records what the control plane told
// us it holds, and a record above the cursor it just sent is a record it
// does not have.
func (s *Store) ReadAuditRecordsAbove(ctx context.Context, sequence int64) ([]audit.Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT delivery_sequence, audit_log_id, occurred_at, action, trigger_kind,
		       trigger, parameters, outcome, outcome_reason, targets, acknowledged
		FROM inference_node_audit_log
		WHERE delivery_sequence > ? AND set_aside_at IS NULL
		ORDER BY delivery_sequence
	`, sequence)
	if err != nil {
		return nil, fmt.Errorf("could not read the audit records above %d from %s: %w", sequence, s.databasePath, err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var records []audit.Row
	for rows.Next() {
		row, scanErr := scanAuditRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		records = append(records, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not finish reading the audit records above %d from %s: %w", sequence, s.databasePath, err)
	}
	return records, nil
}

// SetAsideAuditRecord marks one audit record as one the delivery can never
// carry, with the complete reason; it stays in the ledger and the delivery
// never offers it again.
func (s *Store) SetAsideAuditRecord(ctx context.Context, sequence int64, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(ctx,
		`UPDATE inference_node_audit_log SET set_aside_at = ?, set_aside_reason = ?
		WHERE delivery_sequence = ? AND set_aside_at IS NULL`,
		mustUTCISOFormat(time.Now().UTC()), reason, sequence)
	if err != nil {
		return fmt.Errorf("could not set aside audit record %d in %s: %w", sequence, s.databasePath, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not confirm setting aside audit record %d in %s: %w", sequence, s.databasePath, err)
	}
	if changed != 1 {
		return fmt.Errorf("could not set aside audit record %d in %s: no such record waiting for delivery",
			sequence, s.databasePath)
	}
	return nil
}

// AcknowledgeAuditUpTo records that the control plane holds every audit
// record at or below the sequence — inclusive, the same boundary the
// node-event acknowledgement uses. The ledger retains indefinitely: there
// is no trim here, and the day a retention rule arrives it will be its own
// audited change.
func (s *Store) AcknowledgeAuditUpTo(ctx context.Context, sequence int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(
		ctx,
		"UPDATE inference_node_audit_log SET acknowledged = 1 WHERE delivery_sequence <= ?",
		sequence,
	); err != nil {
		return fmt.Errorf("could not acknowledge the audit records up to %d in %s: %w", sequence, s.databasePath, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// The combined writes: one transaction per state change, its audit row
// riding inside it.

// NodeEventAppend is one outbox row a combined write appends inside the
// same transaction as the state change that caused it.
type NodeEventAppend struct {
	EventID     string
	PayloadKind string
	Protobuf    []byte
	OccurredAt  time.Time
}

// appendNodeEventInTransaction is the outbox's insert over a caller's
// transaction — the same insert AppendNodeEvent runs, joined to the state
// change that caused the event so a phase change without its event rolls
// back with it. It advances the event's stream counter and returns the
// sequence that stream assigned.
func appendNodeEventInTransaction(ctx context.Context, tx *sql.Tx, event NodeEventAppend) (int64, error) {
	occurredAtText, err := utcISOFormat(event.OccurredAt, "occurred_at")
	if err != nil {
		return 0, err
	}
	var sequence int64
	err = tx.QueryRowContext(ctx, `
		UPDATE node_event_streams
		SET highest_appended_event_sequence = highest_appended_event_sequence + 1
		WHERE payload_kind = ?
		RETURNING highest_appended_event_sequence
	`, event.PayloadKind).Scan(&sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("the outbox has no event stream for payload kind %q", event.PayloadKind)
	}
	if err != nil {
		return 0, fmt.Errorf("could not assign the next %s event sequence: %w", event.PayloadKind, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO node_events (
			payload_kind, event_sequence, event_id, node_event_protobuf, occurred_at, appended_at, acknowledged
		) VALUES (?, ?, ?, ?, ?, ?, 0)
	`, event.PayloadKind, sequence, event.EventID, event.Protobuf, occurredAtText,
		mustUTCISOFormat(time.Now().UTC())); err != nil {
		return 0, fmt.Errorf("could not append a %s event to the outbox: %w", event.PayloadKind, err)
	}
	return sequence, nil
}

// RecordInferenceServiceReplicaPhaseTransition durably records one replica
// phase transition as one unit: the replica's phase row, the outbox event
// that delivers the transition, and the audit ledger row that records it
// commit in ONE transaction — a phase change without its event, or without
// its ledger row, rolls back together. Returns the event's assigned
// sequence.
//
// This is the dual-write seam the dual-write rule of docs/architecture/audit-log.md
// pins: one
// transition, one ledger row in the unified shape, one outbox event (the
// outbox remains the event delivery mechanism), same transaction.
func (s *Store) RecordInferenceServiceReplicaPhaseTransition(
	ctx context.Context,
	replicaID, phase string,
	event NodeEventAppend,
	auditRecord audit.PreparedRecord,
) (int64, error) {
	var sequence int64
	err := s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE inference_service_replicas
			SET phase = ?, updated_at = ?
			WHERE inference_service_replica_id = ?
		`, phase, mustUTCISOFormat(time.Now().UTC()), replicaID); err != nil {
			return fmt.Errorf("could not update the replica phase: %w", err)
		}
		// The event's sequence is the one its stream assigned, returned by
		// the append itself: reading a rowid after the audit insert below
		// once returned the audit row's instead, and every sequence this
		// returned was wrong on a running node.
		assigned, err := appendNodeEventInTransaction(ctx, tx, event)
		if err != nil {
			return err
		}
		sequence = assigned
		if err := s.AppendAuditRecordInTransaction(ctx, tx, auditRecord); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return sequence, nil
}

// mustUTCISOFormat is utcISOFormat for a freshly-minted now, which cannot
// be the zero time.
func mustUTCISOFormat(now time.Time) string {
	text, err := utcISOFormat(now, "updated_at")
	if err != nil {
		// Unreachable: time.Now() is never the zero time.
		return now.UTC().Format("2006-01-02T15:04:05.000000-07:00")
	}
	return text
}
