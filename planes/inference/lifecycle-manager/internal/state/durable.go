// Durable compatibility state: control-plane topology, desired state, and the
// node-event outbox rows. The validation wording, revision rules, and SQL are
// deliberately frozen: a node upgrade opens and continues the database an
// earlier release left, and every stored spelling is pinned by tests.

package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// utcISOFormat is the one spelling every persisted timestamp gets: UTC,
// fixed-width microseconds.
func utcISOFormat(value time.Time, fieldName string) (string, error) {
	if value.IsZero() {
		return "", fmt.Errorf("%s must not be the zero time so it can be stored as UTC", fieldName)
	}
	return value.UTC().Format("2006-01-02T15:04:05.000000-07:00"), nil
}

// ErrTopologyHasNoEnabledEndpoint is a topology that announces no address to
// connect to: a control plane whose address for inference nodes is not stored
// yet (a fresh install) sends one. It is no fault of the stream that carried
// it: the node keeps the addresses it has.
var ErrTopologyHasNoEnabledEndpoint = errors.New("Control-plane topology must contain at least one enabled endpoint") //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests

// StoreControlPlaneTopology stores a newer control-plane topology, replacing
// the discovered endpoints and preserving the bootstrap ones. False means an
// older or equal revision was refused and nothing changed.
func (s *Store) StoreControlPlaneTopology(
	ctx context.Context,
	topology *platformv1.ControlPlaneTopology,
) (bool, error) {
	enabledEndpoints := make([]*platformv1.ControlPlaneEndpoint, 0, len(topology.GetEndpoints()))
	for _, endpoint := range topology.GetEndpoints() {
		if endpoint.GetEnabled() {
			enabledEndpoints = append(enabledEndpoints, endpoint)
		}
	}
	if len(enabledEndpoints) == 0 {
		return false, ErrTopologyHasNoEnabledEndpoint
	}
	endpointAddresses := make([]string, 0, len(enabledEndpoints))
	endpointParameters := make([]any, 0, len(enabledEndpoints)*3)
	for _, endpoint := range enabledEndpoints {
		address, err := formatEndpointAddress(endpoint)
		if err != nil {
			return false, err
		}
		endpointAddresses = append(endpointAddresses, address)
		endpointParameters = append(endpointParameters, address, endpoint.GetControlPlaneNodeId(), topology.GetTopologyRevision())
	}
	for i, address := range endpointAddresses {
		for j := i + 1; j < len(endpointAddresses); j++ {
			if address == endpointAddresses[j] {
				return false, fmt.Errorf("Control-plane topology contains duplicate endpoint addresses") //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var persistedRevision sql.NullInt64
	err := s.db.QueryRowContext(
		ctx,
		"SELECT topology_revision FROM accepted_control_plane_topology WHERE singleton_key = 1",
	).Scan(&persistedRevision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("could not read the accepted control-plane topology revision from %s: %w", s.databasePath, err)
	}
	if persistedRevision.Valid && topology.GetTopologyRevision() <= uint64(persistedRevision.Int64) { //nolint:gosec // a non-negative monotonic revision from the SQLite row
		return false, nil
	}

	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("could not begin storing the control-plane topology in %s: %w", s.databasePath, err)
	}
	defer func() { _ = transaction.Rollback() }()

	// The previous discovered endpoints stop being announced (their
	// topology_revision stays older than the accepted one). Those this node
	// never connected through are forgotten; those it did stay as recovery
	// candidates, bounded after the new endpoints are stored.
	if _, err := transaction.ExecContext(
		ctx, "DELETE FROM control_plane_endpoints WHERE endpoint_source = 'discovered' AND last_successful_connection_at IS NULL",
	); err != nil {
		return false, fmt.Errorf("could not replace the discovered control-plane endpoints in %s: %w", s.databasePath, err)
	}
	for i := range enabledEndpoints {
		if _, err := transaction.ExecContext(
			ctx,
			`INSERT INTO control_plane_endpoints (
				control_plane_address,
				control_plane_node_id,
				endpoint_source,
				topology_revision,
				enabled
			) VALUES (?, ?, 'discovered', ?, 1)
			ON CONFLICT(control_plane_address) DO UPDATE SET
				control_plane_node_id = excluded.control_plane_node_id,
				topology_revision = excluded.topology_revision,
				enabled = 1`,
			endpointParameters[i*3], endpointParameters[i*3+1], endpointParameters[i*3+2],
		); err != nil {
			return false, fmt.Errorf("could not store the discovered control-plane endpoint in %s: %w", s.databasePath, err)
		}
	}
	if _, err := transaction.ExecContext(
		ctx,
		`DELETE FROM control_plane_endpoints
		WHERE endpoint_source = 'discovered'
			AND topology_revision <> ?1
			AND control_plane_address NOT IN (
				SELECT control_plane_address FROM control_plane_endpoints
				WHERE endpoint_source = 'discovered' AND topology_revision <> ?1
				ORDER BY last_successful_connection_at DESC
				LIMIT ?2
			)`,
		topology.GetTopologyRevision(), recoveryEndpointLimit,
	); err != nil {
		return false, fmt.Errorf("could not bound the recovery control-plane endpoints in %s: %w", s.databasePath, err)
	}
	if _, err := transaction.ExecContext(
		ctx,
		`INSERT INTO accepted_control_plane_topology (singleton_key, topology_revision)
		VALUES (1, ?)
		ON CONFLICT(singleton_key) DO UPDATE SET
			topology_revision = excluded.topology_revision`,
		topology.GetTopologyRevision(),
	); err != nil {
		return false, fmt.Errorf("could not record the accepted control-plane topology revision in %s: %w", s.databasePath, err)
	}
	if err := transaction.Commit(); err != nil {
		return false, fmt.Errorf("could not commit the control-plane topology in %s: %w", s.databasePath, err)
	}
	return true, nil
}

// formatEndpointAddress validates one topology endpoint and renders its
// dialable address, refusing with the operator-facing wording pinned by tests.
func formatEndpointAddress(endpoint *platformv1.ControlPlaneEndpoint) (string, error) {
	if endpoint.GetControlPlaneNodeId() == "" {
		return "", fmt.Errorf("Control-plane topology endpoint is missing control_plane_node_id") //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
	}
	if !isValidUUIDText(endpoint.GetControlPlaneNodeId()) {
		return "", fmt.Errorf("Control-plane topology endpoint contains an invalid control_plane_node_id") //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
	}
	host := endpoint.GetAddress()
	if host == "" {
		return "", fmt.Errorf("Control-plane topology endpoint is missing address") //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
	}
	if endpoint.GetManagementPort() < 1 || endpoint.GetManagementPort() > 65535 {
		return "", fmt.Errorf("Control-plane topology endpoint has an invalid management_port") //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
	}
	return fmt.Sprintf("%s:%d", host, endpoint.GetManagementPort()), nil
}

func isValidUUIDText(value string) bool {
	if len(value) != 36 {
		return false
	}
	dashes := 0
	for i, c := range value {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
			dashes++
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
	}
	return dashes == 4
}

// DesiredStateFingerprint is the deterministic SHA-256 of a desired state with
// created_at cleared: created_at is message metadata, not desired
// configuration, so a reconnect may resend an otherwise identical revision
// with a new envelope timestamp. The digest's inputs are frozen and pinned by
// the continuation-fixture test.
func DesiredStateFingerprint(desiredState *platformv1.DesiredState) (string, []byte, error) {
	serialized, err := proto.Marshal(desiredState)
	if err != nil {
		return "", nil, fmt.Errorf("could not serialize the desired state: %w", err)
	}
	comparable := proto.Clone(desiredState).(*platformv1.DesiredState)
	// created_at is message metadata, not desired configuration.
	comparable.CreatedAt = nil
	comparableBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(comparable)
	if err != nil {
		return "", nil, fmt.Errorf("could not serialize the comparable desired state: %w", err)
	}
	digest := sha256.Sum256(comparableBytes)
	return hex.EncodeToString(digest[:]), serialized, nil
}

// StoreDesiredState persists the desired state. False means an older revision
// was refused. The first desired state of every connection is stored with
// controlPlaneIsAuthoritative=true, whatever revision this node remembered, so
// a control plane whose database was recreated is not refused forever; within
// one connection the stream delivers in order and a lower revision is the
// out-of-order guard it always was.
func (s *Store) StoreDesiredState(
	ctx context.Context,
	desiredState *platformv1.DesiredState,
	controlPlaneIsAuthoritative bool,
) (bool, error) {
	incomingRevision := desiredState.GetDesiredStateRevision()
	fingerprint, serialized, err := DesiredStateFingerprint(desiredState)
	if err != nil {
		return false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var persistedRevision sql.NullInt64
	err = s.db.QueryRowContext(
		ctx,
		"SELECT desired_state_revision FROM accepted_desired_state WHERE singleton_key = 1",
	).Scan(&persistedRevision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("could not read the accepted desired-state revision from %s: %w", s.databasePath, err)
	}
	if persistedRevision.Valid && !controlPlaneIsAuthoritative {
		if incomingRevision < uint64(persistedRevision.Int64) { //nolint:gosec // a non-negative monotonic revision from the SQLite row
			return false, nil
		}
		if incomingRevision == uint64(persistedRevision.Int64) { //nolint:gosec // a non-negative monotonic revision from the SQLite row
			var persistedFingerprint string
			if err := s.db.QueryRowContext(
				ctx,
				"SELECT desired_state_fingerprint FROM accepted_desired_state WHERE singleton_key = 1",
			).Scan(&persistedFingerprint); err != nil {
				return false, fmt.Errorf("could not read the accepted desired-state fingerprint from %s: %w", s.databasePath, err)
			}
			// The stored fingerprint governs the same-revision replay: an
			// identical payload is the idempotent replay (already stored,
			// nothing to write), and a differing one is refused.
			if persistedFingerprint != fingerprint {
				return false, fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
					"Desired state revision %d differs from the already accepted "+
						"payload for that revision; endpoint changes require a higher revision",
					incomingRevision,
				)
			}
			return true, nil
		}
	}
	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO accepted_desired_state (
			singleton_key,
			desired_state_revision,
			desired_state_protobuf,
			desired_state_fingerprint,
			accepted_at
		) VALUES (1, ?, ?, ?, datetime('now'))
		ON CONFLICT(singleton_key) DO UPDATE SET
			desired_state_revision = excluded.desired_state_revision,
			desired_state_protobuf = excluded.desired_state_protobuf,
			desired_state_fingerprint = excluded.desired_state_fingerprint,
			accepted_at = excluded.accepted_at`,
		incomingRevision, serialized, fingerprint,
	); err != nil {
		return false, fmt.Errorf("could not persist the desired state in %s: %w", s.databasePath, err)
	}
	return true, nil
}

// LoadDesiredState returns the persisted desired state, or nil when none was
// ever accepted.
func (s *Store) LoadDesiredState(ctx context.Context) (*platformv1.DesiredState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var persisted []byte
	err := s.db.QueryRowContext(
		ctx,
		"SELECT desired_state_protobuf FROM accepted_desired_state WHERE singleton_key = 1",
	).Scan(&persisted)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the persisted desired state from %s: %w", s.databasePath, err)
	}
	desiredState := &platformv1.DesiredState{}
	if err := proto.Unmarshal(persisted, desiredState); err != nil {
		return nil, fmt.Errorf("could not decode the persisted accepted desired state: %w", err)
	}
	return desiredState, nil
}

// NodeEventRow is one retained outbox row as stored: its stream (the
// payload kind) and its sequence in that stream.
type NodeEventRow struct {
	EventSequence int64
	PayloadKind   string
	Protobuf      []byte
}

// NodeEventStreamStatistics is one event stream's delivery state, as the
// node's metrics report it.
type NodeEventStreamStatistics struct {
	PayloadKind string
	// Undelivered is how many events the control plane has not yet said
	// it holds, set-aside events excluded.
	Undelivered int
	// OldestUndeliveredAppendedAt is when the oldest of them was queued;
	// the zero time when there is none.
	OldestUndeliveredAppendedAt time.Time
	// SetAside is how many events this stream set aside as undeliverable.
	SetAside int
}

// AppendNodeEvent appends one event to its payload kind's stream and returns
// the sequence the stream assigned. The blob is stored without a sequence:
// the column is the only place the value lives, and the reader stamps it
// onto the message.
func (s *Store) AppendNodeEvent(
	ctx context.Context,
	eventID string,
	payloadKind string,
	nodeEventProtobuf []byte,
	occurredAt time.Time,
) (int64, error) {
	var sequence int64
	err := s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		assigned, err := appendNodeEventInTransaction(ctx, tx, NodeEventAppend{
			EventID:     eventID,
			PayloadKind: payloadKind,
			Protobuf:    nodeEventProtobuf,
			OccurredAt:  occurredAt,
		})
		sequence = assigned
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("could not append a node event to the outbox in %s: %w", s.databasePath, err)
	}
	return sequence, nil
}

// ListNodeEventsAbove returns every retained, deliverable event of one
// stream above the sequence, oldest first. It does not consult
// `acknowledged`: that column records what the control plane told us it
// holds, and a row above the cursor it just sent is a row it does not have.
// A set-aside event is never returned: it can never be delivered.
func (s *Store) ListNodeEventsAbove(ctx context.Context, payloadKind string, eventSequence int64) ([]NodeEventRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT event_sequence, payload_kind, node_event_protobuf FROM node_events
		WHERE payload_kind = ? AND event_sequence > ? AND set_aside_at IS NULL
		ORDER BY event_sequence`,
		payloadKind, eventSequence,
	)
	if err != nil {
		return nil, fmt.Errorf("could not list the %s events above %d from %s: %w",
			payloadKind, eventSequence, s.databasePath, err)
	}
	return scanNodeEventRows(rows, s.databasePath)
}

func scanNodeEventRows(rows *sql.Rows, databasePath string) ([]NodeEventRow, error) {
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var events []NodeEventRow
	for rows.Next() {
		var row NodeEventRow
		if err := rows.Scan(&row.EventSequence, &row.PayloadKind, &row.Protobuf); err != nil {
			return nil, fmt.Errorf("could not read a node event row from %s: %w", databasePath, err)
		}
		events = append(events, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not finish listing node events from %s: %w", databasePath, err)
	}
	return events, nil
}

// ListNodeEventsBetween returns retained events of one payload kind whose
// occurred_at is in the closed window, oldest first.
func (s *Store) ListNodeEventsBetween(
	ctx context.Context,
	payloadKind string,
	windowStart, windowEnd time.Time,
) ([][]byte, error) {
	windowStartText, err := utcISOFormat(windowStart, "window_start")
	if err != nil {
		return nil, err
	}
	windowEndText, err := utcISOFormat(windowEnd, "window_end")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT node_event_protobuf FROM node_events
		WHERE payload_kind = ? AND occurred_at BETWEEN ? AND ?
		ORDER BY event_sequence`,
		payloadKind, windowStartText, windowEndText,
	)
	if err != nil {
		return nil, fmt.Errorf("could not list the node events in the window from %s: %w", s.databasePath, err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var blobs [][]byte
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			return nil, fmt.Errorf("could not read a node event blob from %s: %w", s.databasePath, err)
		}
		blobs = append(blobs, blob)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not finish listing the node event window from %s: %w", s.databasePath, err)
	}
	return blobs, nil
}

// CountUnacknowledgedNodeEvents is how many rows, across every stream, the
// control plane has not yet said it holds. Set-aside rows are not waiting
// for anything and are not counted.
func (s *Store) CountUnacknowledgedNodeEvents(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	if err := s.db.QueryRowContext(
		ctx, "SELECT COUNT(*) FROM node_events WHERE acknowledged = 0 AND set_aside_at IS NULL",
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("could not count the unacknowledged node events in %s: %w", s.databasePath, err)
	}
	return count, nil
}

// NodeEventStreamStatistics reads every stream's delivery state in one
// pass, one entry per stream, streams with nothing queued included.
func (s *Store) NodeEventStreamStatistics(ctx context.Context) ([]NodeEventStreamStatistics, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT streams.payload_kind,
		       COALESCE(SUM(events.acknowledged = 0 AND events.set_aside_at IS NULL), 0),
		       MIN(CASE WHEN events.acknowledged = 0 AND events.set_aside_at IS NULL
		                THEN events.appended_at END),
		       COALESCE(SUM(events.set_aside_at IS NOT NULL), 0)
		FROM node_event_streams AS streams
		LEFT JOIN node_events AS events ON events.payload_kind = streams.payload_kind
		GROUP BY streams.payload_kind
		ORDER BY streams.payload_kind
	`)
	if err != nil {
		return nil, fmt.Errorf("could not read the node event stream statistics from %s: %w", s.databasePath, err)
	}
	defer func() { _ = rows.Close() }()
	var statistics []NodeEventStreamStatistics
	for rows.Next() {
		var entry NodeEventStreamStatistics
		var oldest sql.NullString
		if err := rows.Scan(&entry.PayloadKind, &entry.Undelivered, &oldest, &entry.SetAside); err != nil {
			return nil, fmt.Errorf("could not read a node event stream statistics row from %s: %w", s.databasePath, err)
		}
		if oldest.Valid {
			parsed, err := time.Parse(time.RFC3339Nano, oldest.String)
			if err != nil {
				return nil, fmt.Errorf("could not parse the appended_at %q of a %s event in %s: %w",
					oldest.String, entry.PayloadKind, s.databasePath, err)
			}
			entry.OldestUndeliveredAppendedAt = parsed
		}
		statistics = append(statistics, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not finish reading the node event stream statistics from %s: %w", s.databasePath, err)
	}
	return statistics, nil
}

// SetAsideNodeEvent marks one event as one that can never be delivered,
// with the complete reason. It stays on disk for inspection, is never
// delivered again, and retention never deletes it.
func (s *Store) SetAsideNodeEvent(ctx context.Context, payloadKind string, eventSequence int64, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(ctx,
		`UPDATE node_events SET set_aside_at = ?, set_aside_reason = ?
		WHERE payload_kind = ? AND event_sequence = ? AND set_aside_at IS NULL`,
		mustUTCISOFormat(time.Now().UTC()), reason, payloadKind, eventSequence)
	if err != nil {
		return fmt.Errorf("could not set aside %s event %d in %s: %w", payloadKind, eventSequence, s.databasePath, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not confirm setting aside %s event %d in %s: %w", payloadKind, eventSequence, s.databasePath, err)
	}
	if changed != 1 {
		return fmt.Errorf("could not set aside %s event %d in %s: no such event waiting for delivery",
			payloadKind, eventSequence, s.databasePath)
	}
	return nil
}

// AcknowledgeNodeEventsUpTo records that the control plane holds every event
// of one stream at or below the sequence, then trims that stream:
// acknowledged rows are kept until `retention` of them remain, so a control
// plane that later resumes from an older cursor can still be served; beyond
// that they are deleted, the stream remembers the highest sequence it
// deleted, and a resume below it is reported as events-lost rather than
// silently skipped. Set-aside rows are never trimmed.
func (s *Store) AcknowledgeNodeEventsUpTo(ctx context.Context, payloadKind string, eventSequence int64, retention int) error {
	return s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE node_events SET acknowledged = 1
			WHERE payload_kind = ? AND event_sequence <= ? AND set_aside_at IS NULL`,
			payloadKind, eventSequence,
		); err != nil {
			return fmt.Errorf("could not acknowledge the %s events up to %d in %s: %w",
				payloadKind, eventSequence, s.databasePath, err)
		}
		var keepFrom sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT MIN(event_sequence) FROM (
				SELECT event_sequence FROM node_events
				WHERE payload_kind = ? AND acknowledged = 1
				ORDER BY event_sequence DESC LIMIT ?
			)`, payloadKind, retention,
		).Scan(&keepFrom); err != nil {
			return fmt.Errorf("could not find the %s retention boundary in %s: %w", payloadKind, s.databasePath, err)
		}
		if !keepFrom.Valid {
			return nil
		}
		var highestDeleted sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT MAX(event_sequence) FROM node_events
			WHERE payload_kind = ? AND acknowledged = 1 AND event_sequence < ?`,
			payloadKind, keepFrom.Int64,
		).Scan(&highestDeleted); err != nil {
			return fmt.Errorf("could not read the %s events retention trims in %s: %w", payloadKind, s.databasePath, err)
		}
		if !highestDeleted.Valid {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM node_events WHERE payload_kind = ? AND acknowledged = 1 AND event_sequence < ?`,
			payloadKind, keepFrom.Int64,
		); err != nil {
			return fmt.Errorf("could not trim the acknowledged %s events in %s: %w", payloadKind, s.databasePath, err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE node_event_streams
			SET highest_discarded_event_sequence = max(highest_discarded_event_sequence, ?)
			WHERE payload_kind = ?`,
			highestDeleted.Int64, payloadKind,
		); err != nil {
			return fmt.Errorf("could not record the %s events retention trimmed in %s: %w", payloadKind, s.databasePath, err)
		}
		return nil
	})
}

// ContinueNodeEventsAbove moves one stream's numbering above a sequence the
// control plane holds from a database this node no longer has: every retained
// event keeps its order and gets a number above it, and waits for delivery
// again, because the control plane's cursor never spoke of these events. The
// next event is numbered after them. A set-aside event stays set aside.
func (s *Store) ContinueNodeEventsAbove(ctx context.Context, payloadKind string, eventSequence int64) error {
	return s.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// The sequence is above every number the stream assigned, so no moved
		// row meets one that has not moved yet.
		if _, err := tx.ExecContext(ctx,
			`UPDATE node_events
			SET event_sequence = event_sequence + ?,
				acknowledged = CASE WHEN set_aside_at IS NULL THEN 0 ELSE acknowledged END
			WHERE payload_kind = ?`,
			eventSequence, payloadKind,
		); err != nil {
			return fmt.Errorf("could not number the %s events on above %d in %s: %w",
				payloadKind, eventSequence, s.databasePath, err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE node_event_streams
			SET highest_appended_event_sequence = highest_appended_event_sequence + ?,
				highest_discarded_event_sequence = CASE
					WHEN highest_discarded_event_sequence > 0 THEN highest_discarded_event_sequence + ?
					ELSE 0 END
			WHERE payload_kind = ?`,
			eventSequence, eventSequence, payloadKind,
		); err != nil {
			return fmt.Errorf("could not number the %s event stream on above %d in %s: %w",
				payloadKind, eventSequence, s.databasePath, err)
		}
		return nil
	})
}

// HighestDiscardedNodeEventSequence is the highest sequence retention ever
// deleted from one stream; 0 when it never deleted one.
func (s *Store) HighestDiscardedNodeEventSequence(ctx context.Context, payloadKind string) (int64, error) {
	return s.nodeEventStreamCounter(ctx, payloadKind, "highest_discarded_event_sequence")
}

// HighestAppendedNodeEventSequence is the highest sequence one stream has
// ever assigned, whatever retention deleted.
func (s *Store) HighestAppendedNodeEventSequence(ctx context.Context, payloadKind string) (int64, error) {
	return s.nodeEventStreamCounter(ctx, payloadKind, "highest_appended_event_sequence")
}

// nodeEventStreamCounter reads one of a stream's two counters; column is
// one of the two literal names above, never caller input.
func (s *Store) nodeEventStreamCounter(ctx context.Context, payloadKind, column string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sequence int64
	err := s.db.QueryRowContext(ctx,
		"SELECT "+column+" FROM node_event_streams WHERE payload_kind = ?", payloadKind, //nolint:gosec // column is one of two literal names chosen by this package
	).Scan(&sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%s has no event stream for payload kind %q", s.databasePath, payloadKind)
	}
	if err != nil {
		return 0, fmt.Errorf("could not read the %s of the %s event stream from %s: %w",
			column, payloadKind, s.databasePath, err)
	}
	return sequence, nil
}
