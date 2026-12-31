// The model-image persistence: the rows the image reconciler tracks in the
// inference-node database.

package state

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// ModelImageRow is one row of model_images.
type ModelImageRow struct {
	ModelImageID   string
	ImageReference string
	// ExpectedDigest is what the control plane asked for: a digest, or ""
	// for an image it names by tag only.
	ExpectedDigest string
	// ResolvedDigest is the digest a tag-only image resolved to at this
	// node's first pull; "" (NULL in the table) until then, and always ""
	// for a pinned image.
	ResolvedDigest       string
	DesiredStateRevision int64
	CreatedAt            time.Time
	UpdatedAt            time.Time
	// LastUsedAt is when a replica that ran it was last released; nil when
	// none has been since this was recorded. UpsertModelImage leaves it as
	// it is.
	LastUsedAt *time.Time
}

// UpsertModelImage inserts or updates one model-image row.
func (s *Store) UpsertModelImage(ctx context.Context, row ModelImageRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	createdAt, err := utcISOFormat(row.CreatedAt, "created_at")
	if err != nil {
		return err
	}
	updatedAt, err := utcISOFormat(row.UpdatedAt, "updated_at")
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO model_images (
			model_image_id, image_reference, expected_digest, resolved_digest,
			desired_state_revision, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(model_image_id) DO UPDATE SET
			image_reference = excluded.image_reference,
			expected_digest = excluded.expected_digest,
			resolved_digest = excluded.resolved_digest,
			desired_state_revision = excluded.desired_state_revision,
			updated_at = excluded.updated_at
	`, row.ModelImageID, row.ImageReference, row.ExpectedDigest, nullableText(row.ResolvedDigest),
		row.DesiredStateRevision, createdAt, updatedAt)
	if err != nil {
		return fmt.Errorf("could not upsert the model image: %w", err)
	}
	return nil
}

// ListModelImages returns every model-image row, ordered by id.
func (s *Store) ListModelImages(ctx context.Context) ([]ModelImageRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	rows, err := s.db.QueryContext(ctx, `
		SELECT model_image_id, image_reference, expected_digest, resolved_digest,
			desired_state_revision, created_at, updated_at, last_used_at
		FROM model_images
		ORDER BY model_image_id
	`)
	if err != nil {
		return nil, fmt.Errorf("could not list the model images: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var result []ModelImageRow
	for rows.Next() {
		var row ModelImageRow
		var createdAt, updatedAt string
		var resolvedDigest, lastUsedAt sql.NullString
		if err := rows.Scan(
			&row.ModelImageID, &row.ImageReference, &row.ExpectedDigest, &resolvedDigest,
			&row.DesiredStateRevision, &createdAt, &updatedAt, &lastUsedAt,
		); err != nil {
			return nil, fmt.Errorf("could not read a model image row: %w", err)
		}
		row.ResolvedDigest = resolvedDigest.String
		if row.CreatedAt, err = time.Parse("2006-01-02T15:04:05.000000-07:00", createdAt); err != nil {
			return nil, fmt.Errorf("could not read the model image row's created_at %q: %w", createdAt, err)
		}
		if row.UpdatedAt, err = time.Parse("2006-01-02T15:04:05.000000-07:00", updatedAt); err != nil {
			return nil, fmt.Errorf("could not read the model image row's updated_at %q: %w", updatedAt, err)
		}
		if row.LastUsedAt, err = parseOptionalTimestamp(lastUsedAt); err != nil {
			return nil, fmt.Errorf("could not read the model image row %s's last_used_at: %w", row.ModelImageID, err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not finish listing the model images: %w", err)
	}
	return result, nil
}

// DeleteModelImage removes one model-image row.
func (s *Store) DeleteModelImage(ctx context.Context, modelImageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The single-writer contract state.go documents: one connection, every
	// access serialized. These methods once bypassed the mutex, so a write
	// could execute inside another writer's open transaction.

	_, err := s.db.ExecContext(ctx, `
		DELETE FROM model_images WHERE model_image_id = ?
	`, modelImageID)
	if err != nil {
		return fmt.Errorf("could not delete the model image: %w", err)
	}
	return nil
}

// nullableText stores "" as NULL: a value that is not there yet is absent,
// never an empty string standing in for it.
func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}
