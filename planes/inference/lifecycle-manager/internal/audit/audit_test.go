package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fakeTransactionStore is the ledger seam in memory: it counts the records
// and can be told to refuse one, so the same-transaction discipline's
// failure paths are provable without a database (the state package's tests
// prove them against the real one).
type fakeTransactionStore struct {
	records    []PreparedRecord
	refuseWith error
}

func (f *fakeTransactionStore) RunInTransaction(ctx context.Context, work func(ctx context.Context, tx *sql.Tx) error) error {
	// The work never sees a real transaction here; the refusal is what the
	// tests exercise, and a refused work is a rolled-back work.
	if f.refuseWith != nil {
		return f.refuseWith
	}
	return work(ctx, nil)
}

func (f *fakeTransactionStore) AppendAuditRecordInTransaction(_ context.Context, _ *sql.Tx, record PreparedRecord) error {
	f.records = append(f.records, record)
	return nil
}

func TestPrepareRefusesAnUnknownActionLoudly(t *testing.T) {
	_, err := Prepare(Record{
		Action:  Action("download.exploded"),
		Trigger: DesiredStateRevisionTrigger(7),
		Outcome: OutcomeSucceeded,
	}, time.Now())
	if err == nil {
		t.Fatal("Prepare() of an unknown action = nil error, want the loud refusal")
	}
	if !strings.Contains(err.Error(), "names none") || !strings.Contains(err.Error(), "download.enqueued") {
		t.Fatalf("the refusal = %v, want the vocabulary named in it", err)
	}
	if !strings.Contains(err.Error(), "added to the vocabulary deliberately") {
		t.Fatalf("the refusal = %v, want the deliberate-change rule named in it", err)
	}
}

func TestTheClosedVocabularyIsExactlyTheWiredStateMachines(t *testing.T) {
	// The vocabulary's members, one per wiring site's state machine; the
	// count and the spellings are pinned so an accidental rename or
	// addition is a visible diff, not a silent drift.
	want := []string{
		"download.enqueued", "download.claimed", "download.cancelled",
		"download.dismissed", "download.failed",
		"model-weight.added", "model-weight.removed",
		"cached-file-set-directory.changed",
		"replica.transitioned",
		"gpu.allocated", "gpu.drained",
		"gpu.health-event-detected",
		"node.adopted", "node.unclean-shutdown-detected",
		"control-plane-address.switched",
		"maintenance.started", "maintenance.entered", "maintenance.ended",
		"software-update.pinned", "software-update.installed",
		"software-update.switched", "software-update.healthy",
		"software-update.rolled-back", "software-update.failed",
		"software-update.restored", "software-update.pruned",
	}
	got := actionList()
	if len(got) != len(want) {
		t.Fatalf("actionList() = %d members (%v), want %d", len(got), got, len(want))
	}
	for _, action := range want {
		if !ActionsContains(Action(action)) {
			t.Fatalf("actionList() is missing %q; the wired vocabulary is %v", action, got)
		}
	}
	if !strings.Contains(ActionNames(), "node.unclean-shutdown-detected") {
		t.Fatalf("ActionNames() = %q, want every member named", ActionNames())
	}
	if !strings.Contains(ActionNames(), "software-update.restored") {
		t.Fatalf("ActionNames() = %q, want every member named", ActionNames())
	}
}

// TestTheSoftwareUpdateLifecycleReachesTheLedger pins the defect this
// change fixes: the seven software-update actions were declared and wired
// but absent from the closed vocabulary, so every one of their records
// failed Prepare's refusal and the callers discarded the error — the
// update lifecycle was silently absent from the ledger. One round trip
// per action, through the recorder's own methods, proves the wiring writes.
func TestTheSoftwareUpdateLifecycleReachesTheLedger(t *testing.T) {
	store := &fakeTransactionStore{}
	recorder := NewRecorder(store)
	ctx := context.Background()

	if err := recorder.RecordSoftwareUpdatePinned(ctx, 7, "3.2.0-rc.5", "digest"); err != nil {
		t.Fatalf("RecordSoftwareUpdatePinned() = %v, want nil", err)
	}
	if err := recorder.RecordSoftwareUpdateInstalled(ctx, "3.2.0-rc.5", "3.1.9"); err != nil {
		t.Fatalf("RecordSoftwareUpdateInstalled() = %v, want nil", err)
	}
	if err := recorder.RecordSoftwareUpdateSwitched(ctx, "3.2.0-rc.5", "3.1.9"); err != nil {
		t.Fatalf("RecordSoftwareUpdateSwitched() = %v, want nil", err)
	}
	if err := recorder.RecordSoftwareUpdateHealthy(ctx, "3.2.0-rc.5"); err != nil {
		t.Fatalf("RecordSoftwareUpdateHealthy() = %v, want nil", err)
	}
	if err := recorder.RecordSoftwareUpdateRolledBack(ctx, "3.2.0-rc.5", "3.1.9"); err != nil {
		t.Fatalf("RecordSoftwareUpdateRolledBack() = %v, want nil", err)
	}
	if err := recorder.RecordSoftwareUpdateFailed(ctx, 7, "3.2.0-rc.5", "download-failed", "the reason", true); err != nil {
		t.Fatalf("RecordSoftwareUpdateFailed() = %v, want nil", err)
	}
	if err := recorder.RecordSoftwareUpdateRestored(ctx, "3.2.0-rc.5", "state-backups"); err != nil {
		t.Fatalf("RecordSoftwareUpdateRestored() = %v, want nil", err)
	}

	want := []Action{
		ActionSoftwareUpdatePinned,
		ActionSoftwareUpdateInstalled,
		ActionSoftwareUpdateSwitched,
		ActionSoftwareUpdateHealthy,
		ActionSoftwareUpdateRolledBack,
		ActionSoftwareUpdateFailed,
		ActionSoftwareUpdateRestored,
	}
	if len(store.records) != len(want) {
		t.Fatalf("the audit log holds %d records, want %d", len(store.records), len(want))
	}
	for index, action := range want {
		if store.records[index].Action != action {
			t.Fatalf("record %d = %q, want %q", index, store.records[index].Action, action)
		}
	}
}

func TestPrepareRefusesAnInvalidTrigger(t *testing.T) {
	cases := []struct {
		name    string
		trigger Trigger
		want    string
	}{
		{"an unknown kind", Trigger{Kind: triggerKind("api")}, "is not one of"},
		{"a revision trigger without its revision", Trigger{Kind: TriggerKindDesiredStateRevision}, "revision 0 names none"},
		{"a revision trigger with a function pointer", Trigger{Kind: TriggerKindDesiredStateRevision, Revision: 7, Function: "f"}, "names both"},
		{"an internal trigger without its pointer", Trigger{Kind: TriggerKindInternal}, "names none"},
		{"an internal trigger with a revision", Trigger{Kind: TriggerKindInternal, Revision: 7, Function: "f"}, "names both"},
	}
	for _, testCase := range cases {
		_, err := Prepare(Record{Action: ActionModelWeightAdded, Trigger: testCase.trigger, Outcome: OutcomeSucceeded}, time.Now())
		if err == nil || !strings.Contains(err.Error(), testCase.want) {
			t.Fatalf("%s: Prepare() error = %v, want a refusal containing %q", testCase.name, err, testCase.want)
		}
	}
}

func TestPrepareRefusesAnInvalidOutcome(t *testing.T) {
	_, err := Prepare(Record{
		Action:  ActionDownloadFailed,
		Trigger: InternalTrigger(InternalDownloadFailure),
		Outcome: outcome("exploded"),
	}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "the outcomes are") {
		t.Fatalf("Prepare() error = %v, want the outcome refusal naming the three outcomes", err)
	}
}

func TestPrepareMintsTheIDAndTimestampAndKeepsGivenOnes(t *testing.T) {
	now := time.Date(2026, 9, 11, 14, 0, 0, 0, time.UTC)
	prepared, err := Prepare(Record{
		Action:  ActionDownloadEnqueued,
		Trigger: DesiredStateRevisionTrigger(7),
		Outcome: OutcomeSucceeded,
	}, now)
	if err != nil {
		t.Fatalf("Prepare() error = %v, want nil", err)
	}
	if prepared.OccurredAt != now {
		t.Fatalf("OccurredAt = %v, want the supplied clock's now", prepared.OccurredAt)
	}
	if len(prepared.AuditLogID) != 36 {
		t.Fatalf("AuditLogID = %q, want a minted UUID", prepared.AuditLogID)
	}
	given := "00000000-0000-4000-8000-0000000000f1"
	prepared, err = Prepare(Record{
		AuditLogID: given,
		Action:     ActionDownloadEnqueued,
		Trigger:    DesiredStateRevisionTrigger(7),
		Outcome:    OutcomeSucceeded,
	}, now)
	if err != nil || prepared.AuditLogID != given {
		t.Fatalf("Prepare() with a given id = (%q, %v), want the given id kept", prepared.AuditLogID, err)
	}
	_, err = Prepare(Record{
		AuditLogID: "not-a-uuid",
		Action:     ActionDownloadEnqueued,
		Trigger:    DesiredStateRevisionTrigger(7),
		Outcome:    OutcomeSucceeded,
	}, now)
	if err == nil || !strings.Contains(err.Error(), "which is not a UUID") {
		t.Fatalf("Prepare() with a malformed id error = %v, want the UUID refusal", err)
	}
}

func TestParametersDropCredentialNamedFieldsEntirely(t *testing.T) {
	prepared, err := Prepare(Record{
		Action:  ActionNodeUncleanShutdownDetected,
		Trigger: InternalTrigger(InternalUncleanShutdown),
		Outcome: OutcomeSucceeded,
		Parameters: map[string]any{
			"model_weight":  "org--repo",
			"password":      "hunter2",
			"api_key":       "sk-live-999",
			"token":         "bearer-secret",
			"secret":        "s3cr3t",
			"signature":     "signed",
			"nested":        map[string]any{"license_key": "LK-1", "keep": "me"},
			"tokenizer":     "a routine diagnostic field, never a secret",
			"prompt_tokens": 128,
		},
	}, time.Now())
	if err != nil {
		t.Fatalf("Prepare() error = %v, want nil", err)
	}
	text := string(prepared.Parameters)
	// The dropped fields are asserted by their JSON keys (`"token":`), so
	// the whole-word rule's deliberate survivors — tokenizer,
	// prompt_tokens — are not mistaken for the dropped bare `token`.
	for _, dropped := range []string{`"password":`, `"api_key":`, `"token":`, `"secret":`, `"signature":`, `"license_key":`} {
		if strings.Contains(text, dropped) {
			t.Fatalf("the parameters still name the credential-shaped field %s: %s", dropped, text)
		}
	}
	for _, leaked := range []string{"hunter2", "sk-live-999", "bearer-secret", "s3cr3t", "LK-1", "signed"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("the parameters still carry the credential value %q: %s", leaked, text)
		}
	}
	// The dropped field says nothing at all — not [REDACTED] in its place,
	// which would confirm the field existed and invite probing.
	if strings.Contains(text, "[REDACTED]") {
		t.Fatalf("the parameters redacted a dropped field in place instead of dropping it: %s", text)
	}
	// The non-secret fields survive, and the whole-word rule keeps the
	// routine diagnostic fields (tokenizer, prompt_tokens) intact.
	for _, kept := range []string{"model_weight", "org--repo", "keep", "me", "tokenizer", "prompt_tokens", "128"} {
		if !strings.Contains(text, kept) {
			t.Fatalf("the parameters lost the non-secret field %q: %s", kept, text)
		}
	}
}

func TestParametersRedactSecretShapesInSurvivingValues(t *testing.T) {
	prepared, err := Prepare(Record{
		Action:  ActionDownloadFailed,
		Trigger: InternalTrigger(InternalDownloadFailure),
		Outcome: OutcomeFailed,
		Parameters: map[string]any{
			"error_message": "download from https://storage.example.com/model?sig=abc123&X-Api-Key=key1 failed",
			"bearer":        "bearer eyJhbGciOiJIUzI1NiJ9.secret",
		},
	}, time.Now())
	if err != nil {
		t.Fatalf("Prepare() error = %v, want nil", err)
	}
	text := string(prepared.Parameters)
	for _, secret := range []string{"abc123", "key1", "eyJhbGciOiJIUzI1NiJ9.secret"} {
		if strings.Contains(text, secret) {
			t.Fatalf("the parameters still carry the secret shape %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, "[REDACTED]") {
		t.Fatalf("the parameters carry no [REDACTED] marker: %s", text)
	}
}

func TestParametersAreBoundedAt16KiBAndStayValidJSONWithTheTruncationMarker(t *testing.T) {
	big := make([]string, 0, 2000)
	for i := range 2000 {
		big = append(big, fmt.Sprintf("chunk-%04d of an unusually large parameter snapshot", i))
	}
	prepared, err := Prepare(Record{
		Action:     ActionReplicaTransitioned,
		Trigger:    DesiredStateRevisionTrigger(7),
		Outcome:    OutcomeSucceeded,
		Parameters: map[string]any{"payload": big},
	}, time.Now())
	if err != nil {
		t.Fatalf("Prepare() error = %v, want nil", err)
	}
	if len(prepared.Parameters) > parametersLimitBytes {
		t.Fatalf("the bounded parameters are %d bytes, want at most the %d-byte limit",
			len(prepared.Parameters), parametersLimitBytes)
	}
	// The bound must stay valid JSON: the CLI embeds the stored bytes raw
	// (json.RawMessage), so one invalid record once failed the marshal of
	// the entire audit-log listing, and the delivery append would refuse
	// the same row.
	var roundTrip any
	if err := json.Unmarshal(prepared.Parameters, &roundTrip); err != nil {
		t.Fatalf("the bounded parameters are not valid JSON: %v (tail: %q)",
			err, string(prepared.Parameters[len(prepared.Parameters)-60:]))
	}
	if !strings.Contains(string(prepared.Parameters), truncationMarker) {
		t.Fatalf("the bounded parameters carry no %q marker in any clipped leaf", truncationMarker)
	}
}

func TestNilParametersCarryNoAuditableContent(t *testing.T) {
	prepared, err := Prepare(Record{
		Action:  ActionGpuDrained,
		Trigger: DesiredStateRevisionTrigger(7),
		Outcome: OutcomeSucceeded,
	}, time.Now())
	if err != nil {
		t.Fatalf("Prepare() error = %v, want nil", err)
	}
	if prepared.Parameters != nil {
		t.Fatalf("Parameters = %q, want nil for no auditable content", prepared.Parameters)
	}
}

func TestTheRecorderWritesThroughTheStoreAndSurfacesItsRefusal(t *testing.T) {
	store := &fakeTransactionStore{}
	recorder := NewRecorder(store)
	err := recorder.RecordNodeUncleanShutdownDetected(context.Background(), "00000000-0000-4000-8000-0000000000f1", "report-1")
	if err != nil {
		t.Fatalf("RecordNodeUncleanShutdownDetected() error = %v, want nil", err)
	}
	if len(store.records) != 1 {
		t.Fatalf("the store holds %d records, want 1", len(store.records))
	}
	record := store.records[0]
	if record.Action != ActionNodeUncleanShutdownDetected ||
		record.Trigger.Kind != TriggerKindInternal ||
		record.Trigger.Function != InternalUncleanShutdown ||
		record.Outcome != OutcomeSucceeded {
		t.Fatalf("the record = %+v, want the unclean-shutdown detection in the spec's shape", record)
	}

	store.refuseWith = errors.New("the audit log is locked")
	err = recorder.RecordDownloadEnqueued(context.Background(), 7, "org--repo", "job-1", "onprem-ai/org--repo", false)
	if err == nil || !strings.Contains(err.Error(), "the audit log is locked") {
		t.Fatalf("RecordDownloadEnqueued() over a locked ledger error = %v, want the store's own reason carried whole", err)
	}
}

func TestPrepareReplicaTransitionedCarriesTheFailureOutcomeAndReason(t *testing.T) {
	prepared, err := NewRecorder(&fakeTransactionStore{}).PrepareReplicaTransitioned(
		7, "replica-1", "service-1",
		"INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING",
		"INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
		"Failed: the engine exited", "engine-exited", "report-2")
	if err != nil {
		t.Fatalf("PrepareReplicaTransitioned() error = %v, want nil", err)
	}
	if prepared.Outcome != OutcomeFailed || prepared.OutcomeReason != "engine-exited" {
		t.Fatalf("a FAILED transition's outcome = (%q, %q), want failed with the error code as the reason",
			prepared.Outcome, prepared.OutcomeReason)
	}
	if !strings.Contains(string(prepared.Parameters), "engine-exited") {
		t.Fatalf("the parameters = %s, want the error code in them", prepared.Parameters)
	}
}

func TestAControlPlaneAddressSwitchIsOneRowNamingTheAddressAndWhy(t *testing.T) {
	store := &fakeTransactionStore{}
	recorder := NewRecorder(store)
	since := time.Date(2026, 10, 8, 9, 30, 0, 0, time.UTC)
	if err := recorder.RecordControlPlaneAddressSwitched(context.Background(), true,
		"192.168.0.10:443", []string{"203.0.113.7:443"}, since); err != nil {
		t.Fatalf("recording the switch to the recovery list: %v", err)
	}
	if err := recorder.RecordControlPlaneAddressSwitched(context.Background(), false,
		"203.0.113.7:443", []string{"203.0.113.7:443"}, since); err != nil {
		t.Fatalf("recording the switch back: %v", err)
	}
	if len(store.records) != 2 {
		t.Fatalf("records = %d, want 2", len(store.records))
	}
	toRecovery := store.records[0]
	if toRecovery.Action != ActionControlPlaneAddressSwitched ||
		toRecovery.Trigger.Function != InternalControlPlaneAddressSelection ||
		toRecovery.Targets[0] != (Target{Kind: TargetKindControlPlaneAddress, ID: "192.168.0.10:443"}) {
		t.Fatalf("switch to recovery = %+v", toRecovery)
	}
	want := "connected through 192.168.0.10:443, an address this node used before, because the announced " +
		"control-plane address 203.0.113.7:443 has not been reachable since 2026-10-08T09:30:00Z"
	if toRecovery.OutcomeReason != want {
		t.Fatalf("reason = %q, want %q", toRecovery.OutcomeReason, want)
	}
	var parameters map[string]any
	if err := json.Unmarshal(toRecovery.Parameters, &parameters); err != nil {
		t.Fatal(err)
	}
	if parameters["to"] != ControlPlaneAddressListRecovery || parameters["unreachable_since"] != "2026-10-08T09:30:00Z" {
		t.Fatalf("parameters = %v", parameters)
	}
	back := store.records[1]
	if !strings.Contains(back.OutcomeReason, "an address the control plane announces") {
		t.Fatalf("switch back reason = %q", back.OutcomeReason)
	}
	if err := json.Unmarshal(back.Parameters, &parameters); err != nil {
		t.Fatal(err)
	}
	if parameters["to"] != ControlPlaneAddressListAnnounced {
		t.Fatalf("switch back parameters = %v", parameters)
	}
}
