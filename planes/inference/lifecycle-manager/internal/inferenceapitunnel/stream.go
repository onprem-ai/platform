// The tunnel's gRPC stream handler: one ConnectInference stream carrying
// the hello/welcome handshake, route-set advertisement, and multiplexed
// request forwarding.

package inferenceapitunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	tunnelv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/heartbeat"
)

// streamHandler processes one inference API tunnel control stream.
type streamHandler struct {
	client *TunnelClient

	// The outbound message channel (the sender goroutine drains it into
	// the control stream).
	outbound chan *tunnelv1.NodeTunnelMessage
	// The gateway session id (stamped into the route states).
	sessionID string
	// liveness notes every message from the API gateway and sends this
	// node's heartbeats.
	liveness *heartbeat.Monitor
}

// heartbeatInterval is how often this node sends its heartbeat on the
// inference API tunnel: heartbeat.Interval, a variable so this package's
// own tests can shorten it.
var heartbeatInterval = heartbeat.Interval

// errGatewayClosedStream is the end of a stream the API gateway closed
// cleanly (its handler returned), as opposed to a transport failure.
var errGatewayClosedStream = errors.New("API gateway closed the inference API tunnel")

// servedConnectionError marks a connection that completed its handshake
// and served its stream before ending: the run loop resets its reconnect
// backoff for it (the clean-return reset), while the wrapped reason still
// reaches the connection status unchanged.
type servedConnectionError struct{ err error }

func (e *servedConnectionError) Error() string { return e.err.Error() }
func (e *servedConnectionError) Unwrap() error { return e.err }

// HandleStream runs one connection: the handshake, the route publisher,
// and the request dispatch loop. stream is the gRPC bidi stream; endpoint
// is the endpoint this connection was opened for: its URL is stamped into
// the connection status when the welcome completes, and its machine is the
// one the hello says it meant to reach.
func (c *TunnelClient) HandleStream(
	ctx context.Context,
	stream tunnelControlStream,
	observe observeReplicas,
	endpoint GatewayEndpoint,
) error {
	return c.handleStream(ctx, stream, observe, endpoint, nil)
}

// tunnelControlStream is the control stream's two directions: the gRPC bidi
// stream, or the reversed connection's control stream (reversed.go).
type tunnelControlStream interface {
	Send(*tunnelv1.NodeTunnelMessage) error
	Recv() (*tunnelv1.GatewayTunnelMessage, error)
}

// handleStream is HandleStream, and calls welcomed (when not nil) the moment
// the API gateway's welcome completed the handshake: ServeConnection's
// handshake deadline stops there.
func (c *TunnelClient) handleStream(
	ctx context.Context,
	stream tunnelControlStream,
	observe observeReplicas,
	endpoint GatewayEndpoint,
	welcomed func(),
) error {
	handler := &streamHandler{
		client:   c,
		outbound: make(chan *tunnelv1.NodeTunnelMessage, 64),
		liveness: heartbeat.NewMonitor(heartbeatInterval),
	}

	// The hello.
	if err := stream.Send(&tunnelv1.NodeTunnelMessage{
		Payload: &tunnelv1.NodeTunnelMessage_Hello{
			Hello: &tunnelv1.TunnelHello{
				InferenceNodeId:          c.inferenceNodeID,
				LifecycleManagerVersion:  c.lifecycleManagerVersion,
				DialedControlPlaneNodeId: endpoint.DialedControlPlaneNodeID,
			},
		},
	}); err != nil {
		if ctx.Err() != nil {
			// This side ended the connection — a reconfigure or a stop
			// cancelled its context; the run loop recognizes the cancel.
			return ctx.Err()
		}
		return fmt.Errorf("could not send the opening message of the inference API tunnel to the API gateway: %w", err)
	}

	// The welcome must come first.
	first, err := stream.Recv()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("the API gateway closed the connection before completing the inference API tunnel handshake: %w", err)
	}
	welcome, ok := first.Payload.(*tunnelv1.GatewayTunnelMessage_Welcome)
	if !ok {
		return fmt.Errorf("the API gateway's first message was not the welcome the inference API tunnel handshake requires")
	}
	sessionID := welcome.Welcome.GetInferenceGatewaySessionId()
	handler.sessionID = sessionID
	// The API gateway that answered, by its machine; "" from one that does
	// not name itself. The connection status and each route's
	// acknowledgement are reported for it.
	apiGateway := welcome.Welcome.GetApiGatewayControlPlaneNodeId()
	// The concurrency bound is the API gateway's, stated in the welcome; 0 is
	// no bound. The engine bounds what it runs at once itself and queues the
	// rest, so the tunnel carries whatever the gateway admits.
	c.setRequestBound(welcome.Welcome.GetMaxConcurrentRequests())
	// The handshake completed: every end from here on is a served
	// connection's end, which the run loop answers with a backoff reset,
	// never an outage's accumulated maximum.
	served := true

	// The welcome completed the handshake: this connection is serving.
	c.mu.Lock()
	c.apiGateway = apiGateway
	c.setConnection(tunnelv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED, endpoint.URL, "", "", false)
	c.sessionServing = true
	c.mu.Unlock()
	if welcomed != nil {
		welcomed()
	}
	c.logger.Info("connected to the API gateway", "endpoint", endpoint.URL,
		"inference_gateway_session_id", sessionID, "api_gateway_control_plane_node_id", apiGateway)

	// A derived context: cancelled when the dispatch loop returns, so the
	// sender and route publisher exit cleanly even when the caller's
	// context is still live.
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	// The outbound sender: drains the channel into the stream.
	senderDone := make(chan error, 1)
	go func() {
		for {
			select {
			case <-streamCtx.Done():
				senderDone <- nil
				return
			case message := <-handler.outbound:
				if message == nil {
					senderDone <- nil
					return
				}
				if err := stream.Send(message); err != nil {
					senderDone <- err
					return
				}
			}
		}
	}()

	// The route publisher: polls the observation, publishes on change.
	routeDone := make(chan error, 1)
	go func() {
		routeDone <- handler.publishRouteSets(streamCtx, sessionID, observe)
	}()

	// The heartbeat: this node's TunnelHeartbeat every interval, and the
	// end of the stream once the API gateway sent nothing for
	// heartbeat.Misses intervals. Its verdict is kept so the stream ends
	// with that reason, not with the cancellation it causes (which the run
	// loop would read as a stop).
	var peerSilence atomic.Pointer[heartbeat.PeerSilentError]
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		err := handler.liveness.Run(streamCtx, func(ctx context.Context, sequence uint64) error {
			select {
			case handler.outbound <- &tunnelv1.NodeTunnelMessage{
				Payload: &tunnelv1.NodeTunnelMessage_Heartbeat{Heartbeat: &tunnelv1.TunnelHeartbeat{Sequence: sequence}},
			}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		var silent *heartbeat.PeerSilentError
		if errors.As(err, &silent) {
			peerSilence.Store(silent)
			streamCancel()
		}
	}()

	// The dispatch loop: read gateway messages until the stream ends.
	dispatchErr := handler.dispatch(streamCtx, stream)
	if silent := peerSilence.Load(); silent != nil && ctx.Err() == nil {
		dispatchErr = fmt.Errorf(
			"the API gateway at %s stopped answering on the inference API tunnel for %s, so this inference node "+
				"ended the connection and connects again (%w)", endpoint.URL, silent.SilenceText(), silent)
	}

	// The dispatch returned: cancel everything, then collect it. The
	// requests are their own streams on the connection, which ends with
	// this control stream.
	streamCancel()
	<-senderDone
	<-routeDone
	<-heartbeatDone

	// Mark routes not-routable when the connection ends.
	c.mu.Lock()
	c.markRoutesNotRoutable(codeConnectionLost,
		"The inference node is not connected to the API gateway")
	c.mu.Unlock()

	if served {
		return &servedConnectionError{err: dispatchErr}
	}
	return dispatchErr
}

// dispatch reads gateway messages and dispatches them.
func (h *streamHandler) dispatch(
	ctx context.Context,
	stream interface {
		Send(*tunnelv1.NodeTunnelMessage) error
		Recv() (*tunnelv1.GatewayTunnelMessage, error)
	},
) error {
	// The receive runs on its own goroutine so the loop also ends on ctx: a
	// silent API gateway never answers Recv, and the heartbeat's verdict
	// cancels ctx. The caller ends the gRPC stream once this returns, which
	// ends the receive.
	type received struct {
		message *tunnelv1.GatewayTunnelMessage
		err     error
	}
	receives := make(chan received)
	go func() {
		for {
			message, err := stream.Recv()
			select {
			case receives <- received{message: message, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		var next received
		select {
		case next = <-receives:
		case <-ctx.Done():
			return ctx.Err()
		}
		message, err := next.message, next.err
		if errors.Is(err, io.EOF) {
			return errGatewayClosedStream
		}
		if err != nil {
			if ctx.Err() != nil {
				// This side ended the connection — a reconfigure or a stop
				// cancelled its context; the run loop recognizes the cancel.
				return ctx.Err()
			}
			return fmt.Errorf("the inference API tunnel connection ended: %w", err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h.liveness.Received()

		switch payload := message.Payload.(type) {
		case *tunnelv1.GatewayTunnelMessage_RouteSetResult:
			h.client.acceptRouteSetResult(payload.RouteSetResult, h.sessionID)
		case *tunnelv1.GatewayTunnelMessage_Heartbeat:
			// The API gateway's liveness signal: its arrival is all it
			// says, and the loop noted that above.
		}
	}
}

// publishRouteSets polls the observation and publishes route-set changes.
func (h *streamHandler) publishRouteSets(ctx context.Context, sessionID string, observe observeReplicas) error {
	var previous string
	var revision int64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		replicas := observe()
		routes := h.client.withoutWithdrawn(routesFromObservation(h.client.logger, replicas))
		current := fingerprint(routes)
		if current != previous {
			previous = current
			revision++
			h.client.mu.Lock()
			if revision == 1 {
				// A new session numbers its route sets from 1 again: an
				// acknowledgement of the previous session's says nothing here.
				h.client.acknowledgedRevision = 0
			}
			h.client.routeSetRevision = revision
			h.client.localRoutes = map[string]localRoute{}
			for _, route := range routes {
				h.client.localRoutes[route.InferenceServiceReplicaID] = route
			}
			h.client.routeStates = map[string]RouteState{}
			for _, route := range routes {
				h.client.routeStates[route.InferenceServiceReplicaID] = RouteState{
					Phase:     int32(tunnelv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_REGISTERING),
					SessionID: sessionID,
					ChangedAt: time.Now().UTC(),
				}
			}
			h.client.mu.Unlock()

			// Build and send the route set.
			var protoRoutes []*tunnelv1.InferenceGatewayRoute
			for _, route := range routes {
				protoRoutes = append(protoRoutes, &tunnelv1.InferenceGatewayRoute{
					InferenceServiceId:        route.InferenceServiceID,
					InferenceServiceReplicaId: route.InferenceServiceReplicaID,
					RoutingModelId:            route.RoutingModelID,
					GatewayPathPrefixes:       gatewayPathPrefixMessages(route.GatewayPathPrefixes),
					ApiFamilyUpstreams:        apiFamilyUpstreamMessages(route.APIFamilyUpstreams),
					Protocols: []tunnelv1.ApiProtocol{
						tunnelv1.ApiProtocol_API_PROTOCOL_OPENAI,
						tunnelv1.ApiProtocol_API_PROTOCOL_ANTHROPIC,
						tunnelv1.ApiProtocol_API_PROTOCOL_PROXY,
					},
					Paths: []string{"/"},
				})
			}
			select {
			case h.outbound <- &tunnelv1.NodeTunnelMessage{
				Payload: &tunnelv1.NodeTunnelMessage_RouteSet{
					RouteSet: &tunnelv1.InferenceGatewayRouteSet{
						//nolint:gosec // the revision only ever counts up from zero, so the int64-to-uint64 conversion is lossless
						RouteSetRevision: uint64(revision),
						Routes:           protoRoutes,
					},
				},
			}:
			case <-ctx.Done():
				return ctx.Err()
			}
			// The bounded ack wait: a route-set this revision sent but the
			// gateway never acknowledged once sat REGISTERING forever —
			// on a silently dead path the node reported its routes
			// ROUTABLE-adjacent and CONNECTED for the whole TCP
			// retransmission window, and even on a live path a gateway
			// that dropped the result left routes unacknowledged with no
			// conversion. The wait converts the revision's unacknowledged
			// routes to the missing-ack failure (retryable: the next
			// route-set revision retries them), and a late ack still
			// lands — acceptRouteSetResult only ever sets better news.
			ackTimer := time.NewTimer(routeAckTimeout)
			defer ackTimer.Stop()
			go func() {
				select {
				case <-ackTimer.C:
					h.client.markUnacknowledgedRoutes(revision, sessionID)
				case <-ctx.Done():
				}
			}()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.client.routeSetChanged:
			// A withdrawal (drain.go): the route set without the replica goes
			// out now, not on the next poll.
		case <-time.After(time.Duration(routePollSeconds * float64(time.Second))):
		}
	}
}

// withoutWithdrawn leaves out the routes of replicas being removed.
func (c *TunnelClient) withoutWithdrawn(routes []localRoute) []localRoute {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.withdrawn) == 0 {
		return routes
	}
	kept := routes[:0:0]
	for _, route := range routes {
		if !c.withdrawn[route.InferenceServiceReplicaID] {
			kept = append(kept, route)
		}
	}
	return kept
}

// acceptRouteSetResult accepts the gateway's route-set acknowledgement:
// only the current revision; missing acknowledgements get the missing-ack
// error.
func (c *TunnelClient) acceptRouteSetResult(result *tunnelv1.InferenceGatewayRouteSetResult, sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	//nolint:gosec // routeSetRevision only ever counts up from zero, so the int64-to-uint64 conversion is lossless.
	if result.GetRouteSetRevision() != uint64(c.routeSetRevision) {
		return // a stale revision; ignore
	}
	c.noteRouteSetAcknowledged(c.routeSetRevision)
	now := time.Now().UTC()
	states := map[string]RouteState{}
	acknowledged := map[string]bool{}
	for _, route := range result.GetRoutes() {
		acknowledged[route.GetInferenceServiceReplicaId()] = true
		state := RouteState{
			Phase:     int32(route.GetPhase()),
			SessionID: sessionID,
			ChangedAt: now,
		}
		if err := route.GetError(); err != nil {
			state.ErrorCode = err.GetCode()
			state.ErrorMessage = redactText(err.GetMessage())
			state.Retryable = err.GetRetryable()
		}
		states[route.GetInferenceServiceReplicaId()] = state
	}
	for replicaID := range c.localRoutes {
		if !acknowledged[replicaID] {
			states[replicaID] = RouteState{
				Phase:     int32(tunnelv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_FAILED),
				SessionID: sessionID,
				ChangedAt: now,
				ErrorCode: codeRouteAckMissing,
				ErrorMessage: fmt.Sprintf(
					"The API gateway did not acknowledge inference service replica %s in route-set revision %d",
					replicaID, result.GetRouteSetRevision()),
				Retryable: true,
			}
		}
	}
	c.routeStates = states
}

// markUnacknowledgedRoutes converts one route-set revision's routes that
// are still REGISTERING to the missing-ack failure: the gateway never
// answered the revision within the bounded ack wait, and an unacknowledged
// route must not read as routable. Retryable — the next route-set revision
// retries them, and a late acknowledgement overwrites this with better
// news.
func (c *TunnelClient) markUnacknowledgedRoutes(revision int64, sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	//nolint:gosec // routeSetRevision only ever counts up from zero, so the int64-to-uint64 conversion is lossless.
	if uint64(revision) != uint64(c.routeSetRevision) {
		return // a newer revision superseded this wait; it owns the states
	}
	now := time.Now().UTC()
	for replicaID, state := range c.routeStates {
		if state.Phase != int32(tunnelv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_REGISTERING) {
			continue
		}
		if state.SessionID != sessionID {
			continue // another connection's registration; its own wait owns it
		}
		c.routeStates[replicaID] = RouteState{
			Phase:     int32(tunnelv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_FAILED),
			SessionID: sessionID,
			ChangedAt: now,
			ErrorCode: codeRouteAckMissing,
			ErrorMessage: fmt.Sprintf(
				"The API gateway did not acknowledge inference service replica %s in route-set revision %d within %.0f seconds",
				replicaID, revision, routeAckTimeout.Seconds()),
			Retryable: true,
		}
	}
}

// gatewayPathPrefixMessages is the route's passthrough API path prefixes as the route set
// carries them.
func gatewayPathPrefixMessages(prefixes []GatewayPathPrefix) []*tunnelv1.GatewayPathPrefix {
	var result []*tunnelv1.GatewayPathPrefix
	for _, prefix := range prefixes {
		result = append(result, &tunnelv1.GatewayPathPrefix{
			PathPrefix:         prefix.PathPrefix,
			UpstreamPathPrefix: prefix.UpstreamPathPrefix,
			GatewayUpstream:    gatewayUpstreamMessage(prefix.GatewayUpstream),
		})
	}
	return result
}

// apiFamilyUpstreamMessages is the route's API family upstreams as the route
// set carries them; the family name is the contract's own (ApiProtocol).
func apiFamilyUpstreamMessages(upstreams []APIFamilyUpstream) []*tunnelv1.ApiFamilyUpstream {
	var result []*tunnelv1.ApiFamilyUpstream
	for _, upstream := range upstreams {
		result = append(result, &tunnelv1.ApiFamilyUpstream{
			ApiProtocol:     tunnelv1.ApiProtocol(tunnelv1.ApiProtocol_value[upstream.APIProtocol]),
			GatewayUpstream: gatewayUpstreamMessage(upstream.GatewayUpstream),
		})
	}
	return result
}

// gatewayUpstreamMessage is one gateway upstream as the route set carries it.
func gatewayUpstreamMessage(upstream GatewayUpstream) *tunnelv1.GatewayUpstream {
	return &tunnelv1.GatewayUpstream{Container: upstream.Container, Port: upstream.Port}
}
