// The route-status protobuf builder: what the management client copies onto
// each replica status it reports. A replica the tunnel never advertised
// (or stopped advertising) reports NOT_ADVERTISED with nothing else.

package inferenceapitunnel

import (
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ToProtobufRouteStatus builds the contract's route status for one replica:
// the combined status and, when the API gateway that acknowledged it named
// itself (apiGateway), that API gateway's entry. With one inference API
// tunnel the combined status is its one entry without the API gateway's id.
// The bool is whether the tunnel holds a route state for the replica; false
// means NOT_ADVERTISED, with no entry.
func ToProtobufRouteStatus(state RouteState, apiGateway string, advertised bool) (
	*platformv1.InferenceGatewayRouteStatus, []*platformv1.InferenceGatewayRouteStatus,
) {
	if !advertised {
		return &platformv1.InferenceGatewayRouteStatus{
			Phase: platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ADVERTISED,
		}, nil
	}
	combined := &platformv1.InferenceGatewayRouteStatus{
		Phase:                     platformv1.InferenceGatewayRoutePhase(state.Phase),
		InferenceGatewaySessionId: state.SessionID,
		ChangedAt:                 timestamppb.New(state.ChangedAt),
	}
	if state.ErrorMessage != "" {
		combined.Error = &platformv1.ErrorDetail{
			Code:      state.ErrorCode,
			Message:   state.ErrorMessage,
			Retryable: state.Retryable,
		}
	}
	if apiGateway == "" {
		return combined, nil
	}
	entry := proto.Clone(combined).(*platformv1.InferenceGatewayRouteStatus)
	entry.ApiGatewayControlPlaneNodeId = apiGateway
	return combined, []*platformv1.InferenceGatewayRouteStatus{entry}
}
