package managementstream

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// maintenanceNotAvailable is the refusal of a node built without the
// maintenance controller. Contract vocabulary (maintenance.CodeNotPersisted
// is the closest the node can say: it cannot record a maintenance).
const maintenanceNotAvailable = "maintenance-not-persisted"

// MaintenanceHandler answers one maintenance command (start or end);
// request_id is copied by the client. The composition root binds it to the
// maintenance controller with the node's lifetime context.
type MaintenanceHandler func(request *platformv1.MaintenanceRequest) *platformv1.MaintenanceResult

// SetMaintenanceHandler attaches the node's maintenance controller.
func (c *Client) SetMaintenanceHandler(handler MaintenanceHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maintenanceHandler = handler
}

// handleMaintenance answers one command on the connection that asked. A
// start or an end changes the replicas and waits for them, so the command
// runs off the receive loop and joins the connection's producers, as a job
// command does.
func (c *Client) handleMaintenance(
	ctx context.Context,
	request *platformv1.MaintenanceRequest,
	handler MaintenanceHandler,
	perConnection *connectionState,
) {
	if perConnection.commands == nil || perConnection.context == nil {
		c.answerMaintenance(ctx, request, handler, perConnection)
		return
	}
	connectionContext := perConnection.context
	perConnection.commands.Add(1)
	go func() {
		defer perConnection.commands.Done()
		c.answerMaintenance(connectionContext, request, handler, perConnection)
	}()
}

func (c *Client) answerMaintenance(
	ctx context.Context,
	request *platformv1.MaintenanceRequest,
	handler MaintenanceHandler,
	perConnection *connectionState,
) {
	var result *platformv1.MaintenanceResult
	if handler == nil {
		result = &platformv1.MaintenanceResult{Error: &platformv1.ErrorDetail{
			Code:    maintenanceNotAvailable,
			Message: "This inference node cannot record a maintenance: it was started without its database.",
		}}
	} else {
		result = handler(request)
	}
	result.RequestId = request.GetRequestId()
	if result.GetError() != nil {
		c.log.WarnContext(ctx, "refused a maintenance command",
			"request_id", request.GetRequestId(), "code", result.GetError().GetCode(),
			"reason", result.GetError().GetMessage())
	}
	c.sendOrDrop(ctx, perConnection.outbound, &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_MaintenanceResult{
			MaintenanceResult: result,
		},
	})
}
