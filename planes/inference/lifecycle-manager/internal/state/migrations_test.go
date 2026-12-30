package state

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// releaseBaselineDatabase creates a database exactly as release 4.4.0 left
// it: the baseline schema at baselineSchemaVersion, without the steps that
// came after, carrying one model image row the next step must keep.
func releaseBaselineDatabase(t *testing.T, databasePath string) {
	t.Helper()
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	if err := store.createBaselineSchema(ctx); err != nil {
		t.Fatalf("creating the baseline schema: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO model_images (model_image_id, image_reference, expected_digest, desired_state_revision, created_at, updated_at)
			VALUES ('___probe___image', 'registry.___probe___.invalid/engine:1', '', 1,
			'2026-10-11T09:00:00.000000+00:00', '2026-10-11T09:00:00.000000+00:00')`); err != nil {
		t.Fatalf("seeding the baseline database: %v", err)
	}
}

func appliedSteps(t *testing.T, store *Store) []string {
	t.Helper()
	steps := []string{}
	store.ObserveMigrations(func(step string, err error) {
		steps = append(steps, step)
	})
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	return steps
}

// TestANewDatabaseStartsAtTheBaselineAndReachesTheCurrentSchema: a new
// database is created at the baseline and passes through every later step,
// so it holds the same shape an upgraded one does.
func TestANewDatabaseStartsAtTheBaselineAndReachesTheCurrentSchema(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	steps := appliedSteps(t, store)
	if strings.Join(steps, ",") != "model-image-resolved-digest,model-weights-cache-key,node-maintenance,cached-file-set-content-kind,cached-file-set-directory,cached-fileset-and-model-image-last-used-at" {
		t.Fatalf("the applied migrations = %q, want every step after the baseline", steps)
	}
	version, err := store.userVersion(ctx)
	if err != nil || version != schemaVersion {
		t.Fatalf("the schema version = %d (err=%v), want %d", version, err, schemaVersion)
	}
	var resolvedDigestColumns int
	if err := store.db.QueryRowContext(ctx,
		"SELECT count(*) FROM pragma_table_info('model_images') WHERE name = 'resolved_digest'",
	).Scan(&resolvedDigestColumns); err != nil || resolvedDigestColumns != 1 {
		t.Fatalf("model_images.resolved_digest columns = %d (err %v), want one", resolvedDigestColumns, err)
	}
	if again := appliedSteps(t, store); len(again) != 0 {
		t.Fatalf("a current database re-migrated: %q", again)
	}
}

// TestADatabaseFromTheBaselineReleaseContinuesWithTheNextStep: a database
// release 4.4.0 left continues with the step after the baseline, and its
// rows survive.
func TestADatabaseFromTheBaselineReleaseContinuesWithTheNextStep(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")
	releaseBaselineDatabase(t, databasePath)

	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	steps := appliedSteps(t, store)
	if strings.Join(steps, ",") != "model-image-resolved-digest,model-weights-cache-key,node-maintenance,cached-file-set-content-kind,cached-file-set-directory,cached-fileset-and-model-image-last-used-at" {
		t.Fatalf("the applied migrations = %q, want every step after the baseline", steps)
	}
	images, err := store.ListModelImages(context.Background())
	if err != nil || len(images) != 1 || images[0].ModelImageID != "___probe___image" || images[0].ResolvedDigest != "" {
		t.Fatalf("the baseline rows after the migration = %+v (err %v), want the one row kept, unresolved", images, err)
	}
	if !SnapshotExists(databasePath) {
		t.Fatal("the pre-migration snapshot is absent")
	}
}

// TestADatabaseBelowTheBaselineIsRefusedUnchanged: a database a release
// before 4.4.0 wrote is refused with the reinstall, and left as it was.
func TestADatabaseBelowTheBaselineIsRefusedUnchanged(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, statement := range []string{
		`CREATE TABLE inference_node_identity (
			singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
			inference_node_id TEXT NOT NULL UNIQUE
		)`,
		`PRAGMA user_version = 2`,
	} {
		if _, err := store.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	_, err = store.Initialize(ctx, "", nil)
	if err == nil {
		t.Fatal("Initialize() over a database below the baseline succeeded, want it refused")
	}
	for _, want := range []string{"schema version 2", "release 4.4.0 or later", "onprem-ai-node uninstall --remove-data", "Add Inference Node"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal %q lacks %q", err, want)
		}
	}
	version, err := store.userVersion(ctx)
	if err != nil || version != 2 {
		t.Fatalf("the refused database's schema version = %d (err %v), want it unchanged at 2", version, err)
	}
	if SnapshotExists(databasePath) {
		t.Fatal("a refused database was snapshotted; nothing should have been written")
	}
	_ = store.Close()
}

func TestTheMigrationSnapshotsOnceAndKeepsExactlyOne(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")
	releaseBaselineDatabase(t, databasePath)

	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatal(err)
	}
	if !SnapshotExists(databasePath) {
		t.Fatal("the pre-migration snapshot is absent")
	}
	// A second database in the same directory carries its own snapshot:
	// retention is per database, and both exist for their own restores.
	other := filepath.Join(filepath.Dir(databasePath), "other.sqlite")
	releaseBaselineDatabase(t, other)
	otherStore, err := Open(other)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otherStore.Close() }()
	if _, err := otherStore.Initialize(context.Background(), "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatal(err)
	}
	if !SnapshotExists(other) {
		t.Fatal("the second database's snapshot is absent")
	}
}

func TestRestoreSnapshotRestoresTheDatabaseAndDiscardsStaleWAL(t *testing.T) {
	dir := t.TempDir()
	databasePath := filepath.Join(dir, "node.sqlite")
	releaseBaselineDatabase(t, databasePath)
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	// A stale WAL beside the database would corrupt a naive restore.
	if err := writeStaleWAL(databasePath); err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreSnapshot(databasePath)
	if err != nil || !restored {
		t.Fatalf("RestoreSnapshot() = %v, %v; want restored", restored, err)
	}
	if _, err := os.Stat(databasePath + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("the stale WAL survived the restoration")
	}
	// The restored database opens at the version it was snapshotted at and
	// carries its rows.
	restoredStore, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restoredStore.Close() }()
	ctx := context.Background()
	version, err := restoredStore.userVersion(ctx)
	if err != nil || version != baselineSchemaVersion {
		t.Fatalf("the restored database's schema version = %d (err=%v), want %d", version, err, baselineSchemaVersion)
	}
	var rows int
	if err := restoredStore.db.QueryRowContext(ctx,
		"SELECT count(*) FROM model_images").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("the restored database's rows = %d (err=%v), want the one it snapshotted", rows, err)
	}
}

// newerReleaseDatabase is a database a newer release migrated, with the snapshot it
// took first, and events the newer release appended after it.
func newerReleaseDatabase(t *testing.T) string {
	t.Helper()
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	ctx := t.Context()
	if _, err := store.Initialize(ctx, "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatal(err)
	}
	if err := store.snapshotBeforeMigration(ctx, schemaVersion); err != nil {
		t.Fatal(err)
	}
	for _, eventID := range []string{"event-1", "event-2"} {
		if _, err := store.AppendNodeEvent(ctx, eventID, "software-update", []byte("___probe___"), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return databasePath
}

func setUserVersion(t *testing.T, databasePath string, version int) {
	t.Helper()
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.db.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		t.Fatal(err)
	}
}

// TestADatabaseANewerReleaseMigratedIsRestored: the release that takes over after
// a rollback cannot run on the newer schema. Its events number on above the
// newer release's, whose numbers the control plane may hold.
func TestADatabaseANewerReleaseMigratedIsRestored(t *testing.T) {
	databasePath := newerReleaseDatabase(t)
	setUserVersion(t, databasePath, schemaVersion+1)
	if restored, err := RestoreFromNewerRelease(t.Context(), databasePath); err != nil || !restored {
		t.Fatalf("RestoreFromNewerRelease() = %v, %v; want restored", restored, err)
	}
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if version, err := store.userVersion(t.Context()); err != nil || version != schemaVersion {
		t.Fatalf("schema version = %d (%v), want %d", version, err, schemaVersion)
	}
	sequence, err := store.AppendNodeEvent(t.Context(), "event-3", "software-update", []byte("___probe___"), time.Now())
	if err != nil || sequence != 3 {
		t.Fatalf("the next event got %d (%v), want 3, above the replaced database's events", sequence, err)
	}
}

// TestADatabaseOfThisReleaseIsNeverReplaced: the snapshot of an earlier, healthy
// update still lies beside the database; restoring it would lose everything since.
func TestADatabaseOfThisReleaseIsNeverReplaced(t *testing.T) {
	databasePath := newerReleaseDatabase(t)
	if restored, err := RestoreFromNewerRelease(t.Context(), databasePath); err != nil || restored {
		t.Fatalf("RestoreFromNewerRelease() = %v, %v; want nothing restored", restored, err)
	}
	if !SnapshotExists(databasePath) {
		t.Fatal("the snapshot was used")
	}
}

func writeStaleWAL(databasePath string) error {
	return os.WriteFile(databasePath+"-wal", []byte("stale write-ahead log"), 0o600)
}

// TestAFreshDatabaseMigratesBesideAnExistingSnapshot: a database deleted
// and recreated at the same path in a data directory that still holds the
// previous database's pre-migration snapshot must boot -- VACUUM INTO
// refuses to overwrite, so the snapshot name carries a creation stamp, the
// fresh database writes its own snapshot, and the eviction removes the
// previous one. Found live: the dev node's identity reset beside a
// retained snapshot refused every boot.
func TestAFreshDatabaseMigratesBesideAnExistingSnapshot(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")

	// The first life: a baseline database migrates and leaves its snapshot.
	releaseBaselineDatabase(t, databasePath)
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if !SnapshotExists(databasePath) {
		t.Fatal("the first database's snapshot is absent before the reset")
	}

	// The database is deleted and recreated at the same path, exactly like
	// an operator resetting a node's identity in a kept data directory.
	if err := os.Remove(databasePath); err != nil {
		t.Fatal(err)
	}
	fresh, err := Open(databasePath)
	if err != nil {
		t.Fatalf("Open() on a fresh database beside the retained snapshot: %v", err)
	}
	defer func() { _ = fresh.Close() }()
	if _, err := fresh.Initialize(context.Background(), "", []string{"127.0.0.1:8451"}); err != nil {
		t.Fatalf("Initialize() on the fresh database: %v", err)
	}

	// Retention stays exactly one for this database: the fresh snapshot
	// replaced the previous database's.
	snapshots, err := filepath.Glob(filepath.Join(
		filepath.Dir(databasePath), "state-backups",
		"pre-migration-"+filepath.Base(databasePath)+"-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 1 {
		t.Fatalf("snapshots for the database = %v, want exactly one (the fresh database's)", snapshots)
	}
}

// TestATrackedModelWeightKeepsItsRowAcrossTheCacheKeyStep: the column a
// tracked model weight directory is named by becomes model_weights_cache_key,
// and its value survives the step.
func TestATrackedModelWeightKeepsItsRowAcrossTheCacheKeyStep(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")
	releaseBaselineDatabase(t, databasePath)
	seed, err := sql.Open("sqlite", "file:"+databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.ExecContext(context.Background(), `INSERT INTO model_weight_directories
		(provider, model_weight_id, download_job_id, desired_state_revision, created_at, updated_at)
		VALUES ('onprem-ai', '___probe___org--Model--model', NULL, 7, '2026-11-01T00:00:00+00:00', '2026-11-01T00:00:00+00:00')`); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	appliedSteps(t, store)
	records, err := store.ListModelWeightDirectories(context.Background())
	if err != nil || len(records) != 1 || records[0].ModelWeightsCacheKey != "___probe___org--Model--model" {
		t.Fatalf("records = %+v (err %v), want the tracked row kept under its key", records, err)
	}
}

func TestATrackedDirectoryOfAnEarlierReleaseHoldsModelWeights(t *testing.T) {
	// Every directory tracked before the content kind existed is model
	// weights: an earlier release tracked nothing else.
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")
	releaseBaselineDatabase(t, databasePath)
	seed, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.ExecContext(context.Background(), `INSERT INTO model_weight_directories
		(provider, model_weight_id, download_job_id, desired_state_revision, created_at, updated_at)
		VALUES ('onprem-ai', 'org--repo', NULL, 3, '2026-10-11T09:00:00.000000+00:00', '2026-10-11T09:00:00.000000+00:00')`); err != nil {
		t.Fatal(err)
	}
	_ = seed.Close()

	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	appliedSteps(t, store)
	records, err := store.ListModelWeightDirectories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].ModelWeightsCacheKey != "org--repo" || records[0].ContentKind != "CONTENT_KIND_MODEL_WEIGHTS" {
		t.Fatalf("records after the migration = %+v, want the one directory kept as model weights", records)
	}
}

// TestADatabaseFromRelease540TakesOnlyTheCachedFileSetSteps: release 5.4.0
// left schema version 6 (its last step is node-maintenance); this release
// applies only the steps after it, and a node's maintenance survives.
func TestADatabaseFromRelease540TakesOnlyTheCachedFileSetSteps(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")
	releaseBaselineDatabase(t, databasePath)
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Bring it to release 5.4.0's shape: every step up to node-maintenance.
	for index, step := range migrations[:3] {
		if err := store.applyInTransaction(ctx, step.statements, baselineSchemaVersion+index+1); err != nil {
			t.Fatalf("step %s: %v", step.name, err)
		}
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO node_maintenance (singleton_key, phase, reason, note, requester_kind, requester_value, changed_at)
			VALUES (1, 'in-maintenance', 'operator-requested', '___probe___', 'node-command-user', '___probe___', '2026-11-15T09:00:00Z')`); err != nil {
		t.Fatalf("seeding a maintenance: %v", err)
	}
	if version, err := store.userVersion(ctx); err != nil || version != 6 {
		t.Fatalf("release 5.4.0's schema version = %d (err %v), want 6", version, err)
	}
	_ = store.Close()

	store, err = Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if steps := appliedSteps(t, store); strings.Join(steps, ",") != "cached-file-set-content-kind,cached-file-set-directory,cached-fileset-and-model-image-last-used-at" {
		t.Fatalf("the applied migrations = %q, want the cached file set steps and the last-use step", steps)
	}
	record, err := store.Maintenance(ctx)
	if err != nil || record == nil || record.Phase != MaintenancePhaseIn {
		t.Fatalf("the node's maintenance after the migration = %+v (err %v)", record, err)
	}
}

// TestADatabaseFromRelease550KeepsTheOperatorsDirectory: release 5.5.0 left
// schema version 7 and an operator's directory in model_weights_directory_setting;
// the step renames the table and keeps the directory.
func TestADatabaseFromRelease550KeepsTheOperatorsDirectory(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "node.sqlite")
	releaseBaselineDatabase(t, databasePath)
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for index, step := range migrations[:4] {
		if err := store.applyInTransaction(ctx, step.statements, baselineSchemaVersion+index+1); err != nil {
			t.Fatalf("step %s: %v", step.name, err)
		}
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO model_weights_directory_setting (singleton_key, model_weights_directory, changed_at)
			VALUES (1, '/___probe___/weights', '2026-11-15T09:00:00Z')`); err != nil {
		t.Fatalf("seeding an operator's directory: %v", err)
	}
	_ = store.Close()

	store, err = Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if steps := appliedSteps(t, store); strings.Join(steps, ",") != "cached-file-set-directory,cached-fileset-and-model-image-last-used-at" {
		t.Fatalf("the applied migrations = %q, want the two steps after release 5.5.0", steps)
	}
	directory, err := store.CachedFileSetDirectory(ctx)
	if err != nil || directory != "/___probe___/weights" {
		t.Fatalf("the operator's directory after the migration = %q (err %v)", directory, err)
	}
}
