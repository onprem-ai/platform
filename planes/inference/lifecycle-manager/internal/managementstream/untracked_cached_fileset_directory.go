package managementstream

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// removeUntrackedNotWired is the answer of a node built without the removal
// wired: a defect of this build, never an operator's error.
const removeUntrackedNotWired = "untracked-directory-removal-failed"

// handleRemoveUntrackedCachedFilesetDirectory runs one removal off the
// receive loop, so deleting a large directory never holds the stream. On
// success a fresh snapshot goes out before the answer: the control plane
// reads the answer as "the disk figures no longer count it", and the
// snapshot is what carries them. The work joins the connection's producers,
// so closeConnection waits for it before the outbound queue closes.
func (c *Client) handleRemoveUntrackedCachedFilesetDirectory(
	ctx context.Context,
	request *platformv1.RemoveUntrackedCachedFilesetDirectoryRequest,
	remover UntrackedCachedFilesetDirectoryRemover,
	perConnection *connectionState,
) {
	c.log.InfoContext(ctx, "the control plane asked to remove an untracked directory of the cached file set directory",
		"request_id", request.GetRequestId(),
		"provider", request.GetProvider(),
		"directory_name", request.GetDirectoryName())
	if perConnection.commands == nil || perConnection.context == nil {
		c.answerRemoveUntrackedCachedFilesetDirectory(ctx, ctx, request, remover, perConnection)
		return
	}
	connectionContext := perConnection.context
	perConnection.commands.Add(1)
	go func() {
		defer perConnection.commands.Done()
		// The deletion is not cancelled with the connection: a directory cut
		// off halfway is renamed back and reported again, but an answer is
		// still owed. Only the sends are bound to the connection.
		c.answerRemoveUntrackedCachedFilesetDirectory(context.WithoutCancel(connectionContext), connectionContext, request, remover, perConnection)
	}()
}

func (c *Client) answerRemoveUntrackedCachedFilesetDirectory(
	removeContext context.Context,
	sendContext context.Context,
	request *platformv1.RemoveUntrackedCachedFilesetDirectoryRequest,
	remover UntrackedCachedFilesetDirectoryRemover,
	perConnection *connectionState,
) {
	requestID := request.GetRequestId()
	var failure *platformv1.ErrorDetail
	if remover == nil {
		failure = &platformv1.ErrorDetail{
			Code:    removeUntrackedNotWired,
			Message: "This inference node runs without the removal of untracked directories wired, so nothing was deleted.",
		}
	} else {
		failure = remover(removeContext, request.GetProvider(), request.GetDirectoryName())
	}
	if failure != nil {
		c.log.WarnContext(sendContext, "an untracked directory was not removed",
			"request_id", requestID, "code", failure.GetCode(), "reason", failure.GetMessage())
	} else if perConnection.inventory != nil {
		observation, observeErr := c.observeWorkloads(sendContext)
		if observeErr != nil {
			c.log.ErrorContext(sendContext,
				"could not observe this inference node's workloads for the snapshot after removing an untracked directory",
				"error", observeErr.Error())
		}
		perConnection.send(sendContext, c.buildSnapshotMessage(perConnection.inventory, observation))
	}
	perConnection.send(sendContext, &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_RemoveUntrackedCachedFilesetDirectoryResult{
			RemoveUntrackedCachedFilesetDirectoryResult: &platformv1.RemoveUntrackedCachedFilesetDirectoryResult{
				RequestId: requestID,
				Error:     failure,
			},
		},
	})
}
