// Package state owns the inference node's authoritative SQLite database. The
// schema, identity semantics, and endpoint bookkeeping are pinned by tests,
// including fixtures a 4.4.0 node wrote: a node upgrade opens and continues
// the database the previous version left.
package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
	// The pure-Go SQLite driver, registered for database/sql. Pure Go keeps
	// cross-platform packaging free of a cgo toolchain.
	_ "modernc.org/sqlite"
)

// SQLite's busy timeout is per-connection, so busyTimeoutMilliseconds is
// applied on every connection this package opens.
const busyTimeoutMilliseconds = 5000

// baselineSchemaStatements create the baseline schema (schema version
// baselineSchemaVersion, the schema release 4.4.0 left), statement by
// statement, including the comments that explain a column's contract. They
// run once, on a new database, in the transaction that stamps the baseline
// version; the ordered migrations in migrations.go take it from there.
var baselineSchemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS inference_node_identity (
		singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
		inference_node_id TEXT NOT NULL UNIQUE
	)`,
	`CREATE TABLE IF NOT EXISTS control_plane_endpoints (
		control_plane_address TEXT PRIMARY KEY,
		control_plane_node_id TEXT,
		endpoint_source TEXT NOT NULL CHECK (
			endpoint_source IN ('bootstrap', 'discovered')
		),
		topology_revision INTEGER,
		enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
		last_successful_connection_at TEXT,
		last_connection_error TEXT
	)`,
	// The baseline schema of release 4.4.0, as it was written then: the step
	// "cached-file-set-directory" renames this table and its column.
	`CREATE TABLE IF NOT EXISTS model_weights_directory_setting (
		singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
		model_weights_directory TEXT NOT NULL,
		changed_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS accepted_control_plane_topology (
		singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
		topology_revision INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS accepted_desired_state (
		singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
		desired_state_revision INTEGER NOT NULL,
		desired_state_protobuf BLOB NOT NULL,
		desired_state_fingerprint TEXT,
		accepted_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS hardware_inventory (
		singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
		schema_version INTEGER NOT NULL,
		inventory_json TEXT NOT NULL,
		observed_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS compute_device_identities (
		evidence_hash TEXT PRIMARY KEY,
		compute_device_id TEXT NOT NULL UNIQUE,
		provider TEXT NOT NULL,
		evidence_kind TEXT NOT NULL CHECK (
			evidence_kind IN ('provider-device-id', 'pci-address', 'fingerprint')
		),
		first_observed_at TEXT NOT NULL,
		last_observed_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS model_weight_directories (
		provider TEXT NOT NULL,
		model_weight_id TEXT NOT NULL,
		download_job_id TEXT,
		desired_state_revision INTEGER NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (provider, model_weight_id)
	)`,
	`CREATE TABLE IF NOT EXISTS model_images (
		model_image_id TEXT PRIMARY KEY,
		image_reference TEXT NOT NULL,
		-- expected_digest: '' for an image the control plane names by tag
		-- only. resolved_digest is added by the model-image-resolved-digest
		-- migration, which every database passes through.
		expected_digest TEXT NOT NULL,
		desired_state_revision INTEGER NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS inference_service_replicas (
		inference_service_replica_id TEXT PRIMARY KEY,
		inference_service_id TEXT NOT NULL,
		spec_fingerprint TEXT NOT NULL,
		desired_state_revision INTEGER NOT NULL,
		gpu_uuids TEXT NOT NULL,
		port_allocations TEXT NOT NULL,
		network_id TEXT,
		phase TEXT NOT NULL,
		-- engine_pid: 0 is the written-down decision for "this replica has
		-- no engine process" (direct-process replicas before launch, adopted
		-- replicas before their first observation, container replicas
		-- always). NOT NULL DEFAULT 0 was chosen over a nullable column so
		-- every reader could treat the field as an integer without a nil
		-- case; the trade is that 0 must never be a REAL pid (pid 0 is the
		-- scheduler's swapper, never a user process, so the two can never
		-- collide). A nullable migration remains the deeper fix if the
		-- sentinel is ever unwanted; it is a schema migration on existing
		-- nodes' databases, deliberately not taken now.
		-- engine_start_ticks: the engine process's start identity beside its
		-- pid. Root's uninstall and wipe signal a recorded pid only while the
		-- process holding it started at the recorded moment, so a pid the
		-- kernel handed to another process after the engine died is never
		-- signalled. 0 means not recorded (a platform without /proc), and the
		-- stop falls back to the ownership checks alone.
		engine_pid INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		engine_start_ticks INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS inference_service_replica_containers (
		inference_service_replica_id TEXT NOT NULL
			REFERENCES inference_service_replicas(inference_service_replica_id)
			ON DELETE CASCADE,
		container_name TEXT NOT NULL,
		container_id TEXT NOT NULL,
		start_order INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (inference_service_replica_id, container_name)
	)`,
	// The node's durable event streams: one row per stream, one stream per
	// payload kind. Each stream numbers its own events, so one stream never
	// holds up another. `highest_appended_event_sequence` is the stream's
	// high-water mark (it never lowers, whatever retention deletes);
	// `highest_discarded_event_sequence` is the highest sequence retention
	// ever deleted, so a consumer resuming below it is told about the gap
	// rather than handed a silent hole.
	`CREATE TABLE IF NOT EXISTS node_event_streams (
		payload_kind TEXT PRIMARY KEY CHECK (
			payload_kind IN ('inference-service-replica-event', 'error-report', 'software-update')
		),
		highest_appended_event_sequence INTEGER NOT NULL DEFAULT 0,
		highest_discarded_event_sequence INTEGER NOT NULL DEFAULT 0
	)`,
	`INSERT OR IGNORE INTO node_event_streams (payload_kind) VALUES
		('inference-service-replica-event'), ('error-report'), ('software-update')`,
	// `payload_kind` names which branch of NodeEvent.payload the blob holds
	// and which stream the event belongs to; `event_sequence` is its place
	// in that stream. `occurred_at` repeats the timestamp inside
	// `node_event_protobuf` so an operator reading this database with
	// sqlite3 can follow the stream without decoding protobuf;
	// `appended_at` is when this node queued the event (a resent error
	// report keeps its old occurred_at), which is what the undelivered age
	// measures. A set-aside event is one that can never be delivered: it
	// stays here with its reason for inspection and is never sent again.
	`CREATE TABLE IF NOT EXISTS node_events (
		payload_kind TEXT NOT NULL CHECK (
			payload_kind IN ('inference-service-replica-event', 'error-report', 'software-update')
		),
		event_sequence INTEGER NOT NULL CHECK (event_sequence > 0),
		event_id TEXT NOT NULL UNIQUE,
		node_event_protobuf BLOB NOT NULL,
		occurred_at TEXT NOT NULL,
		appended_at TEXT NOT NULL,
		acknowledged INTEGER NOT NULL CHECK (acknowledged IN (0, 1)) DEFAULT 0,
		set_aside_at TEXT,
		set_aside_reason TEXT,
		PRIMARY KEY (payload_kind, event_sequence)
	)`,
	`CREATE INDEX IF NOT EXISTS node_events_delivery_idx
		ON node_events (payload_kind, acknowledged, event_sequence)`,
	`CREATE TABLE IF NOT EXISTS error_reports (
		error_report_id TEXT PRIMARY KEY,
		occurred_at TEXT NOT NULL,
		last_occurred_at TEXT NOT NULL,
		occurrence_count INTEGER NOT NULL,
		domain TEXT NOT NULL,
		operation TEXT NOT NULL,
		error_code TEXT NOT NULL,
		error_message TEXT NOT NULL,
		error_retryable INTEGER NOT NULL CHECK (error_retryable IN (0, 1)),
		error_context TEXT NOT NULL,
		exception_class_name TEXT NOT NULL,
		source_file TEXT NOT NULL,
		source_function TEXT NOT NULL,
		source_line INTEGER NOT NULL,
		involved_object_ids TEXT NOT NULL,
		correlation_id TEXT NOT NULL,
		coalescing_key TEXT NOT NULL,
		package_state TEXT NOT NULL CHECK (
			package_state IN ('PENDING', 'AVAILABLE', 'PARTIAL', 'EVICTED')
		),
		package_state_reason TEXT NOT NULL,
		package_path TEXT NOT NULL,
		package_size_bytes INTEGER NOT NULL,
		package_files TEXT NOT NULL,
		event_sequence INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS error_reports_coalescing_key_idx
		ON error_reports (coalescing_key, last_occurred_at)`,
	// The inference node's audit ledger
	// (docs/architecture/audit-log.md, "The inference node's audit log", the control plane's
	// record shape adapted to the node): one immutable row per node-side
	// state change, attributed to its trigger. `delivery_sequence` is the
	// unified sequenced-delivery column (the same machinery the node-event
	// outbox uses), `acknowledged` is the delivery cursor's persistence.
	// `action` is validated by the audit package's closed vocabulary on
	// every write — a code-level enum, not a SQL CHECK, because the
	// vocabulary grows by deliberate code change and one list is the
	// source of truth. `trigger` and `targets` repeat their content as
	// JSON so an operator reading this database with sqlite3 can follow
	// the stream without a join; `occurred_at` uses the one timestamp
	// spelling every persisted timestamp gets. A set-aside row
	// (`set_aside_at`, `set_aside_reason`) is one that can never be
	// delivered: it stays here with its reason and is never sent again.
	`CREATE TABLE IF NOT EXISTS inference_node_audit_log (
		delivery_sequence INTEGER PRIMARY KEY AUTOINCREMENT,
		audit_log_id TEXT NOT NULL UNIQUE,
		occurred_at TEXT NOT NULL,
		action TEXT NOT NULL,
		trigger_kind TEXT NOT NULL CHECK (
			trigger_kind IN ('desired-state-revision', 'internal')
		),
		trigger TEXT NOT NULL,
		parameters TEXT,
		outcome TEXT NOT NULL CHECK (outcome IN ('succeeded', 'refused', 'failed')),
		outcome_reason TEXT,
		targets TEXT NOT NULL DEFAULT '[]',
		acknowledged INTEGER NOT NULL CHECK (acknowledged IN (0, 1)) DEFAULT 0,
		set_aside_at TEXT,
		set_aside_reason TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS inference_node_audit_log_occurred_at_idx
		ON inference_node_audit_log (occurred_at)`,
	`CREATE INDEX IF NOT EXISTS inference_node_audit_log_action_idx
		ON inference_node_audit_log (action, occurred_at)`,
	`CREATE INDEX IF NOT EXISTS inference_node_audit_log_acknowledged_idx
		ON inference_node_audit_log (acknowledged, delivery_sequence)`,
}

// Endpoint is one usable control-plane endpoint row.
type Endpoint struct {
	ControlPlaneNodeID  string // empty when only a bootstrap address is known
	ControlPlaneAddress string
	Source              string // 'bootstrap' or 'discovered'
	// Connected reports whether this node ever connected through the
	// endpoint (last_successful_connection_at is set).
	Connected bool
}

// Store is the inference node's SQLite state. One connection serves all
// access, serialized by a mutex: the single-writer discipline over the
// database file.
type Store struct {
	// migrationObserver receives each migration step's result as it
	// happens -- the boot record's wiring; nil observes nothing.
	migrationObserver MigrationObserver
	databasePath      string
	db                *sql.DB
	mu                sync.Mutex
}

// Open opens (creating if needed) the inference node database. busy_timeout
// and foreign_keys are per-connection pragmas and ride along on the one
// connection this store uses; journal_mode=WAL is a property of the database
// file and is set in Initialize.
func Open(databasePath string) (*Store, error) {
	dsn := "file:" + url.PathEscape(filepath.ToSlash(databasePath)) +
		"?_pragma=busy_timeout(" + itoa(busyTimeoutMilliseconds) + ")" +
		"&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("could not open the inference-node database at %s: %w", databasePath, err)
	}
	// One connection: every statement this package runs is serialized behind
	// the same mutex, and SQLite's WAL mode then sees one writer at a time.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)
	return &Store{databasePath: databasePath, db: db}, nil
}

// InferenceNodeDatabasePath is the database file this store owns.
func (s *Store) InferenceNodeDatabasePath() string { return s.databasePath }

// Close releases the database connection.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("could not close the inference-node database at %s: %w", s.databasePath, err)
	}
	return nil
}

// Initialize creates the schema when missing, resolves this inference node's
// identity (creating it when absent), and upserts the bootstrap control-plane
// endpoints. It returns the inference node id in canonical UUID text form.
//
// A configured INFERENCE_NODE_ID that disagrees with a persisted identity is
// refused with its fixed operator-facing message, pinned by tests, so an
// operator always sees one explanation for this refusal.
//
// A new database is created at the baseline schema, and every database is
// brought to the current schema here by the ordered, forward-only
// migrations; a database older than the baseline is refused.
func (s *Store) Initialize(
	ctx context.Context,
	configuredInferenceNodeID string,
	bootstrapControlPlaneAddresses []string,
) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.databasePath), 0o755); err != nil { //nolint:gosec // deliberately 0755, the operator-visible state directory mode
		return "", fmt.Errorf(
			"could not create the inference node data directory at %s: %w",
			filepath.Dir(s.databasePath), err,
		)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA journal_mode=WAL;"); err != nil {
		return "", fmt.Errorf("could not enable WAL journal mode on %s: %w", s.databasePath, err)
	}
	// A new database starts at the baseline schema; the ordered,
	// forward-only migrations take every database from there to the current
	// schema version, each step in one transaction, snapshotted before the
	// first step applies (the migrations.go rules).
	if err := s.migrate(ctx, s.migrationObserver); err != nil {
		return "", err
	}

	var persistedID string
	err := s.db.QueryRowContext(
		ctx,
		"SELECT inference_node_id FROM inference_node_identity WHERE singleton_key = 1",
	).Scan(&persistedID)
	switch err {
	case nil:
		if configuredInferenceNodeID != "" && configuredInferenceNodeID != persistedID {
			return "", fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
				"Configured INFERENCE_NODE_ID does not match the identity persisted in %s",
				s.databasePath,
			)
		}
	case sql.ErrNoRows:
		newID := configuredInferenceNodeID
		if newID == "" {
			newID = uuid.NewString()
		}
		// The configured id is validated BEFORE it is persisted: the
		// refusal once ran after the INSERT, so a malformed configured
		// INFERENCE_NODE_ID was written durably and then rejected — and
		// every later boot failed the same parse even with the setting
		// fixed, until the database file was deleted by hand. (config.Load
		// already refuses non-UUID values; this is the store's own
		// boundary holding the same rule.)
		if _, err := uuid.Parse(newID); err != nil {
			return "", fmt.Errorf(
				"the configured INFERENCE_NODE_ID %q is not a UUID, so it was not persisted: %w",
				newID, err,
			)
		}
		if _, err := s.db.ExecContext(
			ctx,
			"INSERT INTO inference_node_identity (singleton_key, inference_node_id) VALUES (1, ?)",
			newID,
		); err != nil {
			return "", fmt.Errorf("could not persist a new inference node identity in %s: %w", s.databasePath, err)
		}
		persistedID = newID
	default:
		return "", fmt.Errorf("could not read the inference node identity from %s: %w", s.databasePath, err)
	}

	for _, address := range bootstrapControlPlaneAddresses {
		if _, err := s.db.ExecContext(
			ctx,
			`INSERT INTO control_plane_endpoints (
				control_plane_address,
				control_plane_node_id,
				endpoint_source,
				topology_revision,
				enabled
			) VALUES (?, NULL, 'bootstrap', NULL, 1)
			ON CONFLICT(control_plane_address) DO UPDATE SET
				endpoint_source = 'bootstrap',
				enabled = 1`,
			address,
		); err != nil {
			return "", fmt.Errorf("could not record the bootstrap control-plane endpoint %s in %s: %w", address, s.databasePath, err)
		}
	}

	if _, err := uuid.Parse(persistedID); err != nil {
		return "", fmt.Errorf(
			"the identity persisted in %s is %q, which is not a UUID: %w",
			s.databasePath, persistedID, err,
		)
	}
	return persistedID, nil
}

// AdoptIdentity replaces this node's persisted identity with a previous
// registration's id, the re-adopt half of hardware fingerprint re-identification:
// the control plane matched this machine's signals to a dead registration, an
// operator confirmed, and the node keeps the machine's history under one id.
// The update is guarded by the current identity, so a stale message cannot
// overwrite an identity that changed underneath it, and the adopted id must be
// a UUID -- a malformed message is refused with its complete reason rather than
// written.
func (s *Store) AdoptIdentity(
	ctx context.Context,
	currentInferenceNodeID string,
	adoptedInferenceNodeID string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := uuid.Parse(adoptedInferenceNodeID); err != nil {
		return fmt.Errorf(
			"refusing to adopt the identity %q: it is not a UUID: %w",
			adoptedInferenceNodeID, err,
		)
	}
	result, err := s.db.ExecContext(
		ctx,
		"UPDATE inference_node_identity SET inference_node_id = ? WHERE singleton_key = 1 AND inference_node_id = ?",
		adoptedInferenceNodeID,
		currentInferenceNodeID,
	)
	if err != nil {
		return fmt.Errorf(
			"could not adopt the inference node identity %s in place of %s in %s: %w",
			adoptedInferenceNodeID, currentInferenceNodeID, s.databasePath, err,
		)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf(
			"could not confirm the identity adoption in %s: %w", s.databasePath, err,
		)
	}
	if rows == 0 {
		return fmt.Errorf(
			"refusing to adopt the identity %s: the identity persisted in %s is not %s, so it changed since this process read it",
			adoptedInferenceNodeID, s.databasePath, currentInferenceNodeID,
		)
	}
	return nil
}

// ReplaceControlPlaneAddresses makes the given addresses this node's only
// control-plane endpoints, as bootstrap addresses: every endpoint the
// previous control plane announced and the topology it was announced in are
// forgotten, so the node dials the control plane it just joined first, not
// the addresses of the one it left. One transaction.
func (s *Store) ReplaceControlPlaneAddresses(ctx context.Context, addresses []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not replace the control-plane endpoints in %s: %w", s.databasePath, err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []string{
		"DELETE FROM control_plane_endpoints",
		"DELETE FROM accepted_control_plane_topology",
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("could not replace the control-plane endpoints in %s: %w", s.databasePath, err)
		}
	}
	for _, address := range addresses {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO control_plane_endpoints (
				control_plane_address, control_plane_node_id, endpoint_source, topology_revision, enabled
			) VALUES (?, NULL, 'bootstrap', NULL, 1)`, address); err != nil {
			return fmt.Errorf("could not record the control-plane endpoint %s in %s: %w", address, s.databasePath, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("could not replace the control-plane endpoints in %s: %w", s.databasePath, err)
	}
	return nil
}

// PreferControlPlaneAddresses makes the given addresses the ones this node dials
// first, as bootstrap addresses of the control plane it is a member of. Every
// address it connected through before stays behind them as a recovery address, so
// addresses that turn out not to work do not cut the node off; the next topology
// of the control plane bounds them. One transaction.
func (s *Store) PreferControlPlaneAddresses(ctx context.Context, addresses []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed := func(err error) error {
		return fmt.Errorf("could not change the control-plane endpoints in %s: %w", s.databasePath, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return failed(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []string{
		"DELETE FROM accepted_control_plane_topology",
		// Without an accepted topology the bootstrap addresses are the announced
		// ones, so no address of before stays one.
		"UPDATE control_plane_endpoints SET endpoint_source = 'discovered', topology_revision = COALESCE(topology_revision, 0)",
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return failed(err)
		}
	}
	for _, address := range addresses {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO control_plane_endpoints (
				control_plane_address, control_plane_node_id, endpoint_source, topology_revision, enabled
			) VALUES (?, NULL, 'bootstrap', NULL, 1)
			ON CONFLICT(control_plane_address) DO UPDATE SET
				endpoint_source = 'bootstrap', topology_revision = NULL, enabled = 1`, address); err != nil {
			return failed(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return failed(err)
	}
	return nil
}

// recoveryEndpointLimit bounds the recovery list: the most recent addresses
// this node connected through, so addresses long gone do not pile up and
// slow a recovery down.
const recoveryEndpointLimit = 5

// ConnectionCandidates is where this node may connect to the control plane,
// in two tiers.
type ConnectionCandidates struct {
	// Announced is the list the node rotates within: the enabled endpoints of
	// the control plane's accepted topology, or the bootstrap addresses
	// before any topology was accepted. Most recently successful first, then
	// address-ordered.
	Announced []Endpoint
	// Recovery is tried only after every announced endpoint failed: the
	// addresses this node connected through before that are not announced
	// now (most recent first, at most recoveryEndpointLimit), then the
	// bootstrap addresses it never connected through -- the local override
	// an operator sets on the machine when the announced list is wrong.
	Recovery []Endpoint
}

// ControlPlaneConnectionCandidates returns the announced endpoints and the
// recovery endpoints (see ConnectionCandidates).
func (s *Store) ControlPlaneConnectionCandidates(ctx context.Context) (ConnectionCandidates, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var acceptedRevision sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		"SELECT topology_revision FROM accepted_control_plane_topology WHERE singleton_key = 1",
	).Scan(&acceptedRevision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ConnectionCandidates{}, fmt.Errorf("could not read the accepted control-plane topology revision from %s: %w", s.databasePath, err)
	}

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT control_plane_node_id, control_plane_address, endpoint_source,
			topology_revision, last_successful_connection_at
		FROM control_plane_endpoints
		WHERE enabled = 1
		ORDER BY last_successful_connection_at IS NULL, last_successful_connection_at DESC, control_plane_address`,
	)
	if err != nil {
		return ConnectionCandidates{}, fmt.Errorf("could not list the control-plane endpoints from %s: %w", s.databasePath, err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()

	var candidates ConnectionCandidates
	var neverConnectedBootstrap []Endpoint
	for rows.Next() {
		var endpoint Endpoint
		var nodeID, lastSuccess sql.NullString
		var topologyRevision sql.NullInt64
		if err := rows.Scan(&nodeID, &endpoint.ControlPlaneAddress, &endpoint.Source, &topologyRevision, &lastSuccess); err != nil {
			return ConnectionCandidates{}, fmt.Errorf("could not read a control-plane endpoint row from %s: %w", s.databasePath, err)
		}
		endpoint.ControlPlaneNodeID = nodeID.String
		endpoint.Connected = lastSuccess.Valid
		announced := endpoint.Source == "bootstrap"
		if acceptedRevision.Valid {
			announced = topologyRevision.Valid && topologyRevision.Int64 == acceptedRevision.Int64
		}
		switch {
		case announced:
			candidates.Announced = append(candidates.Announced, endpoint)
		case lastSuccess.Valid:
			if len(candidates.Recovery) < recoveryEndpointLimit {
				candidates.Recovery = append(candidates.Recovery, endpoint)
			}
		case endpoint.Source == "bootstrap":
			neverConnectedBootstrap = append(neverConnectedBootstrap, endpoint)
		}
	}
	if err := rows.Err(); err != nil {
		return ConnectionCandidates{}, fmt.Errorf("could not finish listing control-plane endpoints from %s: %w", s.databasePath, err)
	}
	candidates.Recovery = append(candidates.Recovery, neverConnectedBootstrap...)
	return candidates, nil
}

// RecordSuccessfulConnection stamps the endpoint's last successful connection
// with SQLite's own now, datetime('now'), inside the UPDATE statement itself.
func (s *Store) RecordSuccessfulConnection(ctx context.Context, controlPlaneAddress string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(
		ctx,
		`UPDATE control_plane_endpoints
		SET last_successful_connection_at = datetime('now'), last_connection_error = NULL
		WHERE control_plane_address = ?`,
		controlPlaneAddress,
	); err != nil {
		return fmt.Errorf("could not record the successful connection to %s: %w", controlPlaneAddress, err)
	}
	return nil
}

// RecordConnectionError persists an already-redacted connection error for the
// endpoint; the redaction seam itself arrives with the error-report phase.
func (s *Store) RecordConnectionError(ctx context.Context, controlPlaneAddress, redactedError string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(
		ctx,
		`UPDATE control_plane_endpoints
		SET last_connection_error = ?
		WHERE control_plane_address = ?`,
		redactedError, controlPlaneAddress,
	); err != nil {
		return fmt.Errorf("could not record the connection error for %s: %w", controlPlaneAddress, err)
	}
	return nil
}

func itoa(value int) string {
	return fmt.Sprintf("%d", value)
}

// ObserveMigrations sets the observer each migration step reports to as it
// runs; set before Initialize, so a startup that dies mid-migration leaves
// its evidence on disk.
func (s *Store) ObserveMigrations(observe MigrationObserver) {
	s.migrationObserver = observe
}
