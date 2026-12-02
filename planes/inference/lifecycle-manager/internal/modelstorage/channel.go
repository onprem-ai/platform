// Package modelstorage is the inference node's channel to OnPrem AI model
// storage through the control plane: requests ride the management stream,
// responses are correlated by request id, and a signed URL is used
// immediately for one transfer and never persisted or logged.
package modelstorage

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// RequestTimeoutSeconds and maxInFlightRequests are this package's settings
// defaults.
const (
	RequestTimeoutSeconds = 30.0
	maxInFlightRequests   = 16
)

// sender puts one request message on the wire; the management client
// provides it.
type sender func(ctx context.Context, request *platformv1.ModelStorageRequest) error

// Channel correlates model-storage requests with their responses over one
// management-stream connection.
type Channel struct {
	sender  sender
	timeout time.Duration

	mu      sync.Mutex
	pending map[string]chan *platformv1.ModelStorageResponse
}

// NewChannel creates the channel over the given sender with the default
// timeout.
func NewChannel(sender sender, timeout time.Duration) *Channel {
	if timeout <= 0 {
		timeout = time.Duration(RequestTimeoutSeconds * float64(time.Second))
	}
	return &Channel{sender: sender, timeout: timeout, pending: map[string]chan *platformv1.ModelStorageResponse{}}
}

// Attach re-points the channel at a new connection's sender and forgets the
// old connection's pending requests; the caller must have failed them first.
func (c *Channel) Attach(sender sender) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sender = sender
}

// ListFiles asks the control plane for every object below the prefix in the
// model weight directory.
func (c *Channel) ListFiles(
	ctx context.Context,
	directoryName string,
	prefix string,
) (*platformv1.ModelStorageFileList, error) {
	response, err := c.call(ctx, &platformv1.ModelStorageRequest{
		RequestId: uuid.NewString(),
		Request: &platformv1.ModelStorageRequest_ListFiles{ListFiles: &platformv1.ModelStorageListFilesRequest{
			DirectoryName: directoryName,
			Prefix:        prefix,
		}},
	})
	if err != nil {
		return nil, err
	}
	if fileList := response.GetFileList(); fileList != nil {
		return fileList, nil
	}
	return nil, responseError(response)
}

// Access asks the control plane for one short-lived signed URL. The URL is
// returned to the caller for immediate use and never appears in a log line
// or a persisted row from this package.
func (c *Channel) Access(
	ctx context.Context,
	directoryName string,
	relativePath string,
) (*platformv1.ModelStorageAccess, error) {
	response, err := c.call(ctx, &platformv1.ModelStorageRequest{
		RequestId: uuid.NewString(),
		Request: &platformv1.ModelStorageRequest_Access{Access: &platformv1.ModelStorageAccessRequest{
			DirectoryName: directoryName,
			RelativePath:  relativePath,
		}},
	})
	if err != nil {
		return nil, err
	}
	if access := response.GetAccess(); access != nil {
		return access, nil
	}
	return nil, responseError(response)
}

// Dispatch delivers one response to its waiting caller. A response nobody
// waits for anymore is dropped by name.
func (c *Channel) Dispatch(response *platformv1.ModelStorageResponse) {
	c.mu.Lock()
	waiter, ok := c.pending[response.GetRequestId()]
	delete(c.pending, response.GetRequestId())
	c.mu.Unlock()
	if ok {
		waiter <- response
	}
}

// Detach clears the sender so new requests refuse clearly instead of
// touching a dead connection's channel; the management client calls this
// together with FailAll when the connection ends.
func (c *Channel) Detach() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sender = nil
}

// FailAll fails every pending request with the reason at stream end; the
// management client calls this when the connection ends.
func (c *Channel) FailAll(reason string) {
	c.mu.Lock()
	pending := c.pending
	c.pending = map[string]chan *platformv1.ModelStorageResponse{}
	c.mu.Unlock()
	for requestID, waiter := range pending {
		waiter <- &platformv1.ModelStorageResponse{
			RequestId: requestID,
			Error: &platformv1.ErrorDetail{
				Code:      "model-storage-request-failed",
				Message:   reason,
				Retryable: true,
			},
		}
	}
}

func (c *Channel) call(
	ctx context.Context,
	request *platformv1.ModelStorageRequest,
) (*platformv1.ModelStorageResponse, error) {
	c.mu.Lock()
	if len(c.pending) >= maxInFlightRequests {
		c.mu.Unlock()
		// Operator language, and the next step: these are retryable
		// transients (classifyChannelError maps every non-refusal channel
		// error to one), and this text is persisted verbatim into the
		// download job's durable error state, where an operator reads it.
		return nil, fmt.Errorf(
			"this node is already waiting for %d answers from the control plane about model files, "+
				"so one more request was not sent; the download retries automatically",
			maxInFlightRequests,
		)
	}
	if c.sender == nil {
		c.mu.Unlock()
		return nil, fmt.Errorf(
			"this node's connection to the control plane is not open right now, " +
				"so the request for model files was not sent; it retries automatically once the connection returns")
	}
	sender := c.sender
	waiter := make(chan *platformv1.ModelStorageResponse, 1)
	c.pending[request.GetRequestId()] = waiter
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, request.GetRequestId())
		c.mu.Unlock()
	}()

	if err := sender(ctx, request); err != nil {
		return nil, fmt.Errorf("could not send the model-storage request: %w", err)
	}

	timeoutContext, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	select {
	case response := <-waiter:
		return response, nil
	case <-timeoutContext.Done():
		return nil, fmt.Errorf(
			"the control plane did not answer this node's request for model files "+
				"(request %s) within %.0f seconds; the download retries automatically",
			request.GetRequestId(), c.timeout.Seconds(),
		)
	}
}

func responseError(response *platformv1.ModelStorageResponse) error {
	if detail := response.GetError(); detail != nil {
		return &RefusalError{
			Code:      detail.GetCode(),
			Message:   detail.GetMessage(),
			Retryable: detail.GetRetryable(),
		}
	}
	return &RefusalError{
		Code:      "model-storage-response-without-a-branch",
		Message:   "the model-storage response carried neither a file list nor an access grant",
		Retryable: false,
	}
}

// RefusalError is the control plane's refusal of one model-storage request,
// with the retry classification the control plane attached: the download
// engine retries a retryable refusal and fails the job on a permanent one.
// The message text is the control plane's own refusal text, carried
// unchanged.
type RefusalError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("the control plane refused the model-storage request: %s: %s",
		e.Code, e.Message)
}
