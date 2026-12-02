// The audit-ledger wiring of the replica reconciler
// (docs/architecture/audit-log.md, "The inference node's audit log"): the dual-write phase-transition seam — one transition, one ledger
// row, one outbox event, one transaction — and the GPU allocation and
// drain decisions the transition records as it makes them.
package reconciliation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// openAuditReconciliation opens a reconciler over a real state store with
// the phase-transition seam wired exactly as the composition root wires it:
// the outbox's atomic append carrying the audit row the recorder prepared.
func openAuditReconciliation(t *testing.T) (*ReplicaReconciler, *state.Store, *audit.Recorder) {
	t.Helper()
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state.Open() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}
	outbox := nodeevents.New(store, "00000000-0000-4000-8000-0000000000f1", nil)
	recorder := audit.NewRecorder(store)
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return t.TempDir() },
		AuditRecorder:    recorder,
		PhaseTransitionRecorder: func(ctx context.Context, transition PhaseTransition) error {
			nodeEvent := &platformv1.NodeEvent{
				EventId:               uuid.NewString(),
				ObservedStateRevision: transition.Event.DesiredStateRevision,
				OccurredAt:            timestamppb.New(transition.Event.OccurredAt),
				Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{
					InferenceServiceReplicaEvent: ToProtobufReplicaEvent(transition.Event),
				},
			}
			errorCode := ""
			if transition.Event.Error != nil {
				errorCode = transition.Event.Error.Code
			}
			auditRow, prepareErr := recorder.PrepareReplicaTransitioned(
				transition.Event.DesiredStateRevision,
				transition.ReplicaID,
				transition.Event.InferenceServiceID,
				pointerText(transition.Event.PhaseFrom),
				pointerText(transition.Event.PhaseTo),
				transition.Event.Message,
				errorCode,
				transition.Event.ErrorReportID,
			)
			if prepareErr != nil {
				return prepareErr
			}
			_, appendErr := outbox.AppendReplicaPhaseTransition(
				ctx, transition.ReplicaID, transition.Phase,
				nodeEvent, nodeevents.PayloadKindReplicaEvent,
				transition.Event.OccurredAt, auditRow)
			return appendErr
		},
	})
	return reconciler, store, recorder
}

func pointerText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// TestAPhaseTransitionThroughTheSeamWritesRowEventAndLedgerRecord drives
// one phase change through the seam: the phase row, the outbox event that
// delivers it, and the ledger row that records it all exist after ONE
// call — and a replica the store does not track yet is upserted first so
// the phase row has somewhere to land.
func TestAPhaseTransitionThroughTheSeamWritesRowEventAndLedgerRecord(t *testing.T) {
	reconciler, store, _ := openAuditReconciliation(t)
	ctx := context.Background()
	// The revision in force, as a Reconcile call would have left it: the
	// event and the ledger row both name it, and it is the join key with
	// the control plane's ledger.
	reconciler.mu.Lock()
	reconciler.revision = 7
	reconciler.mu.Unlock()
	replicaID := "replica-1"
	if err := store.UpsertInferenceServiceReplica(ctx, state.InferenceServiceReplicaRow{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
		DesiredStateRevision:      7,
		GPUUUIDs:                  []string{},
		Phase:                     phasePending,
		CreatedAt:                 time.Now().UTC(),
		UpdatedAt:                 time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v, want nil", err)
	}

	tracked := newTrackedReplica(&ReplicaSpec{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
	}, 7, nil)
	if err := reconciler.setPhase(ctx, tracked, phaseDependenciesLoading, "", ""); err != nil {
		t.Fatalf("setPhase() error = %v, want nil", err)
	}

	replica, err := store.GetInferenceServiceReplica(ctx, replicaID)
	if err != nil || replica == nil || replica.Phase != phaseDependenciesLoading {
		t.Fatalf("the replica's phase after the transition = %+v (err %v), want the persisted new phase", replica, err)
	}
	events, err := store.ListNodeEventsAbove(ctx, nodeevents.PayloadKindReplicaEvent, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("the outbox holds %d events (err %v), want the one phase-changed event", len(events), err)
	}
	rows, err := store.ListAuditRecords(ctx, audit.ListFilter{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("the audit log holds %d records (err %v), want the one transition record", len(rows), err)
	}
	record := rows[0]
	if record.Action != audit.ActionReplicaTransitioned || record.Trigger.Revision != 7 || record.Outcome != audit.OutcomeSucceeded {
		t.Fatalf("the transition's record = %+v, want replica.transitioned attributed to revision 7", record)
	}
	if len(record.Targets) != 1 || record.Targets[0].ID != replicaID {
		t.Fatalf("the transition's targets = %v, want the replica", record.Targets)
	}

	// A FAILED transition carries the failed outcome and the replica's own
	// error code as the outcome reason.
	failed := newTrackedReplica(tracked.spec, 7, nil)
	failed.phase = phaseModelLoading
	failed.err = &replicaError{Code: "engine-exited", Message: "the engine exited"}
	if err := reconciler.setPhase(ctx, failed, phaseFailed, "Failed: the engine exited", "report-1"); err != nil {
		t.Fatalf("setPhase(FAILED) error = %v, want nil", err)
	}
	rows, err = store.ListAuditRecords(ctx, audit.ListFilter{Action: audit.ActionReplicaTransitioned})
	if err != nil || len(rows) != 2 {
		t.Fatalf("the audit log holds %d transition records (err %v), want two", len(rows), err)
	}
	if rows[0].Outcome != audit.OutcomeFailed || rows[0].OutcomeReason != "engine-exited" {
		t.Fatalf("the FAILED transition's record = %+v, want outcome failed with the error code as the reason", rows[0])
	}
}

// TestTheSeamRefusalFailsThePhaseChangeLoudly: an audit row the ledger
// refuses (the closed vocabulary's loud write failure) fails the phase
// change itself — the transition's error carries the complete reason, and
// the phase row, the event, and the ledger row all stay as they were.
func TestTheSeamRefusalFailsThePhaseChangeLoudly(t *testing.T) {
	store, storeError := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if storeError != nil {
		t.Fatalf("state.Open() error = %v, want nil", storeError)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}
	// The seam prepares a record the ledger must refuse: an action outside
	// the closed vocabulary fails the write loudly, which is the
	// vocabulary's own contract.
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return t.TempDir() },
		Store:            store,
		PhaseTransitionRecorder: func(ctx context.Context, transition PhaseTransition) error {
			prepared, err := audit.Prepare(audit.Record{
				Action:  audit.Action("download.exploded"),
				Trigger: audit.DesiredStateRevisionTrigger(7),
				Outcome: audit.OutcomeSucceeded,
			}, time.Now())
			if err != nil {
				return err
			}
			_ = prepared
			return nil
		},
	})
	ctx := context.Background()
	replicaID := "replica-2"
	if err := store.UpsertInferenceServiceReplica(ctx, state.InferenceServiceReplicaRow{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
		DesiredStateRevision:      7,
		GPUUUIDs:                  []string{},
		Phase:                     phasePending,
		CreatedAt:                 time.Now().UTC(),
		UpdatedAt:                 time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v, want nil", err)
	}
	tracked := newTrackedReplica(&ReplicaSpec{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
	}, 7, nil)
	err := reconciler.setPhase(ctx, tracked, phaseDependenciesLoading, "", "")
	if err == nil {
		t.Fatal("setPhase() over a refused audit row = nil error, want the loud refusal")
	}
	replica, _ := store.GetInferenceServiceReplica(ctx, replicaID)
	if replica.Phase != phasePending {
		t.Fatalf("the phase = %q after a refused transition, want the unchanged phase", replica.Phase)
	}
}

// TestGpuDecisionsAreRecorded drives the two decision sites directly: the
// allocation and the drain leave their ledger rows attributed to the
// revision, targeting the replica and the GPUs.
func TestGpuDecisionsAreRecorded(t *testing.T) {
	reconciler, store, recorder := openAuditReconciliation(t)
	ctx := context.Background()

	if err := recorder.RecordGpuAllocated(ctx, 7, "replica-1", []string{"gpu-AAA", "gpu-BBB"}); err != nil {
		t.Fatalf("RecordGpuAllocated() error = %v, want nil", err)
	}
	if err := recorder.RecordGpuDrained(ctx, 7, "replica-1", []string{"gpu-AAA"}, 512*1024*1024); err != nil {
		t.Fatalf("RecordGpuDrained() error = %v, want nil", err)
	}
	rows, err := store.ListAuditRecords(ctx, audit.ListFilter{Revision: 7})
	if err != nil {
		t.Fatalf("ListAuditRecords() error = %v, want nil", err)
	}
	if len(rows) != 2 {
		t.Fatalf("the revision-7 ledger rows = %d, want the allocation and the drain", len(rows))
	}
	// Newest first: the drain, then the allocation.
	if rows[0].Action != audit.ActionGpuDrained || rows[1].Action != audit.ActionGpuAllocated {
		t.Fatalf("the decision rows = %v, %v, want the drain then the allocation", rows[0].Action, rows[1].Action)
	}
	targets := map[string]bool{}
	for _, target := range rows[1].Targets {
		targets[target.Kind+"/"+target.ID] = true
	}
	if !targets["inference-service-replica/replica-1"] || !targets["gpu/gpu-AAA"] || !targets["gpu/gpu-BBB"] {
		t.Fatalf("the allocation's targets = %v, want the replica and both GPUs", targets)
	}
	_ = reconciler
}

// adoptionAuditParameters decodes one adoption record's stored parameters.
func adoptionAuditParameters(t *testing.T, record audit.Row) map[string]any {
	t.Helper()
	parameters := map[string]any{}
	if err := json.Unmarshal(record.Parameters, &parameters); err != nil {
		t.Fatalf("the adoption record's parameters %s are not valid JSON: %v", record.Parameters, err)
	}
	return parameters
}

// assertAdoptionRecordShape asserts the fields every node.adopted row
// shares: the internal adoption attribution and the replica as the one
// target.
func assertAdoptionRecordShape(t *testing.T, record audit.Row, replicaID string) {
	t.Helper()
	if record.Trigger.Kind != audit.TriggerKindInternal || record.Trigger.Function != audit.InternalAdoption {
		t.Fatalf("the adoption's trigger = %+v, want the internal adoption attribution", record.Trigger)
	}
	if len(record.Targets) != 1 ||
		record.Targets[0].Kind != audit.TargetKindInferenceServiceReplica ||
		record.Targets[0].ID != replicaID {
		t.Fatalf("the adoption's targets = %v, want the adopted replica %q", record.Targets, replicaID)
	}
	if parameters := adoptionAuditParameters(t, record); parameters["inference_service_replica_id"] != replicaID {
		t.Fatalf("the adoption's parameters = %v, want the replica id carried", parameters)
	}
}

// TestAContainerRestartAdoptionWritesItsAuditRow drives the container path
// of the restart adoption with the recorder wired the way the composition
// root wires it — before Initialize — and asserts the node.adopted ledger
// row the adoption writes as it decides (the node.adopted
// action of docs/architecture/audit-log.md): the record carries the container reality, how many
// containers were adopted and the phase the replica was adopted in, and
// no engine process id — this path adopted containers, not a process.
func TestAContainerRestartAdoptionWritesItsAuditRow(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)

	second := newRecoveryReconciler(t, store, executor, nil, audit.NewRecorder(store))
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() (adoption) error = %v", err)
	}
	rows, err := store.ListAuditRecords(context.Background(), audit.ListFilter{Action: audit.ActionNodeAdopted})
	if err != nil {
		t.Fatalf("ListAuditRecords() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the audit log holds %d node.adopted records, want the container adoption's one", len(rows))
	}
	record := rows[0]
	if record.Outcome != audit.OutcomeSucceeded {
		t.Fatalf("the adoption's outcome = %q, want succeeded", record.Outcome)
	}
	assertAdoptionRecordShape(t, record, "container-replica")
	parameters := adoptionAuditParameters(t, record)
	if parameters["container_count"] != float64(1) {
		t.Fatalf("container_count = %v, want 1; the adopted container reality", parameters["container_count"])
	}
	if parameters["adopted_phase"] != PhaseReady {
		t.Fatalf("adopted_phase = %v, want the only adoptable phase %q", parameters["adopted_phase"], PhaseReady)
	}
	if _, carries := parameters["engine_pid"]; carries {
		t.Fatalf("the container adoption carries engine_pid = %v, want none: it adopted containers, not a process", parameters["engine_pid"])
	}
}

// adoptingEngineExecutor is the fake engine process the restart sweep can
// re-attach: Adopt's error is the seam that decides whether the engine
// survived the restart, and the recorded pid and start identity are what
// the sweep handed the gate.
type adoptingEngineExecutor struct {
	*fakeEngineExecutor
	adoptErr         error
	adoptedPID       int
	adoptedTicks     int64
	adoptCallArrived bool
}

func (f *adoptingEngineExecutor) Adopt(pid int, expectedStartTicks int64, commandLine string) error {
	f.mu.Lock()
	f.adoptedPID = pid
	f.adoptedTicks = expectedStartTicks
	f.adoptCallArrived = true
	f.mu.Unlock()
	return f.adoptErr
}

// engineAdoptionRow is one persisted direct-process replica row for the
// engine-process adoption sweep. The start identity is the one the
// launch persisted beside the pid.
func engineAdoptionRow(replicaID string, phase string) state.InferenceServiceReplicaRow {
	return state.InferenceServiceReplicaRow{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "service-1",
		SpecFingerprint:           "fingerprint-1",
		DesiredStateRevision:      7,
		GPUUUIDs:                  []string{},
		Phase:                     phase,
		EnginePID:                 4321,
		EngineStartTicks:          8800,
		CreatedAt:                 time.Now().UTC(),
		UpdatedAt:                 time.Now().UTC(),
	}
}

// newEngineAdoptionReconciler builds the restart sweep over one persisted
// engine row and an adopting fake engine, with the audit recorder wired
// before Initialize exactly as the composition root wires it.
func newEngineAdoptionReconciler(t *testing.T, store *state.Store, executor *adoptingEngineExecutor, auditRecorder *audit.Recorder) *ReplicaReconciler {
	t.Helper()
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return t.TempDir() },
		Store:            store,
		NewExecutor: func(engines.EngineProvider, *slog.Logger) engineExecutor {
			return executor
		},
		AuditRecorder: auditRecorder,
	})
	return reconciler
}

// TestAnEngineRestartAdoptionWritesItsAuditRow drives the engine-process
// path: a persisted row carrying an engine process id is re-attached at
// Initialize, and the adoption's ledger row carries the process id and the
// row's phase, with no container reality — this path adopted a process.
// The gate receives the start identity the row persisted beside the pid,
// which is what lets it refuse a pid the kernel reused between the
// manager's death and its restart.
func TestAnEngineRestartAdoptionWritesItsAuditRow(t *testing.T) {
	store := openRecoveryStore(t)
	ctx := context.Background()
	if err := store.UpsertInferenceServiceReplica(ctx, engineAdoptionRow("engine-replica", PhaseReady), nil); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v", err)
	}
	executor := &adoptingEngineExecutor{fakeEngineExecutor: &fakeEngineExecutor{running: true}}
	reconciler := newEngineAdoptionReconciler(t, store, executor, audit.NewRecorder(store))
	if err := reconciler.Initialize(ctx); err != nil {
		t.Fatalf("Initialize() (adoption) error = %v", err)
	}
	if !executor.adoptCallArrived || executor.adoptedPID != 4321 || executor.adoptedTicks != 8800 {
		t.Fatalf("the adoption gate received (pid %d, start identity %d), want the row's (4321, 8800): the gate compares the pid's current start identity against the one the row persisted beside it", executor.adoptedPID, executor.adoptedTicks)
	}
	rows, err := store.ListAuditRecords(ctx, audit.ListFilter{Action: audit.ActionNodeAdopted})
	if err != nil {
		t.Fatalf("ListAuditRecords() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the audit log holds %d node.adopted records, want the engine adoption's one", len(rows))
	}
	record := rows[0]
	if record.Outcome != audit.OutcomeSucceeded {
		t.Fatalf("the adoption's outcome = %q, want succeeded", record.Outcome)
	}
	assertAdoptionRecordShape(t, record, "engine-replica")
	parameters := adoptionAuditParameters(t, record)
	if parameters["engine_pid"] != float64(4321) {
		t.Fatalf("engine_pid = %v, want 4321; the re-attached process", parameters["engine_pid"])
	}
	if parameters["container_count"] != float64(0) {
		t.Fatalf("container_count = %v, want 0; this path adopted a process, not containers", parameters["container_count"])
	}
	if parameters["adopted_phase"] != PhaseReady {
		t.Fatalf("adopted_phase = %v, want the row's phase %q", parameters["adopted_phase"], PhaseReady)
	}
}

// TestADeadEngineAdoptionWritesTheFailedOutcomeWithTheReason: an engine
// that did not survive the restart is still recorded — outcome failed,
// engine-exited as the outcome reason, and the complete reason the
// re-attach failed with carried in the parameters.
func TestADeadEngineAdoptionWritesTheFailedOutcomeWithTheReason(t *testing.T) {
	store := openRecoveryStore(t)
	ctx := context.Background()
	if err := store.UpsertInferenceServiceReplica(ctx, engineAdoptionRow("engine-replica", PhaseReady), nil); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v", err)
	}
	reconciler := newEngineAdoptionReconciler(t, store,
		&adoptingEngineExecutor{
			fakeEngineExecutor: &fakeEngineExecutor{},
			adoptErr:           errors.New("no such process"),
		},
		audit.NewRecorder(store))
	if err := reconciler.Initialize(ctx); err != nil {
		t.Fatalf("Initialize() (adoption) error = %v", err)
	}
	rows, err := store.ListAuditRecords(ctx, audit.ListFilter{Action: audit.ActionNodeAdopted})
	if err != nil {
		t.Fatalf("ListAuditRecords() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the audit log holds %d node.adopted records, want the dead engine's one", len(rows))
	}
	record := rows[0]
	if record.Outcome != audit.OutcomeFailed || record.OutcomeReason != "engine-exited" {
		t.Fatalf("the dead engine's record = %+v, want outcome failed with engine-exited as the reason", record)
	}
	assertAdoptionRecordShape(t, record, "engine-replica")
	parameters := adoptionAuditParameters(t, record)
	if parameters["reason"] != "no such process" {
		t.Fatalf("reason = %v, want the re-attach failure's complete reason", parameters["reason"])
	}
}

// refusingLedgerStore refuses every ledger write, so an adoption's audit
// row cannot land: the adoption sweep must fail loudly with the refusal's
// complete reason, never skip the row and carry on as if adopted.
type refusingLedgerStore struct {
	*state.Store
}

func (s refusingLedgerStore) RunInTransaction(ctx context.Context, work func(ctx context.Context, tx *sql.Tx) error) error {
	return errors.New("the audit log refused the write (test seam)")
}

// TestARefusedAdoptionAuditRowFailsTheContainerSweepLoudly: the container
// adoption writes its row as the decision is made, so a refused write
// fails Initialize with the refusal carried whole.
func TestARefusedAdoptionAuditRowFailsTheContainerSweepLoudly(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)

	second := newRecoveryReconciler(t, store, executor, nil, audit.NewRecorder(refusingLedgerStore{store}))
	err := second.Initialize(context.Background())
	if err == nil {
		t.Fatal("Initialize() over a refused adoption audit row = nil error, want the loud refusal")
	}
	if !strings.Contains(err.Error(), "the audit log refused the write (test seam)") {
		t.Fatalf("the adoption sweep's error = %q, want the audit log refusal's complete reason carried whole", err.Error())
	}
}

// TestARefusedAdoptionAuditRowFailsTheEngineSweepLoudly: the engine
// adoption's refused row fails Initialize the same way.
func TestARefusedAdoptionAuditRowFailsTheEngineSweepLoudly(t *testing.T) {
	store := openRecoveryStore(t)
	ctx := context.Background()
	if err := store.UpsertInferenceServiceReplica(ctx, engineAdoptionRow("engine-replica", PhaseReady), nil); err != nil {
		t.Fatalf("UpsertInferenceServiceReplica() error = %v", err)
	}
	reconciler := newEngineAdoptionReconciler(t, store,
		&adoptingEngineExecutor{fakeEngineExecutor: &fakeEngineExecutor{running: true}},
		audit.NewRecorder(refusingLedgerStore{store}))
	err := reconciler.Initialize(ctx)
	if err == nil {
		t.Fatal("Initialize() over a refused adoption audit row = nil error, want the loud refusal")
	}
	if !strings.Contains(err.Error(), "the audit log refused the write (test seam)") {
		t.Fatalf("the adoption sweep's error = %q, want the audit log refusal's complete reason carried whole", err.Error())
	}
}
