// Command write_state_fixture writes a state-continuation fixture through
// the lifecycle manager's own state layer: identity, bootstrap and
// discovered endpoints, a stored desired state with a model weight, and
// outbox events. It is test infrastructure, never a deployment mode.
//
// Usage: write_state_fixture <database-path> <inference-node-id>
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	topologyRevision     = 6
	desiredRevision      = 11
	discoveredAddress    = "10.0.0.9"
	modelWeightsCacheKey = "onprem-ai--cross-check--variant"
	replicaEventCount    = 2
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "Usage: write_state_fixture <database-path> <inference-node-id>")
		os.Exit(2)
	}
	databasePath, inferenceNodeID := os.Args[1], os.Args[2]
	ctx := context.Background()

	store, err := state.Open(databasePath)
	if err != nil {
		fail(err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(ctx, inferenceNodeID, []string{"127.0.0.1:443"}); err != nil {
		fail(err)
	}
	if _, err := store.StoreControlPlaneTopology(ctx, &platformv1.ControlPlaneTopology{
		TopologyRevision: topologyRevision,
		Endpoints: []*platformv1.ControlPlaneEndpoint{{
			ControlPlaneNodeId: "11111111-1111-1111-1111-111111111111",
			Address:            discoveredAddress,
			ManagementPort:     443,
			Enabled:            true,
		}, {
			ControlPlaneNodeId: "22222222-2222-2222-2222-222222222222",
			Address:            "10.0.0.10",
			ManagementPort:     443,
			Enabled:            false,
		}},
	}); err != nil {
		fail(err)
	}
	if _, err := store.StoreDesiredState(ctx, &platformv1.DesiredState{
		InferenceNodeId:      inferenceNodeID,
		DesiredStateRevision: desiredRevision,
		CreatedAt:            timestamppb.Now(),
		ModelWeights: []*platformv1.ModelWeightSpec{{
			ModelWeightsCacheKey: modelWeightsCacheKey,
			Retention:            platformv1.RetentionPolicy_RETENTION_POLICY_RETAIN,
			Source: &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
				OnpremAi: &platformv1.OnpremAiModelSource{Repository: modelWeightsCacheKey},
			}},
		}},
	}, false); err != nil {
		fail(err)
	}

	outbox := nodeevents.New(store, inferenceNodeID, slog.New(slog.DiscardHandler))
	for index := range replicaEventCount {
		eventID := fmt.Sprintf("cross-check-replica-event-%d", index+1)
		if _, err := outbox.Append(ctx, &platformv1.NodeEvent{
			EventId:               eventID,
			ObservedStateRevision: desiredRevision,
			OccurredAt:            timestamppb.Now(),
			Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{InferenceServiceReplicaEvent: &platformv1.InferenceServiceReplicaEvent{
				EventId:                   eventID,
				InferenceServiceReplicaId: "cross-check-replica-1",
				DesiredStateRevision:      desiredRevision,
				Kind:                      "phase-changed",
			}},
		}, nodeevents.PayloadKindReplicaEvent, time.Now().UTC()); err != nil {
			fail(err)
		}
	}
	if _, err := outbox.Append(ctx, &platformv1.NodeEvent{
		EventId:               "cross-check-error-report-1",
		ObservedStateRevision: desiredRevision,
		OccurredAt:            timestamppb.Now(),
		Payload: &platformv1.NodeEvent_ErrorReport{ErrorReport: &platformv1.ErrorReport{
			ErrorReportId:      "cross-check-error-report-1",
			InferenceNodeId:    inferenceNodeID,
			Domain:             "inference-nodes",
			Operation:          "cross-check fixture",
			Error:              &platformv1.ErrorDetail{Code: "fixture", Message: "a Go-written error report", Retryable: true},
			ExceptionClassName: "none",
			SourceFile:         "tests/write_state_fixture/main.go",
			SourceFunction:     "main",
			SourceLine:         1,
			PackageSizeBytes:   0,
			OccurrenceCount:    1,
			PackageState:       platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_PENDING,
		}},
	}, nodeevents.PayloadKindErrorReport, time.Now().UTC()); err != nil {
		fail(err)
	}

	fmt.Printf("wrote %s with identity %s, topology revision %d, desired state revision %d, and %d outbox events\n",
		databasePath, inferenceNodeID, topologyRevision, desiredRevision, replicaEventCount+1)
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	os.Exit(1)
}
