package managementstream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// The receive loop only reads. Liveness is noted the moment a message
// arrives, so it can never wait on what the message asks for: the node's
// connection to the control plane once ended every ~18 s for an hour because
// the loop applied a desired state inline (its reconcilers waited behind
// locks held across SQLite and disk work), read no further message for 9 s,
// and took the control plane's unread heartbeats for its silence.
//
// Three paths leave the loop:
//
//   - The ordered handler (orderedHandler): every message whose handling may
//     block, in the order the control plane sent them, on one goroutine.
//   - The heartbeat's acknowledgement (acknowledgements): the control
//     plane's latest event cursors, written by their own goroutine; a newer
//     heartbeat replaces one not written yet.
//   - Inline: the messages whose handling only hands work to a goroutine of
//     its own or a non-blocking dispatch (model-storage answers, file
//     transfers, replica jobs, commands), so a replica job's cancel or a
//     plan file's fetch never waits behind a desired state.

// handledInOrder says whether a message goes to the ordered handler: its
// handling may block (SQLite, Docker, the reconcilers' locks), and its
// meaning depends on the messages before it (a topology before the desired
// state it accompanies, a snapshot request after the state it reports).
func handledInOrder(message *platformv1.ControlPlaneMessage) bool {
	switch message.GetPayload().(type) {
	case *platformv1.ControlPlaneMessage_ModelStorageResponse,
		*platformv1.ControlPlaneMessage_FileTransferRequest,
		*platformv1.ControlPlaneMessage_ComputeDeviceProcessRequest,
		*platformv1.ControlPlaneMessage_TerminateComputeDeviceProcessRequest,
		*platformv1.ControlPlaneMessage_ConsoleLogFollowRequest,
		*platformv1.ControlPlaneMessage_ConsoleLogFollowStop,
		*platformv1.ControlPlaneMessage_ChangeCachedFileSetDirectoryRequest,
		*platformv1.ControlPlaneMessage_RemoveUntrackedCachedFilesetDirectoryRequest,
		*platformv1.ControlPlaneMessage_RestartLifecycleManagerRequest,
		*platformv1.ControlPlaneMessage_ContainerInspectRequest,
		*platformv1.ControlPlaneMessage_HostLogReadRequest,
		*platformv1.ControlPlaneMessage_InferenceServiceReplicaJobRequest,
		*platformv1.ControlPlaneMessage_MaintenanceRequest,
		*platformv1.ControlPlaneMessage_ManagementStreamHeartbeat:
		return false
	default:
		return true
	}
}

// messageHandlingStallReport is how long the ordered handler may work on one
// message before the node reports the stall: the connection stays up, but
// the messages behind it wait, and an operator must be able to see which
// one holds them and since when. A variable so this package's tests can
// shorten it.
var messageHandlingStallReport = 30 * time.Second

// orderedQueue is the ordered handler's queue. It is unbounded on purpose:
// a bounded channel was considered, and a full one blocks the receive loop,
// which is the failure this path exists to remove. What it holds is bounded
// by what the control plane sends that needs order (a desired state, a
// topology, a snapshot request every 30 seconds), and it is dropped with its
// connection.
type orderedQueue struct {
	mu      sync.Mutex
	pending []*platformv1.ControlPlaneMessage
	wake    chan struct{}
}

func newOrderedQueue() *orderedQueue {
	return &orderedQueue{wake: make(chan struct{}, 1)}
}

// push appends one message; it never blocks.
func (q *orderedQueue) push(message *platformv1.ControlPlaneMessage) {
	q.mu.Lock()
	q.pending = append(q.pending, message)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// take answers the next message, or false once ctx ended. The wake token is
// latched (capacity one, non-blocking send) and the queue is checked again
// after every wake, so no push is lost.
func (q *orderedQueue) take(ctx context.Context) (*platformv1.ControlPlaneMessage, bool) {
	for {
		if ctx.Err() != nil {
			return nil, false
		}
		q.mu.Lock()
		if len(q.pending) > 0 {
			message := q.pending[0]
			q.pending[0] = nil
			q.pending = q.pending[1:]
			q.mu.Unlock()
			return message, true
		}
		q.mu.Unlock()
		select {
		case <-q.wake:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// orderedHandler runs the ordered messages of one connection until it ends.
// It is not joined when the connection ends: a reconcile that hangs must not
// hold the node's next connection back. It finishes the message it is on,
// whose answers then meet the connection's closed delivery gate, and drops
// the rest: the control plane sends the desired state again on the next
// connection. The reconcilers' own locks keep its work and the next
// connection's apart.
//
// A handling failure is stored in failure and ends the connection
// (cancelConnection); the receive loop answers it as the connection's end.
func (c *Client) orderedHandler(
	ctx, connectionContext context.Context,
	queue *orderedQueue,
	perConnection *connectionState,
	failure *atomic.Pointer[error],
	cancelConnection context.CancelFunc,
) {
	for {
		message, ok := queue.take(connectionContext)
		if !ok {
			return
		}
		err := c.handleWatched(ctx, message, perConnection)
		if err != nil {
			failure.CompareAndSwap(nil, &err)
			cancelConnection()
			return
		}
	}
}

// handleWatched handles one message and reports a handling that takes
// longer than messageHandlingStallReport, once, with the message's kind and
// how long it has taken so far.
func (c *Client) handleWatched(
	ctx context.Context, message *platformv1.ControlPlaneMessage, perConnection *connectionState,
) error {
	started := time.Now()
	payload := payloadName(message)
	stalled := time.AfterFunc(messageHandlingStallReport, func() {
		err := fmt.Errorf(
			"the inference node has been handling the control plane's %s message for %s and has not finished; "+
				"its connection to the control plane stays up, but the control plane's next desired state, "+
				"topology and snapshot requests wait until it does: %w",
			payload, time.Since(started).Round(time.Second), errMessageHandlingStalled)
		c.log.ErrorContext(ctx, "handling a message from the control plane stalled",
			"payload", payload, "error", err.Error())
		c.recordUnexpectedException(ctx, err, "node connection to the control plane: "+payload)
	})
	defer stalled.Stop()
	return c.captureMessageHandling(ctx, message, perConnection)
}

// errMessageHandlingStalled marks the stall report's error.
var errMessageHandlingStalled = errors.New("message handling stalled")

// acknowledgements writes the control plane's event cursors, which every
// heartbeat carries, off the receive loop: the write is a SQLite transaction
// behind the store's lock. Only the newest cursors matter, so a heartbeat
// that arrives while an older one waits replaces it.
type acknowledgements struct {
	mu     sync.Mutex
	latest *platformv1.ManagementStreamHeartbeat
	wake   chan struct{}
}

func newAcknowledgements() *acknowledgements {
	return &acknowledgements{wake: make(chan struct{}, 1)}
}

// offer keeps the heartbeat as the newest to write; it never blocks.
func (a *acknowledgements) offer(heartbeat *platformv1.ManagementStreamHeartbeat) {
	a.mu.Lock()
	a.latest = heartbeat
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *acknowledgements) next() *platformv1.ManagementStreamHeartbeat {
	a.mu.Lock()
	defer a.mu.Unlock()
	heartbeat := a.latest
	a.latest = nil
	return heartbeat
}

// run writes the newest cursors until connectionContext ends. Like the
// ordered handler it is not joined: a write waiting on the store must not
// hold the next connection back.
func (a *acknowledgements) run(ctx, connectionContext context.Context, c *Client) {
	for {
		select {
		case <-a.wake:
		case <-connectionContext.Done():
			return
		}
		if heartbeat := a.next(); heartbeat != nil {
			c.acknowledgeStoredEvents(ctx, heartbeat)
		}
	}
}
