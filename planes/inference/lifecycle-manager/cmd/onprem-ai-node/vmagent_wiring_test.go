package main

// The vmagent failure wiring: the metrics writes start once the management
// stream connected through a control-plane machine, and a failure to start
// them there is recorded on the workload observer — its vmagent
// reconciliation error field — and the metrics-forwarding connection
// resource carries it as its own FAILED result with the same error detail.
// The replayed revision is the one reported on the connection, so the
// failure reaches the control plane as a RECONCILING result's failed
// resource without waiting for a new desired state, and the next live
// revision resets the error before it applies — the connection resource
// reports the revision in force, never the previous revision's failure.

import (
	"context"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"path/filepath"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/controlplanemachine"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
)

// TestTheVmagentFailureRidesTheConnectionResourceResult composes the
// replay block and the machine followers over the real reconcilers — the
// persisted revision restored from the node's own store, the vmagent
// reconciler the composition root builds, and the workload observer whose
// connection resource carries the failure — and proves the failure surfaces
// on the connection ResourceResult the control plane reads, with the exact
// field mapping, and nowhere else once the next live revision applies
// cleanly.
func TestTheVmagentFailureRidesTheConnectionResourceResult(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()

	// The vmagent reconciler the composition root builds, over the node's
	// own data directory and identity. Its executable is missing, so the
	// metrics writes fail to start once the machine is known.
	vmagent, vmagentErr := telemetry.NewVmagentReconciler(
		node.settings.InferenceNodeDataDirectory, diagnostics.SocketPath(node.settings.InferenceNodeDataDirectory),
		telemetry.NewMetricsRelay(nodeidentity.In(node.settings.InferenceNodeDataDirectory), node.wiring.logger),
		func() string { return "/nonexistent/vmagent" }, nil, nil)
	if vmagentErr != nil {
		t.Fatalf("building the vmagent reconciler: %v", vmagentErr)
	}
	t.Cleanup(func() { _ = vmagent.Close(ctx) })

	modelWeightsRoot := filepath.Join(node.settings.InferenceNodeDataDirectory, modelweights.DirectoryName)
	observer := &workloadObserver{
		modelWeights: modelweights.NewReconciler(modelweights.NewLocation(modelWeightsRoot), node.store, node.wiring.logger),
		replicas: reconciliation.NewReplicaReconciler(reconciliation.ReplicaReconcilerDependencies{
			ModelWeightsRoot: func() string { return modelWeightsRoot },
			Logger:           node.wiring.logger,
		}),
		vmagent: vmagent,
		logger:  node.wiring.logger,
	}

	// The persisted revision this node restarts with: the metrics writes
	// switched on.
	persisted := &platformv1.DesiredState{
		InferenceNodeId:      node.inferenceNodeID,
		DesiredStateRevision: 7,
		Connections: &platformv1.ConnectionSpec{
			MetricsForwardingEnabled: true,
		},
	}
	if _, err := node.store.StoreDesiredState(ctx, persisted, true); err != nil {
		t.Fatalf("persisting the replayed desired state: %v", err)
	}
	loaded, err := node.store.LoadDesiredState(ctx)
	if err != nil {
		t.Fatalf("loading the replayed desired state: %v", err)
	}
	if loaded.GetDesiredStateRevision() != 7 {
		t.Fatalf("the persisted revision = %d, want 7", loaded.GetDesiredStateRevision())
	}

	fake, err := fakecontrolplane.Start("")
	if err != nil {
		t.Fatalf("starting the fake control plane: %v", err)
	}
	t.Cleanup(fake.Stop)
	if _, err := node.store.Initialize(ctx, "", []string{fake.Address()}); err != nil {
		t.Fatalf("re-pointing the endpoints at the fake: %v", err)
	}

	machine := controlplanemachine.New()
	client := managementstream.New(managementstream.Settings{
		InferenceNodeID:                 node.inferenceNodeID,
		DisplayName:                     "wiring-test-node",
		BootID:                          "boot",
		Version:                         "3.1.0-test",
		TransferProgressIntervalSeconds: 0.05,
		ReconnectInitialSeconds:         0.02,
		ReconnectMaxSeconds:             0.1,
		SameEndpointRetryCount:          3,
		NodeIdentity:                    nodeidentity.In(node.settings.InferenceNodeDataDirectory),
		ControlPlaneMachine:             machine,
	}, node.store, node.outbox, node.wiring.logger)
	node.wiring.attachToClient(client, telemetry.NewMetrics(node.inferenceNodeID))
	client.SetWorkloadObserver(observer)
	// The live desired-state observer's vmagent leg, the slice of runNode's
	// callback this wiring pins: the reset before anything applies, the
	// reconcile, and the one detail both carriers read.
	client.SetDesiredStateObserver(func(
		ctx context.Context, desiredState *platformv1.DesiredState,
	) *managementstream.ApplyError {
		observer.setVmagentReconciliationError(nil)
		if _, err := vmagent.Reconcile(ctx, desiredState); err != nil {
			detail := observer.setVmagentReconciliationError(err)
			return &managementstream.ApplyError{
				Code: detail.Code, Message: detail.Message, Retryable: detail.Retryable,
			}
		}
		return nil
	})

	// The replay block's vmagent leg, exactly as runNode spells it: the
	// reconciler over the persisted revision -- nothing starts before the
	// management stream connected through a machine, so the replay itself
	// succeeds -- and the replayed revision marked as the one in force.
	_, metricsForwardingErr := vmagent.Reconcile(ctx, loaded)
	observer.setVmagentReconciliationError(metricsForwardingErr)
	client.ReportReplayFailure(ctx, managementstream.ReplayMetricsForwarding, 7, metricsForwardingErr)
	client.BeginReconciling(7)
	if metricsForwardingErr != nil {
		t.Fatalf("the replay before any machine = %v, want nil (nothing starts yet)", metricsForwardingErr)
	}

	// The composed delivery: the stream connects, the followers start the
	// metrics writes on its machine, the start fails, and the replayed
	// revision's result carries the failed connection resource.
	runCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tunnel := inferenceapitunnel.NewTunnelClient(node.inferenceNodeID, "v1",
		func() []inferenceapitunnel.ReplicaForRoutes { return nil }, node.wiring.logger, nil)
	followers := &machineFollowers{
		machine: machine, tunnel: tunnel, vmagent: vmagent,
		recordVmagentError: observer.setVmagentReconciliationError, logger: node.wiring.logger,
	}
	followersDone := make(chan struct{})
	go func() { followers.run(runCtx, client.CredentialsChanged()); close(followersDone) }()
	t.Cleanup(func() { cancel(); <-followersDone })
	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Run(runCtx) }()

	testwait.Eventually(t, func() bool {
		for _, result := range fake.ReceivedDesiredStateResults() {
			if result.DesiredStateRevision != 7 || result.State != "APPLY_STATE_RECONCILING" {
				continue
			}
			for _, resource := range result.FailedResources {
				if resource.ResourceID == "victoria-metrics" {
					return true
				}
			}
		}
		return false
	}, "the replayed revision's RECONCILING result carrying the failed connection resource")

	// The observer's own output, with the exact field mapping: the
	// reconciliation error fails the connection resource with its own
	// detail before the supervised process's state is read.
	observation, err := observer.ObserveWorkloads(ctx)
	if err != nil {
		t.Fatalf("observing the workloads: %v", err)
	}
	var connectionResource *platformv1.ResourceResult
	for _, resource := range observation.ResourceResults {
		if resource.GetResourceId() == "victoria-metrics" {
			connectionResource = resource
		}
	}
	if connectionResource == nil {
		t.Fatalf("the observation's resources = %v, want the metrics-forwarding connection resource", observation.ResourceResults)
	}
	if connectionResource.GetKind() != platformv1.ResourceKind_RESOURCE_KIND_CONNECTION ||
		connectionResource.GetPhase() != platformv1.ResourcePhase_RESOURCE_PHASE_FAILED {
		t.Fatalf("the connection resource = %+v, want a FAILED CONNECTION", connectionResource)
	}
	detail := connectionResource.GetError()
	if detail.GetCode() != "victoria-metrics-reconciliation-failed" || !detail.GetRetryable() ||
		!strings.Contains(detail.GetMessage(), "managed executable is missing at /nonexistent/vmagent") {
		t.Fatalf("the connection resource's error = %+v, want the retryable start failure with its own reason", detail)
	}

	var reported *fakecontrolplane.RecordedResource
	for _, result := range fake.ReceivedDesiredStateResults() {
		if result.DesiredStateRevision != 7 || result.State != "APPLY_STATE_RECONCILING" {
			continue
		}
		for _, resource := range result.FailedResources {
			if resource.ResourceID == "victoria-metrics" {
				reported = &resource
			}
		}
	}
	if reported == nil {
		t.Fatal("the replayed revision's RECONCILING result never carried the failed connection resource")
	}
	if reported.Kind != "RESOURCE_KIND_CONNECTION" || reported.Phase != "RESOURCE_PHASE_FAILED" ||
		// The supervisor's own failure or the recorded one: both carry
		// the start failure's reason, whichever the progress loop read first.
		(reported.ErrorCode != "victoria-metrics-reconciliation-failed" && reported.ErrorCode != "vmagent-process-failed") ||
		!strings.Contains(reported.ErrorMessage, "managed executable is missing at") {
		t.Fatalf("the reported connection resource = %+v, want the FAILED CONNECTION with the start failure", *reported)
	}

	// The next live revision resets the error before it applies, and the
	// reconciler succeeds over a revision with no remote-write endpoints:
	// the connection resource is the revision in force's own state again,
	// and the replayed revision's failure is left behind.
	fake.PushDesiredState(wiringDesiredState(node.inferenceNodeID, 8).GetDesiredState())
	testwait.Eventually(t, func() bool { return observer.vmagentErrorDetail() == nil },
		"the live reconcile to reset the replay's vmagent reconciliation error")
	testwait.Eventually(t, func() bool {
		for _, result := range fake.ReceivedDesiredStateResults() {
			if result.DesiredStateRevision == 8 && result.State == "APPLY_STATE_APPLIED" {
				return true
			}
		}
		return false
	}, "the live revision to report APPLIED with the connection resource restored")
	for _, result := range fake.ReceivedDesiredStateResults() {
		if result.DesiredStateRevision != 8 {
			continue
		}
		for _, resource := range result.FailedResources {
			if resource.ResourceID == "victoria-metrics" {
				t.Fatalf("revision 8's result = %+v, want the connection resource restored (the replay's error reset with the live reconcile)", result)
			}
		}
	}
}
