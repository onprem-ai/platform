// The cached file set directory setting: the one row that says where this
// inference node keeps its model weights when an operator moved them away
// from the default under the data directory.

package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
)

// CachedFileSetDirectory returns the persisted cached file set directory, or
// "" when none was ever set (the node then uses its default).
func (s *Store) CachedFileSetDirectory(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var directory string
	err := s.db.QueryRowContext(ctx,
		"SELECT cached_file_set_directory FROM cached_file_set_directory_setting WHERE singleton_key = 1",
	).Scan(&directory)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not read the cached file set directory setting from %s: %w", s.databasePath, err)
	}
	return directory, nil
}

// SetCachedFileSetDirectory persists the cached file set directory. When
// auditRecord carries a prepared row, the setting and its ledger row commit
// in one transaction.
func (s *Store) SetCachedFileSetDirectory(ctx context.Context, directory string, auditRecord *audit.PreparedRecord) error {
	now, err := utcISOFormat(time.Now().UTC(), "changed_at")
	if err != nil {
		return err
	}
	err = s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO cached_file_set_directory_setting (singleton_key, cached_file_set_directory, changed_at)
			VALUES (1, ?, ?)
			ON CONFLICT (singleton_key) DO UPDATE SET
				cached_file_set_directory = excluded.cached_file_set_directory,
				changed_at = excluded.changed_at`,
			directory, now,
		); err != nil {
			return err
		}
		if auditRecord != nil {
			return s.AppendAuditRecordInTransaction(ctx, tx, *auditRecord)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("could not record the cached file set directory %s in %s: %w", directory, s.databasePath, err)
	}
	return nil
}
