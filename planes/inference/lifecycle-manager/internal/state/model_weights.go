// Model-weight directory tracking: the rows in the inference-node database
// that say which model weights this node tracks.

package state

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
)

// ModelWeightDirectoryRecord is one row of model_weight_directories.
type ModelWeightDirectoryRecord struct {
	Provider             string
	ModelWeightsCacheKey string
	// ContentKind is what the cached file set's files are used for: the
	// contract's ContentKind value name, such as CONTENT_KIND_BENCHMARKS.
	ContentKind          string
	DownloadJobID        *string
	DesiredStateRevision uint64
	CreatedAt            time.Time
	UpdatedAt            time.Time
	// LastUsedAt is when a replica that mounted it was last released; nil
	// when none has been since this was recorded.
	LastUsedAt *time.Time
}

// ListModelWeightDirectories returns every tracked directory, ordered by
// provider then model weights cache key.
func (s *Store) ListModelWeightDirectories(ctx context.Context) ([]ModelWeightDirectoryRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT provider, model_weights_cache_key, content_kind, download_job_id, desired_state_revision,
		created_at, updated_at, last_used_at FROM model_weight_directories
		ORDER BY provider, model_weights_cache_key`,
	)
	if err != nil {
		return nil, fmt.Errorf("could not list the model weight directories from %s: %w", s.databasePath, err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var records []ModelWeightDirectoryRecord
	for rows.Next() {
		var record ModelWeightDirectoryRecord
		var createdAt, updatedAt string
		var lastUsedAt sql.NullString
		if err := rows.Scan(
			&record.Provider, &record.ModelWeightsCacheKey, &record.ContentKind, &record.DownloadJobID,
			&record.DesiredStateRevision, &createdAt, &updatedAt, &lastUsedAt,
		); err != nil {
			return nil, fmt.Errorf("could not read a model weight directory row from %s: %w", s.databasePath, err)
		}
		if record.CreatedAt, err = time.Parse("2006-01-02T15:04:05.999999999-07:00", createdAt); err != nil {
			return nil, fmt.Errorf("could not parse the created_at of a model weight directory row: %w", err)
		}
		if record.UpdatedAt, err = time.Parse("2006-01-02T15:04:05.999999999-07:00", updatedAt); err != nil {
			return nil, fmt.Errorf("could not parse the updated_at of a model weight directory row: %w", err)
		}
		if record.LastUsedAt, err = parseOptionalTimestamp(lastUsedAt); err != nil {
			return nil, fmt.Errorf("could not parse the last_used_at of the model weight directory row %s/%s: %w",
				record.Provider, record.ModelWeightsCacheKey, err)
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

// UpsertModelWeightDirectory records that this inference node tracks the
// model weight at <data>/model-weights/<provider>/<model_weights_cache_key>,
// refreshing the download job id and desired state revision. When
// auditRecord carries a prepared audit
// row, the directory row and the ledger row commit in ONE transaction — a
// tracked-directory addition without its audit record rolls back together
// (docs/architecture/audit-log.md, "Same transaction as the change"); nil means the
// caller records no audit row.
func (s *Store) UpsertModelWeightDirectory(
	ctx context.Context,
	provider string,
	modelWeightsCacheKey string,
	contentKind string,
	downloadJobID *string,
	desiredStateRevision uint64,
	auditRecord *audit.PreparedRecord,
) error {
	err := s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := upsertModelWeightDirectoryInTransaction(ctx, tx, provider, modelWeightsCacheKey, contentKind, downloadJobID, desiredStateRevision); err != nil {
			return err
		}
		if auditRecord != nil {
			return s.AppendAuditRecordInTransaction(ctx, tx, *auditRecord)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf(
			"could not record the model weight directory %s/%s in %s: %w",
			provider, modelWeightsCacheKey, s.databasePath, err,
		)
	}
	return nil
}

// upsertModelWeightDirectoryInTransaction is the upsert's statement over a
// caller's transaction.
func upsertModelWeightDirectoryInTransaction(
	ctx context.Context,
	tx *sql.Tx,
	provider string,
	modelWeightsCacheKey string,
	contentKind string,
	downloadJobID *string,
	desiredStateRevision uint64,
) error {
	// The timestamp must be the one spelling every persisted timestamp gets
	// so comparisons hold.
	now, err := utcISOFormat(time.Now().UTC(), "updated_at")
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO model_weight_directories (
			provider, model_weights_cache_key, content_kind, download_job_id, desired_state_revision,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider, model_weights_cache_key) DO UPDATE SET
			content_kind = excluded.content_kind,
			download_job_id = excluded.download_job_id,
			desired_state_revision = excluded.desired_state_revision,
			updated_at = excluded.updated_at`,
		provider, modelWeightsCacheKey, contentKind, downloadJobID, desiredStateRevision, now, now,
	); err != nil {
		return err
	}
	return nil
}

// DeleteModelWeightDirectory forgets one tracked directory. When
// auditRecord carries a prepared audit row, the forget and the ledger row
// commit in ONE transaction — a removal without its audit record rolls
// back together (docs/architecture/audit-log.md, "Same transaction as the change").
func (s *Store) DeleteModelWeightDirectory(
	ctx context.Context,
	provider string,
	modelWeightsCacheKey string,
	auditRecord *audit.PreparedRecord,
) error {
	err := s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(
			ctx,
			"DELETE FROM model_weight_directories WHERE provider = ? AND model_weights_cache_key = ?",
			provider, modelWeightsCacheKey,
		); err != nil {
			return err
		}
		if auditRecord != nil {
			return s.AppendAuditRecordInTransaction(ctx, tx, *auditRecord)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf(
			"could forget the model weight directory %s/%s in %s: %w",
			provider, modelWeightsCacheKey, s.databasePath, err,
		)
	}
	return nil
}

var _ = sql.ErrNoRows
