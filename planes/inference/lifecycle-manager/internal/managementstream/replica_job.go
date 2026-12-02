package managementstream

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// replicaJobRuntimeUnreachable is the refusal of a node built without
// a replica job runner: it runs no container runtime. Contract
// vocabulary: frozen (replicajobs.codeRuntimeUnreachable).
const replicaJobRuntimeUnreachable = "replica-job-runtime-unreachable"

// ReplicaJobHandler answers one replica job command (start, read or
// cancel); request_id is copied by the client. The composition root binds it
// to replicajobs' Runner.Handle with the node's lifetime context, so a job
// outlives the management stream that started it.
type ReplicaJobHandler func(request *platformv1.InferenceServiceReplicaJobRequest) *platformv1.InferenceServiceReplicaJobResult

// SetReplicaJobHandler attaches the replica jobs; without it (a node that
// runs no container runtime) every command is answered with a refusal naming
// why.
func (c *Client) SetReplicaJobHandler(handler ReplicaJobHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replicaJobHandler = handler
}

// handleReplicaJob answers one command on the connection that asked. A
// cancel waits for the job's container to stop, so the command runs off the
// receive loop and joins the connection's producers, as an inspection does.
func (c *Client) handleReplicaJob(
	ctx context.Context,
	request *platformv1.InferenceServiceReplicaJobRequest,
	handler ReplicaJobHandler,
	perConnection *connectionState,
) {
	if perConnection.commands == nil || perConnection.context == nil {
		c.answerReplicaJob(ctx, request, handler, perConnection)
		return
	}
	connectionContext := perConnection.context
	perConnection.commands.Add(1)
	go func() {
		defer perConnection.commands.Done()
		c.answerReplicaJob(connectionContext, request, handler, perConnection)
	}()
}

func (c *Client) answerReplicaJob(
	ctx context.Context,
	request *platformv1.InferenceServiceReplicaJobRequest,
	handler ReplicaJobHandler,
	perConnection *connectionState,
) {
	var result *platformv1.InferenceServiceReplicaJobResult
	if handler == nil {
		result = &platformv1.InferenceServiceReplicaJobResult{
			Error: &platformv1.ErrorDetail{
				Code:    replicaJobRuntimeUnreachable,
				Message: "This inference node runs no container runtime, so it cannot run a job container.",
			},
		}
	} else {
		result = handler(request)
	}
	result.RequestId = request.GetRequestId()
	if result.GetError() != nil {
		c.log.WarnContext(ctx, "refused a replica job command",
			"request_id", request.GetRequestId(), "code", result.GetError().GetCode(),
			"reason", result.GetError().GetMessage())
	}
	c.sendOrDrop(ctx, perConnection.outbound, &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_InferenceServiceReplicaJobResult{
			InferenceServiceReplicaJobResult: result,
		},
	})
}
