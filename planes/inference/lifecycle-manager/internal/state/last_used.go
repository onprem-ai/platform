// When a replica last used a cached fileset or a model image.

package state

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// CachedFilesetKey names one tracked cached fileset: its provider directory
// and its model weights cache key.
type CachedFilesetKey struct {
	Provider             string
	ModelWeightsCacheKey string
}

// RecordLastUsed records that a replica using these cached filesets and model
// images was released at usedAt. A fileset or image the node no longer tracks
// is skipped: it has no row to carry the time.
func (s *Store) RecordLastUsed(
	ctx context.Context,
	cachedFilesets []CachedFilesetKey,
	modelImageIDs []string,
	usedAt time.Time,
) error {
	at, err := utcISOFormat(usedAt, "last_used_at")
	if err != nil {
		return err
	}
	err = s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, key := range cachedFilesets {
			if _, err := tx.ExecContext(ctx,
				`UPDATE model_weight_directories SET last_used_at = ?
				WHERE provider = ? AND model_weights_cache_key = ?`,
				at, key.Provider, key.ModelWeightsCacheKey,
			); err != nil {
				return fmt.Errorf("cached fileset %s/%s: %w", key.Provider, key.ModelWeightsCacheKey, err)
			}
		}
		for _, modelImageID := range modelImageIDs {
			if _, err := tx.ExecContext(ctx,
				`UPDATE model_images SET last_used_at = ? WHERE model_image_id = ?`,
				at, modelImageID,
			); err != nil {
				return fmt.Errorf("model image %s: %w", modelImageID, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("could not record the last use of a replica's cached filesets and model images in %s: %w",
			s.databasePath, err)
	}
	return nil
}

// parseOptionalTimestamp reads a timestamp column that may be NULL, in the
// spelling utcISOFormat writes.
func parseOptionalTimestamp(value sql.NullString) (*time.Time, error) {
	if !value.Valid {
		return nil, nil
	}
	parsed, err := time.Parse("2006-01-02T15:04:05.000000-07:00", value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}
