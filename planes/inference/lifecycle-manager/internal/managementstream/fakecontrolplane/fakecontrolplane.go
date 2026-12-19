// Package fakecontrolplane is a fake control-plane management service for
// tests and local development. It speaks the real gRPC management contract
// over the real transport, behind the control plane's edge as a node meets
// it: one address, the control-plane machine's inference port, where an
// in-process edge proxy (internal/testedge) terminates TLS 1.3 and routes
// each call by its path to the fake's plain HTTP/2 services -- the
// management stream, file transfers and leaving with an inference node
// certificate required, joining (EnrollInferenceNode) without one. The
// edge's server certificate names 127.0.0.1, ::1 and localhost, so a node
// dials the fake by IP address or by host name. A test routes further paths
// (the inference API tunnel's) on the same edge. Every certificate comes
// from a test root (internal/nodeidentity/testpki). Like the control plane,
// the fake sends a heartbeat on every confirmed stream. It is test
// infrastructure, never a deployment mode.
package fakecontrolplane

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/heartbeat"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testedge"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// Fixed identities so tests can assert on a complete registration
// confirmation.
const (
	ControlPlaneNodeID  = "11111111-1111-1111-1111-111111111111"
	CpBackendInstanceID = "fake-cp-backend-instance-1"
	// ControlPlaneVersion is the release the fake control plane reports in
	// its hello.
	ControlPlaneVersion = "4.4.0"
)

type configuration struct {
	closeBeforeConfirmation    bool
	withholdConfirmation       bool
	firstMessage               func(sessionID string) *platformv1.ControlPlaneMessage
	messagesAfterConfirmation  []*platformv1.ControlPlaneMessage
	closeAfterConfirmation     bool
	lastReceivedEventSequences EventSequences
	modelStorage               *FakeModelStorage
	desiredState               *platformv1.DesiredState
	authority                  *testpki.Authority
}

// WithAuthority serves the fake's certificates from this root instead of
// the shared test root.
func WithAuthority(authority *testpki.Authority) Option {
	return func(c *configuration) { c.authority = authority }
}

// Option configures one scripted behavior of the fake.
type Option func(*configuration)

// WithCloseBeforeConfirmation closes the stream immediately after the node's
// registration arrives, so the client sees the registration-never-confirmed
// failure.
func WithCloseBeforeConfirmation() Option {
	return func(c *configuration) { c.closeBeforeConfirmation = true }
}

// WithConfirmationWithheld takes the node's registration and never
// confirms it, holding the stream open until the node ends it: a control
// plane that accepted the connection and then went silent.
func WithConfirmationWithheld() Option {
	return func(c *configuration) { c.withholdConfirmation = true }
}

// WithConfirmationAfter enables a scripted confirmation message other than
// the default registration confirmation, to test the confirmation-first rule.
func WithConfirmationAfter(message func(sessionID string) *platformv1.ControlPlaneMessage) Option {
	return func(c *configuration) { c.firstMessage = message }
}

// WithMessagesAfterConfirmation sends the given messages right after the
// registration confirmation.
func WithMessagesAfterConfirmation(messages ...*platformv1.ControlPlaneMessage) Option {
	return func(c *configuration) { c.messagesAfterConfirmation = append(c.messagesAfterConfirmation, messages...) }
}

// SetMessagesAfterConfirmation replaces the scripted messages sent after the
// registration confirmation. It lets a test script a message that depends on
// facts the node only reveals at registration time, such as its identity.
func (s *Server) SetMessagesAfterConfirmation(messages ...*platformv1.ControlPlaneMessage) {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	s.service.configuration.messagesAfterConfirmation = messages
}

// WithCloseAfterConfirmation confirms the registration and then closes the
// stream, so the client completes a connection and must reconnect.
func WithCloseAfterConfirmation() Option {
	return func(c *configuration) { c.closeAfterConfirmation = true }
}

// EventSequences are the per-stream cursors the fake's confirmation
// carries: the highest sequence of each event stream it claims to hold.
type EventSequences struct {
	ReplicaEvents   uint64
	ErrorReports    uint64
	SoftwareUpdates uint64
}

// WithLastReceivedEventSequences stamps the confirmation's per-stream event
// cursors.
func WithLastReceivedEventSequences(sequences EventSequences) Option {
	return func(c *configuration) { c.lastReceivedEventSequences = sequences }
}

// WithDesiredState scripts a desired state the fake delivers to every node
// connection right after the registration confirmation, exactly as the real
// control plane pushes the state in force at registration.
func WithDesiredState(desiredState *platformv1.DesiredState) Option {
	return func(c *configuration) { c.desiredState = desiredState }
}

// Server is one running fake control-plane management service.
type Server struct {
	// edge is the control-plane machine's inference port: every node
	// connection arrives here and is routed by its path.
	edge       *testedge.Edge
	grpc       *grpc.Server
	service    *service
	membership *membership
}

type service struct {
	platformv1.UnimplementedInferenceManagementServiceServer
	membership    *membership
	mu            sync.Mutex
	configuration configuration
	// holdDuration, when positive, is how long every confirmed connection's
	// stream is held open before the fake closes it: the scriptable service
	// time of a stable connection. Guarded by mu.
	holdDuration        time.Duration
	refuseRegistrations bool
	registrations       []*platformv1.NodeHello
	connections         int
	receivedMessages    int
	sessionIDs          []string
	// streamEnds is how every confirmed stream ended (StreamEnds).
	streamEnds      []StreamEnd
	receivedEvents  []RecordedEvent
	telemetries     []RecordedTelemetry
	snapshots       []RecordedSnapshot
	desiredResults  []RecordedDesiredStateResult
	replicaEvents   []RecordedReplicaEvent
	replicaStatuses []RecordedReplicaStatus
	transfers       []RecordedTransfer
	// The live stream and the mutex serializing every send on it: the
	// receive loop and PushDesiredState both write to the same stream.
	liveStream platformv1.InferenceManagementService_ConnectServer
	sendMu     sync.Mutex
	// heartbeatInterval is how often the fake sends its heartbeat; zero is
	// heartbeat.Interval. silent stops every heartbeat and answer
	// (StopAnswering). heartbeats are the sequences the node sent. Guarded
	// by mu.
	heartbeatInterval time.Duration
	silent            bool
	// heartbeatEventSequences is what every heartbeat from now on says the
	// control plane holds of the node's event streams; zero says nothing.
	heartbeatEventSequences EventSequences
	heartbeats              []uint64
}

// RecordedEvent is one node event the fake received on a stream.
type RecordedEvent struct {
	EventID       string
	PayloadKind   string // "error_report", "inference_service_replica_event", "software_update", "transfer", "inference_service_replica", or "connection"
	EventSequence uint64
}

// RecordedTelemetry is one telemetry message the fake received.
type RecordedTelemetry struct {
	Sequence       uint64
	HostCPUPercent float64
	GPUDeviceCount int
}

// RecordedConnection is one connection status a snapshot reported.
type RecordedConnection struct {
	Kind     string
	Phase    string
	Endpoint string
}

// RecordedModelImage is one model image a snapshot reported.
type RecordedModelImage struct {
	ResourceID string
	Digest     string
	Phase      string
}

// RecordedSnapshotReplica is one replica a snapshot reported.
type RecordedSnapshotReplica struct {
	ReplicaID string
	Phase     string
}

// RecordedSnapshot is one snapshot the fake received.
type RecordedSnapshot struct {
	SnapshotID                  string
	ObservedStateRevision       uint64
	AppliedDesiredStateRevision uint64
	HasHardwareInventory        bool
	DataDirectory               string
	Connections                 []RecordedConnection
	// The recovery-list fallback the snapshot reported.
	ThroughRecoveryEndpoint *bool
	UnreachableAnnounced    []string
	UnreachableSinceSet     bool
	ModelImages             []RecordedModelImage
	Replicas                []RecordedSnapshotReplica
}

// RecordedResource is one resource a DesiredStateResult reported.
type RecordedResource struct {
	ResourceID   string
	Kind         string
	Phase        string
	ErrorCode    string
	ErrorMessage string
}

// RecordedDesiredStateResult is one DesiredStateResult the fake received.
type RecordedDesiredStateResult struct {
	DesiredStateRevision uint64
	State                string
	ResourceIDs          []string
	FailedResourceIDs    []string
	FailedResources      []RecordedResource
	ErrorCode            string
	ErrorMessage         string
}

// RecordedReplicaEvent is one inference-service-replica event (the node's own
// event log) the fake received.
type RecordedReplicaEvent struct {
	EventID      string
	ReplicaID    string
	Kind         string
	PhaseFrom    string
	PhaseTo      string
	Sequence     uint64
	ErrorCode    string
	ErrorMessage string
}

// RecordedReplicaStatus is one replica status the fake received, whether as a
// status event or inside a snapshot.
type RecordedReplicaStatus struct {
	ReplicaID       string
	Phase           string
	ProgressPercent uint32
	StatusMessage   string
	// The first published host port, when the status carried one.
	HostPort uint32
	// The first container's health, when the status carried containers.
	ContainerHealth string
}

// RecordedTransfer is one transfer progress the fake received.
type RecordedTransfer struct {
	TransferID      string
	ResourceID      string
	Phase           string
	CompletedBytes  uint64
	TotalBytes      uint64
	ProgressPercent uint32
	BytesPerSecond  uint64
	StartedAtSet    bool
	UpdatedAtSet    bool
}

// Start starts the fake with its edge on the given address; an empty
// address picks a free loopback port.
func Start(address string, options ...Option) (*Server, error) {
	if address == "" {
		address = "127.0.0.1:0"
	}
	var configured configuration
	for _, option := range options {
		option(&configured)
	}
	authority := configured.authority
	if authority == nil {
		shared, err := TestAuthority()
		if err != nil {
			return nil, err
		}
		authority = shared
	}
	// The edge's certificate as the control plane's machine presents it on
	// its inference port: the addresses a node dials it by.
	serverCertificate, err := authority.ServerCertificate("127.0.0.1", "::1", "localhost")
	if err != nil {
		return nil, err
	}
	// The inference node transport endpoint's certificate: the control
	// plane's root, its one URI name, no address.
	endpointCertificate, err := authority.ServerCertificate(transport.TransportEndpointURI)
	if err != nil {
		return nil, err
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	members := newMembership(authority)
	clientRoots := x509.NewCertPool()
	clientRoots.AddCert(authority.Certificate)
	edge, err := testedge.Start(testedge.Config{
		Address:             address,
		Certificate:         serverCertificate,
		EndpointCertificate: endpointCertificate,
		ClientRoots:         clientRoots,
		OnHandshake:         members.recordHandshake,
	})
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	backend := listener.Addr().String()
	edge.Route(testedge.PathManagement, backend, true)
	edge.Route(testedge.PathByteStream, backend, true)
	edge.Route(testedge.PathLeaveInferenceNode, backend, true)
	edge.Route(testedge.PathEnrollInferenceNode, backend, false)
	fake := &Server{
		edge: edge,
		// The services behind the edge: plain HTTP/2, the identity from the
		// header the edge sets.
		grpc:       grpc.NewServer(),
		service:    &service{configuration: configured, membership: members},
		membership: members,
	}
	platformv1.RegisterInferenceManagementServiceServer(fake.grpc, fake.service)
	platformv1.RegisterInferenceNodeEnrollmentServiceServer(fake.grpc, &enrollmentService{membership: members})
	go func() { _ = fake.grpc.Serve(listener) }()
	return fake, nil
}

// Authority is the root the fake's certificates come from.
func (s *Server) Authority() *testpki.Authority { return s.membership.authority }

// Address is the dialable address of the fake: its edge, the control-plane
// machine's address and inference port, where every node connection goes.
func (s *Server) Address() string { return s.edge.Address() }

// Edge is the fake's edge proxy: a test routes more paths on it (the
// inference API tunnel's to a fake API gateway) and reads the server names
// every connection sent.
func (s *Server) Edge() *testedge.Edge { return s.edge }

// Stop stops the fake service and its edge: the control-plane machine is
// gone, and every connection through it breaks.
func (s *Server) Stop() {
	s.edge.Close()
	s.grpc.Stop()
}

// Registrations returns every registration the fake received, in order.
func (s *Server) Registrations() []*platformv1.NodeHello {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]*platformv1.NodeHello(nil), s.service.registrations...)
}

// SetRefuseRegistrations makes the fake close every later stream right after
// the node's registration, without confirming it (true), or confirm them
// again (false): an address that stops and starts working for this node
// while the fake runs. Refused registrations are still counted.
func (s *Server) SetRefuseRegistrations(refuse bool) {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	s.service.refuseRegistrations = refuse
}

// HoldStreamsFor sets how long every confirmed connection's stream is held
// open before the fake closes it. Zero (the default) keeps whatever the
// construction options scripted; a positive value makes every later
// connection a stable one of that length, so a test can flip the fake from
// flapping connections to stable ones while it runs.
func (s *Server) HoldStreamsFor(duration time.Duration) {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	s.service.holdDuration = duration
}

// ConnectionCount is how many streams the fake accepted.
func (s *Server) ConnectionCount() int {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return s.service.connections
}

// SessionIDs returns the session ids the fake confirmed, in order.
func (s *Server) SessionIDs() []string {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]string(nil), s.service.sessionIDs...)
}

// ReceivedMessageCount is how many messages arrived after the registrations.
func (s *Server) ReceivedMessageCount() int {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return s.service.receivedMessages
}

// ReceivedEvents returns every node event the fake received, in order.
func (s *Server) ReceivedEvents() []RecordedEvent {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]RecordedEvent(nil), s.service.receivedEvents...)
}

// ReceivedTelemetries returns every telemetry message the fake received, in order.
func (s *Server) ReceivedTelemetries() []RecordedTelemetry {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]RecordedTelemetry(nil), s.service.telemetries...)
}

// ReceivedSnapshots returns every snapshot the fake received, in order.
func (s *Server) ReceivedSnapshots() []RecordedSnapshot {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]RecordedSnapshot(nil), s.service.snapshots...)
}

// ReceivedDesiredStateResults returns every DesiredStateResult in order.
func (s *Server) ReceivedDesiredStateResults() []RecordedDesiredStateResult {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]RecordedDesiredStateResult(nil), s.service.desiredResults...)
}

// ReceivedReplicaEvents returns every inference-service-replica event in
// order, as the node's own event log recorded it.
func (s *Server) ReceivedReplicaEvents() []RecordedReplicaEvent {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]RecordedReplicaEvent(nil), s.service.replicaEvents...)
}

// ReceivedReplicaStatuses returns every replica status event in order.
func (s *Server) ReceivedReplicaStatuses() []RecordedReplicaStatus {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]RecordedReplicaStatus(nil), s.service.replicaStatuses...)
}

// ReceivedTransfers returns every transfer progress event in order.
func (s *Server) ReceivedTransfers() []RecordedTransfer {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]RecordedTransfer(nil), s.service.transfers...)
}

// PushDesiredState sets the desired state in force and pushes it to the
// connected node immediately. Every later connection receives it after the
// registration confirmation, exactly as the real control plane pushes the
// state in force. False means no node is connected right now; the state is
// still stored and delivered on the next connection.
func (s *Server) PushDesiredState(desiredState *platformv1.DesiredState) bool {
	s.service.mu.Lock()
	s.service.configuration.desiredState = desiredState
	stream := s.service.liveStream
	s.service.mu.Unlock()
	if stream == nil {
		return false
	}
	return s.service.safeSend(stream, &platformv1.ControlPlaneMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload:   &platformv1.ControlPlaneMessage_DesiredState{DesiredState: desiredState},
	}) == nil
}

// PushTopology sends a control-plane topology on the connected node's open
// stream, the way the control plane sends one before a desired state it
// pushes. False means no node is connected right now; nothing is kept.
func (s *Server) PushTopology(topology *platformv1.ControlPlaneTopology) bool {
	s.service.mu.Lock()
	stream := s.service.liveStream
	s.service.mu.Unlock()
	if stream == nil {
		return false
	}
	return s.service.safeSend(stream, &platformv1.ControlPlaneMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload:   &platformv1.ControlPlaneMessage_Topology{Topology: topology},
	}) == nil
}

// StreamEnd is how a confirmed stream ended, read from the fake's own side.
type StreamEnd string

const (
	// StreamEndHalfClosed is a clean end: the node half-closed its send
	// side (END_STREAM) and the fake read it as io.EOF.
	StreamEndHalfClosed StreamEnd = "half-closed"
	// StreamEndReset is any other end: the node's cancel reset the stream
	// (RST_STREAM, read as CANCELLED) or the transport broke.
	StreamEndReset StreamEnd = "reset"
)

func (s *service) recordStreamEnd(end StreamEnd) {
	s.mu.Lock()
	s.streamEnds = append(s.streamEnds, end)
	s.mu.Unlock()
}

// StreamEnds returns how every confirmed stream ended, in order.
func (s *Server) StreamEnds() []StreamEnd {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]StreamEnd(nil), s.service.streamEnds...)
}

// safeSend serializes every send on one stream: the receive loop and
// PushDesiredState both write to it.
func (s *service) safeSend(
	stream platformv1.InferenceManagementService_ConnectServer,
	message *platformv1.ControlPlaneMessage,
) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return stream.Send(message)
}

// Connect implements the management contract: it requires the node's
// registration first, confirms it, then follows the scripted behavior and
// records everything the node reports.
func (s *service) Connect(stream platformv1.InferenceManagementService_ConnectServer) error {
	presented, err := presentedInferenceNodeID(stream.Context())
	if err != nil {
		return err
	}
	if refusal := s.membership.streamRefusal(presented); refusal != nil {
		return refusal
	}
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	registration := first.GetHello()
	if registration == nil {
		return status.Errorf(codes.FailedPrecondition,
			"the fake control plane expects the node's registration (NodeHello) first, but received %s",
			nodePayloadName(first),
		)
	}
	s.mu.Lock()
	s.connections++
	s.registrations = append(s.registrations, registration)
	s.mu.Unlock()

	s.mu.Lock()
	refuse := s.refuseRegistrations
	s.mu.Unlock()
	if s.configuration.closeBeforeConfirmation || refuse {
		return nil
	}
	if s.configuration.withholdConfirmation {
		<-stream.Context().Done()
		return nil
	}

	sessionID := uuid.NewString()
	confirmation := s.confirmationMessage(sessionID)
	if err := s.safeSend(stream, confirmation); err != nil {
		return err
	}
	s.mu.Lock()
	s.sessionIDs = append(s.sessionIDs, sessionID)
	s.mu.Unlock()

	for _, message := range s.configuration.messagesAfterConfirmation {
		if err := s.safeSend(stream, message); err != nil {
			return err
		}
	}
	s.mu.Lock()
	desiredState := s.configuration.desiredState
	s.mu.Unlock()
	if desiredState != nil {
		if err := s.safeSend(stream, &platformv1.ControlPlaneMessage{
			MessageId: uuid.NewString(),
			SentAt:    timestamppb.Now(),
			Payload:   &platformv1.ControlPlaneMessage_DesiredState{DesiredState: desiredState},
		}); err != nil {
			return err
		}
	}
	// The hold runs before the immediate-close script so a test can flip
	// the fake from flapping connections to stable ones at runtime.
	s.mu.Lock()
	holdDuration := s.holdDuration
	s.mu.Unlock()
	if holdDuration > 0 {
		time.Sleep(holdDuration)
		return nil
	}
	if s.configuration.closeAfterConfirmation {
		return nil
	}
	s.mu.Lock()
	s.liveStream = stream
	s.mu.Unlock()
	// The control plane's heartbeat on every confirmed stream, so the
	// node's liveness check sees a live peer however quiet the script is.
	heartbeatContext, stopHeartbeats := context.WithCancel(stream.Context())
	defer stopHeartbeats()
	go s.sendHeartbeats(heartbeatContext, stream)
	defer func() {
		s.mu.Lock()
		if s.liveStream == stream {
			s.liveStream = nil
		}
		s.mu.Unlock()
	}()
	for {
		message, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			s.recordStreamEnd(StreamEndHalfClosed)
			return nil
		}
		if err != nil {
			s.recordStreamEnd(StreamEndReset)
			return err
		}
		s.mu.Lock()
		silent := s.silent
		s.mu.Unlock()
		if silent {
			s.record(message)
			continue
		}
		if renewal := message.GetInferenceNodeCertificateRenewal(); renewal != nil {
			if err := s.safeSend(stream, s.membership.renew(renewal, registration.GetInferenceNodeId())); err != nil {
				return err
			}
		}
		if storageRequest := message.GetModelStorageRequest(); storageRequest != nil {
			response := s.respondModelStorage(storageRequest)
			if err := s.safeSend(stream, &platformv1.ControlPlaneMessage{
				MessageId: "fake-model-storage-response",
				Payload: &platformv1.ControlPlaneMessage_ModelStorageResponse{
					ModelStorageResponse: response,
				},
			}); err != nil {
				return err
			}
		}
		s.record(message)
	}
}

// sendHeartbeats sends the control plane's ManagementStreamHeartbeat every
// heartbeat interval until the stream ends, unless the fake is silenced.
func (s *service) sendHeartbeats(ctx context.Context, stream platformv1.InferenceManagementService_ConnectServer) {
	s.mu.Lock()
	interval := s.heartbeatInterval
	s.mu.Unlock()
	if interval <= 0 {
		interval = heartbeat.Interval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var sequence uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		silent := s.silent
		held := s.heartbeatEventSequences
		s.mu.Unlock()
		if silent {
			continue
		}
		sequence++
		if err := s.safeSend(stream, &platformv1.ControlPlaneMessage{
			MessageId: uuid.NewString(),
			SentAt:    timestamppb.Now(),
			Payload: &platformv1.ControlPlaneMessage_ManagementStreamHeartbeat{
				ManagementStreamHeartbeat: &platformv1.ManagementStreamHeartbeat{
					Sequence: sequence,
					LastReceivedInferenceServiceReplicaEventSequence: held.ReplicaEvents,
					LastReceivedErrorReportEventSequence:             held.ErrorReports,
					LastReceivedSoftwareUpdateEventSequence:          held.SoftwareUpdates,
				},
			},
		}); err != nil {
			return
		}
	}
}

// StopAnswering silences the fake on every stream: no heartbeat and no
// answer goes out any more, while the connection stays open -- a control
// plane whose path died without closing it.
func (s *Server) StopAnswering() {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	s.service.silent = true
}

// SetHeartbeatInterval sets how often the fake sends its heartbeat on the
// streams confirmed from now on (heartbeat.Interval by default), so a test
// that shortens the node's interval keeps the fake inside it.
func (s *Server) SetHeartbeatInterval(interval time.Duration) {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	s.service.heartbeatInterval = interval
}

// SetHeartbeatEventSequences sets what every heartbeat from now on says the
// control plane holds of the node's event streams: the cursors a control
// plane states while a stream stays up, after it stored the node's events.
func (s *Server) SetHeartbeatEventSequences(sequences EventSequences) {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	s.service.heartbeatEventSequences = sequences
}

// ReceivedHeartbeats returns the sequences of every heartbeat the node sent,
// in order.
func (s *Server) ReceivedHeartbeats() []uint64 {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	return append([]uint64(nil), s.service.heartbeats...)
}

// recordedReplicaStatusOf captures one status's observable facts.
func recordedReplicaStatusOf(status *platformv1.InferenceServiceReplicaStatus) RecordedReplicaStatus {
	recorded := RecordedReplicaStatus{
		ReplicaID:       status.GetInferenceServiceReplicaId(),
		Phase:           status.GetPhase().String(),
		ProgressPercent: status.GetProgressPercent(),
		StatusMessage:   status.GetStatusMessage(),
	}
	if len(status.GetPortAllocations()) > 0 {
		recorded.HostPort = status.GetPortAllocations()[0].GetHostPort()
	}
	if len(status.GetContainers()) > 0 {
		recorded.ContainerHealth = status.GetContainers()[0].GetHealth().String()
	}
	return recorded
}

// record folds one node message into the fake's recorded state.
func (s *service) record(message *platformv1.InferenceNodeMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if beat := message.GetManagementStreamHeartbeat(); beat != nil {
		s.heartbeats = append(s.heartbeats, beat.GetSequence())
		return
	}
	s.receivedMessages++
	if result := message.GetDesiredStateResult(); result != nil {
		recorded := RecordedDesiredStateResult{
			DesiredStateRevision: result.GetDesiredStateRevision(),
			State:                result.GetState().String(),
			ErrorCode:            result.GetError().GetCode(),
			ErrorMessage:         result.GetError().GetMessage(),
		}
		for _, resource := range result.GetResources() {
			recorded.ResourceIDs = append(recorded.ResourceIDs, resource.GetResourceId())
			if resource.GetPhase() == platformv1.ResourcePhase_RESOURCE_PHASE_FAILED {
				recorded.FailedResourceIDs = append(recorded.FailedResourceIDs, resource.GetResourceId())
				recorded.FailedResources = append(recorded.FailedResources, RecordedResource{
					ResourceID:   resource.GetResourceId(),
					Kind:         resource.GetKind().String(),
					Phase:        resource.GetPhase().String(),
					ErrorCode:    resource.GetError().GetCode(),
					ErrorMessage: resource.GetError().GetMessage(),
				})
			}
		}
		s.desiredResults = append(s.desiredResults, recorded)
	}
	if event := message.GetEvent(); event != nil {
		recorded := RecordedEvent{EventID: event.GetEventId()}
		if report := event.GetErrorReport(); report != nil {
			recorded.PayloadKind = "error_report"
			recorded.EventSequence = report.GetEventSequence()
		} else if replicaEvent := event.GetInferenceServiceReplicaEvent(); replicaEvent != nil {
			recorded.PayloadKind = "inference_service_replica_event"
			recorded.EventSequence = replicaEvent.GetEventSequence()
			s.replicaEvents = append(s.replicaEvents, RecordedReplicaEvent{
				EventID:      replicaEvent.GetEventId(),
				ReplicaID:    replicaEvent.GetInferenceServiceReplicaId(),
				Kind:         replicaEvent.GetKind(),
				PhaseFrom:    replicaEvent.GetPhaseFrom().String(),
				PhaseTo:      replicaEvent.GetPhaseTo().String(),
				Sequence:     replicaEvent.GetEventSequence(),
				ErrorCode:    replicaEvent.GetError().GetCode(),
				ErrorMessage: replicaEvent.GetError().GetMessage(),
			})
		} else if notice := event.GetSoftwareUpdate(); notice != nil {
			recorded.PayloadKind = "software_update"
			recorded.EventSequence = notice.GetEventSequence()
		} else if transfer := event.GetTransfer(); transfer != nil {
			recorded.PayloadKind = "transfer"
			s.transfers = append(s.transfers, RecordedTransfer{
				TransferID:      transfer.GetTransferId(),
				ResourceID:      transfer.GetResourceId(),
				Phase:           transfer.GetPhase().String(),
				CompletedBytes:  transfer.GetCompletedBytes(),
				TotalBytes:      transfer.GetTotalBytes(),
				ProgressPercent: transfer.GetProgressPercent(),
				BytesPerSecond:  transfer.GetBytesPerSecond(),
				StartedAtSet:    transfer.GetStartedAt() != nil,
				UpdatedAtSet:    transfer.GetUpdatedAt() != nil,
			})
		} else if status := event.GetInferenceServiceReplica(); status != nil {
			recorded.PayloadKind = "inference_service_replica"
			s.replicaStatuses = append(s.replicaStatuses, recordedReplicaStatusOf(status))
		} else if event.GetConnection() != nil {
			recorded.PayloadKind = "connection"
		}
		s.receivedEvents = append(s.receivedEvents, recorded)
	}
	if telemetry := message.GetTelemetry(); telemetry != nil {
		s.telemetries = append(s.telemetries, RecordedTelemetry{
			Sequence:       telemetry.GetTelemetrySequence(),
			HostCPUPercent: telemetry.GetHost().GetCpuUtilizationPercent(),
			GPUDeviceCount: len(telemetry.GetGpuDevices()),
		})
	}
	if snapshot := message.GetSnapshot(); snapshot != nil {
		recorded := RecordedSnapshot{
			SnapshotID:                  snapshot.GetSnapshotId(),
			ObservedStateRevision:       snapshot.GetObservedStateRevision(),
			AppliedDesiredStateRevision: snapshot.GetAppliedDesiredStateRevision(),
			HasHardwareInventory:        snapshot.GetHardwareInventory() != nil,
			DataDirectory:               snapshot.GetDataDirectories().GetDataDirectory(),
			ThroughRecoveryEndpoint:     snapshot.ManagementStreamThroughRecoveryEndpoint,
			UnreachableAnnounced:        snapshot.GetUnreachableAnnouncedControlPlaneEndpoints(),
			UnreachableSinceSet:         snapshot.GetAnnouncedControlPlaneEndpointsUnreachableSince() != nil,
		}
		for _, connection := range snapshot.GetConnections() {
			recorded.Connections = append(recorded.Connections, RecordedConnection{
				Kind:     connection.GetKind().String(),
				Phase:    connection.GetPhase().String(),
				Endpoint: connection.GetEndpoint(),
			})
		}
		for _, image := range snapshot.GetModelImages() {
			recorded.ModelImages = append(recorded.ModelImages, RecordedModelImage{
				ResourceID: image.GetResourceId(),
				Digest:     image.GetDigest(),
				Phase:      image.GetPhase().String(),
			})
		}
		for _, replica := range snapshot.GetInferenceServiceReplicas() {
			recorded.Replicas = append(recorded.Replicas, RecordedSnapshotReplica{
				ReplicaID: replica.GetInferenceServiceReplicaId(),
				Phase:     replica.GetPhase().String(),
			})
		}
		s.snapshots = append(s.snapshots, recorded)
	}
}

func (s *service) confirmationMessage(sessionID string) *platformv1.ControlPlaneMessage {
	if s.configuration.firstMessage != nil {
		return s.configuration.firstMessage(sessionID)
	}
	return &platformv1.ControlPlaneMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.ControlPlaneMessage_Hello{Hello: &platformv1.ControlHello{
			InferenceNodeSessionId:                           sessionID,
			ControlPlaneVersion:                              ControlPlaneVersion,
			DesiredStateRevision:                             0,
			ControlPlaneNodeId:                               ControlPlaneNodeID,
			CpBackendInstanceId:                              CpBackendInstanceID,
			LastReceivedInferenceServiceReplicaEventSequence: s.configuration.lastReceivedEventSequences.ReplicaEvents,
			LastReceivedErrorReportEventSequence:             s.configuration.lastReceivedEventSequences.ErrorReports,
			LastReceivedSoftwareUpdateEventSequence:          s.configuration.lastReceivedEventSequences.SoftwareUpdates,
		}},
	}
}

func nodePayloadName(message *platformv1.InferenceNodeMessage) string {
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
	case *platformv1.InferenceNodeMessage_ManagementStreamHeartbeat:
		return "management_stream_heartbeat"
	default:
		return "another message"
	}
}
