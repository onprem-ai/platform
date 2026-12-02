package managementstream

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// restartLifecycleManagerUnsupervised is the refusal of a node that has no
// service manager to start it again: a development checkout. Stopping it
// would leave it stopped, so it does not. Contract vocabulary: frozen.
const restartLifecycleManagerUnsupervised = "lifecycle-manager-restart-unsupervised"

// LifecycleManagerRestarter stops this process gracefully so its service
// manager starts it again: the composition root binds it to the same
// restart-by-exit the software update's switch runs. It returns at once;
// the shutdown runs on the process's own signal path.
type LifecycleManagerRestarter func(reason string)

// SetLifecycleManagerRestarter attaches the restart; without it (a node
// with no service manager behind it) the request is refused with the
// unsupervised code and the node keeps running.
func (c *Client) SetLifecycleManagerRestarter(restarter LifecycleManagerRestarter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lifecycleManagerRestarter = restarter
}

// handleRestartLifecycleManager answers the request, and only then
// restarts. The answer is queued before the restart begins, and the
// graceful shutdown the restart triggers flushes every queued frame before
// it ends the stream (Stop's flush and ordered half-close), so the control
// plane reads the answer before the node goes away.
func (c *Client) handleRestartLifecycleManager(
	ctx context.Context,
	request *platformv1.RestartLifecycleManagerRequest,
	restarter LifecycleManagerRestarter,
	perConnection *connectionState,
) {
	requestID := request.GetRequestId()
	c.log.InfoContext(ctx, "the control plane asked this inference node to restart",
		"request_id", requestID)
	result := &platformv1.RestartLifecycleManagerResult{RequestId: requestID}
	if restarter == nil {
		result.Error = &platformv1.ErrorDetail{
			Code: restartLifecycleManagerUnsupervised,
			Message: "This inference node runs without a service manager that starts it again " +
				"(a development checkout), so it did not restart: stopping it would leave it stopped.",
		}
		c.log.WarnContext(ctx, "refused to restart: no service manager starts this inference node again",
			"request_id", requestID, "code", restartLifecycleManagerUnsupervised)
	}
	c.sendOrDrop(ctx, perConnection.outbound, &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_RestartLifecycleManagerResult{
			RestartLifecycleManagerResult: result,
		},
	})
	if restarter == nil {
		return
	}
	restarter("the control plane requested a restart (request " + requestID + ")")
}
