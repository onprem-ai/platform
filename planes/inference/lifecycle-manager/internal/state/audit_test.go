package state

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/sequenceddelivery"
)

// openAuditStore opens an initialized store for the ledger's tests.
func openAuditStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}
	return store
}

// prepareAudit prepares one valid record for the tests.
func prepareAudit(t *testing.T, action audit.Action, trigger audit.Trigger) audit.PreparedRecord {
	t.Helper()
	prepared, err := audit.Prepare(audit.Record{
		Action:     action,
		Trigger:    trigger,
		Outcome:    audit.OutcomeSucceeded,
		Targets:    []audit.Target{{Kind: audit.TargetKindModelWeight, ID: "onprem-ai/org--repo"}},
		Parameters: map[string]any{"model_weight": "org--repo"},
	}, time.Now())
	if err != nil {
		t.Fatalf("audit.Prepare(%s) error = %v, want nil", action, err)
	}
	return prepared
}

// duplicateIDRecord builds a record whose audit_log_id collides with an
// existing row's, so the audit INSERT fails inside a transaction and the
// same-transaction rollback is provable: the UNIQUE constraint is the one
// failure a real ledger write can hit that no preparation can prevent.
func duplicateIDRecord(t *testing.T, existing audit.PreparedRecord, action audit.Action) audit.PreparedRecord {
	t.Helper()
	duplicate, err := audit.Prepare(audit.Record{
		AuditLogID: existing.AuditLogID,
		Action:     action,
		Trigger:    audit.DesiredStateRevisionTrigger(7),
		Outcome:    audit.OutcomeSucceeded,
	}, time.Now())
	if err != nil {
		t.Fatalf("audit.Prepare() error = %v, want nil", err)
	}
	return duplicate
}

func TestAppendAuditRecordAssignsStrictlyIncreasingDeliverySequences(t *testing.T) {
	store := openAuditStore(t)
	ctx := context.Background()
	previous := int64(0)
	for index := range 3 {
		sequence, err := store.AppendAuditRecord(ctx, prepareAudit(t, audit.ActionDownloadEnqueued, audit.DesiredStateRevisionTrigger(7)))
		if err != nil {
			t.Fatalf("AppendAuditRecord() error = %v, want nil", err)
		}
		if sequence <= previous {
			t.Fatalf("AppendAuditRecord() = %d after %d, want a strictly increasing delivery sequence", sequence, previous)
		}
		previous = sequence
		if sequence != int64(index+1) {
			t.Fatalf("AppendAuditRecord() = %d, want %d", sequence, index+1)
		}
	}
}

// TestAModelWeightAdditionWithoutItsAuditRowRollsBack is the spec's core
// discipline, proven in both directions against the real database: when the
// audit row's INSERT fails, the directory row the same transaction wrote
// is rolled back with it; and when the state change fails, no audit row
// survives.
func TestAModelWeightAdditionWithoutItsAuditRowRollsBack(t *testing.T) {
	store := openAuditStore(t)
	ctx := context.Background()

	// An existing row whose id the addition's audit row will collide with.
	existing := prepareAudit(t, audit.ActionModelWeightAdded, audit.DesiredStateRevisionTrigger(7))
	if _, err := store.AppendAuditRecord(ctx, existing); err != nil {
		t.Fatalf("AppendAuditRecord() error = %v, want nil", err)
	}

	// The addition's audit row fails (the UNIQUE collision) inside the same
	// transaction as the directory upsert: both roll back.
	err := store.UpsertModelWeightDirectory(ctx, "onprem-ai", "org--repo", "CONTENT_KIND_MODEL_WEIGHTS", nil, 7,
		&[]audit.PreparedRecord{duplicateIDRecord(t, existing, audit.ActionModelWeightAdded)}[0])
	if err == nil {
		t.Fatal("UpsertModelWeightDirectory() with a colliding audit row = nil error, want the insert's refusal")
	}
	directories, listErr := store.ListModelWeightDirectories(ctx)
	if listErr != nil {
		t.Fatalf("ListModelWeightDirectories() error = %v, want nil", listErr)
	}
	if len(directories) != 0 {
		t.Fatalf("the directory row survived its audit row's failure: %v; the state change without its audit record must roll back together",
			directories)
	}

	// The other direction: a state change that fails leaves no audit row —
	// the transaction's error is the state change's own, and the audit
	// insert after it never runs. The discipline is the state package's
	// own pair of primitives (RunInTransaction carrying the work and the
	// audit insert together — the same shape every combined-write seam,
	// like UpsertModelWeightDirectory above, is built from).
	stateChangeRefused := errors.New("the state change was refused")
	err = store.RunInTransaction(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		if err := stateChangeRefused; err != nil {
			return err
		}
		return store.AppendAuditRecordInTransaction(ctx, transaction,
			prepareAudit(t, audit.ActionModelWeightAdded, audit.DesiredStateRevisionTrigger(7)))
	})
	if err == nil || !errors.Is(err, stateChangeRefused) {
		t.Fatalf("RunInTransaction() over a refused state change error = %v, want the refusal carried whole", err)
	}
	auditRows, err := store.ListAuditRecords(ctx, audit.ListFilter{})
	if err != nil {
		t.Fatalf("ListAuditRecords() error = %v, want nil", err)
	}
	if len(auditRows) != 1 {
		t.Fatalf("the audit log holds %d records after the rolled-back addition, want only the pre-existing one", len(auditRows))
	}
}

// TestARemovalWithoutItsAuditRowRollsBack is the addition proof's other
// seam: the forget and its ledger row commit together, and the audit
// row's failure rolls the forget back — the directory row stays.
func TestARemovalWithoutItsAuditRowRollsBack(t *testing.T) {
	store := openAuditStore(t)
	ctx := context.Background()
	if err := store.UpsertModelWeightDirectory(ctx, "onprem-ai", "org--repo", "CONTENT_KIND_MODEL_WEIGHTS", nil, 7, nil); err != nil {
		t.Fatalf("UpsertModelWeightDirectory() error = %v, want nil", err)
	}
	existing := prepareAudit(t, audit.ActionModelWeightRemoved, audit.DesiredStateRevisionTrigger(9))
	if _, err := store.AppendAuditRecord(ctx, existing); err != nil {
		t.Fatalf("AppendAuditRecord() error = %v, want nil", err)
	}

	err := store.DeleteModelWeightDirectory(ctx, "onprem-ai", "org--repo",
		&[]audit.PreparedRecord{duplicateIDRecord(t, existing, audit.ActionModelWeightRemoved)}[0])
	if err == nil {
		t.Fatal("DeleteModelWeightDirectory() with a colliding audit row = nil error, want the insert's refusal")
	}
	directories, listErr := store.ListModelWeightDirectories(ctx)
	if listErr != nil {
		t.Fatalf("ListModelWeightDirectories() error = %v, want nil", listErr)
	}
	if len(directories) != 1 || directories[0].ModelWeightsCacheKey != "org--repo" {
		t.Fatalf("the directory row was forgotten without its audit record: %v; the removal must roll back with its ledger row",
			directories)
	}
}

// TestAPhaseTransitionWritesItsRowItsEventAndItsAuditRecordInOneTransaction
// is the dual-write seam's proof: one call leaves the phase row updated,
// one outbox event appended, and one ledger row written — and when the
// audit row's INSERT fails, all three roll back together: the phase is
// unchanged and no event was delivered.
func TestAPhaseTransitionWritesItsRowItsEventAndItsAuditRecordInOneTransaction(t *testing.T) {
	store := openAuditStore(t)
	ctx := context.Background()
	replicaID := "replica-1"
	if err := store.UpsertInferenceServiceReplica(ctx, InferenceServiceReplicaRow{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
		DesiredStateRevision:      7,
		Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_PENDING",
		CreatedAt:                 time.Now().UTC(),
		UpdatedAt:                 time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v, want nil", err)
	}

	auditRow := prepareAudit(t, audit.ActionReplicaTransitioned, audit.DesiredStateRevisionTrigger(7))
	event := NodeEventAppend{
		EventID:     "event-1",
		PayloadKind: "inference-service-replica-event",
		Protobuf:    []byte("the serialized phase-changed event"),
		OccurredAt:  time.Now().UTC(),
	}
	sequence, err := store.RecordInferenceServiceReplicaPhaseTransition(ctx,
		replicaID, "INFERENCE_SERVICE_REPLICA_PHASE_READY", event, auditRow)
	if err != nil {
		t.Fatalf("RecordInferenceServiceReplicaPhaseTransition() error = %v, want nil", err)
	}
	if sequence != 1 {
		t.Fatalf("the transition's event sequence = %d, want the first outbox sequence", sequence)
	}
	replica, err := store.GetInferenceServiceReplica(ctx, replicaID)
	if err != nil || replica == nil {
		t.Fatalf("GetInferenceServiceReplica() = (%v, %v), want the tracked replica", replica, err)
	}
	if replica.Phase != "INFERENCE_SERVICE_REPLICA_PHASE_READY" {
		t.Fatalf("the replica's phase = %q, want READY", replica.Phase)
	}
	outboxRows, err := store.ListNodeEventsAbove(ctx, "inference-service-replica-event", 0)
	if err != nil || len(outboxRows) != 1 || outboxRows[0].EventSequence != 1 {
		t.Fatalf("the outbox holds %v (err %v), want the one transition event at sequence 1", outboxRows, err)
	}
	auditRows, err := store.ListAuditRecords(ctx, audit.ListFilter{})
	if err != nil || len(auditRows) != 1 || auditRows[0].Action != audit.ActionReplicaTransitioned {
		t.Fatalf("the audit log holds %v (err %v), want the one transition record", auditRows, err)
	}

	// The rollback: a colliding audit row rolls the phase, the event, and
	// the ledger row back together.
	failedEvent := NodeEventAppend{
		EventID:     "event-2",
		PayloadKind: "inference-service-replica-event",
		Protobuf:    []byte("the serialized second event"),
		OccurredAt:  time.Now().UTC(),
	}
	_, err = store.RecordInferenceServiceReplicaPhaseTransition(ctx,
		replicaID, "INFERENCE_SERVICE_REPLICA_PHASE_STOPPING", failedEvent,
		duplicateIDRecord(t, auditRow, audit.ActionReplicaTransitioned))
	if err == nil {
		t.Fatal("the colliding transition = nil error, want the audit insert's refusal")
	}
	replica, _ = store.GetInferenceServiceReplica(ctx, replicaID)
	if replica.Phase != "INFERENCE_SERVICE_REPLICA_PHASE_READY" {
		t.Fatalf("the phase rolled forward to %q without its audit record; the transition must roll back whole",
			replica.Phase)
	}
	outboxRows, err = store.ListNodeEventsAbove(ctx, "inference-service-replica-event", 0)
	if err != nil || len(outboxRows) != 1 {
		t.Fatalf("the outbox holds %v (err %v) after the rolled-back transition, want only the committed one",
			outboxRows, err)
	}
}

func TestListAuditRecordsNewestFirstWithComposedFilters(t *testing.T) {
	store := openAuditStore(t)
	ctx := context.Background()
	rev7 := audit.DesiredStateRevisionTrigger(7)
	rev9 := audit.DesiredStateRevisionTrigger(9)
	records := []struct {
		action  audit.Action
		trigger audit.Trigger
		at      time.Time
	}{
		{audit.ActionModelWeightAdded, rev7, time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)},
		{audit.ActionDownloadEnqueued, rev7, time.Date(2026, 9, 11, 11, 0, 0, 0, time.UTC)},
		{audit.ActionReplicaTransitioned, rev9, time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)},
		{audit.ActionGpuDrained, rev9, time.Date(2026, 9, 11, 13, 0, 0, 0, time.UTC)},
		{audit.ActionModelWeightRemoved, rev7, time.Date(2026, 9, 11, 14, 0, 0, 0, time.UTC)},
	}
	for _, record := range records {
		prepared, err := audit.Prepare(audit.Record{
			Action:     record.action,
			Trigger:    record.trigger,
			Outcome:    audit.OutcomeSucceeded,
			OccurredAt: record.at,
			Targets:    []audit.Target{{Kind: audit.TargetKindModelWeight, ID: "onprem-ai/org--repo"}},
		}, time.Now())
		if err != nil {
			t.Fatalf("audit.Prepare(%s) error = %v, want nil", record.action, err)
		}
		if _, err := store.AppendAuditRecord(ctx, prepared); err != nil {
			t.Fatalf("AppendAuditRecord() error = %v, want nil", err)
		}
	}

	// Newest first, unfiltered.
	rows, err := store.ListAuditRecords(ctx, audit.ListFilter{})
	if err != nil {
		t.Fatalf("ListAuditRecords() error = %v, want nil", err)
	}
	if len(rows) != 5 || rows[0].Action != audit.ActionModelWeightRemoved || rows[4].Action != audit.ActionModelWeightAdded {
		t.Fatalf("the unfiltered list = %v, want all five newest first", actionsOf(rows))
	}

	// The revision filter — the join key with the control plane's ledger.
	rows, err = store.ListAuditRecords(ctx, audit.ListFilter{Revision: 7})
	if err != nil {
		t.Fatalf("ListAuditRecords(revision 7) error = %v, want nil", err)
	}
	if len(rows) != 3 || rows[0].Action != audit.ActionModelWeightRemoved {
		t.Fatalf("the revision-7 list = %v, want the three records revision 7 caused, newest first", actionsOf(rows))
	}

	// The action filter.
	rows, err = store.ListAuditRecords(ctx, audit.ListFilter{Action: audit.ActionDownloadEnqueued})
	if err != nil || len(rows) != 1 || rows[0].Action != audit.ActionDownloadEnqueued {
		t.Fatalf("the action-filtered list = %v (err %v), want the one enqueue", actionsOf(rows), err)
	}

	// The time window.
	rows, err = store.ListAuditRecords(ctx, audit.ListFilter{
		Since: time.Date(2026, 9, 11, 11, 30, 0, 0, time.UTC),
		Until: time.Date(2026, 9, 11, 13, 30, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ListAuditRecords(window) error = %v, want nil", err)
	}
	if len(rows) != 2 || rows[0].Action != audit.ActionGpuDrained || rows[1].Action != audit.ActionReplicaTransitioned {
		t.Fatalf("the windowed list = %v, want the replica transition and the drain", actionsOf(rows))
	}

	// The composed filters: revision 9 inside the same window.
	rows, err = store.ListAuditRecords(ctx, audit.ListFilter{
		Revision: 9,
		Since:    time.Date(2026, 9, 11, 11, 30, 0, 0, time.UTC),
		Until:    time.Date(2026, 9, 11, 13, 30, 0, 0, time.UTC),
	})
	if err != nil || len(rows) != 2 {
		t.Fatalf("the composed list = %v (err %v), want both revision-9 records in the window", actionsOf(rows), err)
	}

	// The newest-first pagination cursor: the page below the oldest row of
	// the first page.
	rows, err = store.ListAuditRecords(ctx, audit.ListFilter{Limit: 2})
	if err != nil || len(rows) != 2 {
		t.Fatalf("the first page = %v (err %v), want two records", actionsOf(rows), err)
	}
	secondPage, err := store.ListAuditRecords(ctx, audit.ListFilter{Limit: 2, BeforeSequence: rows[len(rows)-1].DeliverySequence})
	if err != nil {
		t.Fatalf("the second page error = %v, want nil", err)
	}
	if len(secondPage) != 2 || secondPage[0].Action != audit.ActionReplicaTransitioned {
		t.Fatalf("the second page = %v, want the next two older records", actionsOf(secondPage))
	}
}

func actionsOf(rows []audit.Row) []string {
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, string(row.Action))
	}
	return names
}

func TestTheLedgerDeliversThroughTheUnifiedMachinery(t *testing.T) {
	store := openAuditStore(t)
	ctx := context.Background()
	for index := range 3 {
		if _, err := store.AppendAuditRecord(ctx, prepareAudit(t,
			audit.Action(audit.ActionDownloadEnqueued), audit.DesiredStateRevisionTrigger(uint64(7+index)))); err != nil {
			t.Fatalf("AppendAuditRecord() error = %v, want nil", err)
		}
	}

	// The Phase B shape: the ledger is a stream in the unified
	// sequenced-delivery machinery, exactly as the outbox is.
	stream := audit.NewDeliveryStream(store, nil)

	// The cursor guard, shared with the outbox: a cursor at or beyond
	// MaxInt64 is refused, not wrapped.
	_, err := stream.ReplayAbove(ctx, 9223372036854775807)
	if err == nil || !strings.Contains(err.Error(), "refusing to replay this inference node's audit records from cursor") {
		t.Fatalf("ReplayAbove(MaxInt64) error = %v, want the unrepresentable-cursor refusal", err)
	}

	// The replay: everything above the acknowledged cursor, oldest first.
	replayed, err := stream.ReplayAbove(ctx, 1)
	if err != nil {
		t.Fatalf("ReplayAbove(1) error = %v, want nil", err)
	}
	if len(replayed) != 2 || replayed[0].DeliverySequence != 2 || replayed[1].DeliverySequence != 3 {
		t.Fatalf("the replay = %v, want the two records above the cursor, oldest first", replayed)
	}

	// The acknowledge is inclusive and durable; a fresh stream resumes
	// exactly above it.
	if err := stream.AcknowledgeCursor(ctx, 2); err != nil {
		t.Fatalf("AcknowledgeCursor(2) error = %v, want nil", err)
	}
	afterAck, err := audit.NewDeliveryStream(store, nil).ReplayAbove(ctx, 2)
	if err != nil || len(afterAck) != 1 || afterAck[0].DeliverySequence != 3 {
		t.Fatalf("the replay after the acknowledge = %v (err %v), want only the unacknowledged record", afterAck, err)
	}
	rows, err := store.ReadAuditRecordsAbove(ctx, 0)
	if err != nil || len(rows) != 3 {
		t.Fatalf("ReadAuditRecordsAbove(0) = %d rows (err %v), want all three", len(rows), err)
	}
	if !rows[0].Acknowledged || !rows[1].Acknowledged || rows[2].Acknowledged {
		t.Fatalf("the acknowledged flags = %v %v %v, want the first two acknowledged (inclusive)",
			rows[0].Acknowledged, rows[1].Acknowledged, rows[2].Acknowledged)
	}
	highest, err := store.HighestAuditSequence(ctx)
	if err != nil || highest != 3 {
		t.Fatalf("HighestAuditSequence() = %d (err %v), want 3", highest, err)
	}
	// A record the delivery can never carry is set aside: it stays in the
	// ledger and the delivery never offers it again.
	if err := store.SetAsideAuditRecord(ctx, 3, "record 3 can never be delivered: a ___probe___ reason"); err != nil {
		t.Fatalf("SetAsideAuditRecord(3) error = %v, want nil", err)
	}
	if deliverable, err := store.ReadAuditRecordsAbove(ctx, 2); err != nil || len(deliverable) != 0 {
		t.Fatalf("ReadAuditRecordsAbove(2) after the set-aside = %v (err %v), want nothing", deliverable, err)
	}
	if err := store.SetAsideAuditRecord(ctx, 3, "again"); err == nil ||
		!strings.Contains(err.Error(), "no such record waiting for delivery") {
		t.Fatalf("setting the same record aside twice = %v, want the refusal", err)
	}
	if _, err := store.db.ExecContext(ctx,
		"UPDATE inference_node_audit_log SET set_aside_at = NULL, set_aside_reason = NULL WHERE delivery_sequence = 3"); err != nil {
		t.Fatal(err)
	}

	// The loop itself runs over the ledger without acknowledging anything.
	// The sent sequences are mutex-guarded: the loop runs on its own
	// goroutine and the poll below reads them from this one.
	var sentMu sync.Mutex
	sent := make([]int64, 0, 1)
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	replayFinished := make(chan struct{})
	go func() {
		defer close(done)
		sequenceddelivery.Deliver(loopCtx, stream, 2, sequenceddelivery.Loop[audit.Row]{
			Send: func(_ context.Context, row audit.Row) error {
				sentMu.Lock()
				sent = append(sent, row.DeliverySequence)
				sentMu.Unlock()
				return nil
			},
			WaitForAppend: func(ctx context.Context) error {
				close(replayFinished) // the replay round has finished, including any sends
				<-ctx.Done()
				return ctx.Err()
			},
			RetryDelay: time.Millisecond,
		})
	}()
	select {
	case <-replayFinished:
	case <-time.After(30 * time.Second):
		cancel()
		<-done
		t.Fatal("the audit delivery replay did not finish")
	}
	cancel()
	<-done
	sentMu.Lock()
	first := int64(0)
	if len(sent) > 0 {
		first = sent[0]
	}
	count := len(sent)
	sentMu.Unlock()
	if count == 0 || first != 3 {
		t.Fatalf("the delivery loop sent %d records (first %d), want the one unacknowledged record", count, first)
	}
	rows, err = store.ReadAuditRecordsAbove(ctx, 0)
	if err != nil || rows[2].Acknowledged {
		t.Fatalf("the newest record's acknowledged flag = %v after the loop delivered it; sending is not storing (err %v)",
			rows[2].Acknowledged, err)
	}
}

// TestAnAuditCursorAboveTheLedgerIsRefusedAndAcknowledgesNothing: a cursor of a
// ledger this node no longer has must not mark this ledger's records delivered.
func TestAnAuditCursorAboveTheLedgerIsRefusedAndAcknowledgesNothing(t *testing.T) {
	stream := audit.NewDeliveryStream(openAuditStore(t), nil)
	if _, err := stream.ReplayAbove(t.Context(), 1_000_000); err == nil || !strings.Contains(err.Error(), "1000000") {
		t.Fatalf("ReplayAbove() error = %v, want a refusal naming the cursor", err)
	}
}

// TestAPhaseTransitionReturnsTheEventsSequenceNotTheLedgerRows pins the
// defect this change fixes: the sequence was read after the audit insert,
// so it named the ledger row's rowid — the two AUTOINCREMENT counters
// diverge as soon as either table carries any other row, and every
// sequence this seam returned was wrong on a running node while the
// fresh-store test passed only because both counters were 1.
func TestAPhaseTransitionReturnsTheEventsSequenceNotTheLedgerRows(t *testing.T) {
	store := openAuditStore(t)
	ctx := context.Background()
	replicaID := "replica-1"
	if err := store.UpsertInferenceServiceReplica(ctx, InferenceServiceReplicaRow{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
		DesiredStateRevision:      7,
		Phase:                     "INFERENCE_SERVICE_REPLICA_PHASE_PENDING",
		CreatedAt:                 time.Now().UTC(),
		UpdatedAt:                 time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v, want nil", err)
	}

	// Diverge the counters: one ledger-only row (a download decision the
	// recorder writes with no node event beside it).
	recorder := audit.NewRecorder(store)
	if err := recorder.RecordDownloadEnqueued(ctx, 7, "weight-1", "job-1", "weights/weight-1", false); err != nil {
		t.Fatalf("RecordDownloadEnqueued() error = %v, want nil", err)
	}

	// The transition: its node event is the outbox's second row (sequence
	// 2) while its ledger row is the ledger's third — the value this seam
	// once returned.
	auditRow := prepareAudit(t, audit.ActionReplicaTransitioned, audit.DesiredStateRevisionTrigger(7))
	sequence, err := store.RecordInferenceServiceReplicaPhaseTransition(ctx,
		replicaID, "INFERENCE_SERVICE_REPLICA_PHASE_READY", NodeEventAppend{
			EventID:     "event-1",
			PayloadKind: "inference-service-replica-event",
			Protobuf:    []byte("the serialized phase-changed event"),
			OccurredAt:  time.Now().UTC(),
		}, auditRow)
	if err != nil {
		t.Fatalf("RecordInferenceServiceReplicaPhaseTransition() error = %v, want nil", err)
	}

	events, err := store.ListNodeEventsAbove(ctx, "inference-service-replica-event", 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("the outbox holds %d events (err %v), want the one transition event", len(events), err)
	}
	if sequence != events[0].EventSequence {
		t.Fatalf("the returned sequence = %d, want the event's own %d: the audit log row's rowid was returned instead",
			sequence, events[0].EventSequence)
	}
	ledgerRows, err := store.ListAuditRecords(ctx, audit.ListFilter{})
	if err != nil || len(ledgerRows) != 2 {
		t.Fatalf("the audit log holds %d rows (err %v), want the download decision and the transition", len(ledgerRows), err)
	}
}
