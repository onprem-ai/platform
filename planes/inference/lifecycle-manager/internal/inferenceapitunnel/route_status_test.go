package inferenceapitunnel

import (
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"google.golang.org/protobuf/proto"
)

func TestToProtobufRouteStatusAnswersNotAdvertisedForAnUnknownReplica(t *testing.T) {
	status, entries := ToProtobufRouteStatus(RouteState{}, "___probe___gateway-machine", false)
	if status.GetPhase() != platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ADVERTISED {
		t.Fatalf("phase = %v, want NOT_ADVERTISED", status.GetPhase())
	}
	if status.GetInferenceGatewaySessionId() != "" || status.GetChangedAt() != nil || status.GetError() != nil {
		t.Fatalf("status = %+v, want nothing else set", status)
	}
	if entries != nil {
		t.Fatalf("entries = %+v, want none for a replica no API gateway was told about", entries)
	}
}

func TestToProtobufRouteStatusCarriesTheState(t *testing.T) {
	changedAt := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	status, _ := ToProtobufRouteStatus(RouteState{
		Phase:        int32(platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE),
		SessionID:    "session-1",
		ChangedAt:    changedAt,
		ErrorCode:    "inference-gateway-route-ack-missing",
		ErrorMessage: "The API gateway did not acknowledge the replica",
		Retryable:    true,
	}, "", true)
	if status.GetPhase() != platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE {
		t.Fatalf("phase = %v", status.GetPhase())
	}
	if status.GetInferenceGatewaySessionId() != "session-1" {
		t.Fatalf("session id = %q", status.GetInferenceGatewaySessionId())
	}
	if status.GetChangedAt().AsTime() != changedAt {
		t.Fatalf("changed_at = %v, want %v", status.GetChangedAt().AsTime(), changedAt)
	}
	if status.GetError().GetCode() != "inference-gateway-route-ack-missing" ||
		status.GetError().GetMessage() != "The API gateway did not acknowledge the replica" ||
		!status.GetError().GetRetryable() {
		t.Fatalf("error = %+v, want the complete detail", status.GetError())
	}
}

func TestToProtobufRouteStatusLeavesTheErrorUnsetWhenThereIsNone(t *testing.T) {
	status, _ := ToProtobufRouteStatus(RouteState{
		Phase:     int32(platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE),
		SessionID: "session-1",
		ChangedAt: time.Now().UTC(),
	}, "", true)
	if status.GetError() != nil {
		t.Fatalf("error = %+v, want unset", status.GetError())
	}
}

// The API gateway that acknowledged the route named itself: the combined
// status is unchanged and one entry carries the same status with the API
// gateway's machine, so a reader of either sees the same verdict.
func TestToProtobufRouteStatusAddsTheNamedAPIGatewaysEntry(t *testing.T) {
	state := RouteState{
		Phase:     int32(platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE),
		SessionID: "session-1",
		ChangedAt: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
	}
	combined, entries := ToProtobufRouteStatus(state, "___probe___gateway-machine", true)
	if combined.GetApiGatewayControlPlaneNodeId() != "" {
		t.Fatalf("the combined status names an API gateway: %+v", combined)
	}
	if len(entries) != 1 || entries[0].GetApiGatewayControlPlaneNodeId() != "___probe___gateway-machine" {
		t.Fatalf("entries = %+v, want one for the named API gateway", entries)
	}
	entries[0].ApiGatewayControlPlaneNodeId = ""
	if !proto.Equal(entries[0], combined) {
		t.Fatalf("the entry %+v differs from the combined status %+v", entries[0], combined)
	}
}
