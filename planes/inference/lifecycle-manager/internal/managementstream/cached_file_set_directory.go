package managementstream

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// changeCachedFileSetDirectoryNotWired is the answer of a node built without
// the change wired: a defect of this build, never an operator's error, so
// it carries the not-persisted code the control plane reports as one.
const changeCachedFileSetDirectoryNotWired = "cached-file-set-directory-not-persisted"

// handleChangeCachedFileSetDirectory runs one change off the receive loop,
// so deleting the previous directory never holds the stream. The answer
// goes out on the connection that asked, and a fresh snapshot follows a
// successful change so the new directory is visible at once. The work
// joins the connection's producers, so closeConnection waits for it before
// the outbound queue closes.
func (c *Client) handleChangeCachedFileSetDirectory(
	ctx context.Context,
	request *platformv1.ChangeCachedFileSetDirectoryRequest,
	changer CachedFileSetDirectoryChanger,
	perConnection *connectionState,
) {
	c.log.InfoContext(ctx, "the control plane asked to change the cached file set directory",
		"request_id", request.GetRequestId(),
		"requested_cached_file_set_directory", request.GetCachedFileSetDirectory())
	if perConnection.commands == nil || perConnection.context == nil {
		c.answerChangeCachedFileSetDirectory(ctx, ctx, request, changer, perConnection)
		return
	}
	connectionContext := perConnection.context
	perConnection.commands.Add(1)
	go func() {
		defer perConnection.commands.Done()
		// The change itself is not cancelled with the connection: a switch
		// cut off halfway is worse than an answer nobody hears. Only the
		// sends are bound to the connection.
		c.answerChangeCachedFileSetDirectory(context.WithoutCancel(connectionContext), connectionContext, request, changer, perConnection)
	}()
}

func (c *Client) answerChangeCachedFileSetDirectory(
	changeContext context.Context,
	sendContext context.Context,
	request *platformv1.ChangeCachedFileSetDirectoryRequest,
	changer CachedFileSetDirectoryChanger,
	perConnection *connectionState,
) {
	requestID := request.GetRequestId()
	var result *platformv1.ChangeCachedFileSetDirectoryResult
	if changer == nil {
		result = &platformv1.ChangeCachedFileSetDirectoryResult{
			Error: &platformv1.ErrorDetail{
				Code: changeCachedFileSetDirectoryNotWired,
				Message: "This inference node runs without the cached file set directory change wired, " +
					"so nothing changed.",
			},
		}
	} else {
		result = changer(changeContext, request.GetCachedFileSetDirectory())
	}
	result.RequestId = requestID
	if result.GetError() != nil {
		c.log.WarnContext(sendContext, "the cached file set directory was not changed",
			"request_id", requestID, "code", result.GetError().GetCode(),
			"reason", result.GetError().GetMessage())
	} else {
		c.log.InfoContext(sendContext, "changed the cached file set directory",
			"request_id", requestID,
			"cached_file_set_directory", result.GetCachedFileSetDirectory(),
			"previous_directory_removal_error", result.GetPreviousDirectoryRemovalError())
	}
	c.sendOrDrop(sendContext, perConnection.outbound, &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_ChangeCachedFileSetDirectoryResult{
			ChangeCachedFileSetDirectoryResult: result,
		},
	})
	if result.GetError() != nil || perConnection.inventory == nil {
		return
	}
	observation, observeErr := c.observeWorkloads(sendContext)
	if observeErr != nil {
		c.log.ErrorContext(sendContext,
			"could not observe this inference node's workloads for the snapshot after the directory change",
			"error", observeErr.Error())
	}
	c.sendOrDrop(sendContext, perConnection.outbound, c.buildSnapshotMessage(perConnection.inventory, observation))
}
