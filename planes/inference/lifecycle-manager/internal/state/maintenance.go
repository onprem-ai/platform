// The node's maintenance: the one row that says this inference node takes no
// work, why, and who asked (docs/architecture/inference-node-maintenance.md). No
// row means the node accepts work.

package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
)

// The maintenance phases a row holds. Accepting work is the absence of a row.
const (
	MaintenancePhaseEntering = "entering-maintenance"
	MaintenancePhaseIn       = "in-maintenance"
)

// The maintenance reasons.
const (
	MaintenanceReasonOperatorRequested = "operator-requested"
	MaintenanceReasonSoftwareUpdate    = "software-update"
	MaintenanceReasonMachineShutdown   = "machine-shutdown"
)

// The kinds of who started a maintenance.
const (
	MaintenanceRequesterControlPlaneRequest = "control-plane-request"
	MaintenanceRequesterNodeCommandUser     = "node-command-user"
	MaintenanceRequesterNodeAutomatic       = "node-automatic"
)

// MaintenanceRecord is the node's maintenance as stored.
type MaintenanceRecord struct {
	Phase  string
	Reason string
	Note   string
	// RequesterKind is one of the MaintenanceRequester constants;
	// RequesterValue is the control plane's request id, the local user, or
	// empty for the node itself.
	RequesterKind  string
	RequesterValue string
	// GracePeriodEndsAt is set while entering maintenance.
	GracePeriodEndsAt *time.Time
	ChangedAt         time.Time
}

// Maintenance returns the node's maintenance, or nil while it accepts work.
func (s *Store) Maintenance(ctx context.Context) (*MaintenanceRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		record            MaintenanceRecord
		gracePeriodEndsAt sql.NullString
		changedAt         string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT phase, reason, note, requester_kind, requester_value, grace_period_ends_at, changed_at
		FROM node_maintenance WHERE singleton_key = 1`,
	).Scan(&record.Phase, &record.Reason, &record.Note, &record.RequesterKind, &record.RequesterValue,
		&gracePeriodEndsAt, &changedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the node's maintenance from %s: %w", s.databasePath, err)
	}
	if record.ChangedAt, err = time.Parse(time.RFC3339Nano, changedAt); err != nil {
		return nil, fmt.Errorf("the node's maintenance in %s has an unreadable changed_at %q: %w", s.databasePath, changedAt, err)
	}
	if gracePeriodEndsAt.Valid {
		ends, err := time.Parse(time.RFC3339Nano, gracePeriodEndsAt.String)
		if err != nil {
			return nil, fmt.Errorf("the node's maintenance in %s has an unreadable grace_period_ends_at %q: %w",
				s.databasePath, gracePeriodEndsAt.String, err)
		}
		record.GracePeriodEndsAt = &ends
	}
	return &record, nil
}

// SetMaintenance records the node's maintenance. When auditRecord carries a
// prepared row, the maintenance and its ledger row commit in one transaction.
func (s *Store) SetMaintenance(ctx context.Context, record MaintenanceRecord, auditRecord *audit.PreparedRecord) error {
	var gracePeriodEndsAt any
	if record.GracePeriodEndsAt != nil {
		gracePeriodEndsAt = record.GracePeriodEndsAt.UTC().Format(time.RFC3339Nano)
	}
	err := s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO node_maintenance
				(singleton_key, phase, reason, note, requester_kind, requester_value, grace_period_ends_at, changed_at)
			VALUES (1, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (singleton_key) DO UPDATE SET
				phase = excluded.phase, reason = excluded.reason, note = excluded.note,
				requester_kind = excluded.requester_kind, requester_value = excluded.requester_value,
				grace_period_ends_at = excluded.grace_period_ends_at, changed_at = excluded.changed_at`,
			record.Phase, record.Reason, record.Note, record.RequesterKind, record.RequesterValue,
			gracePeriodEndsAt, record.ChangedAt.UTC().Format(time.RFC3339Nano),
		); err != nil {
			return err
		}
		if auditRecord != nil {
			return s.AppendAuditRecordInTransaction(ctx, tx, *auditRecord)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("could not record the node's maintenance (%s, %s) in %s: %w",
			record.Phase, record.Reason, s.databasePath, err)
	}
	return nil
}

// ClearMaintenance records that the node accepts work again.
func (s *Store) ClearMaintenance(ctx context.Context, auditRecord *audit.PreparedRecord) error {
	err := s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM node_maintenance WHERE singleton_key = 1`); err != nil {
			return err
		}
		if auditRecord != nil {
			return s.AppendAuditRecordInTransaction(ctx, tx, *auditRecord)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("could not record the end of the node's maintenance in %s: %w", s.databasePath, err)
	}
	return nil
}
