package managementstream

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// operatorForbiddenWords may never reach an operator (CLAUDE.md, naming and
// error classification).
var operatorForbiddenWords = []string{"contract", "management stream", "handshake", "quarantine", "lifecycle manager"}

func assertOperatorWords(t *testing.T, text string) {
	t.Helper()
	lowered := strings.ToLower(text)
	for _, word := range operatorForbiddenWords {
		if strings.Contains(lowered, word) {
			t.Fatalf("%q reached operator text: %s", word, text)
		}
	}
}

func TestMajorVersionsAreComparedAsReleases(t *testing.T) {
	cases := []struct {
		node, controlPlane string
		older              bool
	}{
		{"4.4.0", "5.0.0", true},
		{"4.9.9-rc.2", "5.1.0", true},
		{"5.0.0", "5.9.0", false},
		{"5.3.0", "5.0.0", false},
		{"6.0.0", "5.0.0", false},
		{"4.4.0-dirty", "5.0.0-1a2b3c4", true},
		{"test", "5.0.0", false},
		{"4.4.0", "", false},
	}
	for _, testCase := range cases {
		if got := olderMajor(testCase.node, testCase.controlPlane); got != testCase.older {
			t.Fatalf("olderMajor(%q, %q) = %v, want %v", testCase.node, testCase.controlPlane, got, testCase.older)
		}
	}
}

func TestTheNodeHelloCarriesNoContractLabel(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")
	registration := fake.Registrations()[0]
	if len(registration.ProtoReflect().GetUnknown()) != 0 {
		t.Fatalf("the hello carries fields this contract does not name")
	}
	if registration.GetLifecycleManagerVersion() != "3.1.0-test" {
		t.Fatalf("lifecycle_manager_version = %q", registration.GetLifecycleManagerVersion())
	}
	if client.Status().ControlPlaneVersion != fakecontrolplane.ControlPlaneVersion {
		t.Fatalf("control plane version = %q", client.Status().ControlPlaneVersion)
	}
}

// TestANodeOfAnOlderMajorLogsThatItNeedsAnUpdate: the node connects (the
// control plane admits it in the update_required state) and its log says so,
// with both versions and where the update starts.
func TestANodeOfAnOlderMajorLogsThatItNeedsAnUpdate(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	logs := &recordedLogs{}
	settings := withNodeIdentity(t, testSettings(nodeID))
	settings.Version = "3.9.0"
	client := New(settings, store, nodeevents.New(store, nodeID, nil), slog.New(logs))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	testwait.Eventually(t, func() bool { return logs.has(updateRequiredLogMessage) }, "the update-required line")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if !strings.Contains(updateRequiredLogMessage, "Software update") {
		t.Fatalf("the line names no next step: %s", updateRequiredLogMessage)
	}
	assertOperatorWords(t, updateRequiredLogMessage)
}

// TestARefusalForANewerMajorIsLoggedWithBothVersionsAndRetried: the control
// plane ends the session with CONTROL_PLANE_UPDATE_REQUIRED; the node logs the
// reason with both versions and keeps retrying with its normal backoff.
func TestARefusalForANewerMajorIsLoggedWithBothVersionsAndRetried(t *testing.T) {
	fake := startFake(t)
	fake.RefuseStreamsWithMetadata(codes.FailedPrecondition, nodeidentity.ReasonControlPlaneUpdateRequired,
		"Inference node test-node runs 6.0.0, which is newer than this control plane (5.2.0).",
		map[string]string{"control_plane_version": "5.2.0", "inference_node_version": "6.0.0"})
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	logs := &versionLogs{}
	settings := withNodeIdentity(t, testSettings(nodeID))
	settings.Version = "6.0.0"
	client := New(settings, store, nodeevents.New(store, nodeID, nil), slog.New(logs))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	waitForFake(t, fake, func() bool { return fake.StreamRefusals() >= 3 }, "the loop to retry after the refusal")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v, want nil after cancellation: the loop keeps retrying", err)
	}
	if client.Status().Membership != nil {
		t.Fatalf("membership = %+v, want no stop", client.Status().Membership)
	}
	if !strings.Contains(client.Status().LastRefusal, "Update the control plane under Updates") {
		t.Fatalf("refusal = %q", client.Status().LastRefusal)
	}
	line, ok := logs.find(controlPlaneUpdateRequiredLogMessage)
	if !ok {
		t.Fatalf("the refusal was not logged")
	}
	if line["inference_node_version"] != "6.0.0" || line["control_plane_version"] != "5.2.0" {
		t.Fatalf("the line carries %v, want both versions", line)
	}
	assertOperatorWords(t, controlPlaneUpdateRequiredLogMessage)
	assertOperatorWords(t, client.Status().LastRefusal)
}

// TestThePinOnlyDesiredStateKeepsTheReplicasAndAppliesOnlyThePin: the node
// hands the pin to its observer on the state it already runs, and changes
// nothing else: the accepted desired state stays, and no result is sent.
func TestThePinOnlyDesiredStateKeepsTheReplicasAndAppliesOnlyThePin(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	var mu sync.Mutex
	var observed []*platformv1.DesiredState
	_, _, _ = startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetDesiredStateObserver(func(_ context.Context, desiredState *platformv1.DesiredState) *ApplyError {
			mu.Lock()
			defer mu.Unlock()
			observed = append(observed, cloneDesiredState(desiredState))
			return nil
		})
	})
	observedCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(observed)
	}

	running := &platformv1.DesiredState{
		InferenceNodeId:      nodeID,
		DesiredStateRevision: 4,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{
			{InferenceServiceId: "service-1", InferenceServiceReplicaId: "replica-1"},
		},
	}
	fake.PushDesiredState(running)
	testwait.Eventually(t, func() bool { return observedCount() == 1 }, "the running state to be applied")
	// The running state's own results (ACCEPTED, RECONCILING, and APPLIED once
	// its replica is reported ready) keep arriving after the observer saw it;
	// wait until its RECONCILING result is in, so only results sent for the
	// pin-only state below are counted against it.
	testwait.Eventually(t, func() bool {
		for _, result := range fake.ReceivedDesiredStateResults() {
			if result.DesiredStateRevision == 4 && result.State == platformv1.ApplyState_APPLY_STATE_RECONCILING.String() {
				return true
			}
		}
		return false
	}, "the running state's RECONCILING result")
	resultsBefore := len(fake.ReceivedDesiredStateResults())

	fake.PushDesiredState(&platformv1.DesiredState{
		InferenceNodeId:      nodeID,
		DesiredStateRevision: 4,
		LifecycleManagerRelease: &platformv1.LifecycleManagerReleaseSpec{
			Version: "5.0.0", ManifestSha256: strings.Repeat("a", 64),
		},
		LifecycleManagerReleaseOnly: true,
	})
	testwait.Eventually(t, func() bool { return observedCount() == 2 }, "the pin to reach the observer")

	mu.Lock()
	applied := observed[1]
	mu.Unlock()
	if applied.GetLifecycleManagerRelease().GetVersion() != "5.0.0" {
		t.Fatalf("the observer saw pin %q, want 5.0.0", applied.GetLifecycleManagerRelease().GetVersion())
	}
	if len(applied.GetInferenceServiceReplicas()) != 1 ||
		applied.GetInferenceServiceReplicas()[0].GetInferenceServiceReplicaId() != "replica-1" {
		t.Fatalf("the observer saw replicas %v, want the running replica kept", applied.GetInferenceServiceReplicas())
	}
	if applied.GetLifecycleManagerReleaseOnly() {
		t.Fatalf("the observer saw the pin-only flag; it must see the state it runs")
	}
	stored, err := store.LoadDesiredState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stored.GetLifecycleManagerRelease() != nil || len(stored.GetInferenceServiceReplicas()) != 1 {
		t.Fatalf("the accepted desired state changed: %v", stored)
	}
	// The pin-only state is answered with no result. A later APPLIED for the
	// running revision 4 is the running state's own report, not an answer to
	// the pin, so only a result the running state never sends counts: a second
	// ACCEPTED or RECONCILING for revision 4, or any result for another revision.
	for _, result := range fake.ReceivedDesiredStateResults()[resultsBefore:] {
		if result.DesiredStateRevision != 4 || result.State != platformv1.ApplyState_APPLY_STATE_APPLIED.String() {
			t.Fatalf("the pin-only state was answered with a result: %+v", result)
		}
	}
}

// TestPinOnlyDesiredStateKeepsTheRequestID: the pin the observer receives from
// a pin-only desired state is the control plane's pin as sent, the id of the
// software update request included, so the node can repeat it in its notices.
func TestPinOnlyDesiredStateKeepsTheRequestID(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	var mu sync.Mutex
	var observed []*platformv1.DesiredState
	_, _, _ = startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetDesiredStateObserver(func(_ context.Context, desiredState *platformv1.DesiredState) *ApplyError {
			mu.Lock()
			defer mu.Unlock()
			observed = append(observed, cloneDesiredState(desiredState))
			return nil
		})
	})

	fake.PushDesiredState(&platformv1.DesiredState{
		InferenceNodeId:      nodeID,
		DesiredStateRevision: 4,
		LifecycleManagerRelease: &platformv1.LifecycleManagerReleaseSpec{
			Version: "5.0.0", ManifestSha256: strings.Repeat("a", 64), SoftwareUpdateRequestId: "req-1",
		},
		LifecycleManagerReleaseOnly: true,
	})
	testwait.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(observed) == 1
	}, "the pin to reach the observer")

	mu.Lock()
	applied := observed[0]
	mu.Unlock()
	if got := applied.GetLifecycleManagerRelease().GetSoftwareUpdateRequestId(); got != "req-1" {
		t.Fatalf("the observer saw software update request id %q, want req-1", got)
	}
}

// versionLogs records each line's message and its string attributes.
type versionLogs struct {
	mu    sync.Mutex
	lines []map[string]string
}

func (r *versionLogs) Enabled(context.Context, slog.Level) bool { return true }

func (r *versionLogs) Handle(_ context.Context, record slog.Record) error {
	line := map[string]string{"msg": record.Message}
	record.Attrs(func(attribute slog.Attr) bool {
		line[attribute.Key] = attribute.Value.String()
		return true
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	return nil
}

func (r *versionLogs) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *versionLogs) WithGroup(string) slog.Handler      { return r }

func (r *versionLogs) find(message string) (map[string]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, line := range r.lines {
		if line["msg"] == message {
			return line, true
		}
	}
	return nil, false
}
