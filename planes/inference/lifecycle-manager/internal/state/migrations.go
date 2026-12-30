package state

// The inference node's schema migrations: forward-only, one transaction
// each, snapshot before the first step of a version that has them -- the
// audit-and-reporting proposal's database rules. A migration that fails
// leaves the database byte-identical (the transaction holds), the snapshot
// beside it is the survivor's restore point, and the boot record carries
// each step so a dying startup's evidence survives it.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// schemaVersion is the schema's version: PRAGMA user_version carries it, and
// every database reaches it through the ordered migrations below.
const schemaVersion = 9

// baselineSchemaVersion is the schema version release 4.4.0 left, the oldest
// inference node data this release continues: a new database is created at
// this version by baselineSchemaStatements (state.go), and a database below
// it is refused. The versions below the baseline were the steps that brought
// releases before 4.4.0 to it; a node on such a release is reinstalled, not
// upgraded, so their steps are not kept.
const baselineSchemaVersion = 3

// migration is one forward-only schema step: a name for the boot record and
// the ledger's human eye, and the statements that apply it -- executed in
// one transaction, so a failure leaves the database exactly as it was.
type migration struct {
	name       string
	statements []string
}

// migrations are the ordered steps from baselineSchemaVersion to
// schemaVersion: the step at index i takes a database from
// baselineSchemaVersion+i to baselineSchemaVersion+i+1.
var migrations = []migration{
	{
		// A model image the control plane names by tag only (its
		// expected_digest empty) is pinned by the node: the digest the tag
		// resolved to at the node's first pull, kept until the image is
		// removed, so every replica on this node runs the same image and a
		// restart never looks the tag up again. Two facts, two columns:
		// expected_digest is what the control plane asked for (empty for a
		// tag-only image), resolved_digest what this node pulled. NULL: not
		// resolved yet -- a pinned image never has one, its digest is the
		// expected one.
		name: "model-image-resolved-digest",
		statements: []string{
			`ALTER TABLE model_images ADD COLUMN resolved_digest TEXT`,
		},
	},
	{
		// The name a model weight's directory carries is its model weights
		// cache key, computed from its source; one concept, one name. The
		// rows keep their values: keys of an earlier naming rule are no
		// longer desired by a 5.0 control plane, so the reconciliation
		// removes them and their directories like any weight that left the
		// desired state.
		name: "model-weights-cache-key",
		statements: []string{
			`ALTER TABLE model_weight_directories RENAME COLUMN model_weight_id TO model_weights_cache_key`,
		},
	},
	{
		// The node's maintenance (docs/architecture/inference-node-maintenance.md):
		// the node owns it and keeps it across restarts. No row means the
		// node accepts work. requester_kind names who started it:
		// control-plane-request (requester_value is the request id),
		// node-command-user (the local user) or node-automatic (empty).
		name: "node-maintenance",
		statements: []string{
			`CREATE TABLE node_maintenance (
				singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
				phase TEXT NOT NULL CHECK (phase IN ('entering-maintenance', 'in-maintenance')),
				reason TEXT NOT NULL CHECK (reason IN ('operator-requested', 'software-update', 'machine-shutdown')),
				note TEXT NOT NULL,
				requester_kind TEXT NOT NULL CHECK (requester_kind IN ('control-plane-request', 'node-command-user', 'node-automatic')),
				requester_value TEXT NOT NULL,
				grace_period_ends_at TEXT,
				changed_at TEXT NOT NULL
			)`,
		},
	},
	{
		// A tracked directory is a cached file set, and what its files are
		// used for is its content kind (the contract's ContentKind, by
		// name). Every directory tracked before this step holds model
		// weights: an earlier release tracked nothing else.
		name: "cached-file-set-content-kind",
		statements: []string{
			`ALTER TABLE model_weight_directories ADD COLUMN content_kind TEXT NOT NULL DEFAULT 'CONTENT_KIND_MODEL_WEIGHTS'`,
		},
	},
	{
		// The directory an operator chose holds every cached file set, model
		// weights and benchmark files: the cached file set directory. No row
		// means the default, <data directory>/cached-file-sets.
		name: "cached-file-set-directory",
		statements: []string{
			`ALTER TABLE model_weights_directory_setting RENAME TO cached_file_set_directory_setting`,
			`ALTER TABLE cached_file_set_directory_setting RENAME COLUMN model_weights_directory TO cached_file_set_directory`,
		},
	}, {
		// When a replica last used a cached fileset or a model image: set
		// when a replica that mounted or ran it is released, so an operator
		// sees what has not been used for long. NULL: no replica has
		// released it since this column exists.
		name: "cached-fileset-and-model-image-last-used-at",
		statements: []string{
			`ALTER TABLE model_weight_directories ADD COLUMN last_used_at TEXT`,
			`ALTER TABLE model_images ADD COLUMN last_used_at TEXT`,
		},
	},
}

// MigrationObserver receives each migration step's result as it happens --
// the boot record's wiring, so a startup that dies mid-migration leaves its
// evidence on disk. Nil observes nothing.
type MigrationObserver func(step string, err error)

// migrate creates a new database at the baseline schema and applies every
// ordered step the database has not reached, each in one transaction,
// snapshotting once before the first step applies to an existing database.
// The version pragma rides the same transaction as the step it versions, so
// a failed step never advances the version. A database below the baseline is
// refused, unchanged.
func (s *Store) migrate(ctx context.Context, observe MigrationObserver) error {
	current, err := s.userVersion(ctx)
	if err != nil {
		return err
	}
	if current == 0 {
		empty, err := s.holdsNoTables(ctx)
		if err != nil {
			return err
		}
		if empty {
			if err := s.createBaselineSchema(ctx); err != nil {
				return err
			}
			current = baselineSchemaVersion
		}
	}
	if current < baselineSchemaVersion {
		return fmt.Errorf(
			"the inference-node database at %s has schema version %d, which a release before 4.4.0 wrote; "+
				"this release continues only a database from release 4.4.0 or later (schema version %d). "+
				"Uninstall this inference node with sudo onprem-ai-node uninstall --remove-data and install it "+
				"again with a new install command from Servers, Add Inference Node",
			s.databasePath, current, baselineSchemaVersion)
	}
	if current >= schemaVersion {
		return nil
	}
	if err := s.snapshotBeforeMigration(ctx, current); err != nil {
		return err
	}
	for index, step := range migrations {
		stepVersion := baselineSchemaVersion + index
		if stepVersion < current {
			continue
		}
		if observe != nil {
			observe(step.name, nil)
		}
		if err := s.applyInTransaction(ctx, step.statements, stepVersion+1); err != nil {
			err = fmt.Errorf(
				"could not apply the schema migration %s to the inference-node database at %s: %w",
				step.name, s.databasePath, err)
			if observe != nil {
				observe(step.name, err)
			}
			return err
		}
	}
	return nil
}

// createBaselineSchema creates a new database's tables at the baseline
// schema and stamps the baseline version, in one transaction.
func (s *Store) createBaselineSchema(ctx context.Context) error {
	if err := s.applyInTransaction(ctx, baselineSchemaStatements, baselineSchemaVersion); err != nil {
		return fmt.Errorf("could not initialize the inference-node database schema at %s: %w", s.databasePath, err)
	}
	return nil
}

// applyInTransaction runs the statements and sets the schema version to
// version in one transaction: all of it lands, or none of it.
func (s *Store) applyInTransaction(ctx context.Context, statements []string, version int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		return err
	}
	return tx.Commit()
}

// holdsNoTables reports whether the database is new: it holds no table of
// its own (SQLite's internal tables excluded).
func (s *Store) holdsNoTables(ctx context.Context) (bool, error) {
	var tables int
	if err := s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'",
	).Scan(&tables); err != nil {
		return false, fmt.Errorf("could not read the tables of the inference-node database at %s: %w", s.databasePath, err)
	}
	return tables == 0, nil
}

func (s *Store) userVersion(ctx context.Context) (int, error) {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("could not read the inference-node database's schema version at %s: %w", s.databasePath, err)
	}
	return version, nil
}

// stateBackupsDirectoryName is the directory, beside the database in the
// data directory, that holds the pre-migration snapshots.
const stateBackupsDirectoryName = "state-backups"

// snapshotPattern names the pre-migration snapshots: per database (its file
// name, so two databases in one data directory never collide), one per
// version step, the schema versions it carried the database from and to,
// and a creation stamp so a database starting fresh beside an older
// snapshot of the same version step never collides with it.
var snapshotPattern = regexp.MustCompile(`^pre-migration-.*-schema-[0-9]+-to-[0-9]+\.db$`)

// snapshotBeforeMigration writes one consistent copy of the database
// through SQLite's own backup path -- never a naive file copy beside a live
// WAL -- before the first migration step of this startup runs. Retention is
// exactly one: the new snapshot is written first and the older ones removed
// second, so an interrupted eviction leaves two (harmless; the next
// migration evicts) rather than zero.
func (s *Store) snapshotBeforeMigration(ctx context.Context, fromVersion int) error {
	// The snapshots live in the data directory beside the database, and
	// every file operation goes through an os.Root on that directory: a
	// name a symbolic link or a ".." would carry outside it is refused by
	// the kernel-backed root, not by string checks.
	dataDirectory := filepath.Dir(s.databasePath)
	backupsDir := filepath.Join(dataDirectory, stateBackupsDirectoryName)
	root, err := os.OpenRoot(dataDirectory)
	if err != nil {
		return fmt.Errorf("could not open the data directory at %s to snapshot the database: %w", dataDirectory, err)
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll(stateBackupsDirectoryName, 0o750); err != nil {
		return fmt.Errorf("could not create the state-backups directory at %s: %w", backupsDir, err)
	}
	// The creation stamp makes the write collide with nothing: a fresh
	// database starting at the same version step in a directory that still
	// holds the previous database's snapshot writes its own snapshot first
	// (VACUUM INTO refuses to overwrite, so a colliding name would fail the
	// boot), and the eviction below removes the older one second -- the
	// write-first order the retention rule exists for.
	snapshotName := fmt.Sprintf(
		"pre-migration-%s-%d-schema-%d-to-%d.db",
		filepath.Base(s.databasePath), time.Now().UnixNano(), fromVersion, schemaVersion)
	snapshotPath := filepath.Join(backupsDir, snapshotName)
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", snapshotPath); err != nil {
		return fmt.Errorf(
			"could not snapshot the inference-node database at %s before migrating its schema: %w",
			s.databasePath, err)
	}
	existing, err := fs.Glob(root.FS(), stateBackupsDirectoryName+"/pre-migration-*")
	if err != nil {
		return nil //nolint:nilerr // an unreadable backups directory must not block the migration; the snapshot this run needs is already written
	}
	sort.Strings(existing)
	for _, old := range existing {
		name := path.Base(old)
		if name == snapshotName || !snapshotPattern.MatchString(name) {
			continue
		}
		// Retention is exactly one per database: this database's older
		// snapshots go, another database's snapshots (their own restore
		// points) stay.
		if !strings.HasPrefix(name, "pre-migration-"+filepath.Base(s.databasePath)+"-") {
			continue
		}
		// A snapshot that cannot be evicted leaves two on disk, which the
		// retention rule accepts (the next migration evicts it); it never
		// blocks the migration this snapshot protects.
		_ = root.Remove(old)
	}
	return nil
}

// RestoreSnapshot restores the database file from the newest pre-migration
// snapshot, discarding any stale WAL and SHM beside it -- a snapshot
// restored into a live WAL is a corrupted view. The caller runs this before
// opening the store, on the rollback path a failed migration's update left
// behind; it reports whether a snapshot existed to restore.
func RestoreSnapshot(databasePath string) (bool, error) {
	backupsDir := filepath.Join(filepath.Dir(databasePath), "state-backups")
	existing, err := filepath.Glob(filepath.Join(
		backupsDir, "pre-migration-"+filepath.Base(databasePath)+"-*.db"))
	if err != nil || len(existing) == 0 {
		return false, nil //nolint:nilerr // an unreadable backups directory is honestly no snapshot to restore; the caller proceeds on the database it has
	}
	sort.Strings(existing)
	newest := existing[len(existing)-1]
	// The snapshot is a standalone database file: it restores by replacing
	// the database, never by merging into it.
	if err := os.Remove(databasePath); err != nil && !os.IsNotExist(err) {
		return true, fmt.Errorf("could not move the inference-node database aside for restoration: %w", err)
	}
	if err := os.Rename(newest, databasePath); err != nil {
		return true, fmt.Errorf("could not restore the inference-node database from %s: %w", newest, err)
	}
	_ = os.Remove(databasePath + "-wal")
	_ = os.Remove(databasePath + "-shm")
	return true, nil
}

// SnapshotExists says whether a pre-migration snapshot sits beside the
// database -- the survivor's signal that the release it rolled back from
// migrated the schema.
func SnapshotExists(databasePath string) bool {
	existing, err := filepath.Glob(filepath.Join(
		filepath.Dir(databasePath), "state-backups",
		"pre-migration-"+filepath.Base(databasePath)+"-*.db"))
	return err == nil && len(existing) > 0
}

// RestoreFromNewerRelease restores the pre-migration snapshot over a database a
// newer release migrated, for the release that takes over after a rollback, before
// it opens the database: this release does not know the newer schema. A database
// this release can run on is left alone, so the snapshot of an earlier, healthy
// update never replaces what the node recorded since. The events of the restored
// database number on above the replaced one's, whose numbers the control plane may
// hold. It answers whether it restored.
func RestoreFromNewerRelease(ctx context.Context, databasePath string) (bool, error) {
	if _, err := os.Stat(databasePath); err != nil || !SnapshotExists(databasePath) {
		return false, nil //nolint:nilerr // no database, or no snapshot: nothing to restore; opening the database reports its own failure
	}
	replaced, err := Open(databasePath)
	if err != nil {
		return false, err
	}
	version, err := replaced.userVersion(ctx)
	if err != nil || version <= schemaVersion {
		return false, errors.Join(err, replaced.Close())
	}
	highestAppended, countersError := replaced.highestAppendedEventSequences(ctx)
	if err := replaced.Close(); err != nil {
		return false, err
	}
	restored, err := RestoreSnapshot(databasePath)
	if err != nil || !restored {
		return restored, err
	}
	if countersError != nil {
		return true, fmt.Errorf("restored the database, but could not read how far the replaced one numbered its events: %w", countersError)
	}
	store, err := Open(databasePath)
	if err != nil {
		return true, err
	}
	defer func() { _ = store.Close() }()
	for payloadKind, sequence := range highestAppended {
		if _, err := store.db.ExecContext(ctx,
			`UPDATE node_event_streams
			SET highest_appended_event_sequence = max(highest_appended_event_sequence, ?)
			WHERE payload_kind = ?`, sequence, payloadKind); err != nil {
			return true, fmt.Errorf("restored the database, but could not number its %s events on: %w", payloadKind, err)
		}
	}
	return true, nil
}

// highestAppendedEventSequences is how far each event stream numbered its events.
func (s *Store) highestAppendedEventSequences(ctx context.Context) (map[string]int64, error) {
	streams, err := s.NodeEventStreamStatistics(ctx)
	if err != nil {
		return nil, err
	}
	highest := make(map[string]int64, len(streams))
	for _, stream := range streams {
		if highest[stream.PayloadKind], err = s.HighestAppendedNodeEventSequence(ctx, stream.PayloadKind); err != nil {
			return nil, err
		}
	}
	return highest, nil
}
