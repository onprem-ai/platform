// Package managementstream maintains the inference node's outbound HTTP/2
// gRPC connection to the control plane: the endpoint rotation with
// same-endpoint retry, the jittered doubling backoff, the registration-first
// handshake, and the reconnect behavior.
package managementstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/controlplanemachine"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/heartbeat"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelstorage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/sequenceddelivery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// messageByteLimit is the byte bound the gRPC channel's send and receive
// call options carry.
const messageByteLimit = 4 * 1024 * 1024

// The connection dials with the shared transport policy (grpctransport).
// Liveness is the stream's own: both sides send a ManagementStreamHeartbeat
// every heartbeatInterval once the registration is confirmed, and a stream
// on which nothing arrived for heartbeat.Misses intervals ends (package
// heartbeat), so a silently dead path is found within seconds rather than
// after TCP's retransmission gives up.

// heartbeatInterval is how often this node sends its heartbeat on the
// management stream: heartbeat.Interval, a variable so this package's own
// tests can shorten it.
var heartbeatInterval = heartbeat.Interval

// registrationTimeout bounds the wait for the control plane's confirmation
// of the node's registration, from the stream's opening; the connection
// itself is bounded by transport.HandshakeTimeout. A variable so this
// package's tests can shorten it.
var registrationTimeout = 30 * time.Second

// Settings is what the client needs from the configuration.
type Settings struct {
	InferenceNodeID             string
	DisplayName                 string
	BootID                      string
	Version                     string
	InitialDesiredStateRevision uint64
	TelemetryIntervalSeconds    float64
	// TransferProgressIntervalSeconds is how often workload observations are
	// polled and reported; the default is 2.
	TransferProgressIntervalSeconds float64
	ReconnectInitialSeconds         float64
	ReconnectMaxSeconds             float64
	SameEndpointRetryCount          int
	// IdentityWasConfigured says this node's identity came from the
	// operator's INFERENCE_NODE_ID at install time, not from the mint on
	// first boot. An adopted identity never overrides it: the operator's
	// deliberate decision outranks the fingerprint's match.
	IdentityWasConfigured bool
	// NodeIdentity is this node's membership material: the certificate
	// every connection presents, the trust bundle it verifies the control
	// plane with, and where a renewed certificate is stored.
	NodeIdentity nodeidentity.Directory
	// ControlPlaneMachine is where the client records the control-plane
	// machine its stream connected through, the one every other connection
	// follows; nil records nowhere (a client in a test that needs none).
	ControlPlaneMachine *controlplanemachine.Current
	// NetworkDial replaces the TCP dial under the inference node transport,
	// for a test that routes the connection in memory; nil in production,
	// where every connection dials the control-plane address over TCP.
	NetworkDial func(ctx context.Context, address string) (net.Conn, error)
	// OutboundProxy is the node's forward proxy every connection dials
	// through when it applies (nil for none).
	OutboundProxy *outboundproxy.Proxy
}

// NodeData is the node's own telemetry, inventory, and connection status,
// implemented by the composition root over the collector, the inventory
// collector, and the vmagent reconciler.
type NodeData interface {
	// CollectTelemetry samples the host, the GPUs, every running replica's
	// containers, and every replica's GPU allocations for one telemetry
	// message.
	CollectTelemetry(ctx context.Context) (*platformv1.NodeTelemetry, error)
	// HardwareInventory collects this node's inventory once per connection
	// and persists it.
	HardwareInventory(ctx context.Context) (*platformv1.NodeHardwareInventory, error)
	// ConnectionStatuses are the statuses the snapshot reports, vmagent first.
	ConnectionStatuses() []*platformv1.ConnectionStatus
	// DataDirectory is this node's resolved data directory.
	DataDirectory() string
	// CachedFileSetDirectory is the cached file set directory in effect.
	CachedFileSetDirectory() string
}

// CachedFileSetDirectoryChanger runs one cached file set directory change and
// returns its answer (request_id left empty; the client fills it). The
// composition root binds it to modelweights' ChangeDirectory, the same
// implementation the node's CLI runs.
type CachedFileSetDirectoryChanger func(ctx context.Context, requestedDirectory string) *platformv1.ChangeCachedFileSetDirectoryResult

// UntrackedCachedFilesetDirectoryRemover deletes one directory of the cached
// file set directory the node does not track; nil when it was removed or is
// gone already, else the refusal or failure with its contract code. The
// composition root binds it to modelweights' RemoveUntrackedDirectory.
type UntrackedCachedFilesetDirectoryRemover func(ctx context.Context, provider, directoryName string) *platformv1.ErrorDetail

// ObservedPublicAddressSource answers the latest address the license server
// saw for this node's egress, or nil when there is none yet. The composition
// root binds it to the publicaddress observer.
type ObservedPublicAddressSource func() *platformv1.ObservedPublicAddress

// GpuHealthMonitoringStatusSource answers the state of this node's GPU
// health monitoring every snapshot reports, or nil when the node has none
// to report (not wired in tests). The composition root binds it to the
// state the DCGM start left on this boot.
type GpuHealthMonitoringStatusSource func() *platformv1.GpuHealthMonitoringStatus

// Store is the durable state the client reads and records, implemented by
// the state package.
type Store interface {
	ControlPlaneConnectionCandidates(ctx context.Context) (state.ConnectionCandidates, error)
	RecordSuccessfulConnection(ctx context.Context, controlPlaneAddress string) error
	RecordConnectionError(ctx context.Context, controlPlaneAddress, redactedError string) error
	StoreControlPlaneTopology(ctx context.Context, topology *platformv1.ControlPlaneTopology) (bool, error)
	StoreDesiredState(ctx context.Context, desiredState *platformv1.DesiredState, controlPlaneIsAuthoritative bool) (bool, error)
	LoadDesiredState(ctx context.Context) (*platformv1.DesiredState, error)
	// AdoptIdentity persists a previous registration's id in place of this
	// node's minted one, the re-adopt half of hardware fingerprint
	// re-identification; the guard and the complete refusal reasons are the
	// store's own (state.AdoptIdentity).
	AdoptIdentity(ctx context.Context, currentInferenceNodeID, adoptedInferenceNodeID string) error
}

// Status is the client's externally visible state.
type Status struct {
	Connected              bool
	ControlPlaneAddress    string
	InferenceNodeSessionID string
	// ControlPlaneVersion is the release the control plane reported in its
	// hello (ControlHello.control_plane_version); empty when it named none.
	ControlPlaneVersion string
	// LastReceivedEventSequences are the control plane's per-stream cursors
	// from the latest handshake.
	LastReceivedEventSequences   nodeevents.Cursors
	DesiredStateRevision         uint64
	Handshakes                   uint64
	ReceivedTopologyMessages     uint64
	ReceivedDesiredStateMessages uint64
	ReceivedSnapshotRequests     uint64
	ReceivedOtherMessages        uint64
	// Membership is why the connection loop stopped for good, or nil while
	// it runs: the control plane removed this node, or this node has no
	// certificate to connect with. Only a restart (after onprem-ai-node
	// connect) starts the loop again.
	Membership *MembershipStop
	// LastRefusal is the operator wording of the control plane's last
	// refusal of this node's connection, when the refusal carried a known
	// code; empty otherwise. The loop keeps retrying through it.
	LastRefusal string
	// CertificateRenewals counts the certificates renewed on this process.
	CertificateRenewals uint64
}

type clientState struct {
	status          Status
	lastAddress     string
	statusChangedAt time.Time
	// recovery is the recovery-list fallback this node reports while its
	// management stream is connected through a recovery-list address.
	recovery recoveryFallback
	// handover is a stream the background attempt handshook on an announced
	// address, waiting for the recovery stream it replaces to end; the
	// connection loop serves it next (connectAndServe). Nil otherwise.
	handover *handshakenStream
	// announcedChecks is the latest check of each announced address
	// (checkAnnouncedReachability), sorted by endpoint; nil before the first
	// round.
	announcedChecks []*platformv1.AnnouncedControlPlaneEndpointCheck
}

// recoveryFallback is whether the management stream is connected through a
// recovery-list address, and why: the announced addresses the node could not
// reach in its latest full round over them, and when the first of the
// consecutive failed rounds began. It is cleared when a stream connects
// through an announced address.
type recoveryFallback struct {
	throughRecovery      bool
	unreachableAnnounced []string
	unreachableSince     time.Time
}

// ControlPlaneAddressSwitch is one switch of the management stream between
// the announced list and the recovery list, as the audit ledger records it.
type ControlPlaneAddressSwitch struct {
	// ToRecovery is true for a switch to a recovery-list address, false for
	// the switch back to an announced address.
	ToRecovery bool
	// Address is the address the stream connected through.
	Address string
	// UnreachableAnnounced and UnreachableSince are the announced addresses
	// the node could not reach and since when: for a switch to recovery the
	// reason, for the switch back how long the fallback lasted.
	UnreachableAnnounced []string
	UnreachableSince     time.Time
}

// ControlPlaneAddressSwitchRecorder writes one audit record per switch; the
// composition root binds it to the audit recorder. A failure is logged, and
// the connection carries on.
type ControlPlaneAddressSwitchRecorder func(ctx context.Context, change ControlPlaneAddressSwitch) error

// ErrIdentityAdopted ends the connection loop after this node persisted a
// previous registration's identity in place of its minted one (the re-adopt
// half of hardware fingerprint re-identification). The node stops cleanly so
// the service manager starts it again, and it registers with the adopted id:
// the reconnecting hello naming it is the completion signal, the same shape
// the software-update switch uses. The composition root watches for it.
var ErrIdentityAdopted = errors.New("the inference node adopted a previous identity")

// MembershipStop is a membership state that ends the connection loop: the
// code is contract vocabulary, the message is the operator's next step.
type MembershipStop struct {
	Code    string
	Message string
}

// ErrMembershipStopped ends the connection loop when this node cannot
// connect as a member: the control plane removed it, or it has no
// certificate. Retrying would only be refused again; the operator's next
// step is onprem-ai-node connect with a new join token, which restarts the
// service. Status().Membership carries the reason.
var ErrMembershipStopped = errors.New("this inference node is not a member of a control plane")

// The membership stops, in operator words.
const (
	membershipRemovedMessage = "This inference node was removed from the control plane. To add it again, " +
		"run onprem-ai-node connect with a new join token (Servers, Add Inference Node)."
	membershipStopRemoved   = "inference-node-removed"
	membershipStopNotJoined = "inference-node-not-joined"
)

// errEventStreamEnded marks a delivery failure caused by the stream itself
// ending; the delivery loop stops instead of retrying, because the receive
// loop is ending for the same reason. It wraps the unified machinery's
// sentinel (internal/sequenceddelivery's ErrStreamEnded) so the shared loop
// recognizes it while this package's own messages keep their wording.
var errEventStreamEnded = fmt.Errorf("%w: the node's connection ended while delivering events",
	sequenceddelivery.ErrStreamEnded)

// connectionState is per-connection bookkeeping: the first desired state of
// every connection is authoritative, whatever revision this node remembered,
// and the hardware inventory is collected once and reused by every snapshot.
type connectionState struct {
	seenDesiredState bool
	inventory        *platformv1.NodeHardwareInventory
	outbound         chan *platformv1.InferenceNodeMessage
	// context is the connection's own context, and commands joins the
	// commands answered on this connection: closeConnection waits for them
	// before the outbound queue closes. Both are nil in tests that build a
	// connectionState by hand.
	context  context.Context
	commands *sync.WaitGroup
	// deliver is the connection's gated sender: it refuses once the
	// connection stopped accepting sends, and gives up when the connection
	// ends, so a handler that outlives its connection never meets a closed
	// channel or waits on a full one. Nil in tests that build a
	// connectionState by hand: send then puts on outbound directly.
	deliver func(context.Context, *platformv1.InferenceNodeMessage) error
}

// send puts one answer on this connection, or drops it once the connection
// ended (a dropped status message is sent again by its own loop).
func (s *connectionState) send(ctx context.Context, message *platformv1.InferenceNodeMessage) {
	if s.deliver != nil {
		_ = s.deliver(ctx, message)
		return
	}
	select {
	case s.outbound <- message:
	case <-ctx.Done():
	}
}

// Client maintains the node's connection to the control plane.
type Client struct {
	settings Settings
	store    Store
	outbox   *nodeevents.Outbox
	nodeData NodeData
	// nodeCapabilities is what the node registers in every NodeHello, what
	// SetNodeCapabilities attached from BuildNodeCapabilities's verdict over
	// the real Docker runtime probe and the operator's EXECUTION_CLASS pin.
	// Nil means never set, and the client registers the nil-probe default.
	// Guarded by mu.
	nodeCapabilities              *platformv1.NodeCapabilities
	workloadObserver              WorkloadObserver
	onTelemetry                   func(*platformv1.NodeTelemetry)
	desiredStateObserver          func(context.Context, *platformv1.DesiredState) *ApplyError
	modelStorageChannel           *modelstorage.Channel
	fileTransferHandler           FileTransferHandler
	computeDeviceProcessHandler   ComputeDeviceProcessHandler
	consoleLogFollowHandler       ConsoleLogFollowHandler
	cachedFileSetDirectoryChanger CachedFileSetDirectoryChanger
	untrackedDirectoryRemover     UntrackedCachedFilesetDirectoryRemover
	lifecycleManagerRestarter     LifecycleManagerRestarter
	containerInspector            ContainerInspector
	hostLogReader                 HostLogReader
	replicaJobHandler             ReplicaJobHandler
	maintenanceHandler            MaintenanceHandler
	observedPublicAddress         ObservedPublicAddressSource
	gpuHealthMonitoring           GpuHealthMonitoringStatusSource
	connectionRecorder            ConnectionRecorder
	addressSwitchRecorder         ControlPlaneAddressSwitchRecorder
	unexpectedExceptionCapture    UnexpectedExceptionCapture
	unexpectedExceptionRecorder   UnexpectedExceptionRecorder
	// unexpectedExceptionSiteRecorder records the failures reported with
	// their own site — the startup replay's.
	unexpectedExceptionSiteRecorder UnexpectedExceptionSiteRecorder
	// reconciliationFailureRecorder durably records the rejected desired
	// states.
	reconciliationFailureRecorder ReconciliationFailureRecorder
	log                           *slog.Logger
	mu                            sync.Mutex
	state                         clientState
	desiredStateRevision          atomic.Uint64
	// storedEventsFailure is why the last heartbeat's cursors could not be
	// marked as delivered in this node's database, empty while they can
	// (see acknowledgeStoredEvents). Guarded by mu.
	storedEventsFailure string
	// connectedAt is when the current or last connection passed its
	// registration. Guarded by mu.
	connectedAt time.Time
	// connectionStreakReported says the current streak of failed or dropped
	// connections already wrote its error report. Only the run loop reads
	// and writes it.
	connectionStreakReported bool
	// stopRun ends the connection loop's own context; Stop sets it once the
	// ordered shutdown has run. Guarded by mu.
	stopRun context.CancelFunc
	// flushOutbound is the active connection's sender progress wait (see
	// outboundFlushState): bounded, it holds the stream up until what the
	// shutdown's drains queued has been put on the wire. Guarded by mu; set
	// by connectOnce once the sender goroutine exists, cleared when the
	// connection ends.
	flushOutbound func(timeout time.Duration) bool
	// endActiveStreamGracefully is the active connection's ordered
	// half-close: it ends the node's send side after every queued frame, so
	// the control plane reads what this node sent it — the send-direction
	// spelling of the stop contract. Guarded by mu like flushOutbound.
	endActiveStreamGracefully func()
	// consoleLogSend offers one console log chunk to the active connection's
	// outbound queue without ever blocking: the gate refuses once the
	// connection has stopped accepting, and a full queue answers false so
	// the producer's send window re-offers the chunk later — the control
	// plane deduplicates by sequence, so a re-offer is a no-op there. Set by
	// connectOnce beside the handlers' gated sender, cleared when the
	// connection ends. Guarded by mu.
	consoleLogSend func(chunk *platformv1.ConsoleLogChunk) bool
	// stopOnce makes the ordered shutdown run exactly once, whether the
	// caller's context ended inside Run or Stop was called directly.
	stopOnce sync.Once
	// The desired-state result bookkeeping: the revision being reconciled
	// (0 = none), the revisions already reported
	// APPLIED (exactly once each), and the fingerprint of the last reported
	// failed resources (a recurring identical failure is reported once).
	reconcilingDesiredStateRevision uint64
	appliedDesiredStateRevisions    map[uint64]bool
	lastFailedResourcesFingerprint  *[]byte
	// identityAdopted latches when this process adopted a previous
	// registration's identity: the adoption ends the process, so a second
	// message is a control-plane defect, refused loudly.
	identityAdopted bool
	// certificates is the inference node certificate's renewal state.
	certificates *certificateRenewal
	// membershipChanged latches one wake token whenever the membership
	// state in Status changes (a stop, a refusal, a renewal), so a waiter
	// re-checks instead of polling.
	membershipChanged chan struct{}
	// credentialsChanged latches one wake token whenever the stored
	// certificate or trust bundle changed (a renewal, a root rotation), so
	// what loads them once (vmagent) reloads.
	credentialsChanged chan struct{}
	// progressWake makes the progress loop report at once (ReportProgressNow);
	// capacity one, a pending wake stands for every later one.
	progressWake chan struct{}
}

// New creates a client. A nil logger discards log output.
func New(settings Settings, store Store, outbox *nodeevents.Outbox, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	client := &Client{
		settings:                     settings,
		store:                        store,
		outbox:                       outbox,
		log:                          logger,
		appliedDesiredStateRevisions: map[uint64]bool{},
		certificates:                 newCertificateRenewal(),
		membershipChanged:            make(chan struct{}, 1),
		credentialsChanged:           make(chan struct{}, 1),
		progressWake:                 make(chan struct{}, 1),
	}
	client.desiredStateRevision.Store(settings.InitialDesiredStateRevision)
	return client
}

// ReportProgressNow makes the progress loop observe and send what changed at
// once instead of at its next interval: the node's maintenance changed, and
// the control plane's card should follow without waiting. A wake that comes
// while one is pending is the same wake.
func (c *Client) ReportProgressNow() {
	select {
	case c.progressWake <- struct{}{}:
	default:
	}
}

// SetNodeData attaches the node's telemetry, inventory, and connection
// status sources; without it the client sends no telemetry or snapshots.
func (c *Client) SetNodeData(nodeData NodeData) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nodeData = nodeData
}

// SetNodeCapabilities attaches the capabilities reported in every NodeHello.
// The client receives them, it never invents them: the composition root
// builds them with BuildNodeCapabilities from the Docker runtime probe that
// already ran and the operator's EXECUTION_CLASS pin — the same
// declared-execution-class decision that gates the Docker wiring, so the
// registration cannot disagree with what the node actually runs. Without it
// the client registers the nil-probe default: direct-process with the
// probe-did-not-run reason.
func (c *Client) SetNodeCapabilities(capabilities *platformv1.NodeCapabilities) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nodeCapabilities = capabilities
}

// SetOnTelemetry attaches the observer invoked for every telemetry message
// that is about to be sent, which is how the metrics exposition stays current.
func (c *Client) SetOnTelemetry(observer func(*platformv1.NodeTelemetry)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onTelemetry = observer
}

// SetDesiredStateObserver attaches the observer invoked after the node
// accepts and persists a desired state, which is how every workload
// reconciler follows the accepted state. The observer's error, when not
// nil, rides the RECONCILING result with its complete reason.
func (c *Client) SetDesiredStateObserver(observer func(context.Context, *platformv1.DesiredState) *ApplyError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.desiredStateObserver = observer
}

// FileTransferHandler dispatches the control plane's file-transfer
// requests onto the node's transfer client — satisfied structurally by
// *filetransfers.Client. The client attaches it per connection (its
// completion sender and the control-plane address to dial) and detaches it
// when the connection ends, cancelling what is in flight; Stop drains it
// while the connection is still up, so a package that finishes during the
// drain still has a queue to answer on.
type FileTransferHandler interface {
	HandleFileTransferRequest(ctx context.Context, request *platformv1.FileTransferRequest)
	Attach(sender func(context.Context, *platformv1.InferenceNodeMessage) error, controlPlaneAddress string)
	Detach()
	// BeginShutdown takes on no further transfers; the ones already running
	// are left to finish (Stop calls this before its drain, while the
	// connection is still up).
	BeginShutdown()
	// Drain waits for the transfers in flight, bounded, and answers with
	// the file_transfer_ids still running — so a drain that gives up names
	// what it gave up on.
	Drain(ctx context.Context, timeout time.Duration) []string
}

// ComputeDeviceProcessHandler dispatches the control plane's
// compute-device process commands — satisfied structurally by
// *computedeviceprocesses.CommandHandler. The client attaches it per
// connection and drains-then-detaches it when the connection ends, so a
// command that outlives the stream is dropped loudly, never silently.
type ComputeDeviceProcessHandler interface {
	HandleInspection(request *platformv1.ComputeDeviceProcessRequest)
	HandleTermination(request *platformv1.TerminateComputeDeviceProcessRequest)
	Attach(deliver func(context.Context, *platformv1.InferenceNodeMessage) error)
	Detach()
	Drain(timeout time.Duration)
}

// ConsoleLogFollowHandler serves the control plane's console log follows —
// satisfied structurally by *consolelogfollow.Handler. Unlike the handlers
// above it is not attached per connection: a follow's chunks go out through
// SendConsoleLogChunk, whose producer re-offers what a redial dropped, so a
// follow survives a redial and its lease bounds it. Both handle methods
// return at once: they run in the receive loop. Stop shuts the follows down
// while the connection is still up, so their terminal chunks can go out.
type ConsoleLogFollowHandler interface {
	HandleConsoleLogFollowRequest(request *platformv1.ConsoleLogFollowRequest)
	HandleConsoleLogFollowStop(stop *platformv1.ConsoleLogFollowStop)
	// Shutdown ends every follow INTERRUPTED, bounded by timeout.
	Shutdown(timeout time.Duration)
}

// SetConsoleLogFollowHandler attaches the console log follow handler.
func (c *Client) SetConsoleLogFollowHandler(handler ConsoleLogFollowHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consoleLogFollowHandler = handler
}

// SetFileTransferHandler attaches the file-transfer dispatcher.
func (c *Client) SetFileTransferHandler(handler FileTransferHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fileTransferHandler = handler
}

// SetCachedFileSetDirectoryChanger attaches the cached file set directory
// change; without it the request is answered with a refusal naming why.
func (c *Client) SetCachedFileSetDirectoryChanger(changer CachedFileSetDirectoryChanger) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cachedFileSetDirectoryChanger = changer
}

// SetUntrackedCachedFilesetDirectoryRemover attaches the removal of untracked
// directories; without it the request is answered with a failure naming why.
func (c *Client) SetUntrackedCachedFilesetDirectoryRemover(remover UntrackedCachedFilesetDirectoryRemover) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.untrackedDirectoryRemover = remover
}

// SetObservedPublicAddressSource attaches the observed public address every
// snapshot reports; without it the snapshots carry none.
func (c *Client) SetObservedPublicAddressSource(source ObservedPublicAddressSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observedPublicAddress = source
}

// SetGpuHealthMonitoringStatusSource attaches the state of this node's GPU
// health monitoring every snapshot reports; without it the snapshots carry
// none.
func (c *Client) SetGpuHealthMonitoringStatusSource(source GpuHealthMonitoringStatusSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gpuHealthMonitoring = source
}

// SetComputeDeviceProcessHandler attaches the compute-device process
// command dispatcher.
func (c *Client) SetComputeDeviceProcessHandler(handler ComputeDeviceProcessHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.computeDeviceProcessHandler = handler
}

// SetModelStorageChannel attaches the model-storage request channel; the
// client dispatches responses to it by request id and re-attaches it to every
// new connection, failing pending requests when a connection ends.
func (c *Client) SetModelStorageChannel(channel *modelstorage.Channel) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.modelStorageChannel = channel
}

// ConnectionRecorder is the error-report rings' connection feed: the events
// of the node's connection to the control plane and a summary of every
// message on it, in both directions, payloads never recorded. Satisfied
// structurally by *errorreports.ConnectionRing — the same shape as NodeData
// and the two handler seams above, so this package keeps no import of the
// error-reports package the composition root wires it to.
type ConnectionRecorder interface {
	// RecordConnection summarizes one connection event with the four fixed
	// spellings below; the detail is redacted by the ring itself.
	RecordConnection(event, controlPlaneAddress, detail string)
	// RecordMessage summarizes one message as direction, type and size —
	// never its payload.
	RecordMessage(direction, messageType string, byteSize int)
}

// The connection events recorded into the rings. They are the error-report
// rings' own spellings (internal/errorreports/rings.go: ConnectionEvent*),
// spelled here as well because this package imports nothing of the
// error-reports package — the composition root passes the ring to
// SetConnectionRecorder, and the values are pinned by the ring's recording
// contract.
const (
	connectionEventConnected    = "connected"
	connectionEventDisconnected = "disconnected"
	connectionEventAttempt      = "connection-attempt"
	connectionEventFailed       = "connection-failed"
)

// The directions one message is recorded in.
const (
	directionReceived = "received"
	directionSent     = "sent"
)

// The error-report domains this client reports under — the same values as
// the error-reports package's Domain* constants ("inference-nodes" and its
// siblings), spelled here because this package imports nothing of the
// error-reports package the composition root wires it to, like the
// connection-event spellings above.
const (
	domainInferenceNodes    = "inference-nodes"
	domainModelWeights      = "model-weights"
	domainModelImages       = "model-images"
	domainInferenceServices = "inference-services"
)

// SetConnectionRecorder attaches the rings' connection feed; without it the
// client records nothing — a node built without the error-report machinery
// stays silent rather than broken.
func (c *Client) SetConnectionRecorder(recorder ConnectionRecorder) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connectionRecorder = recorder
}

// SetControlPlaneAddressSwitchRecorder attaches the audit ledger's record of
// a switch between the announced list and the recovery list; without it the
// client records none.
func (c *Client) SetControlPlaneAddressSwitchRecorder(recorder ControlPlaneAddressSwitchRecorder) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addressSwitchRecorder = recorder
}

// RecoveryFallback is the recovery-list fallback the node reports: whether
// the management stream is connected through a recovery-list address, the
// announced addresses it could not reach (sorted), and since when. The list
// is empty and the time zero while it is not.
func (c *Client) RecoveryFallback() (throughRecovery bool, unreachableAnnounced []string, unreachableSince time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fallback := c.state.recovery
	if !fallback.throughRecovery {
		return false, nil, time.Time{}
	}
	return true, slices.Clone(fallback.unreachableAnnounced), fallback.unreachableSince
}

// noteAnnouncedRoundFailed records one full round over the announced
// addresses in which every one failed: the addresses are the latest round's,
// the time is the first failure of the consecutive failed rounds.
func (c *Client) noteAnnouncedRoundFailed(addresses []string, firstFailureAt time.Time) {
	if len(addresses) == 0 {
		return
	}
	sorted := slices.Clone(addresses)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.recovery.unreachableSince.IsZero() {
		c.state.recovery.unreachableSince = firstFailureAt.UTC()
	}
	c.state.recovery.unreachableAnnounced = sorted
}

// noteConnectedThrough records which list the stream that just connected
// came from, and writes one audit record when that changed: a switch to a
// recovery-list address, or the switch back to an announced one. A stream
// on an announced address clears the fallback.
func (c *Client) noteConnectedThrough(ctx context.Context, address string, throughRecovery bool) {
	c.mu.Lock()
	previous := c.state.recovery
	recorder := c.addressSwitchRecorder
	if throughRecovery {
		c.state.recovery.throughRecovery = true
	} else {
		c.state.recovery = recoveryFallback{}
	}
	c.mu.Unlock()
	if previous.throughRecovery == throughRecovery {
		return
	}
	change := ControlPlaneAddressSwitch{
		ToRecovery:           throughRecovery,
		Address:              address,
		UnreachableAnnounced: slices.Clone(previous.unreachableAnnounced),
		UnreachableSince:     previous.unreachableSince,
	}
	if throughRecovery {
		c.log.WarnContext(ctx,
			"connected to the control plane through an address this node used before, because no "+
				"address the control plane announced could be reached; check the control-plane address "+
				"for inference nodes under Configuration",
			"address", address,
			"unreachable_announced_addresses", strings.Join(previous.unreachableAnnounced, ", "),
			"unreachable_since", previous.unreachableSince.Format(time.RFC3339))
	} else {
		c.log.InfoContext(ctx,
			"connected to the control plane through an address it announces again",
			"address", address)
	}
	if recorder == nil {
		return
	}
	if err := recorder(ctx, change); err != nil {
		c.log.ErrorContext(ctx, "could not record the control-plane address switch in the audit log",
			"address", address, "error", err.Error())
	}
}

// recordConnectionEvent feeds one connection event to the rings when they
// are attached.
func (c *Client) recordConnectionEvent(event, controlPlaneAddress, detail string) {
	c.mu.Lock()
	recorder := c.connectionRecorder
	c.mu.Unlock()
	if recorder != nil {
		recorder.RecordConnection(event, controlPlaneAddress, detail)
	}
}

// recordConnectionMessage feeds one message summary to the rings when they
// are attached.
func (c *Client) recordConnectionMessage(direction, messageType string, byteSize int) {
	c.mu.Lock()
	recorder := c.connectionRecorder
	c.mu.Unlock()
	if recorder != nil {
		recorder.RecordMessage(direction, messageType, byteSize)
	}
}

// UnexpectedExceptionCapture wraps the handling of one control-plane
// message: it runs work, records one "unexpected-exception" error report
// when work ends with anything but a cancellation, and returns work's error
// unchanged — the exception still propagates and still ends the connection;
// only a report is added. Satisfied structurally by a closure over
// errorreports.CaptureUnexpectedException
// with the domain this client names — the same shape as ConnectionRecorder,
// so this package imports nothing of the error-reports package the
// composition root wires it to.
type UnexpectedExceptionCapture func(
	ctx context.Context, operation string, work func(ctx context.Context) error,
) error

// UnexpectedExceptionRecorder records one unexpected-exception error report
// for a failure that escaped one of this client's own loops — the delivery
// loop's first failure of a streak and every failed observation pass of the
// progress loop, whose repeats the writer's coalescing window counts onto
// one report. Satisfied structurally by a closure over
// errorreports.RecordUnexpectedException.
type UnexpectedExceptionRecorder func(ctx context.Context, err error, operation string) string

// SetUnexpectedExceptionCapture attaches the wrapper around every
// control-plane message's handling; without it the handling runs bare — a
// client built without the error-report machinery behaves as before, never
// broken.
func (c *Client) SetUnexpectedExceptionCapture(capture UnexpectedExceptionCapture) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unexpectedExceptionCapture = capture
}

// SetUnexpectedExceptionRecorder attaches the recorder for this client's
// own loop failures; without it such a failure is logged and retried,
// never reported.
func (c *Client) SetUnexpectedExceptionRecorder(recorder UnexpectedExceptionRecorder) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unexpectedExceptionRecorder = recorder
}

// Site names where a failure happened, for the report's domain and
// operation and the ids of the platform objects it involves — the fields
// that decide coalescing. The same fields as the error-reports package's
// Site, spelled here because this package imports nothing of the
// error-reports package the composition root wires it to, like every other
// seam shape here.
type Site struct {
	Domain    string
	Operation string
	// InvolvedObjectIDs are the ids of the platform objects the failure
	// involves, keyed by their id name; nil means none.
	InvolvedObjectIDs map[string]string
}

// UnexpectedExceptionSiteRecorder records one unexpected-exception error
// report for a failure reported with its whole site — domain, operation,
// and involved object ids — which is how the startup replay's failures are
// reported. Satisfied structurally by a
// closure over errorreports.RecordUnexpectedException, the same shape as
// the recorder above.
type UnexpectedExceptionSiteRecorder func(ctx context.Context, err error, site Site) string

// SetUnexpectedExceptionSiteRecorder attaches the recorder failures with
// their own site are reported through; without it such a failure is logged
// and not reported — a client built without the error-report machinery
// behaves as before, never broken.
func (c *Client) SetUnexpectedExceptionSiteRecorder(recorder UnexpectedExceptionSiteRecorder) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unexpectedExceptionSiteRecorder = recorder
}

// ReconciliationFailure is one handled failure an operator must see — the
// rejected desired state, recorded durably — carrying the same error detail
// the result on the wire carries, so the answer, the log, and the record all
// say the same thing about the same refusal. The same fields as the
// error-reports package's trigger-2 record, spelled here for the same
// reason as every other seam shape.
type ReconciliationFailure struct {
	Domain    string
	Operation string
	Code      string
	Message   string
	Retryable bool
	// InvolvedObjectIDs are the ids of the platform objects the failure
	// involves, keyed by their id name.
	InvolvedObjectIDs map[string]string
}

// ReconciliationFailureRecorder durably records one handled failure — the
// writer persists the report node-side and appends it to the durable
// outbox, so the refusal is queryable on this node and reaches the control
// plane. Satisfied structurally by a closure over
// errorreports.RecordReconciliationFailure.
type ReconciliationFailureRecorder func(ctx context.Context, failure ReconciliationFailure) string

// SetReconciliationFailureRecorder attaches the recorder rejected desired
// states are durably recorded through; without it the rejection is still
// answered on the wire and logged in full, just not recorded.
func (c *Client) SetReconciliationFailureRecorder(recorder ReconciliationFailureRecorder) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reconciliationFailureRecorder = recorder
}

// captureMessageHandling runs one message's handling under the
// unexpected-exception capture when it is attached. The operation is
// the operator's words for this connection, not the contract's name for it.
func (c *Client) captureMessageHandling(
	ctx context.Context,
	message *platformv1.ControlPlaneMessage,
	perConnection *connectionState,
) error {
	c.mu.Lock()
	capture := c.unexpectedExceptionCapture
	c.mu.Unlock()
	if capture == nil {
		return c.handleControlPlaneMessage(ctx, message, perConnection)
	}
	// The identity adoption ends the connection on purpose: it is the
	// operator's confirmed hardware match, and the node stops so it starts
	// again as the adopted inference node. It is a signal, not a failure, so
	// it passes the capture by and writes no error report.
	var adopted bool
	err := capture(ctx, "node connection to the control plane: "+payloadName(message),
		func(ctx context.Context) error {
			err := c.handleControlPlaneMessage(ctx, message, perConnection)
			if errors.Is(err, ErrIdentityAdopted) {
				adopted = true
				return nil
			}
			return err
		})
	if adopted {
		return ErrIdentityAdopted
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		// The capture wrote this failure's report: the connection it ends
		// writes no second one for the same cause.
		return &reportedFailure{err: err}
	}
	return err
}

// reportedFailure is a failure whose error report was already written; the
// connection it ends adds none of its own.
type reportedFailure struct{ err error }

func (e *reportedFailure) Error() string { return e.err.Error() }
func (e *reportedFailure) Unwrap() error { return e.err }

// recordUnexpectedException records one failure of this client's own loops
// when the recorder is attached: the delivery loop's first failure of a
// streak, and every failed observation pass of the progress loop — the
// repeats of an observation streak are counted onto one report by the
// writer's coalescing window, the one-report-per-streak rule.
func (c *Client) recordUnexpectedException(ctx context.Context, err error, operation string) {
	c.mu.Lock()
	recorder := c.unexpectedExceptionRecorder
	c.mu.Unlock()
	if recorder != nil {
		recorder(ctx, err, operation)
	}
}

// recordDeliveryFailure records a delivery failure once, when it starts
// (or its reason changes) -- never once per retry, and never again because
// the node reconnected while it lasted.
func (c *Client) recordDeliveryFailure(ctx context.Context, err error) {
	c.recordUnexpectedException(ctx, err, "deliver this inference node's events to the control plane")
}

// connectionStreakResetAfter is how long a connection stays up before its
// end starts a new streak of connection failures. Longer than the cycle of
// a connection that is dropped again and again (up 9 s, every
// 18 s), so such a loop is one streak with one report.
const connectionStreakResetAfter = time.Minute

// connectionStayedUp says whether the attempt started at attemptStarted
// passed its registration and stayed up connectionStreakResetAfter.
func (c *Client) connectionStayedUp(attemptStarted time.Time) bool {
	c.mu.Lock()
	connectedAt := c.connectedAt
	c.mu.Unlock()
	return !connectedAt.Before(attemptStarted) && time.Since(connectedAt) >= connectionStreakResetAfter
}

// acknowledgeStoredEvents marks as delivered the events a heartbeat says
// the control plane holds, so an event sent while the connection stays up
// does not wait for the next handshake to be confirmed. A failure is this
// node's database refusing the write: it is logged and reported when it
// starts and when its reason changes, tried again on every heartbeat, and
// its end is logged once.
func (c *Client) acknowledgeStoredEvents(ctx context.Context, heartbeat *platformv1.ManagementStreamHeartbeat) {
	err := c.outbox.AcknowledgeStored(ctx, nodeevents.CursorsFromHeartbeat(heartbeat))
	if err != nil && ctx.Err() != nil {
		// The connection ended under the write; the next handshake states
		// the same cursors.
		return
	}
	c.mu.Lock()
	previous := c.storedEventsFailure
	c.storedEventsFailure = ""
	if err != nil {
		c.storedEventsFailure = err.Error()
	}
	c.mu.Unlock()
	switch {
	case err != nil && err.Error() != previous:
		c.log.ErrorContext(ctx,
			"the control plane holds events of this inference node that the node could not mark as "+
				"delivered in its own database; it tries again on every heartbeat, and logs again only "+
				"if the reason changes and when it clears",
			"error", err.Error())
		c.recordDeliveryFailure(ctx, err)
	case err == nil && previous != "":
		c.log.InfoContext(ctx,
			"marking this inference node's events as delivered again",
			"previous_error", previous)
	}
}

// recordSetAsideEvent records one event this node can never deliver: a
// defect, not an operator's error, so it is an error report the operator
// can hand over -- once per event, and the events behind it carry on.
func (c *Client) recordSetAsideEvent(ctx context.Context, payloadKind string, eventSequence int64, reason error) {
	c.recordUnexpectedException(ctx,
		fmt.Errorf("the %s event %d can never be delivered and was set aside; the events behind it "+
			"carry on: %w", payloadKind, eventSequence, reason),
		"deliver this inference node's events to the control plane")
}

// outboundPayloadName is the payload name of one InferenceNodeMessage — the
// same names the contract carries, "unknown" when the message carries no
// payload branch this sender knows.
func outboundPayloadName(message *platformv1.InferenceNodeMessage) string {
	switch message.GetPayload().(type) {
	case *platformv1.InferenceNodeMessage_Hello:
		return "hello"
	case *platformv1.InferenceNodeMessage_Snapshot:
		return "snapshot"
	case *platformv1.InferenceNodeMessage_DesiredStateResult:
		return "desired_state_result"
	case *platformv1.InferenceNodeMessage_Event:
		return "event"
	case *platformv1.InferenceNodeMessage_Telemetry:
		return "telemetry"
	case *platformv1.InferenceNodeMessage_ModelStorageRequest:
		return "model_storage_request"
	case *platformv1.InferenceNodeMessage_FileTransferCompleted:
		return "file_transfer_completed"
	case *platformv1.InferenceNodeMessage_ComputeDeviceProcessResult:
		return "compute_device_process_result"
	case *platformv1.InferenceNodeMessage_TerminateComputeDeviceProcessResult:
		return "terminate_compute_device_process_result"
	case *platformv1.InferenceNodeMessage_ChangeCachedFileSetDirectoryResult:
		return "change_cached_file_set_directory_result"
	case *platformv1.InferenceNodeMessage_RemoveUntrackedCachedFilesetDirectoryResult:
		return "remove_untracked_cached_fileset_directory_result"
	case *platformv1.InferenceNodeMessage_RestartLifecycleManagerResult:
		return "restart_lifecycle_manager_result"
	case *platformv1.InferenceNodeMessage_ContainerInspectResult:
		return "container_inspect_result"
	case *platformv1.InferenceNodeMessage_HostLogReadResult:
		return "host_log_read_result"
	case *platformv1.InferenceNodeMessage_InferenceServiceReplicaJobResult:
		return "inference_service_replica_job_result"
	case *platformv1.InferenceNodeMessage_MaintenanceResult:
		return "maintenance_result"
	case *platformv1.InferenceNodeMessage_InferenceNodeCertificateRenewal:
		return "inference_node_certificate_renewal"
	case *platformv1.InferenceNodeMessage_ManagementStreamHeartbeat:
		return "management_stream_heartbeat"
	default:
		return "unknown"
	}
}

// commandDrainTimeout is how long an in-flight compute-device stop may
// finish while the connection closes — the same value as
// computedeviceprocesses.CommandDrainTimeout, spelled here because this
// package takes that handler structurally and imports nothing of it. A
// variable so this package's own tests can shorten it.
var commandDrainTimeout = 10 * time.Second

// transferDrainTimeout is how long the file transfers in flight may finish
// while the node stops: 10 seconds — a variable for the same reason as
// commandDrainTimeout.
var transferDrainTimeout = 10 * time.Second

// consoleLogFollowShutdownTimeout bounds how long Stop waits for the console
// log follows to offer their terminal chunks: 5 seconds — a variable for the
// same reason as commandDrainTimeout.
var consoleLogFollowShutdownTimeout = 5 * time.Second

// deliveryRetry is how long the event delivery loop waits after its first
// failed pass — 5 seconds — doubling per further failure up to
// deliveryRetryMax; variables for the same reason as the drain timeouts
// above: this package's own tests shorten them.
var (
	deliveryRetry    = 5 * time.Second
	deliveryRetryMax = 5 * time.Minute
	// deliveryStillFailingReminder is how often a delivery failure that
	// lasts is logged again.
	deliveryStillFailingReminder = nodeevents.DefaultStillFailingReminder
)

// Status reports the client's current externally visible state.
func (c *Client) Status() Status {
	c.mu.Lock()
	status := c.state.status
	c.mu.Unlock()
	status.DesiredStateRevision = c.desiredStateRevision.Load()
	return status
}

// SendConsoleLogChunk offers one console log chunk to the active connection's
// outbound queue. It never blocks and never fails the caller: false means the
// connection is absent, ending, or behind — the producer's send window keeps
// the chunk and re-offers it, and the control plane deduplicates by sequence,
// so a re-offered chunk is a no-op there rather than a duplicate.
func (c *Client) SendConsoleLogChunk(chunk *platformv1.ConsoleLogChunk) bool {
	c.mu.Lock()
	send := c.consoleLogSend
	c.mu.Unlock()
	if send == nil {
		return false
	}
	return send(chunk)
}

func (c *Client) setStatusConnected(address string, hello *platformv1.ControlHello) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.lastAddress = address
	c.state.statusChangedAt = time.Now()
	c.state.status = Status{
		Connected:                  true,
		ControlPlaneAddress:        address,
		InferenceNodeSessionID:     hello.GetInferenceNodeSessionId(),
		ControlPlaneVersion:        hello.GetControlPlaneVersion(),
		LastReceivedEventSequences: nodeevents.CursorsFromControlHello(hello),
		Handshakes:                 c.state.status.Handshakes + 1,
		// The renewals count across connections: a renewal is a fact of
		// this process, not of one connection.
		CertificateRenewals: c.state.status.CertificateRenewals,
	}
}

func (c *Client) setStatusDisconnected() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.status.Connected {
		c.state.status.Connected = false
		c.state.statusChangedAt = time.Now()
	}
}

// ConnectionStatus renders the management stream's own state as the
// connection status the snapshot reports. The stream is the transport every
// other report travels on, so a snapshot can only be assembled while it is
// up: the phase is CONNECTED while the stream lives and CONNECTING while
// the client works to (re)establish it — the control plane's own session
// view, not this report, is the authoritative liveness signal when the
// stream is down. The endpoint is the control-plane management address the
// client dials, prefixed with the grpcs:// scheme it speaks when the
// configured address carries none, so every reported endpoint reads
// uniformly.
func (c *Client) ConnectionStatus() *platformv1.ConnectionStatus {
	c.mu.Lock()
	connected := c.state.status.Connected
	address := c.state.status.ControlPlaneAddress
	if address == "" {
		address = c.state.lastAddress
	}
	changedAt := c.state.statusChangedAt
	c.mu.Unlock()

	phase := platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTING
	if connected {
		phase = platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED
	}
	if changedAt.IsZero() {
		changedAt = time.Now()
	}
	return &platformv1.ConnectionStatus{
		Kind:      platformv1.ConnectionKind_CONNECTION_KIND_MANAGEMENT,
		Phase:     phase,
		Endpoint:  GrpcEndpointLabel(address),
		ChangedAt: timestamppb.New(changedAt),
	}
}

// GrpcEndpointLabel prefixes a bare dial address with the gRPC scheme the
// client speaks, gRPC over TLS ("host:port" becomes "grpcs://host:port");
// an address that already carries a scheme, and an empty address, pass
// through verbatim.
func GrpcEndpointLabel(address string) string {
	if address == "" || strings.Contains(address, "://") {
		return address
	}
	return "grpcs://" + address
}

func (c *Client) countMessage(count func(*Status)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	count(&c.state.status)
}

// Run maintains the node's connection to the control plane until the
// context ends. It returns nil when the context is cancelled, and the
// complete reason when a condition ends the connection loop itself (for
// example, no usable control-plane endpoint is configured).
//
// The caller's context ending does not cut the connection directly: it
// triggers Stop, the ordered shutdown, whose drains run BEFORE the stream
// is cancelled. The connection loop lives on a context this client owns so
// that the drains still have a live stream to answer on, and only the
// caller can end the loop early.
func (c *Client) Run(ctx context.Context) error {
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	c.mu.Lock()
	c.stopRun = cancelRun
	c.mu.Unlock()
	runDone := make(chan error, 1)
	go func() { runDone <- c.run(runCtx) }()
	select {
	case err := <-runDone:
		return err
	case <-ctx.Done():
		c.Stop()
		return <-runDone
	}
}

// Stop runs the ordered shutdown: the compute-device commands drain and
// detach first, then the console log follows end INTERRUPTED, then the file
// transfers stop accepting and drain bounded — both while the connection is
// still up, so a result that finishes during the drain still has a queue to
// answer on — then the active connection's sender is given its own bounded
// moment to put what the drains queued on the wire, and only then does the
// connection loop end. Cancelling the context handed to Run triggers
// exactly this order, so the drains happen before the stream is torn down,
// completions included, on every shutdown path, not only an explicit Stop.
//
// Idempotent: the ordered shutdown runs once, whichever of the caller's
// context and this call reaches it first.
func (c *Client) Stop() {
	c.stopOnce.Do(func() {
		c.mu.Lock()
		computeDeviceProcessHandler := c.computeDeviceProcessHandler
		fileTransferHandler := c.fileTransferHandler
		consoleLogFollowHandler := c.consoleLogFollowHandler
		stopRun := c.stopRun
		c.mu.Unlock()
		if computeDeviceProcessHandler != nil {
			computeDeviceProcessHandler.Drain(commandDrainTimeout)
			computeDeviceProcessHandler.Detach()
		}
		if consoleLogFollowHandler != nil {
			// The follows end INTERRUPTED while the stream is up, so the
			// viewers read why their live logs stopped.
			consoleLogFollowHandler.Shutdown(consoleLogFollowShutdownTimeout)
		}
		if fileTransferHandler != nil {
			fileTransferHandler.BeginShutdown()
			stillRunning := fileTransferHandler.Drain(context.Background(), transferDrainTimeout)
			if len(stillRunning) > 0 {
				sort.Strings(stillRunning)
				c.log.Warn(fmt.Sprintf(
					"Stopping with %d inference node file transfer(s) still running "+
						"after %.0f seconds (%s); the control plane fails each at its "+
						"deadline and the error report packages stay on this node",
					len(stillRunning), transferDrainTimeout.Seconds(),
					strings.Join(stillRunning, ", ")))
			}
		}
		// The transfers the drain waited for have queued their completions;
		// give the active connection's sender its own bounded moment to put
		// them on the wire, then end that send side in order so the control
		// plane reads every frame — the stop contract quoted on
		// outboundFlushState.
		c.flushOutboundBeforeEndingTheStream()
		c.endTheActiveStreamGracefully()
		if stopRun != nil {
			stopRun()
		}
	})
}

// flushOutboundBeforeEndingTheStream runs the active connection's sender
// flush, when there is one: bounded by the transfer drain's own timeout, a
// variable for this package's tests like every other shutdown bound. A
// flush that times out is honest about what it costs — the completions
// still queued go down with the stream, and the control plane's deadline
// returns those rows to available.
func (c *Client) flushOutboundBeforeEndingTheStream() {
	c.mu.Lock()
	flush := c.flushOutbound
	c.mu.Unlock()
	if flush != nil {
		flush(transferDrainTimeout)
	}
}

// endTheActiveStreamGracefully half-closes the active connection's send
// side after every frame its sender put on the wire, when there is one —
// the deterministic spelling of the ordered stop, where the sender
// goroutine delivers the queued completions before the cancel
// takes the stream down. Without it, cancelling the stream can reset it
// with frames still unread on the control plane's side, and a completion
// the drain waited for would be lost to a race.
func (c *Client) endTheActiveStreamGracefully() {
	c.mu.Lock()
	end := c.endActiveStreamGracefully
	c.mu.Unlock()
	if end != nil {
		end()
	}
}

// deliveryGate keeps a handler send that is still in flight when the
// connection ends off the closed outbound channel. Both dispatch handlers
// run their work on goroutines whose lifetimes this client does not own,
// and a send selected onto a closed channel panics the process; the gate
// serializes "is this connection still accepting sends" with the sends
// themselves, and closing the connection waits for the sends that entered
// before it closes the channel underneath them.
//
// The established tools were considered and their semantics differ. A
// per-connection context (the compute-device handler's acceptance gate)
// refuses new work but cannot JOIN the sends already in flight — a context
// has no wait — and the channel may close only after they leave. errgroup
// is fail-fast group execution, not an admission gate. What remains is the
// WaitGroup contract itself: Add must not race an in-flight Wait, so the
// closed check and the Add share this mutex, and closeAndWait flips the
// flag under it before waiting — the honest spelling of refuse-and-join.
type deliveryGate struct {
	mu      sync.Mutex
	closed  bool
	pending sync.WaitGroup
}

// enter registers one send as in flight, or refuses it once the connection
// has stopped accepting — the honest answer to a result that outlived its
// connection, never a panic.
func (g *deliveryGate) enter() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return fmt.Errorf(
			"%w: this connection ended while the message was being sent", errEventStreamEnded)
	}
	g.pending.Add(1)
	return nil
}

// leave releases one registered send.
func (g *deliveryGate) leave() { g.pending.Done() }

// closeAndWait stops accepting sends and waits for the ones in flight.
func (g *deliveryGate) closeAndWait() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.pending.Wait()
}

// outboundFlushState is the sender goroutine's progress signal: how many
// messages it has dequeued but not yet put on the wire, and a broadcast
// channel that flips whenever that number changes. It is what lets Stop
// hold the stream up until the completions the shutdown's drains queued
// have actually been sent — the stop contract: the packages
// are given their bounded moment "while the stream is still up, so their
// completions go out on its outbound queue". The sender is its own
// goroutine, so the flush below is the explicit mechanism that waits that
// moment out.
//
// This is a condition variable, and sync.Cond was considered: its Wait is
// unbounded and cannot sit in a select beside the flush deadline's timer
// or a context, while the flush must give up at its timeout. A channel
// closed on every change is the composable broadcast — every waiter wakes,
// re-reads the count under the mutex, and selects on the fresh channel —
// so the bound is an ordinary select case.
type outboundFlushState struct {
	mu      sync.Mutex
	pending int
	changed chan struct{}
}

func newOutboundFlushState() *outboundFlushState {
	return &outboundFlushState{changed: make(chan struct{})}
}

// begin registers one dequeued message whose send has not returned yet.
func (s *outboundFlushState) begin() { s.flip(1) }

// end releases one; the send's outcome is the sender's own business, and a
// failed send ends the sender, after which a flush simply times out.
func (s *outboundFlushState) end() { s.flip(-1) }

func (s *outboundFlushState) flip(delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending += delta
	close(s.changed)
	s.changed = make(chan struct{})
}

// flushed waits until the queue is empty and nothing is mid-send — every
// message handed to this connection's sender is on the wire — bounded by
// the timeout, which answers false: whatever is still queued is lost with
// the stream the caller is about to end.
func (s *outboundFlushState) flushed(
	outbound chan *platformv1.InferenceNodeMessage, timeout time.Duration,
) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		s.mu.Lock()
		pending, changed := s.pending, s.changed
		s.mu.Unlock()
		if pending == 0 && len(outbound) == 0 {
			return true
		}
		select {
		case <-changed:
		case <-timer.C:
			return false
		}
	}
}

// run is the connection loop, on the context this client owns (see Run).
//
// The cycle behavior: the node rotates within the endpoints the control
// plane announced (connectionAttemptOrder): the last connected one is
// retried first SameEndpointRetryCount times — after a restart, the most
// recently successful one is tried first — and the others follow in random
// order. Only when every announced endpoint failed does the cycle go on to
// the recovery endpoints, each once: addresses this node connected through
// before, then configured addresses it never connected through. A completed
// connection (one that
// passed the handshake and later lost its stream) restarts the cycle so the
// same endpoint is retried first, and every cycle ends with a wait drawn
// between zero and a ceiling that doubles up to ReconnectMaxSeconds (full
// jitter, the inference node transport's policy, transport.Backoff). A completed connection that stayed
// up at least ReconnectMaxSeconds resets the backoff to the floor for the
// next cycle (nextReconnectBackoff): one full maximum-backoff period of
// stable service proves the endpoint healthy, while a shorter completed
// connection — one that flapped soon after its handshake — keeps the
// accumulated backoff, so a flapping endpoint is never hammered at the floor.
func (c *Client) run(ctx context.Context) error {
	backoffSeconds := c.settings.ReconnectInitialSeconds
	for {
		// The context ending is this client's stop signal, not a failure:
		// Run's contract returns nil for it (see Run).
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		candidates, err := c.store.ControlPlaneConnectionCandidates(ctx)
		if err != nil {
			// A stop that lands during the read ends the read with the
			// context's own error: that is the stop signal again, which Run's
			// contract answers with nil. Any other failure of the read is one.
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return nil
			}
			return fmt.Errorf("could not read the configured control-plane endpoints: %w", err)
		}
		if len(candidates.Announced) == 0 && len(candidates.Recovery) == 0 {
			return fmt.Errorf("no usable control-plane endpoints are configured")
		}

		c.mu.Lock()
		lastAddress := c.state.lastAddress
		c.mu.Unlock()

		attemptAddresses := connectionAttemptOrder(candidates, lastAddress, c.settings.SameEndpointRetryCount)
		recoveryFrom := len(attemptAddresses) - len(candidates.Recovery)

		completedConnection := false
		connectionStayedUpSeconds := 0.0
		var roundFirstFailureAt time.Time
		for attempt, address := range attemptAddresses {
			select {
			case <-ctx.Done():
				return nil
			default:
			}
			if attempt == recoveryFrom && recoveryFrom > 0 {
				c.log.WarnContext(ctx,
					"every control-plane address the control plane announced failed; trying the addresses this node connected through before")
				c.noteAnnouncedRoundFailed(announcedAddresses(candidates), roundFirstFailureAt)
			}
			c.log.InfoContext(ctx, "connecting to the control plane", "address", address)
			c.recordConnectionEvent(connectionEventAttempt, address, "")
			attemptStarted := time.Now()
			connectionError := c.connectAndServe(ctx, address, attempt >= recoveryFrom)
			if connectionError != nil && roundFirstFailureAt.IsZero() {
				roundFirstFailureAt = attemptStarted
			}
			if c.connectionStayedUp(attemptStarted) {
				// A connection that stayed up ends the streak of failures:
				// the next failure is a new incident with a report of its own.
				c.connectionStreakReported = false
			}
			if connectionError == nil {
				// A completed connection had passed the handshake and later
				// lost its stream. Start a new cycle so this same endpoint is
				// retried first, carrying how long it stayed up so the
				// backoff can decide whether it counts as stable.
				completedConnection = true
				connectionStayedUpSeconds = time.Since(attemptStarted).Seconds()
				break
			}
			if errors.Is(connectionError, ErrIdentityAdopted) {
				// The adoption ends this process by design: retrying would
				// register the superseded identity again. The composition
				// root sees the sentinel and stops the node so the service
				// manager starts it with the adopted one.
				return connectionError
			}
			if stop := membershipStopOf(connectionError); stop != nil {
				// A removed node, or one without a certificate, is refused
				// on every endpoint and every retry: the loop stops and
				// says so once, and readiness reports it until a restart.
				c.setStatusDisconnected()
				c.stopForMembership(ctx, address, stop, connectionError)
				return fmt.Errorf("%w: %s", ErrMembershipStopped, stop.Message)
			}
			c.noteRefusal(connectionError)
			c.logVersionRefusal(ctx, address, connectionError)
			c.setStatusDisconnected()
			select {
			case <-ctx.Done():
				return nil
			default:
			}
			// One redacted spelling of the failure, fed to the rings and to
			// the durable endpoint record both — redact once at this
			// boundary and pass the same text to each; the ring would redact
			// again, but the endpoint row stores exactly what it is handed.
			redactedConnectionError := redaction.RedactSensitiveText(
				fmt.Sprintf("%s: %v", connectionErrorClassName(connectionError), connectionError),
				redaction.DefaultTextLimit,
			)
			c.recordConnectionEvent(connectionEventFailed, address, redactedConnectionError)
			c.log.WarnContext(ctx, "the node's connection to the control plane failed",
				"address", address, "error", redactedConnectionError)
			var reported *reportedFailure
			if !c.connectionStreakReported && !errors.As(connectionError, &reported) {
				// One error report per streak of failed or dropped
				// connections, written when it starts and naming its cause,
				// so support sees what kept the node away while it retries.
				c.connectionStreakReported = true
				c.recordUnexpectedException(ctx, connectionError, "node connection to the control plane")
			}
			if recordError := c.store.RecordConnectionError(ctx, address, redactedConnectionError); recordError != nil {
				c.log.ErrorContext(ctx, "could not record the connection error for a control-plane endpoint",
					"address", address, "error", recordError.Error())
			}
		}

		jitteredBackoff := fullJitter(backoffSeconds)
		if completedConnection && connectionStayedUpSeconds >= c.settings.ReconnectMaxSeconds {
			// A connection that was stable reconnects at once, as every
			// connection of the inference node transport does after one
			// that was established ended.
			jitteredBackoff = 0
		}
		if completedConnection {
			c.log.InfoContext(ctx, "the node's connection to the control plane ended; reconnecting",
				"seconds", fmt.Sprintf("%.1f", jitteredBackoff))
		} else {
			c.log.WarnContext(ctx, "all control-plane connection candidates failed; retrying",
				"seconds", fmt.Sprintf("%.1f", jitteredBackoff))
		}
		if completedConnection && connectionStayedUpSeconds >= c.settings.ReconnectMaxSeconds {
			c.log.InfoContext(ctx, "the reconnect backoff reset after a stable connection",
				"stayed_up_seconds", fmt.Sprintf("%.1f", connectionStayedUpSeconds))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(jitteredBackoff * float64(time.Second))):
		}
		backoffSeconds = nextReconnectBackoff(backoffSeconds, completedConnection, connectionStayedUpSeconds, c.settings)
	}
}

// controlPlaneNodeIDOf is the control_plane_node_id the stored topology names
// for an address: what the inference API tunnel's hello says it meant to
// reach. "" when the store names no machine for the address (an install
// address before any topology arrived), and when the store cannot be read:
// the tunnel then dials without naming a machine, as it always could, and
// the read failure is logged with its reason.
func (c *Client) controlPlaneNodeIDOf(ctx context.Context, address string) string {
	candidates, err := c.store.ControlPlaneConnectionCandidates(ctx)
	if err != nil {
		c.log.WarnContext(ctx, "could not read which control-plane machine an address belongs to; "+
			"the inference API tunnel dials it without naming the machine",
			"address", address, "error", err.Error())
		return ""
	}
	for _, endpoint := range slices.Concat(candidates.Announced, candidates.Recovery) {
		if endpoint.ControlPlaneAddress == address && endpoint.ControlPlaneNodeID != "" {
			return endpoint.ControlPlaneNodeID
		}
	}
	return ""
}

// announcedAddresses is the announced list's addresses, in the store's order.
func announcedAddresses(candidates state.ConnectionCandidates) []string {
	addresses := make([]string, 0, len(candidates.Announced))
	for _, endpoint := range candidates.Announced {
		addresses = append(addresses, endpoint.ControlPlaneAddress)
	}
	return addresses
}

// connectionAttemptOrder is one cycle's attempt order: the announced
// endpoints first — the last connected one sameEndpointRetryCount times
// when it is announced, otherwise the most recently successful one once
// (the store lists that first), then the others shuffled — and the
// recovery endpoints after them, each once, in the store's order.
func connectionAttemptOrder(candidates state.ConnectionCandidates, lastAddress string, sameEndpointRetryCount int) []string {
	announced := make([]string, 0, len(candidates.Announced))
	for _, endpoint := range candidates.Announced {
		announced = append(announced, endpoint.ControlPlaneAddress)
	}
	attempts := make([]string, 0, len(announced)+sameEndpointRetryCount+len(candidates.Recovery))
	switch {
	case lastAddress != "" && slices.Contains(announced, lastAddress):
		for range sameEndpointRetryCount {
			attempts = append(attempts, lastAddress)
		}
		announced = slices.DeleteFunc(announced, func(address string) bool { return address == lastAddress })
	case len(candidates.Announced) > 0 && candidates.Announced[0].Connected:
		attempts = append(attempts, announced[0])
		announced = announced[1:]
	}
	rand.Shuffle(len(announced), func(i, j int) { //nolint:gosec // the candidate order is deliberately random; failover ordering needs no cryptographic randomness
		announced[i], announced[j] = announced[j], announced[i]
	})
	attempts = append(attempts, announced...)
	for _, endpoint := range candidates.Recovery {
		attempts = append(attempts, endpoint.ControlPlaneAddress)
	}
	return attempts
}

// fullJitter is one wait under a ceiling: a uniform draw between zero and
// the ceiling, so nodes that failed together do not retry together (the
// inference node transport's policy, transport.Backoff).
func fullJitter(ceilingSeconds float64) float64 {
	return ceilingSeconds * rand.Float64() //nolint:gosec // reconnect jitter, never credential material
}

// nextReconnectBackoff decides the next cycle's reconnect backoff: every
// cycle doubles it up to ReconnectMaxSeconds, and a completed connection
// that stayed up at least ReconnectMaxSeconds resets it to the floor — one
// full maximum-backoff period of stable service proves the endpoint
// healthy, while a shorter completed connection (one that flapped soon
// after its handshake) keeps the accumulated backoff, so a flapping
// endpoint is never hammered at the floor. Pure, so the rule is testable
// without waiting out real backoffs.
func nextReconnectBackoff(currentBackoff float64, completedConnection bool, stayedUpSeconds float64, settings Settings) float64 {
	if completedConnection && stayedUpSeconds >= settings.ReconnectMaxSeconds {
		return settings.ReconnectInitialSeconds
	}
	return min(currentBackoff*2, settings.ReconnectMaxSeconds)
}

// handshakenStream is one management stream whose registration the control
// plane confirmed and that nothing serves yet: the handshake made it, and
// serve holds it until it ends. A stream the background attempt made on an
// announced address waits as the client's pending handover until the
// recovery stream it replaces has ended.
type handshakenStream struct {
	address           string
	connection        *grpc.ClientConn
	stream            platformv1.InferenceManagementService_ConnectClient
	confirmation      *platformv1.ControlHello
	connectionContext context.Context
	cancelConnection  context.CancelFunc
}

// abandon ends a stream nothing serves (any more): its context and its
// connection.
func (h *handshakenStream) abandon() {
	h.cancelConnection()
	_ = h.connection.Close()
}

// connectAndServe opens one connection, registers, and holds the stream open
// until it ends; throughRecovery says the address is on the recovery list. A
// stream the background attempt handed over when the recovery stream ended
// is served next, at once: the switch back to an announced address is one
// stream ending and the next one, already admitted, taking over, never a
// reconnect cycle. A nil return means the stream ran and later ended; every
// other return carries the complete reason.
func (c *Client) connectAndServe(ctx context.Context, controlPlaneAddress string, throughRecovery bool) error {
	handshaken, err := c.handshake(ctx, controlPlaneAddress)
	if err != nil {
		return err
	}
	for {
		c.noteConnectedThrough(ctx, handshaken.address, throughRecovery)
		serveError := c.serve(ctx, handshaken, throughRecovery)
		// serve joined the background attempt before it returned, so a
		// handover, when there is one, is complete here.
		next := c.takeHandover()
		if next == nil {
			return serveError
		}
		if ctx.Err() != nil || errors.Is(serveError, ErrIdentityAdopted) {
			// The client is stopping, or the identity this stream
			// registered is no longer this node's: nothing serves the
			// handed-over stream.
			next.abandon()
			return serveError
		}
		if serveError != nil {
			// The recovery stream ends with the cancellation the switch
			// caused, or with its own failure in the same moment; either
			// way the announced stream is admitted and takes over.
			c.log.InfoContext(ctx, "the connection through the recovery address ended for the switch",
				"address", handshaken.address,
				"error", redaction.RedactSensitiveText(serveError.Error(), redaction.DefaultTextLimit))
		}
		handshaken, throughRecovery = next, false
	}
}

// takeHandover answers the stream the background attempt handed over, once.
func (c *Client) takeHandover() *handshakenStream {
	c.mu.Lock()
	defer c.mu.Unlock()
	handover := c.state.handover
	c.state.handover = nil
	return handover
}

// tryAnnouncedInBackground runs while the management stream is connected
// through a recovery-list address: on the connection loop's own cadence (the
// same ceiling doubling from ReconnectInitialSeconds to ReconnectMaxSeconds,
// the same full jitter) it tries each announced address once by
// completing the handshake as this node. The first that succeeds is handed
// over (clientState.handover) and the recovery stream ends; the connection
// loop then serves the handed-over stream. The control plane admitted the
// new stream's hello and so already superseded the recovery stream's
// session: never two admitted streams. The switch only ever goes from the
// recovery list to the announced list, so it cannot flap: the way back to a
// recovery address is the connection loop's normal cycle, after every
// announced address failed again. A handshake still in flight when the
// recovery stream ends for another reason is cancelled with it, and serve
// joins this goroutine before it returns, so no stream outlives the loop's
// knowledge of it.
func (c *Client) tryAnnouncedInBackground(ctx, connectionContext context.Context, endRecoveryStream func()) {
	backoffSeconds := c.settings.ReconnectInitialSeconds
	var roundFirstFailureAt time.Time
	for {
		jitteredBackoff := fullJitter(backoffSeconds)
		select {
		case <-connectionContext.Done():
			return
		case <-time.After(time.Duration(jitteredBackoff * float64(time.Second))):
		}
		candidates, err := c.store.ControlPlaneConnectionCandidates(connectionContext)
		if err != nil {
			c.log.ErrorContext(ctx, "could not read the announced control-plane addresses to try them again",
				"error", err.Error())
			backoffSeconds = min(backoffSeconds*2, c.settings.ReconnectMaxSeconds)
			continue
		}
		addresses := announcedAddresses(candidates)
		for _, address := range addresses {
			if connectionContext.Err() != nil {
				return
			}
			attemptStarted := time.Now()
			handshaken, err := c.handshakeWhile(ctx, connectionContext, address)
			if err != nil {
				if roundFirstFailureAt.IsZero() {
					roundFirstFailureAt = attemptStarted
				}
				redacted := redaction.RedactSensitiveText(
					fmt.Sprintf("%s: %v", connectionErrorClassName(err), err), redaction.DefaultTextLimit)
				c.log.InfoContext(ctx, "an announced control-plane address is still not reachable",
					"address", address, "error", redacted)
				if recordError := c.store.RecordConnectionError(ctx, address, redacted); recordError != nil {
					c.log.ErrorContext(ctx, "could not record the connection error for a control-plane endpoint",
						"address", address, "error", recordError.Error())
				}
				continue
			}
			c.log.InfoContext(ctx,
				"an announced control-plane address is reachable again; switching the node's connection to it",
				"address", address)
			c.mu.Lock()
			c.state.handover = handshaken
			c.mu.Unlock()
			endRecoveryStream()
			return
		}
		c.noteAnnouncedRoundFailed(addresses, roundFirstFailureAt)
		backoffSeconds = min(backoffSeconds*2, c.settings.ReconnectMaxSeconds)
	}
}

// checkAnnouncedReachability checks, while a stream on an announced address
// serves, whether this node can open a new connection to each announced
// address, once per round, on the reconnect cadence. The address its stream
// runs through is checked like every other one: the stream proves the
// certificate and the network of the moment it was opened, not of now. A check opens the
// management connection's outer TLS (the certificate must name the
// address), its WebSocket and its inner TLS, and closes it before any
// registration, so the control plane never sees a second hello and the
// stream in use is never replaced. The checks ride every snapshot
// (announced_control_plane_endpoint_checks), each failed one with its
// complete reason: the control plane retires an address it announced before
// only once every inference node reports the one that replaces it as passed.
//
// When the address in use is no longer announced (the control plane retired it
// after an address change), the stream moves: the first announced address
// whose handshake completes is handed over, as tryAnnouncedInBackground hands
// one over, and the stream through the retired address ends. Its certificate
// may no longer name that address, so every new connection there (file
// transfers, a tunnel reconnect) would fail although the stream still works.
func (c *Client) checkAnnouncedReachability(ctx, connectionContext context.Context, servingAddress string, endStream func()) {
	// The first round runs after one wait, so a check never competes with the
	// stream that just connected (its registration, its first snapshot); until
	// then the list is empty: no check has run.
	backoffSeconds := c.settings.ReconnectInitialSeconds
	for {
		select {
		case <-connectionContext.Done():
			return
		case <-time.After(time.Duration(fullJitter(backoffSeconds) * float64(time.Second))):
		}
		backoffSeconds = min(backoffSeconds*2, c.settings.ReconnectMaxSeconds)
		candidates, err := c.store.ControlPlaneConnectionCandidates(connectionContext)
		if err != nil {
			if connectionContext.Err() != nil {
				return
			}
			c.log.ErrorContext(connectionContext, "could not read the announced control-plane addresses to check them",
				"error", err.Error())
		} else {
			addresses := announcedAddresses(candidates)
			slices.Sort(addresses)
			addresses = slices.Compact(addresses)
			if !slices.Contains(addresses, servingAddress) && c.moveOffRetiredAddress(ctx, connectionContext, servingAddress, addresses, endStream) {
				return
			}
			checks := make([]*platformv1.AnnouncedControlPlaneEndpointCheck, 0, len(addresses))
			for _, address := range addresses {
				check := &platformv1.AnnouncedControlPlaneEndpointCheck{Endpoint: address}
				if err := c.probeAddress(connectionContext, address); err != nil {
					if connectionContext.Err() != nil {
						return
					}
					message := redaction.RedactSensitiveText(fmt.Sprintf(
						"This inference node could not open a new connection to the "+
							"control-plane address %s: %v", address, err), redaction.DefaultTextLimit)
					c.log.InfoContext(connectionContext,
						"an announced control-plane address cannot be reached by a new connection",
						"address", address, "error", message)
					check.Error = &platformv1.ErrorDetail{
						Code: codeAnnouncedEndpointUnreachable, Message: message, Retryable: true,
					}
				}
				check.CheckedAt = timestamppb.Now()
				checks = append(checks, check)
			}
			c.mu.Lock()
			c.state.announcedChecks = checks
			c.mu.Unlock()
		}
	}
}

// moveOffRetiredAddress hands the stream over to the first announced address
// whose handshake completes, and ends the stream through servingAddress,
// which the control plane no longer announces. It answers whether it did; with
// no announced address reachable, the stream stays where it is and the next
// round tries again.
func (c *Client) moveOffRetiredAddress(ctx, connectionContext context.Context, servingAddress string, announced []string, endStream func()) bool {
	for _, address := range announced {
		if connectionContext.Err() != nil {
			return false
		}
		handshaken, err := c.handshakeWhile(ctx, connectionContext, address)
		if err != nil {
			c.log.InfoContext(ctx,
				"the control plane no longer announces the address this node's connection runs through, and an announced address could not be reached",
				"address_in_use", servingAddress, "address", address,
				"error", redaction.RedactSensitiveText(
					fmt.Sprintf("%s: %v", connectionErrorClassName(err), err), redaction.DefaultTextLimit))
			continue
		}
		c.log.InfoContext(ctx,
			"the control plane no longer announces the address this node's connection runs through; switching the connection to an announced address",
			"address_in_use", servingAddress, "address", address)
		c.mu.Lock()
		c.state.handover = handshaken
		c.mu.Unlock()
		endStream()
		return true
	}
	return false
}

// probeAddress opens one management connection to address up to its inner
// TLS and closes it: the part of a connection a certificate, a firewall or
// a proxy can refuse, without a registration the control plane would take
// as this node's new stream.
func (c *Client) probeAddress(ctx context.Context, address string) error {
	dialer := grpctransport.ConnectionDialer(transport.ConnectionManagement, c.settings.NodeIdentity, c.settings.OutboundProxy)
	dialer.NetworkDial = c.settings.NetworkDial
	probeContext, cancel := context.WithTimeout(ctx, transport.HandshakeTimeout)
	defer cancel()
	connection, err := dialer.DialContext(probeContext, address)
	if err != nil {
		return err
	}
	return connection.Close()
}

// codeAnnouncedEndpointUnreachable is the code of a failed check of an
// announced address. Contract vocabulary.
const codeAnnouncedEndpointUnreachable = "announced-endpoint-unreachable"

// AnnouncedChecks is the latest check of each announced address, sorted by
// endpoint, for the snapshot; nil before the first round.
func (c *Client) AnnouncedChecks() []*platformv1.AnnouncedControlPlaneEndpointCheck {
	c.mu.Lock()
	defer c.mu.Unlock()
	checks := make([]*platformv1.AnnouncedControlPlaneEndpointCheck, 0, len(c.state.announcedChecks))
	for _, check := range c.state.announcedChecks {
		checks = append(checks, proto.Clone(check).(*platformv1.AnnouncedControlPlaneEndpointCheck))
	}
	return checks
}

// handshakeWhile runs one handshake that the end of connectionContext
// cancels, while the stream it answers lives on ctx: a background handshake
// must outlive the recovery stream it replaces, and must not outlive one
// that ended on its own.
func (c *Client) handshakeWhile(ctx, connectionContext context.Context, address string) (*handshakenStream, error) {
	attemptContext, cancelAttempt := context.WithCancel(ctx)
	stopWatching := context.AfterFunc(connectionContext, cancelAttempt)
	handshaken, err := c.handshake(attemptContext, address)
	if !stopWatching() {
		// The recovery stream ended during the handshake: whatever the
		// handshake made is cancelled with it.
		cancelAttempt()
		if handshaken != nil {
			handshaken.abandon()
			return nil, fmt.Errorf("the node's connection through %s ended during the handshake", address)
		}
		return nil, err
	}
	if err != nil {
		cancelAttempt()
		return nil, err
	}
	cancelStream := handshaken.cancelConnection
	handshaken.cancelConnection = func() {
		cancelStream()
		cancelAttempt()
	}
	return handshaken, nil
}

// handshake opens one connection, sends the registration, and reads the
// control plane's confirmation: the part of a connection that proves an
// address works for this node. The stream it answers lives on a context
// derived from ctx, so ending ctx ends it.
func (c *Client) handshake(ctx context.Context, controlPlaneAddress string) (*handshakenStream, error) {
	// The membership is read before the connection, so a node without a
	// certificate stops with the join step instead of dialling.
	if _, err := c.settings.NodeIdentity.Load(); err != nil {
		return nil, fmt.Errorf("could not prepare the node's connection to the control plane at %s: %w", controlPlaneAddress, err)
	}
	dialer := grpctransport.ConnectionDialer(transport.ConnectionManagement, c.settings.NodeIdentity, c.settings.OutboundProxy)
	dialer.NetworkDial = c.settings.NetworkDial
	connection, err := grpc.NewClient(
		grpctransport.Target(controlPlaneAddress),
		append(dialer.DialOptions(),
			grpc.WithDefaultCallOptions(
				grpc.MaxCallRecvMsgSize(messageByteLimit),
				grpc.MaxCallSendMsgSize(messageByteLimit),
			),
		)...,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"could not prepare the node's connection to the control plane at %s: %w",
			controlPlaneAddress, err,
		)
	}

	// The stream and its delivery goroutine share one per-connection context,
	// so ending the connection ends both.
	connectionContext, cancelConnection := context.WithCancel(ctx)
	handshakeSucceeded := false
	defer func() {
		if !handshakeSucceeded {
			cancelConnection()
			_ = connection.Close()
		}
	}()

	// The registration deadline: the control plane confirms the registration
	// within registrationTimeout, or the attempt ends with that reason and the
	// connection loop goes on. Without it an attempt whose confirmation never
	// arrives holds the loop with nothing logged; the heartbeat starts only
	// once the registration is confirmed.
	var registrationTimedOut atomic.Bool
	registrationDeadline := time.AfterFunc(registrationTimeout, func() {
		registrationTimedOut.Store(true)
		cancelConnection()
	})
	defer registrationDeadline.Stop()
	timedOut := func(err error) error {
		if registrationTimedOut.Load() {
			return fmt.Errorf(
				"the control plane at %s did not confirm the node's registration within %s, so this inference "+
					"node ended the attempt and connects again: %w", controlPlaneAddress, registrationTimeout, err)
		}
		return err
	}

	stream, err := platformv1.NewInferenceManagementServiceClient(connection).Connect(connectionContext)
	if err != nil {
		return nil, duringSetup(fmt.Errorf(
			"could not open the node's connection to the control plane at %s: %w",
			controlPlaneAddress, err,
		))
	}

	registration := c.buildRegistrationMessage()
	// The registration is summarized into the rings like every message this
	// node sends — it is sent directly on the stream, so it is recorded at
	// the send.
	c.recordConnectionMessage(directionSent, outboundPayloadName(registration), proto.Size(registration))
	// io.EOF from Send means the control plane already ended the stream (a
	// refusal can arrive before the registration is written), and gRPC gives
	// the reason only to the next Recv: the code falls through to it, so a
	// removed node's refusal is read as one, not as a lost connection.
	if err := stream.Send(registration); err != nil && !errors.Is(err, io.EOF) {
		return nil, duringSetup(fmt.Errorf(
			"could not send the node's registration to the control plane at %s: %w",
			controlPlaneAddress, err,
		))
	}

	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf(
			"the control plane at %s closed the node's connection before confirming the registration",
			controlPlaneAddress,
		)
	}
	if err != nil {
		return nil, duringSetup(timedOut(fmt.Errorf(
			"could not receive the registration confirmation from the control plane at %s: %w",
			controlPlaneAddress, err,
		)))
	}
	if !registrationDeadline.Stop() {
		// The deadline fired as the confirmation arrived: the connection is
		// cancelled already, so this attempt ends like a missed deadline.
		return nil, duringSetup(timedOut(context.Canceled))
	}
	// The first message is recorded like every other: the rings summarize
	// what arrived, never its payload.
	c.recordConnectionMessage(directionReceived, payloadName(first), proto.Size(first))
	confirmation := first.GetHello()
	if confirmation == nil {
		return nil, fmt.Errorf(
			"the control plane at %s did not confirm the registration first (it sent %s)",
			controlPlaneAddress, payloadName(first),
		)
	}

	if err := c.store.RecordSuccessfulConnection(ctx, controlPlaneAddress); err != nil {
		return nil, fmt.Errorf(
			"could not record the successful connection to the control plane at %s: %w",
			controlPlaneAddress, err,
		)
	}
	handshakeSucceeded = true
	return &handshakenStream{
		address:           controlPlaneAddress,
		connection:        connection,
		stream:            stream,
		confirmation:      confirmation,
		connectionContext: connectionContext,
		cancelConnection:  cancelConnection,
	}, nil
}

// serve holds one handshaken stream until it ends: the sender, the
// handlers, the snapshot, telemetry, events, and the heartbeat, all on the
// stream's own context. throughRecovery says the address is on the recovery
// list; such a stream also runs the background attempt on the announced
// addresses (tryAnnouncedInBackground), which hands a stream it made over
// and ends this one.
func (c *Client) serve(ctx context.Context, handshaken *handshakenStream, throughRecovery bool) error {
	defer handshaken.abandon()
	controlPlaneAddress := handshaken.address
	stream := handshaken.stream
	confirmation := handshaken.confirmation
	connectionContext, cancelConnection := handshaken.connectionContext, handshaken.cancelConnection

	// One sender goroutine feeds the stream: grpc streams accept one Send at
	// a time, and the delivery, telemetry, and status goroutines all produce
	// into it. Every message sent is summarized into the rings on the way
	// out — never its payload. The flush state it maintains is what Stop
	// waits on before it ends this stream, and the graceful-end channel is
	// how Stop ends it: a half-close after every queued frame, so what the
	// drains queued is delivered before the stream ends.
	outbound := make(chan *platformv1.InferenceNodeMessage, 32)
	senderDone := make(chan struct{})
	flushState := newOutboundFlushState()
	endGracefully := make(chan struct{})
	var endGracefullyOnce sync.Once
	// streamEnded closes when the receive loop below stops reading: the
	// control plane ended its side (io.EOF, its answer to this node's
	// half-close) or the stream broke. Stop waits for it after the
	// half-close, so the cancel never overtakes END_STREAM on the wire.
	streamEnded := make(chan struct{})
	var streamEndedOnce sync.Once
	markStreamEnded := func() { streamEndedOnce.Do(func() { close(streamEnded) }) }
	go func() {
		defer close(senderDone)
		send := func(message *platformv1.InferenceNodeMessage) bool {
			flushState.begin()
			c.recordConnectionMessage(directionSent, outboundPayloadName(message), proto.Size(message))
			if err := stream.Send(message); err != nil {
				flushState.end()
				return false
			}
			flushState.end()
			return true
		}
		for {
			// What is queued goes out first, always: the frames keep
			// their order, and a graceful end arriving beside a message
			// sends the message before it ends the send side.
			select {
			case message, ok := <-outbound:
				if !ok {
					return
				}
				if !send(message) {
					return
				}
				continue
			default:
			}
			select {
			case message, ok := <-outbound:
				if !ok {
					return
				}
				if !send(message) {
					return
				}
			case <-endGracefully:
				// END_STREAM rides after every data frame this sender
				// put on the wire, so the control plane reads them all.
				// CloseSend only queues it; endActiveStreamGracefully
				// holds the cancel until the control plane's own end.
				_ = stream.CloseSend()
				return
			}
		}
	}()
	c.mu.Lock()
	c.flushOutbound = func(timeout time.Duration) bool {
		return flushState.flushed(outbound, timeout)
	}
	c.endActiveStreamGracefully = func() {
		endGracefullyOnce.Do(func() { close(endGracefully) })
		// Both waits share one bound: a sender stuck mid-Send or a control
		// plane that never ends its side must not hold the node's shutdown
		// open, and the flush above has already waited for the first.
		bound := time.NewTimer(transferDrainTimeout)
		defer bound.Stop()
		// The sender queued the half-close...
		select {
		case <-senderDone:
		case <-bound.C:
			return
		}
		// ...and CloseSend only queued END_STREAM on gRPC's control buffer.
		// A cancel reaching the transport before the frame is written drops
		// it and resets the stream instead, so the cancel waits for the
		// half-close's normal completion: the control plane ends its side
		// once it read the node's end, and the receive loop sees io.EOF.
		select {
		case <-streamEnded:
		case <-bound.C:
		}
	}
	c.mu.Unlock()

	// The sender and the graceful end above are in place before the
	// connection is reported connected: a Stop that follows the connected
	// status at once finds the half-close to run, never a bare cancel.
	c.setStatusConnected(controlPlaneAddress, confirmation)
	// This is the one place the control-plane machine is decided: the
	// inference API tunnel and the metrics writes move to the machine the
	// management stream connected through.
	if c.settings.ControlPlaneMachine != nil {
		c.settings.ControlPlaneMachine.Set(controlPlaneAddress, c.controlPlaneNodeIDOf(ctx, controlPlaneAddress))
	}
	c.clearRefusal()
	c.mu.Lock()
	c.connectedAt = time.Now()
	c.mu.Unlock()
	c.recordConnectionEvent(connectionEventConnected, controlPlaneAddress, "")
	// From here the connection is established: whatever ends it — a clean
	// stream end, a broken stream, a message this node could not accept —
	// is a disconnect in the rings, recorded on every exit path.
	defer c.recordConnectionEvent(connectionEventDisconnected, controlPlaneAddress, "")
	c.log.InfoContext(ctx, "connected to the control plane",
		"address", controlPlaneAddress,
		"inference_node_session_id", confirmation.GetInferenceNodeSessionId(),
		"inference_node_version", c.settings.Version,
		"control_plane_version", confirmation.GetControlPlaneVersion(),
	)
	if olderMajor(c.settings.Version, confirmation.GetControlPlaneVersion()) {
		c.log.WarnContext(ctx, updateRequiredLogMessage,
			"inference_node_version", c.settings.Version,
			"control_plane_version", confirmation.GetControlPlaneVersion())
	}

	// The delivery gate: the handlers below answer on this connection from
	// their own goroutines, and a send still in flight when the connection
	// ends must meet a gate, not a closed channel (see deliveryGate).
	gate := &deliveryGate{}
	gated := func(ctx context.Context, message *platformv1.InferenceNodeMessage) error {
		if err := gate.enter(); err != nil {
			return err
		}
		defer gate.leave()
		return sendNodeMessage(ctx, outbound, message)
	}
	// The console log producer sends from the reconciler's own goroutines,
	// on this connection, without a deadline of its own: the gate answers
	// for a connection that ended, and the queue's own bounded capacity
	// answers for one that is merely behind — a chunk refused here waits in
	// the producer's send window and is re-offered on the next flush, never
	// blocking the deployment it observes.
	c.mu.Lock()
	c.consoleLogSend = func(chunk *platformv1.ConsoleLogChunk) bool {
		if err := gate.enter(); err != nil {
			return false
		}
		defer gate.leave()
		message := &platformv1.InferenceNodeMessage{
			MessageId: uuid.NewString(),
			SentAt:    timestamppb.Now(),
			Payload: &platformv1.InferenceNodeMessage_ConsoleLogChunk{
				ConsoleLogChunk: chunk,
			},
		}
		select {
		case outbound <- message:
			return true
		default:
			return false
		}
	}
	c.mu.Unlock()

	// The model-storage channel rides this connection: attach its sender,
	// and fail every pending request when the connection ends.
	c.mu.Lock()
	channel := c.modelStorageChannel
	fileTransferHandler := c.fileTransferHandler
	computeDeviceProcessHandler := c.computeDeviceProcessHandler
	c.mu.Unlock()
	if channel != nil {
		channel.Attach(func(ctx context.Context, request *platformv1.ModelStorageRequest) error {
			message := &platformv1.InferenceNodeMessage{
				MessageId: uuid.NewString(),
				SentAt:    timestamppb.Now(),
				Payload:   &platformv1.InferenceNodeMessage_ModelStorageRequest{ModelStorageRequest: request},
			}
			return gated(ctx, message)
		})
	}
	defer func() {
		if channel != nil {
			channel.FailAll("the node's connection to the control plane ended")
			channel.Detach()
		}
	}()

	// The dispatch-only handlers ride this connection too, beside the
	// model-storage channel: the transfer client answers on this
	// connection's outbound queue and dials the address this connection
	// dialled, and the compute-device command handler answers on the same
	// queue. The teardown order at connection end is the reverse — the
	// compute-device commands drain and detach, then the transfers detach,
	// cancelling what is in flight — inside closeConnection, before the
	// outbound channel closes.
	if fileTransferHandler != nil {
		fileTransferHandler.Attach(gated, controlPlaneAddress)
	}
	if computeDeviceProcessHandler != nil {
		computeDeviceProcessHandler.Attach(gated)
	}

	var producers sync.WaitGroup
	perConnection := &connectionState{outbound: outbound, context: connectionContext, commands: &producers}
	perConnection.deliver = func(ctx context.Context, message *platformv1.InferenceNodeMessage) error {
		if err := gate.enter(); err != nil {
			return err
		}
		defer gate.leave()
		select {
		case outbound <- message:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", errEventStreamEnded, ctx.Err())
		case <-connectionContext.Done():
			return fmt.Errorf("%w: %w", errEventStreamEnded, connectionContext.Err())
		}
	}
	// Hardware identity does not change during a connection: probe it once
	// here, persist it, and let every snapshot on this connection reuse it.
	if c.nodeData != nil {
		inventory, inventoryErr := c.nodeData.HardwareInventory(connectionContext)
		if inventoryErr != nil {
			c.log.ErrorContext(ctx,
				"could not collect this inference node's hardware inventory for the snapshot",
				"error", inventoryErr.Error())
		} else {
			perConnection.inventory = inventory
			observation, observeErr := c.observeWorkloads(connectionContext)
			if observeErr != nil {
				c.log.ErrorContext(ctx,
					"could not observe this inference node's workloads for the initial snapshot",
					"error", observeErr.Error())
			}
			c.sendOrDrop(connectionContext, outbound, c.buildSnapshotMessage(inventory, observation))
		}
	}

	producers.Add(1)
	go func() {
		defer producers.Done()
		c.deliverNodeEvents(connectionContext, outbound, nodeevents.CursorsFromControlHello(confirmation))
	}()
	if c.nodeData != nil {
		producers.Add(1)
		go func() {
			defer producers.Done()
			c.sendTelemetry(connectionContext, outbound)
		}()
		producers.Add(1)
		go func() {
			defer producers.Done()
			c.sendStatusChanges(connectionContext, outbound)
		}()
	}
	// The workload progress reporting runs whenever a workload observer is
	// attached, even without node data: it is what turns applied workloads
	// into control-plane-visible state.
	c.mu.Lock()
	workloadObserver := c.workloadObserver
	c.mu.Unlock()
	if workloadObserver != nil {
		producers.Add(1)
		go func() {
			defer producers.Done()
			c.sendObservedProgress(connectionContext, outbound, perConnection.inventory)
		}()
	}
	// The inference node certificate renews itself on this connection: at
	// two-thirds of its lifetime, when the trust bundle carries a root that
	// did not sign it, and when it names another node than the one this
	// node runs as (an adopted identity).
	producers.Add(1)
	go func() {
		defer producers.Done()
		c.renewCertificateWhenDue(connectionContext, gated)
	}()

	// The heartbeat: this node's ManagementStreamHeartbeat every interval,
	// and the end of the stream once the control plane sent nothing for
	// heartbeat.Misses intervals. Its silence verdict is kept so the stream
	// ends with that reason, not with the cancellation it causes.
	liveness := heartbeat.NewMonitor(heartbeatInterval)
	var peerSilence atomic.Pointer[heartbeat.PeerSilentError]
	producers.Add(1)
	go func() {
		defer producers.Done()
		err := liveness.Run(connectionContext, func(ctx context.Context, sequence uint64) error {
			return sendNodeMessage(ctx, outbound, &platformv1.InferenceNodeMessage{
				MessageId: uuid.NewString(),
				SentAt:    timestamppb.Now(),
				Payload: &platformv1.InferenceNodeMessage_ManagementStreamHeartbeat{
					ManagementStreamHeartbeat: &platformv1.ManagementStreamHeartbeat{Sequence: sequence},
				},
			})
		})
		var silent *heartbeat.PeerSilentError
		if errors.As(err, &silent) {
			peerSilence.Store(silent)
			cancelConnection()
		}
	}()

	if throughRecovery {
		producers.Add(1)
		go func() {
			defer producers.Done()
			c.tryAnnouncedInBackground(ctx, connectionContext, cancelConnection)
		}()
	} else {
		producers.Add(1)
		go func() {
			defer producers.Done()
			c.checkAnnouncedReachability(ctx, connectionContext, controlPlaneAddress, cancelConnection)
		}()
	}

	// The receive loop only reads and hands off (dispatch.go): the ordered
	// handler and the heartbeat's acknowledgements run on their own
	// goroutines, so nothing a message asks for delays the next read, and the
	// control plane's heartbeats are noted the moment they arrive.
	ordered := newOrderedQueue()
	var handlingFailure atomic.Pointer[error]
	go c.orderedHandler(ctx, connectionContext, ordered, perConnection, &handlingFailure, cancelConnection)
	acknowledged := newAcknowledgements()
	go acknowledged.run(ctx, connectionContext, c)

	defer markStreamEnded()
	for {
		message, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			markStreamEnded()
			break
		}
		if err != nil {
			markStreamEnded()
			if failure := handlingFailure.Load(); failure != nil {
				// The ordered handler could not accept a message and ended the
				// connection: its reason is the connection's end.
				c.closeConnection(&producers, outbound, senderDone, cancelConnection, gate)
				if errors.Is(*failure, ErrIdentityAdopted) {
					c.setStatusDisconnected()
					return *failure
				}
				return fmt.Errorf(
					"the control plane at %s sent a message this node could not accept: %w",
					controlPlaneAddress, *failure,
				)
			}
			if silent := peerSilence.Load(); silent != nil {
				err = fmt.Errorf(
					"the control plane at %s stopped answering for %s, so this inference node ended its "+
						"connection and connects again (%w)",
					controlPlaneAddress, silent.SilenceText(), silent,
				)
			} else {
				err = fmt.Errorf(
					"the node's connection to the control plane at %s broke: %w",
					controlPlaneAddress, err,
				)
			}
			c.closeConnection(&producers, outbound, senderDone, cancelConnection, gate)
			return err
		}
		liveness.Received()
		// Every received message is summarized into the rings before it is
		// handled.
		c.recordConnectionMessage(directionReceived, payloadName(message), proto.Size(message))
		if heartbeat := message.GetManagementStreamHeartbeat(); heartbeat != nil {
			// The control plane's liveness signal, noted above, and its word
			// on the events it holds, written off this loop.
			acknowledged.offer(heartbeat)
			continue
		}
		if handledInOrder(message) {
			ordered.push(message)
			continue
		}
		// One wrapper around the handling of every message: the error still
		// propagates and still ends the connection; only a report is added.
		if err := c.captureMessageHandling(ctx, message, perConnection); err != nil {
			if errors.Is(err, ErrIdentityAdopted) {
				// The adoption persisted a new identity; this stream's
				// registration no longer names this machine, so it ends here
				// and the loop above stops instead of retrying.
				c.closeConnection(&producers, outbound, senderDone, cancelConnection, gate)
				c.setStatusDisconnected()
				return err
			}
			err = fmt.Errorf(
				"the control plane at %s sent a message this node could not accept: %w",
				controlPlaneAddress, err,
			)
			c.closeConnection(&producers, outbound, senderDone, cancelConnection, gate)
			return err
		}
	}

	c.closeConnection(&producers, outbound, senderDone, cancelConnection, gate)
	c.setStatusDisconnected()
	if failure := handlingFailure.Load(); failure != nil {
		// The control plane ended its side in the moment the ordered handler
		// failed: the failure is still the connection's end.
		if errors.Is(*failure, ErrIdentityAdopted) {
			return *failure
		}
		return fmt.Errorf("the control plane at %s sent a message this node could not accept: %w",
			controlPlaneAddress, *failure)
	}
	c.log.InfoContext(ctx, "the node's connection to the control plane ended", "address", controlPlaneAddress)
	return nil
}

// closeConnection winds one connection down in order: cancel the
// producers and wait for them; give the compute-device commands their
// bounded moment to finish and detach both dispatch handlers — the
// compute-device handler first so its results still have the queue, then
// the transfer client, cancelling what is in flight; close the delivery
// gate so no handler send can race onto the channel; close the outbound
// channel so the sender drains and exits; then wait for the sender.
func (c *Client) closeConnection(
	producers *sync.WaitGroup,
	outbound chan *platformv1.InferenceNodeMessage,
	senderDone chan struct{},
	cancelConnection context.CancelFunc,
	gate *deliveryGate,
) {
	cancelConnection()
	producers.Wait()
	c.mu.Lock()
	computeDeviceProcessHandler := c.computeDeviceProcessHandler
	fileTransferHandler := c.fileTransferHandler
	c.flushOutbound = nil
	c.endActiveStreamGracefully = nil
	c.consoleLogSend = nil
	c.mu.Unlock()
	if computeDeviceProcessHandler != nil {
		computeDeviceProcessHandler.Drain(commandDrainTimeout)
		computeDeviceProcessHandler.Detach()
	}
	if fileTransferHandler != nil {
		fileTransferHandler.Detach()
	}
	gate.closeAndWait()
	close(outbound)
	<-senderDone
}

// connectionErrorClassName is the error's type as the rings' connection
// detail names it — the same rule errorreports.ExceptionClassName
// implements; spelled here because this package imports nothing of the
// error-reports package.
func connectionErrorClassName(err error) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
}

// sendOrDrop puts one message on the outbound channel unless the connection
// is already ending; a dropped status message is retried by its own loop.
func (c *Client) sendOrDrop(
	ctx context.Context,
	outbound chan *platformv1.InferenceNodeMessage,
	message *platformv1.InferenceNodeMessage,
) {
	select {
	case outbound <- message:
	case <-ctx.Done():
	}
}

// handleControlPlaneMessage stores what this phase stores and dispatches
// the rest: topology is stored (newer revisions only), desired state is
// validated, persisted, acknowledged, and applied, snapshots are answered
// from this connection's inventory, model-storage responses are dispatched
// to the waiting caller by request id, file-transfer requests go to the
// transfer client, and compute-device process commands go to the command
// handler — each named and logged rather than silently dropped when its
// handler is not attached.
func (c *Client) handleControlPlaneMessage(
	ctx context.Context,
	message *platformv1.ControlPlaneMessage,
	perConnection *connectionState,
) error {
	// The dispatch-only handlers (file transfer, compute-device process
	// commands) are read once per message; their per-connection attach
	// happens in the connection loop, where the outbound queue lives.
	c.mu.Lock()
	fileTransferHandler := c.fileTransferHandler
	computeDeviceProcessHandler := c.computeDeviceProcessHandler
	consoleLogFollowHandler := c.consoleLogFollowHandler
	cachedFileSetDirectoryChanger := c.cachedFileSetDirectoryChanger
	untrackedDirectoryRemover := c.untrackedDirectoryRemover
	lifecycleManagerRestarter := c.lifecycleManagerRestarter
	containerInspector := c.containerInspector
	hostLogReader := c.hostLogReader
	replicaJobHandler := c.replicaJobHandler
	maintenanceHandler := c.maintenanceHandler
	c.mu.Unlock()
	switch which := message.GetPayload().(type) {
	case *platformv1.ControlPlaneMessage_Topology:
		c.countMessage(func(status *Status) { status.ReceivedTopologyMessages++ })
		updated, err := c.store.StoreControlPlaneTopology(ctx, message.GetTopology())
		if errors.Is(err, state.ErrTopologyHasNoEnabledEndpoint) {
			// A control plane whose address for inference nodes is not stored yet
			// announces none; the node keeps the addresses it has, and the stream
			// that carried it stays up.
			c.log.InfoContext(ctx, "the control plane announced no address for inference nodes yet; keeping the addresses this node has",
				"topology_revision", message.GetTopology().GetTopologyRevision())
			return nil
		}
		if err != nil {
			return err
		}
		if updated {
			c.log.InfoContext(ctx, "stored control-plane topology",
				"topology_revision", message.GetTopology().GetTopologyRevision())
			// The topology may name the machine of the address this stream runs
			// through for the first time (a node that joined through an install
			// address), or a new one: the connections that follow the stream dial
			// the machine it names now.
			if c.settings.ControlPlaneMachine != nil {
				if address := c.settings.ControlPlaneMachine.Address(); address != "" {
					c.settings.ControlPlaneMachine.Set(address, c.controlPlaneNodeIDOf(ctx, address))
				}
			}
		} else {
			c.log.DebugContext(ctx, "ignored an older control-plane topology",
				"topology_revision", message.GetTopology().GetTopologyRevision())
		}
	case *platformv1.ControlPlaneMessage_DesiredState:
		c.countMessage(func(status *Status) { status.ReceivedDesiredStateMessages++ })
		if err := c.handleDesiredState(ctx, message.GetDesiredState(), perConnection); err != nil {
			return err
		}
	case *platformv1.ControlPlaneMessage_SnapshotRequest:
		c.countMessage(func(status *Status) { status.ReceivedSnapshotRequests++ })
		c.log.InfoContext(ctx, "the control plane requested a snapshot",
			"request_id", message.GetSnapshotRequest().GetRequestId(),
			"reason", message.GetSnapshotRequest().GetReason())
		if perConnection.inventory != nil {
			observation, observeErr := c.observeWorkloads(ctx)
			if observeErr != nil {
				c.log.ErrorContext(ctx,
					"could not observe this inference node's workloads for the requested snapshot",
					"error", observeErr.Error())
			}
			perConnection.send(ctx, c.buildSnapshotMessage(perConnection.inventory, observation))
		} else {
			c.log.WarnContext(ctx,
				"could not answer the snapshot request: this connection has no hardware inventory")
		}
	case *platformv1.ControlPlaneMessage_AdoptIdentity:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		return c.handleAdoptIdentity(ctx, which.AdoptIdentity)
	case *platformv1.ControlPlaneMessage_ModelStorageResponse:
		// The response is dispatched to the waiting caller by request id.
		// Only the request id is logged: the response may carry a signed URL.
		response := message.GetModelStorageResponse()
		c.log.DebugContext(ctx, "received a model-storage response",
			"request_id", response.GetRequestId())
		c.mu.Lock()
		channel := c.modelStorageChannel
		c.mu.Unlock()
		if channel != nil {
			channel.Dispatch(response)
		}
	case *platformv1.ControlPlaneMessage_FileTransferRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		request := which.FileTransferRequest
		c.log.InfoContext(ctx, "the control plane asked for a file transfer",
			"resource_name", request.GetResourceName(),
			"file_transfer_id", request.GetFileTransferId())
		if fileTransferHandler == nil {
			// The refusal names the transfer it is refusing: the control
			// plane's deadline closes it either way, and an operator reading
			// this log must be able to name which one went unanswered.
			c.log.WarnContext(ctx,
				"ignoring the file transfer: this inference node runs without a "+
					"file transfer client, so nothing was uploaded",
				"file_transfer_id", request.GetFileTransferId())
			return nil
		}
		fileTransferHandler.HandleFileTransferRequest(ctx, request)
		return nil
	case *platformv1.ControlPlaneMessage_ComputeDeviceProcessRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		if computeDeviceProcessHandler == nil {
			c.log.WarnContext(ctx,
				"ignoring the compute-device process inspection: this inference node "+
					"runs without a compute-device process handler, so nothing was observed",
				"request_id", which.ComputeDeviceProcessRequest.GetRequestId())
			return nil
		}
		computeDeviceProcessHandler.HandleInspection(which.ComputeDeviceProcessRequest)
		return nil
	case *platformv1.ControlPlaneMessage_TerminateComputeDeviceProcessRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		if computeDeviceProcessHandler == nil {
			c.log.WarnContext(ctx,
				"ignoring the compute-device process termination: this inference node "+
					"runs without a compute-device process handler, so nothing was signalled",
				"request_id", which.TerminateComputeDeviceProcessRequest.GetRequestId())
			return nil
		}
		computeDeviceProcessHandler.HandleTermination(which.TerminateComputeDeviceProcessRequest)
		return nil
	case *platformv1.ControlPlaneMessage_ConsoleLogFollowRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		if consoleLogFollowHandler == nil {
			c.log.WarnContext(ctx,
				"ignoring the console log follow request: this inference node runs without a "+
					"console log follow handler, so nothing is followed",
				"console_log_stream_id", which.ConsoleLogFollowRequest.GetConsoleLogStreamId())
			return nil
		}
		consoleLogFollowHandler.HandleConsoleLogFollowRequest(which.ConsoleLogFollowRequest)
		return nil
	case *platformv1.ControlPlaneMessage_ConsoleLogFollowStop:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		if consoleLogFollowHandler == nil {
			c.log.WarnContext(ctx,
				"ignoring the console log follow stop: this inference node runs without a "+
					"console log follow handler, so nothing was being followed",
				"console_log_stream_id", which.ConsoleLogFollowStop.GetConsoleLogStreamId())
			return nil
		}
		consoleLogFollowHandler.HandleConsoleLogFollowStop(which.ConsoleLogFollowStop)
		return nil
	case *platformv1.ControlPlaneMessage_ChangeCachedFileSetDirectoryRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.handleChangeCachedFileSetDirectory(ctx, which.ChangeCachedFileSetDirectoryRequest, cachedFileSetDirectoryChanger, perConnection)
		return nil
	case *platformv1.ControlPlaneMessage_RemoveUntrackedCachedFilesetDirectoryRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.handleRemoveUntrackedCachedFilesetDirectory(ctx, which.RemoveUntrackedCachedFilesetDirectoryRequest, untrackedDirectoryRemover, perConnection)
		return nil
	case *platformv1.ControlPlaneMessage_RestartLifecycleManagerRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.handleRestartLifecycleManager(ctx, which.RestartLifecycleManagerRequest, lifecycleManagerRestarter, perConnection)
		return nil
	case *platformv1.ControlPlaneMessage_ContainerInspectRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.handleContainerInspect(ctx, which.ContainerInspectRequest, containerInspector, perConnection)
		return nil
	case *platformv1.ControlPlaneMessage_HostLogReadRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.handleHostLogRead(ctx, which.HostLogReadRequest, hostLogReader, perConnection)
		return nil
	case *platformv1.ControlPlaneMessage_InferenceServiceReplicaJobRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.handleReplicaJob(ctx, which.InferenceServiceReplicaJobRequest, replicaJobHandler, perConnection)
		return nil
	case *platformv1.ControlPlaneMessage_MaintenanceRequest:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.handleMaintenance(ctx, which.MaintenanceRequest, maintenanceHandler, perConnection)
		return nil
	case *platformv1.ControlPlaneMessage_InferenceNodeCertificateIssued:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.handleCertificateIssued(ctx, which.InferenceNodeCertificateIssued)
		return nil
	case *platformv1.ControlPlaneMessage_ManagementStreamHeartbeat:
		// The control plane's liveness signal, which the receive loop noted
		// already, and its word on the events it holds.
		c.acknowledgeStoredEvents(ctx, which.ManagementStreamHeartbeat)
		return nil
	default:
		c.countMessage(func(status *Status) { status.ReceivedOtherMessages++ })
		c.log.InfoContext(ctx,
			"ignoring a control-plane message the Go implementation does not handle yet",
			"message_type", payloadName(message),
		)
	}
	return nil
}

// handleDesiredState persists, acknowledges, and applies one desired
// state: REJECTED when the revision is stale; ACCEPTED after persistence; then the workload
// reconcilers run and a RECONCILING result with one ResourceResult per
// resource follows immediately. APPLIED arrives from the progress loop,
// exactly once, when every resource is READY. The first desired state of
// every connection is authoritative, whatever revision this node remembered.
func (c *Client) handleDesiredState(
	ctx context.Context,
	desiredState *platformv1.DesiredState,
	perConnection *connectionState,
) error {
	if desiredState.GetInferenceNodeId() != c.settings.InferenceNodeID {
		return fmt.Errorf(
			"the control plane sent desired state for inference node %q, but this node is %q",
			desiredState.GetInferenceNodeId(), c.settings.InferenceNodeID,
		)
	}
	if desiredState.GetLifecycleManagerReleaseOnly() {
		c.handleSoftwareUpdatePinOnly(ctx, desiredState)
		return nil
	}
	revision := desiredState.GetDesiredStateRevision()
	stored, err := c.store.StoreDesiredState(ctx, desiredState, !perConnection.seenDesiredState)
	if err != nil {
		return err
	}
	perConnection.seenDesiredState = true
	if !stored {
		staleMessage := fmt.Sprintf(
			"Desired state revision %d is older than the last accepted revision on this inference node",
			revision)
		c.log.WarnContext(ctx, "rejected a stale desired-state revision",
			"desired_state_revision", revision)
		perConnection.send(ctx, desiredStateResultMessage(
			revision, platformv1.ApplyState_APPLY_STATE_REJECTED,
			withError(&platformv1.ErrorDetail{
				Code:      "stale-desired-state-revision",
				Message:   staleMessage,
				Retryable: false,
			}),
		))
		c.recordRejectedDesiredState(ctx, revision, "stale-desired-state-revision", staleMessage)
		return nil
	}
	c.log.InfoContext(ctx, "persisted desired state", "desired_state_revision", revision)
	c.applyTrustBundle(ctx, desiredState.GetConnections().GetTrustBundlePem())
	perConnection.send(ctx, desiredStateResultMessage(
		revision, platformv1.ApplyState_APPLY_STATE_ACCEPTED))

	// The workload reconcilers follow the accepted state; a reconciler's
	// failure rides the RECONCILING result with its complete reason and the
	// progress loop keeps reporting resource state.
	c.mu.Lock()
	observer := c.desiredStateObserver
	c.mu.Unlock()
	var applyErr *ApplyError
	if observer != nil {
		applyErr = observer(ctx, desiredState)
	}

	// The order the results mean is ACCEPTED, RECONCILING, APPLIED. While this
	// revision is observed, the progress loop reports no revision: not the one
	// it replaces (the observation describes the new workloads), and not this
	// one, whose RECONCILING is not queued yet. Made reportable before its
	// RECONCILING result, a tick running while the observation below was slow
	// queued APPLIED first, and the control plane read the revision going
	// backwards.
	c.suspendReconciling()
	observation, observeErr := c.observeWorkloads(ctx)
	if observeErr != nil {
		c.log.ErrorContext(ctx,
			"could not observe this inference node's workloads for the desired-state result",
			"desired_state_revision", revision, "error", observeErr.Error())
	}
	perConnection.send(ctx, desiredStateResultMessage(
		revision, platformv1.ApplyState_APPLY_STATE_RECONCILING,
		withResources(resourceResultsOf(observation)...),
		withError(errorDetailOf(applyErr)),
	))
	// RECONCILING is queued: from now on the progress loop may report this
	// revision, and an APPLIED it reports can only follow. A new revision
	// replaces whatever the previous one was still reconciling; its failures
	// are reported afresh even when identical.
	c.beginReconciling(revision)
	return nil
}

// recordRejectedDesiredState durably records one rejected desired-state
// attempt: a desired state this node
// refused is a handled failure an operator must see — the node stays on its
// previous revision until the control plane sends another, so the refusal
// is recorded with the same code and message the result carries, naming
// this node and the rejected revision. The record is one error report: the
// writer persists it node-side (the error_reports row carries the error
// detail, the involved revision, and when it happened) and appends it to
// the durable outbox, so it is queryable on this node and reaches the
// control plane. Without a recorder attached — a client built without the
// error-report machinery — the rejection is still answered on the wire and
// logged in full; the recorder itself never fails into this loop.
func (c *Client) recordRejectedDesiredState(
	ctx context.Context, revision uint64, code, message string,
) {
	c.mu.Lock()
	recorder := c.reconciliationFailureRecorder
	c.mu.Unlock()
	if recorder == nil {
		return
	}
	recorder(ctx, ReconciliationFailure{
		Domain:    domainInferenceNodes,
		Operation: "apply desired state",
		Code:      code,
		Message:   message,
		Retryable: false,
		InvolvedObjectIDs: map[string]string{
			"inference_node_id":      c.settings.InferenceNodeID,
			"desired_state_revision": fmt.Sprintf("%d", revision),
		},
	})
}

// deliverNodeEvents sends this node's durable events, replaying what the
// control plane missed, one independent stream per payload kind, and never
// ends on an error: a failure here would silence the node's event streams,
// so it is retried with a growing delay. Only the stream itself ending
// stops it.
//
// What the operator hears is one line and one error report per failure,
// never one per retry: the start (the complete reason), a reminder at most
// every fifteen minutes with the count of failed rounds, and the recovery.
// An event that can never be delivered is set aside with one error report
// of its own, and its stream carries on.
//
// The loops are the unified ones from internal/sequenceddelivery (the audit
// ledger delivers through the same machinery): the replay-once-then-
// incremental shape, the send high-water mark clamped to the highest
// appended sequence, and the never-acknowledge rule — what this connection
// has sent is not what the control plane stored, so the durable cursors
// move only when the control plane states them: in the handshake, and in
// its heartbeats (acknowledgeStoredEvents).
func (c *Client) deliverNodeEvents(
	ctx context.Context,
	outbound chan *platformv1.InferenceNodeMessage,
	cursors nodeevents.Cursors,
) {
	c.outbox.DeliverEvents(ctx, cursors,
		func(ctx context.Context, event *platformv1.NodeEvent) error {
			return sendNodeEvent(ctx, outbound, event)
		},
		nodeevents.DeliveryHooks{
			OnFailureStarted: func(ctx context.Context, payloadKind string, err error) {
				c.log.ErrorContext(ctx,
					"could not deliver this inference node's events to the control plane; retrying "+
						"with a growing delay, and logging again only if the reason changes, every "+
						"fifteen minutes while it lasts, and when it clears",
					"payload_kind", payloadKind, "error", err.Error())
				c.recordDeliveryFailure(ctx, err)
			},
			OnStillFailing: func(ctx context.Context, payloadKind string, err error, failedRounds int, failingFor time.Duration) {
				c.log.ErrorContext(ctx,
					"still could not deliver this inference node's events to the control plane",
					"payload_kind", payloadKind, "error", err.Error(),
					"failed_rounds", failedRounds, "failing_for", failingFor.Round(time.Second).String())
			},
			OnRecovered: func(ctx context.Context, payloadKind string, failedRounds int, failedFor time.Duration) {
				c.log.InfoContext(ctx,
					"delivering this inference node's events to the control plane again",
					"payload_kind", payloadKind,
					"failed_rounds", failedRounds, "failed_for", failedFor.Round(time.Second).String())
			},
			OnSetAside: func(ctx context.Context, payloadKind string, eventSequence int64, reason error) {
				c.log.ErrorContext(ctx,
					"set aside an event this inference node can never deliver; the events behind it "+
						"carry on, and the event stays in the node's database for inspection",
					"payload_kind", payloadKind, "event_sequence", eventSequence, "error", reason.Error())
				c.recordSetAsideEvent(ctx, payloadKind, eventSequence, reason)
			},
			RetryDelay:           deliveryRetry,
			MaxRetryDelay:        deliveryRetryMax,
			StillFailingReminder: deliveryStillFailingReminder,
		})
}

func sendNodeEvent(
	ctx context.Context,
	outbound chan *platformv1.InferenceNodeMessage,
	event *platformv1.NodeEvent,
) error {
	message := &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload:   &platformv1.InferenceNodeMessage_Event{Event: event},
	}
	select {
	case outbound <- message:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errEventStreamEnded, ctx.Err())
	}
}

// buildRegistrationMessage builds the node's registration (NodeHello).
// The capabilities are what
// SetNodeCapabilities attached — built by BuildNodeCapabilities from the
// real Docker runtime probe and the operator's EXECUTION_CLASS pin, so a
// node whose probe passed registers the container class with the daemon's
// own version; a client that never attached any registers the
// nil-probe default: direct-process with the probe-did-not-run reason. The
// revisions come from the persisted desired state: what this node remembers
// is what it observed and last accepted.
func (c *Client) buildRegistrationMessage() *platformv1.InferenceNodeMessage {
	desiredStateRevision := c.desiredStateRevision.Load()
	c.mu.Lock()
	capabilities := c.nodeCapabilities
	c.mu.Unlock()
	if capabilities == nil {
		capabilities = BuildNodeCapabilities(c.settings.DisplayName, nil, "", nil, nil)
	}
	return &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_Hello{Hello: &platformv1.NodeHello{
			InferenceNodeId:             c.settings.InferenceNodeID,
			BootId:                      c.settings.BootID,
			LifecycleManagerVersion:     c.settings.Version,
			ObservedStateRevision:       desiredStateRevision,
			AppliedDesiredStateRevision: desiredStateRevision,
			Capabilities:                capabilities,
		}},
	}
}

// sendTelemetry sends one telemetry message per interval: the sequence
// starts at zero on every connection, a failed
// collection sends nothing and does not advance the sequence, and every
// message that is about to be sent reaches the metrics observer first.
func (c *Client) sendTelemetry(
	ctx context.Context,
	outbound chan *platformv1.InferenceNodeMessage,
) {
	interval := c.settings.TelemetryIntervalSeconds
	if interval <= 0 {
		interval = 3
	}
	sequence := uint64(0)
	for {
		telemetry, err := c.nodeData.CollectTelemetry(ctx)
		if err != nil {
			c.log.ErrorContext(ctx, "could not collect this inference node's telemetry",
				"error", err.Error())
			select {
			case <-time.After(time.Duration(interval * float64(time.Second))):
				continue
			case <-ctx.Done():
				return
			}
		}
		telemetry.InferenceNodeId = c.settings.InferenceNodeID
		telemetry.TelemetrySequence = sequence
		telemetry.ObservedAt = timestamppb.Now()
		sequence++
		c.mu.Lock()
		observer := c.onTelemetry
		c.mu.Unlock()
		if observer != nil {
			observer(telemetry)
		}
		if err := sendNodeMessage(ctx, outbound, &platformv1.InferenceNodeMessage{
			MessageId: uuid.NewString(),
			SentAt:    telemetry.GetObservedAt(),
			Payload:   &platformv1.InferenceNodeMessage_Telemetry{Telemetry: telemetry},
		}); err != nil {
			return
		}
		select {
		case <-time.After(time.Duration(interval * float64(time.Second))):
		case <-ctx.Done():
			return
		}
	}
}

// sendStatusChanges watches the connection statuses and reports every change
// as a node event on the connection branch, on a quarter-second poll.
func (c *Client) sendStatusChanges(
	ctx context.Context,
	outbound chan *platformv1.InferenceNodeMessage,
) {
	var previous []*platformv1.ConnectionStatus
	firstRound := true
	for {
		current := c.nodeData.ConnectionStatuses()
		if !firstRound && !equalConnectionStatuses(previous, current) {
			for index, status := range current {
				previousStatus := connectionStatusByKind(previous, status.GetKind())
				if previousStatus != nil && proto.Equal(previousStatus, status) {
					continue
				}
				event := &platformv1.NodeEvent{
					EventId:               uuid.NewString(),
					ObservedStateRevision: c.desiredStateRevision.Load(),
					OccurredAt:            timestamppb.Now(),
					Payload:               &platformv1.NodeEvent_Connection{Connection: status},
				}
				_ = index
				if err := sendNodeEvent(ctx, outbound, event); err != nil {
					return
				}
			}
		}
		previous = current
		firstRound = false
		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return
		}
	}
}

func connectionStatusByKind(statuses []*platformv1.ConnectionStatus, kind platformv1.ConnectionKind) *platformv1.ConnectionStatus {
	for _, status := range statuses {
		if status.GetKind() == kind {
			return status
		}
	}
	return nil
}

func equalConnectionStatuses(left, right []*platformv1.ConnectionStatus) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if !proto.Equal(left[index], right[index]) {
			return false
		}
	}
	return true
}

// handleAdoptIdentity persists a previous registration's identity in place of
// this node's minted one, after the fingerprint matched this machine to a dead
// registration and an operator confirmed. This is the one message that rewrites
// who a machine is, so the acceptance rules are strict, and every refusal is
// loud -- the complete reason in the log, both ids named, the proposal on the
// control plane staying unfulfilled (no reconnect ever names the adopted id).
//
// The configured-identity refusal is the operator's own decision standing: a
// node installed with INFERENCE_NODE_ID chose its identity deliberately, and
// the fingerprint never overrides a deliberate choice. The once-per-process
// refusal is a control-plane defect: the adoption already happened, a second
// message names a stream that no longer exists.
func (c *Client) handleAdoptIdentity(ctx context.Context, adopt *platformv1.AdoptIdentity) error {
	adoptedInferenceNodeID := adopt.GetInferenceNodeId()
	currentInferenceNodeID := c.settings.InferenceNodeID
	c.log.InfoContext(ctx,
		"the control plane asked this inference node to re-adopt a previous identity",
		"current_inference_node_id", currentInferenceNodeID,
		"adopted_inference_node_id", adoptedInferenceNodeID)
	if c.settings.IdentityWasConfigured {
		c.log.ErrorContext(ctx,
			"refusing to adopt the identity "+adoptedInferenceNodeID+
				": this inference node's identity was configured (INFERENCE_NODE_ID) at install "+
				"time, an operator's deliberate decision the hardware fingerprint never overrides")
		return nil
	}
	c.mu.Lock()
	alreadyAdopted := c.identityAdopted
	c.mu.Unlock()
	if alreadyAdopted {
		c.log.ErrorContext(ctx,
			"refusing to adopt the identity "+adoptedInferenceNodeID+
				": this process already adopted an identity, so a second adoption message is a "+
				"control-plane defect")
		return nil
	}
	if _, parseErr := uuid.Parse(adoptedInferenceNodeID); parseErr != nil {
		c.log.ErrorContext(ctx,
			"refusing to adopt the identity "+adoptedInferenceNodeID+
				": the adoption message names a value that is not a UUID",
			"current_inference_node_id", currentInferenceNodeID,
			"reason", parseErr.Error(),
		)
		return nil
	}
	if adoptedInferenceNodeID == "" || adoptedInferenceNodeID == currentInferenceNodeID {
		c.log.ErrorContext(ctx,
			"refusing to adopt an identity adoption message that names no other identity",
			"current_inference_node_id", currentInferenceNodeID,
			"adopted_inference_node_id", adoptedInferenceNodeID,
		)
		return nil
	}
	if err := c.store.AdoptIdentity(ctx, currentInferenceNodeID, adoptedInferenceNodeID); err != nil {
		return fmt.Errorf(
			"could not adopt the inference node identity %s in place of %s: %w",
			adoptedInferenceNodeID, currentInferenceNodeID, err,
		)
	}
	c.mu.Lock()
	c.identityAdopted = true
	c.mu.Unlock()
	c.log.InfoContext(ctx,
		"adopted a previous inference node identity; this node stops so the service manager "+
			"starts it again, and it registers with the adopted identity",
		"current_inference_node_id", currentInferenceNodeID,
		"adopted_inference_node_id", adoptedInferenceNodeID)
	return ErrIdentityAdopted
}

// buildSnapshotMessage builds the node snapshot: identity,
// revisions, connection statuses, the hardware inventory, the data
// directories, and the workload observations — model weight directories,
// model images, transfers, and inference service replicas.
func (c *Client) buildSnapshotMessage(inventory *platformv1.NodeHardwareInventory, observation WorkloadObservation) *platformv1.InferenceNodeMessage {
	revision := c.desiredStateRevision.Load()
	snapshot := &platformv1.NodeSnapshot{
		SnapshotId:                  uuid.NewString(),
		InferenceNodeId:             c.settings.InferenceNodeID,
		BootId:                      c.settings.BootID,
		ObservedStateRevision:       revision,
		AppliedDesiredStateRevision: revision,
		ObservedAt:                  timestamppb.Now(),
		HardwareInventory:           inventory,
		ModelWeights:                observation.ModelWeights,
		CachedFileSets:              observation.CachedFileSets,
		ModelImages:                 observation.ModelImages,
		DiskUse:                     observation.DiskUse,
		Transfers:                   observation.Transfers,
		InferenceServiceReplicas:    observation.Replicas,
		Storage:                     observation.Storage,
		HeldDeploymentPlanDigests:   observation.HeldDeploymentPlanDigests,
		Maintenance:                 observation.Maintenance,
	}
	if c.nodeData != nil {
		// The management status rides first — the stream's own report before
		// the ones it carries.
		snapshot.Connections = append(
			[]*platformv1.ConnectionStatus{c.ConnectionStatus()},
			c.nodeData.ConnectionStatuses()...,
		)
		snapshot.DataDirectories = &platformv1.NodeDataDirectories{
			DataDirectory:          c.nodeData.DataDirectory(),
			CachedFileSetDirectory: c.nodeData.CachedFileSetDirectory(),
		}
	}
	c.mu.Lock()
	observedPublicAddress := c.observedPublicAddress
	c.mu.Unlock()
	if observedPublicAddress != nil {
		snapshot.ObservedPublicAddress = observedPublicAddress()
	}
	snapshot.AnnouncedControlPlaneEndpointChecks = c.AnnouncedChecks()
	throughRecovery, unreachableAnnounced, unreachableSince := c.RecoveryFallback()
	snapshot.ManagementStreamThroughRecoveryEndpoint = proto.Bool(throughRecovery)
	if throughRecovery {
		snapshot.UnreachableAnnouncedControlPlaneEndpoints = unreachableAnnounced
		if !unreachableSince.IsZero() {
			snapshot.AnnouncedControlPlaneEndpointsUnreachableSince = timestamppb.New(unreachableSince)
		}
	}
	c.mu.Lock()
	gpuHealthMonitoring := c.gpuHealthMonitoring
	c.mu.Unlock()
	if gpuHealthMonitoring != nil {
		snapshot.GpuHealthMonitoring = gpuHealthMonitoring()
	}
	return &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload:   &platformv1.InferenceNodeMessage_Snapshot{Snapshot: snapshot},
	}
}

func sendNodeMessage(
	ctx context.Context,
	outbound chan *platformv1.InferenceNodeMessage,
	message *platformv1.InferenceNodeMessage,
) error {
	select {
	case outbound <- message:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errEventStreamEnded, ctx.Err())
	}
}

func payloadName(message *platformv1.ControlPlaneMessage) string {
	switch message.GetPayload().(type) {
	case *platformv1.ControlPlaneMessage_Hello:
		return "hello"
	case *platformv1.ControlPlaneMessage_DesiredState:
		return "desired_state"
	case *platformv1.ControlPlaneMessage_SnapshotRequest:
		return "snapshot_request"
	case *platformv1.ControlPlaneMessage_Topology:
		return "topology"
	case *platformv1.ControlPlaneMessage_ModelStorageResponse:
		return "model_storage_response"
	case *platformv1.ControlPlaneMessage_FileTransferRequest:
		return "file_transfer_request"
	case *platformv1.ControlPlaneMessage_ComputeDeviceProcessRequest:
		return "compute_device_process_request"
	case *platformv1.ControlPlaneMessage_TerminateComputeDeviceProcessRequest:
		return "terminate_compute_device_process_request"
	case *platformv1.ControlPlaneMessage_AdoptIdentity:
		return "adopt_identity"
	case *platformv1.ControlPlaneMessage_ChangeCachedFileSetDirectoryRequest:
		return "change_cached_file_set_directory_request"
	case *platformv1.ControlPlaneMessage_RemoveUntrackedCachedFilesetDirectoryRequest:
		return "remove_untracked_cached_fileset_directory_request"
	case *platformv1.ControlPlaneMessage_RestartLifecycleManagerRequest:
		return "restart_lifecycle_manager_request"
	case *platformv1.ControlPlaneMessage_ConsoleLogFollowRequest:
		return "console_log_follow_request"
	case *platformv1.ControlPlaneMessage_ConsoleLogFollowStop:
		return "console_log_follow_stop"
	case *platformv1.ControlPlaneMessage_ContainerInspectRequest:
		return "container_inspect_request"
	case *platformv1.ControlPlaneMessage_HostLogReadRequest:
		return "host_log_read_request"
	case *platformv1.ControlPlaneMessage_InferenceServiceReplicaJobRequest:
		return "inference_service_replica_job_request"
	case *platformv1.ControlPlaneMessage_MaintenanceRequest:
		return "maintenance_request"
	case *platformv1.ControlPlaneMessage_InferenceNodeCertificateIssued:
		return "inference_node_certificate_issued"
	case *platformv1.ControlPlaneMessage_ManagementStreamHeartbeat:
		return "management_stream_heartbeat"
	default:
		return "unknown"
	}
}
