package audit

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/sequenceddelivery"
)

// DeliveryStoreBackend is the ledger's durable delivery surface, satisfied
// by *state.Store. The Phase B delivery loop — the contract messages that
// carry the ledger to the control plane — runs over the stream built from
// it without schema changes: the delivery sequence column and the
// acknowledged cursor are already this shape.
type DeliveryStoreBackend interface {
	AppendAuditRecord(ctx context.Context, record PreparedRecord) (int64, error)
	ReadAuditRecordsAbove(ctx context.Context, sequence int64) ([]Row, error)
	HighestAuditSequence(ctx context.Context) (int64, error)
	AcknowledgeAuditUpTo(ctx context.Context, sequence int64) error
	SetAsideAuditRecord(ctx context.Context, sequence int64, reason string) error
}

// deliveryStore adapts the ledger's backend to the unified
// sequenced-delivery machinery. Its Append is the write path's own guard
// again — the closed vocabulary, the trigger, the outcome, and the parameters
// redaction of docs/architecture/audit-log.md all validate on EVERY write, so a record that reaches the table
// by any route is a record that passed them.
type deliveryStore struct {
	backend DeliveryStoreBackend
}

// Append writes one row through the backend, re-sanitized and re-validated:
// the row's Parameters are already the stored redacted bounded JSON, and
// sanitizeParameterJSON over that form is stable — so a caller cannot reach
// the table around the recorder's rules.
func (d deliveryStore) Append(ctx context.Context, row Row) (int64, error) {
	parameters, err := sanitizeParameterJSON(row.Parameters)
	if err != nil {
		return 0, fmt.Errorf("could not append audit record %s for delivery: %w", row.AuditLogID, err)
	}
	return d.backend.AppendAuditRecord(ctx, PreparedRecord{
		AuditLogID:    row.AuditLogID,
		OccurredAt:    row.OccurredAt,
		Action:        row.Action,
		Trigger:       row.Trigger,
		Outcome:       row.Outcome,
		OutcomeReason: row.OutcomeReason,
		Targets:       row.Targets,
		Parameters:    parameters,
	})
}

// ReadAbove returns every retained audit record above the sequence, oldest
// first.
func (d deliveryStore) ReadAbove(ctx context.Context, sequence int64) ([]Row, error) {
	return d.backend.ReadAuditRecordsAbove(ctx, sequence)
}

// HighestSequenced is the highest delivery sequence ever assigned.
func (d deliveryStore) HighestSequenced(ctx context.Context) (int64, error) {
	return d.backend.HighestAuditSequence(ctx)
}

// HighestDiscarded is 0: the ledger retains indefinitely (no retention
// is built, docs/architecture/audit-log.md), so retention has never deleted a record.
func (d deliveryStore) HighestDiscarded(context.Context) (int64, error) {
	return 0, nil
}

// AcknowledgeUpTo persists the control plane's cursor at the sequence —
// inclusive.
func (d deliveryStore) AcknowledgeUpTo(ctx context.Context, sequence int64) error {
	return d.backend.AcknowledgeAuditUpTo(ctx, sequence)
}

// SetAside marks one audit record as one the delivery can never carry; it
// stays in the ledger, and the delivery never offers it again.
func (d deliveryStore) SetAside(ctx context.Context, sequence int64, reason string) error {
	return d.backend.SetAsideAuditRecord(ctx, sequence, reason)
}

// ContinueAbove refuses: a record's delivery sequence is part of the ledger,
// and the ledger is append-only, so its records are never numbered again. The
// refusal acknowledges nothing, so no record counts as delivered that is not.
func (d deliveryStore) ContinueAbove(_ context.Context, sequence int64) error {
	return fmt.Errorf(
		"the audit log cannot be delivered from cursor %d: it is above every record this inference node's audit log "+
			"holds, so it belongs to an audit log this node no longer has, and the records of an audit log are never numbered again",
		sequence)
}

// NewDeliveryStream builds the ledger's stream over the unified
// sequenced-delivery machinery: the cursor guard, the replay assembly, and
// the delivery loop (sequenceddelivery.Deliver) all run over it, exactly as
// the node-event outbox's do — the Phase B contract messages plug in here
// without schema changes. The stream carries no gap record — the ledger
// never deletes unacknowledged records, and a gap that appeared anyway
// would be refused by the machinery rather than silently skipped.
func NewDeliveryStream(backend DeliveryStoreBackend, logger *slog.Logger) *sequenceddelivery.Stream[Row] {
	return sequenceddelivery.NewStream(sequenceddelivery.StreamOptions[Row]{
		Store: deliveryStore{backend: backend},
		Vocabulary: sequenceddelivery.Vocabulary{
			ReplayAction:      "replay this inference node's audit records from",
			AcknowledgeAction: "acknowledge this inference node's audit records up to",
			Producer:          "this node's audit log",
			Record:            "an audit record this node appended",
		},
		SequenceOf: func(row Row) int64 { return row.DeliverySequence },
		Logger:     logger,
	})
}
