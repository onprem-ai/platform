package managementstream

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// containerInspectRuntimeUnreachable is the refusal of a node built without
// a container inspector: it runs no container runtime to ask. Contract
// vocabulary: frozen (containerinspect.RuntimeUnreachableCode).
const containerInspectRuntimeUnreachable = "container-inspect-runtime-unreachable"

// ContainerInspector answers one container inspection (request_id left
// empty; the client fills it). The composition root binds it to
// containerinspect's Inspector over the node's container runtime client.
type ContainerInspector func(ctx context.Context, request *platformv1.ContainerInspectRequest) *platformv1.ContainerInspectResult

// SetContainerInspector attaches the container inspection; without it (a
// node that runs no container runtime) the request is answered with a
// refusal naming why.
func (c *Client) SetContainerInspector(inspector ContainerInspector) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.containerInspector = inspector
}

// handleContainerInspect runs one inspection off the receive loop, so the
// container runtime's answer and the filesystem measurements never hold the
// stream. The answer goes out on the connection that asked; the work joins
// the connection's producers, so closeConnection waits for it before the
// outbound queue closes.
func (c *Client) handleContainerInspect(
	ctx context.Context,
	request *platformv1.ContainerInspectRequest,
	inspector ContainerInspector,
	perConnection *connectionState,
) {
	c.log.InfoContext(ctx, "the control plane asked to inspect a container",
		"request_id", request.GetRequestId(),
		"inference_service_replica_id", request.GetInferenceServiceReplicaId(),
		"container_name", request.GetContainerName())
	if perConnection.commands == nil || perConnection.context == nil {
		c.answerContainerInspect(ctx, request, inspector, perConnection)
		return
	}
	connectionContext := perConnection.context
	perConnection.commands.Add(1)
	go func() {
		defer perConnection.commands.Done()
		c.answerContainerInspect(connectionContext, request, inspector, perConnection)
	}()
}

func (c *Client) answerContainerInspect(
	ctx context.Context,
	request *platformv1.ContainerInspectRequest,
	inspector ContainerInspector,
	perConnection *connectionState,
) {
	requestID := request.GetRequestId()
	var result *platformv1.ContainerInspectResult
	if inspector == nil {
		result = &platformv1.ContainerInspectResult{
			ObservedAt: timestamppb.Now(),
			Error: &platformv1.ErrorDetail{
				Code: containerInspectRuntimeUnreachable,
				Message: "This inference node runs no container runtime, so container " +
					request.GetContainerName() + " of replica " + request.GetInferenceServiceReplicaId() +
					" was not inspected.",
			},
		}
	} else {
		result = inspector(ctx, request)
	}
	result.RequestId = requestID
	if result.GetError() != nil {
		c.log.WarnContext(ctx, "could not inspect the container",
			"request_id", requestID, "code", result.GetError().GetCode(),
			"reason", result.GetError().GetMessage())
	}
	c.sendOrDrop(ctx, perConnection.outbound, &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_ContainerInspectResult{
			ContainerInspectResult: result,
		},
	})
}
