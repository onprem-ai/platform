// The outbound inference API tunnel: one reconnecting gRPC stream to the
// API gateway that advertises locally ready replicas and forwards
// multiplexed HTTP requests to their loopback ports.

package inferenceapitunnel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Connection and request defaults for the tunnel client.
const (
	routePollSeconds       = 1.0
	maxRequestBytes        = 16 * 1024 * 1024
	defaultMaxMessageBytes = 1024 * 1024
	// routeAckTimeout bounds how long a sent route-set may sit
	// unacknowledged before its routes convert to the missing-ack failure.
	routeAckTimeout = 10 * time.Second

	// Error codes, verbatim.
	codeUnknownRequest      = "unknown-request"
	codeRequestBodyTooLarge = "request-body-too-large"
	codeReplicaNotRoutable  = "inference-service-replica-not-routable"
	// A request naming a container and port the API gateway does not reach
	// on this replica, or a byte-stream port: refused with its reason.
	codeGatewayUpstreamUnknown = "gateway-upstream-unknown"
	codeGatewayUpstreamNotHTTP = "gateway-upstream-not-http"
	codeRequestFailed          = "inference-service-request-failed"
	// codeRequestNotDelivered is a request the replica's engine never took:
	// the connection to it was refused, reset or broken before any answer.
	// The API gateway may send it to another replica.
	codeRequestNotDelivered = "inference-service-request-not-delivered"
	// codeRequestDeadlineExceeded is a request the node abandoned at the
	// deadline the API gateway set.
	codeRequestDeadlineExceeded = "inference-service-request-deadline-exceeded"
	codeConnectionFailed        = "inference-gateway-connection-failed"
	codeConnectionLost          = "inference-gateway-connection-lost"
	codeGatewayDisabled         = "inference-gateway-disabled"
	codeRouteAckMissing         = "inference-gateway-route-acknowledgement-missing"
	// codeInferenceNodeRemoved is the API gateway's refusal of a removed
	// inference node (its ErrorInfo reason INFERENCE_NODE_REMOVED): the
	// tunnel stops reconnecting.
	codeInferenceNodeRemoved = "inference-node-removed"
	// codeReachedAnotherAPIGateway is the API gateway's refusal of a tunnel
	// whose hello named another control-plane machine (its ErrorInfo reason
	// INFERENCE_API_TUNNEL_REACHED_ANOTHER_API_GATEWAY): the address leads
	// elsewhere. The tunnel keeps retrying it with its normal backoff.
	codeReachedAnotherAPIGateway = "inference-api-tunnel-reached-another-api-gateway"
)

// ErrInferenceNodeRemoved ends the run loop when the API gateway refuses
// the tunnel because this inference node was removed from the control
// plane (contracts/management.md, "Refusals"): reconnecting cannot help
// until the node is added again, which restarts the lifecycle manager.
var ErrInferenceNodeRemoved = errors.New("this inference node was removed from the control plane")

// removedMessage is what the connection status and the log say once the
// tunnel stops for a removal, in the operator's words: what happened and
// the way back.
const removedMessage = "The API gateway refused the inference API tunnel because this inference node was " +
	"removed from the control plane. The tunnel stops reconnecting. To add the node again, run " +
	"onprem-ai-node connect with a new join token (Servers, Add Inference Node)."

// GatewayEndpoint is where the tunnel connects: the control-plane machine
// the management stream is connected to, on its inference port, where the
// edge proxy terminates TLS and passes the tunnel's path to an API gateway.
// The connection is always TLS 1.3 with the node's certificate, so the
// endpoint carries no transport choice.
type GatewayEndpoint struct {
	// URL is what the connection status reports.
	URL string
	// GRPCTarget is what the gRPC client dials.
	GRPCTarget string
	// DialedControlPlaneNodeID is the control-plane machine the topology
	// names for the address, which the hello says it meant to reach
	// (TunnelHello.dialed_control_plane_node_id); "" when none is known.
	DialedControlPlaneNodeID string
}

// EndpointAt is the tunnel's endpoint on the control-plane machine at
// controlPlaneAddress (host:port, controlplaneaddress.ParseList), which the
// topology names controlPlaneNodeID ("" when it names none).
func EndpointAt(controlPlaneAddress, controlPlaneNodeID string) *GatewayEndpoint {
	return &GatewayEndpoint{
		URL:                      "grpcs://" + controlPlaneAddress,
		GRPCTarget:               controlPlaneAddress,
		DialedControlPlaneNodeID: controlPlaneNodeID,
	}
}

// localRoute is one advertised replica route.
type localRoute struct {
	InferenceServiceID        string
	InferenceServiceReplicaID string
	// HTTPUpstreams maps each container and port the API gateway sends
	// client requests to (GATEWAY exposure) to the loopback URL it is reached
	// at on this machine: the one lookup a request is forwarded by.
	HTTPUpstreams       map[GatewayUpstream]string
	RoutingModelID      string
	GatewayPathPrefixes []GatewayPathPrefix
	APIFamilyUpstreams  []APIFamilyUpstream
	// ByteStreamPorts maps each port the replica declares for byte streams
	// (INGRESS_EXPOSURE_BYTE_STREAM, its container port) to the loopback
	// address it is reached at on this machine. A port not in it is never
	// reached by a byte stream.
	ByteStreamPorts map[uint32]string
	// ByteStreamUpstreams are the replica's byte-stream ports by container,
	// so an HTTP request naming one is refused for what it is.
	ByteStreamUpstreams map[GatewayUpstream]bool
}

// RouteState is one route's advertisement state.
type RouteState struct {
	Phase        int32
	SessionID    string
	ChangedAt    time.Time
	ErrorCode    string
	ErrorMessage string
	Retryable    bool
}

// ReplicaForRoutes is what the tunnel needs from the replica observation.
type ReplicaForRoutes struct {
	InferenceServiceID        string
	InferenceServiceReplicaID string
	RoutingModelID            string
	// GatewayPathPrefixes are the replica's passthrough API path prefixes on the API
	// gateway, and APIFamilyUpstreams the upstream of each API family routed
	// by the request's model, from its spec.
	GatewayPathPrefixes []GatewayPathPrefix
	APIFamilyUpstreams  []APIFamilyUpstream
	Phase               string
	// PreviousRuntimeServing: the replica replaces itself and the READY
	// runtime it replaces still serves while the replacement prepares. Such
	// a replica is routed to that runtime's ports until the replacement
	// stops it, whatever Phase says.
	PreviousRuntimeServing bool
	// PortAllocations are the replica's observed port allocations, the shape
	// both execution paths report — the direct-process engine's loopback
	// port and the container path's Docker-published host ports alike.
	PortAllocations []ReplicaPortAllocation
}

// GatewayPathPrefix is one passthrough API's path on the API gateway and the
// prefix the engine receives in its place.
type GatewayPathPrefix struct {
	PathPrefix         string
	UpstreamPathPrefix string
	GatewayUpstream    GatewayUpstream
}

// GatewayUpstream is a port of one of a replica's containers that the API
// gateway connects to.
type GatewayUpstream struct {
	Container string
	Port      uint32
}

// String is the upstream as the tunnel path writes it: container/port.
func (upstream GatewayUpstream) String() string {
	return upstream.Container + "/" + strconv.FormatUint(uint64(upstream.Port), 10)
}

// APIFamilyUpstream is the container and port of one API family routed by
// the request's model (APIProtocol is the contract's ApiProtocol name).
type APIFamilyUpstream struct {
	APIProtocol     string
	GatewayUpstream GatewayUpstream
}

// ReplicaPortAllocation is one observed port allocation, the observation's
// own shape: the contract's transport-protocol and ingress-exposure names
// as strings, the host address Docker or the engine bound, and the host
// port the tunnel routes to.
type ReplicaPortAllocation struct {
	ContainerPort uint32
	HostPort      uint32
	HostAddress   string
	Protocol      string // TransportProtocol name (TRANSPORT_PROTOCOL_*)
	Exposure      string // IngressExposure name (INGRESS_EXPOSURE_*)
	// ContainerName is the container publishing the port; empty for a
	// direct-process engine's port, which belongs to no container.
	ContainerName string
}

// observeReplicas is the observation callback.
type observeReplicas func() []ReplicaForRoutes

// TunnelClient is one reconnecting outbound tunnel.
type TunnelClient struct {
	// engineTransport carries the requests to the replicas' engines; nil is
	// net/http's default transport. A test sets an engine that never reads.
	engineTransport http.RoundTripper
	// failureRecorder writes one error report per streak of failed or
	// dropped connections (SetFailureRecorder); nil writes none.
	// failureStreakReported is read and written by Run alone.
	failureRecorder func(ctx context.Context, err error, operation string) string
	// networkDial, when set, replaces the TCP dial (and the forward proxy):
	// a test decides how an attempt ends. Nil in production.
	networkDial             func(ctx context.Context, address string) (net.Conn, error)
	failureStreakReported   bool
	inferenceNodeID         string
	lifecycleManagerVersion string
	observeReplicas         observeReplicas
	logger                  *slog.Logger
	// credentials answers the TLS credentials of each dial: the node's
	// certificate and the trust bundle, read again at every connection so a
	// renewed certificate or a rotated root reaches the next one.
	credentials grpctransport.CredentialsSource

	mu                  sync.Mutex
	endpoint            *GatewayEndpoint
	configurationChange chan struct{}
	stopRequested       chan struct{}
	// stopOnce makes Stop's close of stopRequested happen exactly once.
	stopOnce sync.Once
	// activeCancel ends the connection the run loop is serving, so a
	// reconfigure or a stop takes it down at once.
	activeCancel     context.CancelFunc
	connectionStatus *platformv1.ConnectionStatus
	// apiGateway is the API gateway the tunnel last reached, by the
	// control-plane machine its welcome named; "" while none named itself.
	// The connection status and the route statuses carry one entry for it.
	apiGateway  string
	routeStates map[string]RouteState
	localRoutes map[string]localRoute
	// requestSlots is the API gateway's bound on concurrent requests, from
	// its welcome; nil for none.
	requestSlots     chan struct{}
	routeSetRevision int64
	// connectionEnds counts every served connection that ended, by the
	// gRPC status code it ended with, for the node's metrics exposition.
	// A counter, not a gauge: a connection that drops and reconnects
	// between two scrapes still moves it.
	connectionEnds map[string]uint64
	// outboundProxy is the node's forward proxy the tunnel dials through
	// when it applies; nil dials directly. Guarded by mu.
	outboundProxy *outboundproxy.Proxy

	// withdrawn are the replicas being removed (drain.go): never advertised
	// again, even while their phase still reads READY, so the route set
	// leaves them out from the moment the removal begins. Guarded by mu.
	withdrawn map[string]bool
	// inFlight counts the requests each replica is answering now; drain
	// waits for its replica's count to reach zero. Guarded by mu.
	inFlight map[string]int
	// routeSetChanged wakes the route publisher at once (capacity one), so
	// a withdrawal does not wait for the next poll.
	routeSetChanged chan struct{}
	// routesAcknowledged is closed and replaced every time the API gateway
	// acknowledges a route set, so a drain waiting for one wakes. Guarded
	// by mu.
	routesAcknowledged chan struct{}
	// acknowledgedRevision is the route set revision the API gateway last
	// acknowledged on the current session; 0 when none. Guarded by mu.
	acknowledgedRevision int64
	// sessionServing: a session completed its handshake and has not ended,
	// so the API gateway may route requests here. Guarded by mu.
	sessionServing bool
	// requestsFinished is closed and replaced every time a request ends, so
	// a drain waiting for its replica's requests wakes. Guarded by mu.
	requestsFinished chan struct{}
}

// SetOutboundProxy makes every later connection dial through the node's
// forward proxy when it applies to the API gateway's address.
func (c *TunnelClient) SetOutboundProxy(proxy *outboundproxy.Proxy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outboundProxy = proxy
}

// ConnectionEnds reports how many served connections to the API gateway
// ended, by the gRPC status code name each ended with (lowercase, for
// example "unavailable"), since the node started.
func (c *TunnelClient) ConnectionEnds() map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	ends := make(map[string]uint64, len(c.connectionEnds))
	for code, count := range c.connectionEnds {
		ends[code] = count
	}
	return ends
}

// NewTunnelClient creates the tunnel. credentials is the node's TLS
// credentials source (grpctransport.FromDirectory in production): the
// connection to the API gateway is mutual TLS, the same as the management
// stream's.
func NewTunnelClient(inferenceNodeID, version string, observe observeReplicas, logger *slog.Logger, credentials grpctransport.CredentialsSource) *TunnelClient {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &TunnelClient{
		inferenceNodeID:         inferenceNodeID,
		lifecycleManagerVersion: version,
		observeReplicas:         observe,
		logger:                  logger,
		credentials:             credentials,
		configurationChange:     make(chan struct{}, 1),
		stopRequested:           make(chan struct{}),
		// The initial status is DISCONNECTED; the run loop keeps it
		// current.
		connectionStatus: &platformv1.ConnectionStatus{
			Kind:  platformv1.ConnectionKind_CONNECTION_KIND_INFERENCE_GATEWAY,
			Phase: platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED,
		},
		routeStates:        map[string]RouteState{},
		localRoutes:        map[string]localRoute{},
		connectionEnds:     map[string]uint64{},
		withdrawn:          map[string]bool{},
		inFlight:           map[string]int{},
		routeSetChanged:    make(chan struct{}, 1),
		routesAcknowledged: make(chan struct{}),
		requestsFinished:   make(chan struct{}),
	}
}

// Reconcile applies the endpoint from the desired state.
func (c *TunnelClient) Reconcile(endpoint *GatewayEndpoint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if endpointsEqual(endpoint, c.endpoint) {
		return
	}
	c.endpoint = endpoint
	// The API gateway a welcome named belongs to the address it answered
	// on: a new address, or none, has not been answered yet.
	c.apiGateway = ""
	if endpoint == nil {
		c.setConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED, "", "", "", false)
		c.markRoutesNotRoutable(codeGatewayDisabled,
			"The control plane disabled the API gateway connection")
	}
	// Wake the run loop and cancel the active connection.
	select {
	case c.configurationChange <- struct{}{}:
	default:
	}
	if c.activeCancel != nil {
		c.activeCancel()
	}
}

// RouteStatus returns one replica's route state, and the API gateway it is
// from ("" when that API gateway did not name itself).
func (c *TunnelClient) RouteStatus(replicaID string) (RouteState, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, ok := c.routeStates[replicaID]
	return state, c.apiGateway, ok
}

// DirectProcessContainer stands for the container of a direct-process
// engine's one gateway port, which belongs to no container: the gateway names
// it with the engine's port like any other.
const DirectProcessContainer = "engine"

// routesFromObservation builds the advertised routes from the replica
// observation: only replicas that serve -- READY, or replacing themselves
// while the runtime they replace still serves -- with at least one loopback
// TCP gateway port, each reached by its container and port. A gateway port without a
// container beside other gateway ports is refused (logged, the replica not
// advertised) rather than routed to an arbitrary port. A nil logger discards
// the refusal line.
func routesFromObservation(logger *slog.Logger, replicas []ReplicaForRoutes) []localRoute {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var routes []localRoute
	for _, replica := range replicas {
		if replica.Phase != "INFERENCE_SERVICE_REPLICA_PHASE_READY" && !replica.PreviousRuntimeServing {
			continue
		}
		var gatewayPorts []ReplicaPortAllocation
		byteStreamPorts := map[uint32]string{}
		byteStreamUpstreams := map[GatewayUpstream]bool{}
		for _, allocation := range replica.PortAllocations {
			if allocation.Protocol != "TRANSPORT_PROTOCOL_TCP" {
				continue
			}
			if allocation.HostAddress != "127.0.0.1" && allocation.HostAddress != "::1" &&
				allocation.HostAddress != "localhost" {
				continue
			}
			switch allocation.Exposure {
			case "INGRESS_EXPOSURE_GATEWAY":
				gatewayPorts = append(gatewayPorts, allocation)
			case "INGRESS_EXPOSURE_BYTE_STREAM":
				byteStreamPorts[allocation.ContainerPort] = net.JoinHostPort(allocation.HostAddress,
					strconv.FormatUint(uint64(allocation.HostPort), 10))
				byteStreamUpstreams[GatewayUpstream{Container: allocation.ContainerName, Port: allocation.ContainerPort}] = true
			}
		}
		if len(gatewayPorts) == 0 {
			continue
		}
		httpUpstreams, refusal := httpUpstreamsOf(gatewayPorts)
		if refusal != "" {
			logger.Error("an inference service replica's gateway ports cannot be told apart, so it is not advertised: "+refusal,
				"inference_service_replica_id", replica.InferenceServiceReplicaID,
				"loopback_tcp_ports", len(gatewayPorts))
			continue
		}
		routes = append(routes, localRoute{
			InferenceServiceID:        replica.InferenceServiceID,
			InferenceServiceReplicaID: replica.InferenceServiceReplicaID,
			HTTPUpstreams:             httpUpstreams,
			RoutingModelID:            replica.RoutingModelID,
			GatewayPathPrefixes:       replica.GatewayPathPrefixes,
			APIFamilyUpstreams:        replica.APIFamilyUpstreams,
			ByteStreamPorts:           byteStreamPorts,
			ByteStreamUpstreams:       byteStreamUpstreams,
		})
	}
	// Sorted by replica id for a stable fingerprint.
	slices.SortFunc(routes, func(left, right localRoute) int {
		return cmp.Compare(left.InferenceServiceReplicaID, right.InferenceServiceReplicaID)
	})
	return routes
}

// httpUpstreamsOf maps each gateway port's container and port to its
// loopback URL. A single port without a container is a direct-process
// engine's, under DirectProcessContainer; such a port beside others is a
// refusal (its reason).
func httpUpstreamsOf(gatewayPorts []ReplicaPortAllocation) (map[GatewayUpstream]string, string) {
	upstreams := map[GatewayUpstream]string{}
	for _, port := range gatewayPorts {
		container := port.ContainerName
		if container == "" {
			if len(gatewayPorts) != 1 {
				return nil, fmt.Sprintf("gateway port %d belongs to no container beside %d other gateway ports",
					port.ContainerPort, len(gatewayPorts)-1)
			}
			container = DirectProcessContainer
		}
		host := port.HostAddress
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		upstreams[GatewayUpstream{Container: container, Port: port.ContainerPort}] =
			fmt.Sprintf("http://%s:%d", host, port.HostPort)
	}
	return upstreams, ""
}

// httpUpstreamNames lists the route's http upstreams as container/port, sorted.
func (route localRoute) httpUpstreamNames() []string {
	names := make([]string, 0, len(route.HTTPUpstreams))
	for upstream := range route.HTTPUpstreams {
		names = append(names, upstream.String())
	}
	slices.Sort(names)
	return names
}

// isByteStreamUpstream reports whether the container and port is one of the
// replica's byte-stream ports.
func (route localRoute) isByteStreamUpstream(upstream GatewayUpstream) bool {
	return route.ByteStreamUpstreams[upstream]
}

// fingerprint computes the routes' change-detection fingerprint.
func fingerprint(routes []localRoute) string {
	var parts []string
	for _, route := range routes {
		byteStreams := make([]string, 0, len(route.ByteStreamPorts))
		for port, address := range route.ByteStreamPorts {
			byteStreams = append(byteStreams, fmt.Sprintf("%d=%s", port, address))
		}
		slices.Sort(byteStreams)
		upstreams := make([]string, 0, len(route.HTTPUpstreams))
		for upstream, address := range route.HTTPUpstreams {
			upstreams = append(upstreams, upstream.String()+"="+address)
		}
		slices.Sort(upstreams)
		// Everything the route set carries is in the fingerprint, so a change
		// to any of it is advertised again.
		var advertised []string
		for _, prefix := range route.GatewayPathPrefixes {
			advertised = append(advertised, prefix.PathPrefix+">"+prefix.UpstreamPathPrefix+"@"+prefix.GatewayUpstream.String())
		}
		for _, family := range route.APIFamilyUpstreams {
			advertised = append(advertised, family.APIProtocol+"@"+family.GatewayUpstream.String())
		}
		parts = append(parts,
			route.InferenceServiceID+"/"+route.InferenceServiceReplicaID+
				"@"+strings.Join(upstreams, ",")+"#"+route.RoutingModelID+"+"+strings.Join(byteStreams, ",")+
				"|"+strings.Join(advertised, ","))
	}
	return strings.Join(parts, "\n")
}

// markRoutesNotRoutable marks every local route not-routable.
func (c *TunnelClient) markRoutesNotRoutable(code, message string) {
	now := time.Now().UTC()
	states := map[string]RouteState{}
	for replicaID := range c.localRoutes {
		states[replicaID] = RouteState{
			Phase:        int32(platformv1.InferenceGatewayRoutePhase_INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ROUTABLE),
			ChangedAt:    now,
			ErrorCode:    code,
			ErrorMessage: redactText(message),
			Retryable:    true,
		}
	}
	c.routeStates = states
	// The session is over, so the API gateway routes nothing here any more:
	// a drain waiting for an acknowledgement re-checks and finds no session.
	// The caller holds mu.
	c.sessionServing = false
	close(c.routesAcknowledged)
	c.routesAcknowledged = make(chan struct{})
}

func endpointsEqual(a, b *GatewayEndpoint) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// bearerPattern matches a Bearer token prefix and its credential.
var bearerPattern = regexp.MustCompile(`(?i)bearer\s+\S+`)

// redactText removes credentials from text before it crosses the wire.
// The full redaction layer lives in internal/redaction; this is the
// tunnel's local application of it.
func redactText(text string) string {
	text = bearerPattern.ReplaceAllString(text, "Bearer [REDACTED]")
	return text
}
