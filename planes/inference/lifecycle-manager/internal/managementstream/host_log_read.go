package managementstream

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
)

// HostLogReader answers one host log read (request_id left empty; the
// client fills it). The composition root binds it to hostlog's Reader.
type HostLogReader func(ctx context.Context, request *platformv1.HostLogReadRequest) *platformv1.HostLogReadResult

// SetHostLogReader attaches the host log reader; without it the request is
// answered with a refusal naming why.
func (c *Client) SetHostLogReader(reader HostLogReader) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hostLogReader = reader
}

// handleHostLogRead runs one read off the receive loop, so a journal that
// takes its time never holds the stream. The answer goes out on the
// connection that asked; the work joins the connection's producers, so
// closeConnection waits for it before the outbound queue closes.
func (c *Client) handleHostLogRead(
	ctx context.Context,
	request *platformv1.HostLogReadRequest,
	reader HostLogReader,
	perConnection *connectionState,
) {
	c.log.InfoContext(ctx, "the control plane asked to read a log of this machine",
		"request_id", request.GetRequestId(),
		"host_log", request.GetHostLog().String())
	if perConnection.commands == nil || perConnection.context == nil {
		c.answerHostLogRead(ctx, request, reader, perConnection)
		return
	}
	connectionContext := perConnection.context
	perConnection.commands.Add(1)
	go func() {
		defer perConnection.commands.Done()
		c.answerHostLogRead(connectionContext, request, reader, perConnection)
	}()
}

func (c *Client) answerHostLogRead(
	ctx context.Context,
	request *platformv1.HostLogReadRequest,
	reader HostLogReader,
	perConnection *connectionState,
) {
	requestID := request.GetRequestId()
	var result *platformv1.HostLogReadResult
	if reader == nil {
		result = &platformv1.HostLogReadResult{
			ObservedAt: timestamppb.Now(),
			Error: &platformv1.ErrorDetail{
				Code:    hostlog.ReadFailedCode,
				Message: "This inference node was started without a reader for its machine's logs, so " + request.GetHostLog().String() + " was not read.",
			},
		}
	} else {
		result = reader(ctx, request)
	}
	result.RequestId = requestID
	if result.GetError() != nil {
		c.log.WarnContext(ctx, "could not read the log of this machine",
			"request_id", requestID, "host_log", request.GetHostLog().String(),
			"code", result.GetError().GetCode(), "reason", result.GetError().GetMessage())
	}
	c.sendOrDrop(ctx, perConnection.outbound, &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_HostLogReadResult{
			HostLogReadResult: result,
		},
	})
}
