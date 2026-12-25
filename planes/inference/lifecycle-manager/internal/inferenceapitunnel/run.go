// The tunnel's run loop: one loop that consumes the configuration changes
// Reconcile signals, connects to the API gateway, serves the stream to its
// end, and reconnects with a jittered doubling backoff. The connection's
// own body is HandleStream (stream.go); this file owns the phases around
// it and the failure reporting.

package inferenceapitunnel

import (
	"context"
	"errors"
	"fmt"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"strings"
	"time"
)

// Run maintains the tunnel until Stop is called, the context ends, or the
// API gateway answers that this node was removed (ErrInferenceNodeRemoved).
// Nothing else ends it: without the tunnel every model on this node answers
// 503, and nobody but this process can open it again.
func (c *TunnelClient) Run(ctx context.Context) error {
	return c.keepRunning(ctx, c.runLoop)
}

// keepRunning starts the loop again whenever it ended without being told to.
// Such an end is a defect: each one is logged and writes an error report.
func (c *TunnelClient) keepRunning(ctx context.Context, loop func(context.Context) error) error {
	backoff := transport.NewBackoff()
	for {
		err := loop(ctx)
		if errors.Is(err, ErrInferenceNodeRemoved) || c.stopped() || ctx.Err() != nil {
			return err
		}
		reason := "it gave no reason"
		if err != nil {
			reason = redaction.RedactSensitiveText(
				fmt.Sprintf("%s: %v", errorClassName(err), err), redaction.DefaultTextLimit)
		}
		ended := fmt.Errorf(
			"the loop that keeps this inference node connected to the API gateway ended without being told to; it starts again: %s",
			reason)
		c.logger.Error(ended.Error())
		if c.failureRecorder != nil {
			c.failureRecorder(ctx, ended, "inference API tunnel run loop")
		}
		select {
		case <-time.After(backoff.Wait(ended)):
		case <-c.stopRequested:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// runLoop maintains the tunnel's connection to the API gateway until Stop is
// called or the context ends. With no endpoint the loop idles disconnected
// and waits for the next Reconcile; with one it connects, serves the
// stream to its end, and reconnects: immediately when the endpoint changed
// (the reconfigure branch) or a connection that had served its stream
// ended, after the transport's reconnect backoff (transport.Backoff: full
// jitter under a ceiling doubling from 1 to 10 seconds) when an attempt
// failed, so one past outage never taxes every later reconnect. Every connection failure is reported through the
// connection status with its complete redacted reason and marks the
// advertised routes not routable. The one refusal the loop does not retry
// is the API gateway's INFERENCE_NODE_REMOVED (read from the refusal's
// ErrorInfo reason, never its message): it reports the removal and returns
// ErrInferenceNodeRemoved.
func (c *TunnelClient) runLoop(ctx context.Context) error {
	backoff := transport.NewBackoff()
	var previous error
	for {
		if c.stopped() {
			return nil
		}
		endpoint := c.takeEndpoint()
		if endpoint == nil {
			select {
			case <-c.configurationChange:
			case <-c.stopRequested:
				return nil
			case <-ctx.Done():
				return nil
			}
			continue
		}

		// Every attempt is logged, and every outcome below: a run loop that
		// says "retrying" and then nothing is indistinguishable from one
		// that stopped.
		c.logger.Info("connecting to the API gateway", "endpoint", endpoint.URL)
		attemptStarted := time.Now()
		connectError := c.connectOnce(ctx, endpoint)
		if errors.Is(connectError, context.Canceled) || errors.Is(connectError, context.DeadlineExceeded) {
			// Stop, the caller's context ending and a reconfigure cancel
			// the active connection; an attempt's own time limit answers
			// the same errors. What was asked for decides, never the
			// error: a stop ends the loop, a reconfigure connects at once
			// with the new endpoint, and everything else is a failed
			// attempt for the failure branch below.
			if c.stopped() || ctx.Err() != nil {
				return nil //nolint:nilerr // a cancelled or deadlined connect is this loop's stop signal, not a failure to surface — Stop and the caller's context ending are answered with the loop's clean end, and every real failure keeps its own branch below
			}
			if c.drainConfigurationChange() {
				continue
			}
		}
		if refusal, ok := nodeidentity.RefusalOf(connectError); ok &&
			refusal.Reason == nodeidentity.ReasonInferenceNodeRemoved {
			// The removal is read from the refusal's ErrorInfo reason, never
			// its message: the loop stops instead of retrying a refusal that
			// cannot clear on its own, and says so once.
			c.mu.Lock()
			c.setConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED, endpoint.URL,
				codeInferenceNodeRemoved, removedMessage, false)
			c.markRoutesNotRoutable(codeInferenceNodeRemoved, removedMessage)
			c.mu.Unlock()
			c.logger.Warn(removedMessage, "endpoint", endpoint.URL)
			return ErrInferenceNodeRemoved
		}
		if connectError != nil {
			// The failure branch: the complete reason, redacted, in the
			// connection status and on the routes, with the endpoint
			// named for the operator.
			code := codeConnectionFailed
			detail := redaction.RedactSensitiveText(
				fmt.Sprintf("%s: %v", errorClassName(connectError), connectError),
				redaction.DefaultTextLimit)
			if refusal, ok := nodeidentity.RefusalOf(connectError); ok &&
				refusal.Reason == nodeidentity.ReasonInferenceAPITunnelReachedAnotherAPIGateway {
				// The address led to another machine's API gateway: its
				// message is the operator's, and the loop retries it like
				// any other failure, its other connections unaffected.
				code = codeReachedAnotherAPIGateway
				detail = redaction.RedactSensitiveText(
					fmt.Sprintf("%s (the inference node dialled %s, announced for control-plane machine %s)",
						refusal.Message, endpoint.URL, endpoint.DialedControlPlaneNodeID),
					redaction.DefaultTextLimit)
			}
			c.mu.Lock()
			if !endpointsEqual(endpoint, c.endpoint) {
				c.mu.Unlock()
				continue // this attempt must not overwrite a newer desired state
			}
			c.setConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED, endpoint.URL,
				code, detail, true)
			if code == codeReachedAnotherAPIGateway {
				c.markRoutesNotRoutable(code, detail)
			} else {
				c.markRoutesNotRoutable(codeConnectionLost,
					"The inference node's connection to the API gateway ended: "+detail)
			}
			c.mu.Unlock()
			c.logger.Warn("the API gateway connection failed; retrying",
				"endpoint", endpoint.URL, "error", detail)
			c.reportFailureStreak(ctx, connectError, attemptStarted)
			// A connection that completed its handshake and served its
			// stream resets the backoff: a gateway restart weeks after one
			// outage reconnects at the floor, not at the outage's
			// accumulated maximum. The served marker rides the error so the
			// ended status above is still recorded unchanged.
			previous = connectError
			var served *servedConnectionError
			if errors.As(connectError, &served) {
				backoff.Established()
				previous = nil
				c.mu.Lock()
				c.connectionEnds[connectionEndCode(connectError)]++
				c.mu.Unlock()
			}
		}

		// The backoff wait: a configuration change interrupts it, so a
		// reconfigure never waits out a backoff.
		select {
		case <-c.configurationChange:
		case <-time.After(backoff.Wait(previous)):
		case <-c.stopRequested:
			return nil
		case <-ctx.Done():
			return nil
		}
		previous = nil
	}
}

// connectionStreakResetAfter is how long a connection serves before its end
// starts a new streak of connection failures. Longer than the cycle of a
// connection that is dropped again and again, so such a loop is one streak
// with one report.
const connectionStreakResetAfter = time.Minute

// SetFailureRecorder attaches the writer of the connection's error reports:
// one per streak of failed or dropped connections, naming the first
// failure's cause, so support sees what kept the API gateway from this
// node while it retried (issue 95). Call it before Run.
func (c *TunnelClient) SetFailureRecorder(recorder func(ctx context.Context, err error, operation string) string) {
	c.failureRecorder = recorder
}

// reportFailureStreak writes the report of a streak's first failure. A
// connection that served for connectionStreakResetAfter ended the streak
// before it, so its end starts a new one.
func (c *TunnelClient) reportFailureStreak(ctx context.Context, err error, attemptStarted time.Time) {
	var served *servedConnectionError
	if errors.As(err, &served) && time.Since(attemptStarted) >= connectionStreakResetAfter {
		c.failureStreakReported = false
	}
	if c.failureStreakReported || c.failureRecorder == nil {
		return
	}
	c.failureStreakReported = true
	c.failureRecorder(ctx, err, "inference API tunnel connection to the API gateway")
}

// takeEndpoint consumes only notifications represented by this snapshot.
// Reconcile uses the same mutex, so a change after the snapshot leaves a wakeup
// for the subsequent wait. Draining after unlocking can lose that wakeup.
func (c *TunnelClient) takeEndpoint() *GatewayEndpoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drainConfigurationChange()
	if c.endpoint == nil {
		c.setConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED, "", "", "", false)
	}
	return c.endpoint
}

// Stop ends the run loop: the stop flag wakes every wait, the active
// connection is cancelled, and the loop returns. Idempotent.
func (c *TunnelClient) Stop() {
	c.stopOnce.Do(func() {
		close(c.stopRequested)
		select {
		case c.configurationChange <- struct{}{}:
		default:
		}
		c.mu.Lock()
		cancel := c.activeCancel
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
}

// connectOnce opens one connection to the API gateway and serves it to its
// end: CONNECTING while the channel opens, then the stream whose handshake
// and body HandleStream serves. Every end is an error — the run loop
// classifies ends by their error value — and a stream that completed its
// handshake ends wrapped in servedConnectionError, so the run loop records
// the ended status like any other while resetting its backoff for it.
func (c *TunnelClient) connectOnce(ctx context.Context, endpoint *GatewayEndpoint) error {
	connectionCtx, cancelConnection := context.WithCancel(ctx)
	defer cancelConnection()
	c.mu.Lock()
	if !endpointsEqual(endpoint, c.endpoint) || c.stopped() {
		c.mu.Unlock()
		return context.Canceled
	}
	// Publish the cancellation before dialing: Reconcile can now cancel
	// this attempt even if it changes the endpoint before gRPC starts.
	c.activeCancel = cancelConnection
	// Reconnecting after a failure keeps that failure's reason on the
	// status: an operator sees why the node is connecting again, not only
	// that it is. A first connect, or one after a clean end, carries none.
	var previousEnd *platformv1.ErrorDetail
	if c.connectionStatus != nil &&
		c.connectionStatus.GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED &&
		c.connectionStatus.GetEndpoint() == endpoint.URL {
		previousEnd = c.connectionStatus.GetError()
	}
	c.setConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTING, endpoint.URL, "", "", false)
	if previousEnd != nil {
		c.connectionStatus.Error = previousEnd
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.activeCancel = nil
		c.mu.Unlock()
	}()

	// The inference node transport (grpctransport): the WebSocket at the
	// tunnel's own path, the node's certificate on the inner TLS 1.3 and
	// the control plane verified by its own roots on both layers. Inside,
	// the roles are reversed: this node is the HTTP/2 server, and the
	// control plane opens the control stream and one stream per request
	// (reversed.go). The source reads the node's membership at every dial,
	// so a renewal applies here too. Liveness is the control stream's own
	// heartbeat (HandleStream).
	c.mu.Lock()
	proxy := c.outboundProxy
	c.mu.Unlock()
	if c.credentials == nil {
		return fmt.Errorf(
			"could not prepare the inference API tunnel connection to the API gateway at %s: "+
				"this lifecycle manager was started without the inference node's TLS credentials",
			endpoint.URL)
	}
	credentials, err := c.credentials(endpoint.GRPCTarget)
	if err != nil {
		return fmt.Errorf(
			"could not prepare the inference API tunnel connection to the API gateway at %s: %w",
			endpoint.URL, err)
	}
	// The node's forward proxy is the tunnel's own setting (SetOutboundProxy),
	// whatever the credentials source carries.
	credentials.Proxy = proxy
	dialer := credentials.Dialer(transport.ConnectionInferenceAPITunnel)
	dialer.NetworkDial = c.networkDial
	conn, err := dialer.DialContext(connectionCtx, endpoint.GRPCTarget)
	if err != nil {
		if connectionCtx.Err() != nil {
			// This side ended the connection before it opened: a
			// reconfigure or a stop cancelled it, which the run loop
			// recognizes.
			return connectionCtx.Err()
		}
		return fmt.Errorf(
			"could not open the inference API tunnel to the API gateway at %s: %w",
			endpoint.URL, err)
	}
	observe := c.observeReplicas
	if observe == nil {
		observe = func() []ReplicaForRoutes { return nil }
	}
	return c.ServeConnection(connectionCtx, conn, observe, *endpoint)
}

// setConnection records the connection status: the kind is fixed, the
// endpoint is the URL the desired state carried, and a message rides the
// status redacted. The caller holds mu.
func (c *TunnelClient) setConnection(
	phase platformv1.ConnectionPhase, endpointURL, code, message string, retryable bool,
) {
	status := &platformv1.ConnectionStatus{
		Kind:      platformv1.ConnectionKind_CONNECTION_KIND_INFERENCE_GATEWAY,
		Phase:     phase,
		Endpoint:  endpointURL,
		ChangedAt: timestamppb.Now(),
	}
	if message != "" {
		status.Error = &platformv1.ErrorDetail{
			Code:      code,
			Message:   redaction.RedactSensitiveText(message, redaction.DefaultTextLimit),
			Retryable: retryable,
		}
	}
	c.connectionStatus = status
}

// ConnectionStatus reports the tunnel's connection status, the shape the
// node's snapshots and connection events carry: the status of the one
// tunnel, and, when the API gateway it reached named itself, that API
// gateway's entry in inference_gateway_connections. With one tunnel the
// status is its one entry (the entry closest to connected, taken whole).
func (c *TunnelClient) ConnectionStatus() *platformv1.ConnectionStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connectionStatus == nil {
		return &platformv1.ConnectionStatus{
			Kind:  platformv1.ConnectionKind_CONNECTION_KIND_INFERENCE_GATEWAY,
			Phase: platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED,
		}
	}
	status := proto.Clone(c.connectionStatus).(*platformv1.ConnectionStatus)
	if c.apiGateway != "" {
		entry := proto.Clone(c.connectionStatus).(*platformv1.ConnectionStatus)
		entry.ApiGatewayControlPlaneNodeId = c.apiGateway
		status.InferenceGatewayConnections = []*platformv1.ConnectionStatus{entry}
	}
	return status
}

// stopped reports whether Stop was called.
func (c *TunnelClient) stopped() bool {
	select {
	case <-c.stopRequested:
		return true
	default:
		return false
	}
}

// drainConfigurationChange consumes one pending configuration-change signal,
// reporting whether there was one.
func (c *TunnelClient) drainConfigurationChange() bool {
	select {
	case <-c.configurationChange:
		return true
	default:
		return false
	}
}

// connectionEndCode is the gRPC status code a served connection ended
// with, lowercased ("unavailable" for a cut connection), the reason label
// of the node's inference API tunnel session-end counter. An end that
// carries no gRPC status -- the gateway closing the stream cleanly --
// reads as "ok", which is what gRPC itself calls a status-less end.
func connectionEndCode(err error) string {
	if errors.Is(err, errGatewayClosedStream) {
		return "gateway_closed"
	}
	return strings.ToLower(status.Code(err).String())
}

// errorClassName is the error's type as the failure detail names it — the
// same rule managementstream's connectionErrorClassName and errorreports'
// ExceptionClassName implement; spelled here because this package imports
// neither.
func errorClassName(err error) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
}
