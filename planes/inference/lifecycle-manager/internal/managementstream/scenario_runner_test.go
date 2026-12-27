package managementstream

// The runner for testdata/scenarios: the real client, on a real SQLite
// store, over real gRPC with mutual TLS 1.3, against a scripted control
// plane. Every control-plane address is an in-memory listener the node's
// dialer reaches by address, so a connection attempt to an address that
// refuses fails at once, and a broken stream is a broken pipe. Everything
// runs inside a testing/synctest bubble: the reconnect backoff, the renewal
// due time and the retry delays fire exactly, and settling is
// synctest.Wait.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v4"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// ---------------------------------------------------------------------------
// The scenario files.

type streamScenarioFile struct {
	Scenarios []streamScenario `yaml:"scenarios"`
}

type streamScenario struct {
	Name string `yaml:"name"`
	// KnownDefect names the issue of a defect the scenario pins: it states
	// the intended behavior, which the current client does not meet yet. It
	// is skipped unless KNOWN_DEFECTS=1, where it runs and fails until the
	// fix lands; the fix removes the key.
	KnownDefect  string                `yaml:"known_defect"`
	Node         streamScenarioNode    `yaml:"node"`
	ControlPlane streamScenarioControl `yaml:"control_plane"`
	Steps        []streamScenarioStep  `yaml:"steps"`
}

type streamScenarioNode struct {
	Addresses                 []string `yaml:"addresses"`
	DesiredStateRevision      uint64   `yaml:"desired_state_revision"`
	SameEndpointRetries       *int     `yaml:"same_endpoint_retries"`
	ReconnectInitialSeconds   *float64 `yaml:"reconnect_initial_seconds"`
	ReconnectMaxSeconds       *float64 `yaml:"reconnect_max_seconds"`
	CertificateLifetimeDays   *float64 `yaml:"certificate_lifetime_days"`
	CertificateNamesOtherNode bool     `yaml:"certificate_names_other_node"`
	Joined                    *bool    `yaml:"joined"`
	Workloads                 *bool    `yaml:"workloads"`
	// TransfersTakeSeconds is how long a file transfer the control plane
	// asks for runs before it completes on its own; absent, it runs until a
	// finish_transfer step.
	TransfersTakeSeconds *float64 `yaml:"transfers_take_seconds"`
	// ReportsSnapshots gives the node its hardware inventory, so it sends a
	// snapshot when its stream connects and on every snapshot_request; a
	// node without it sends none (the default, which keeps the sent
	// messages of the other scenarios short).
	ReportsSnapshots bool `yaml:"reports_snapshots"`
}

type streamScenarioControl struct {
	Addresses    map[string]string                `yaml:"addresses"`
	Refusals     map[string]streamScenarioRefusal `yaml:"refusals"`
	EventCursors map[string]uint64                `yaml:"event_cursors"`
	// Holds are armed before the node starts, for calls its first
	// connection makes at once (a renewal asked for at connect).
	Holds []string `yaml:"holds"`
	// RefuseRenewals answers every certificate renewal with a refusal.
	RefuseRenewals bool `yaml:"refuse_renewals"`
}

type streamScenarioStep struct {
	Advance        *float64                   `yaml:"advance"`
	Address        *streamScenarioAddress     `yaml:"address"`
	RefuseStream   *streamScenarioRefusal     `yaml:"refuse_stream"`
	CloseStream    *struct{}                  `yaml:"close_stream"`
	BreakStream    *struct{}                  `yaml:"break_stream"`
	Send           *streamScenarioMessage     `yaml:"send"`
	AppendEvent    *streamScenarioEvent       `yaml:"append_event"`
	SetWorkloads   *streamScenarioWorkloads   `yaml:"set_workloads"`
	FinishTransfer *streamScenarioTransfer    `yaml:"finish_transfer"`
	Hold           *streamScenarioHold        `yaml:"hold"`
	Release        *streamScenarioHold        `yaml:"release"`
	Stop           *struct{}                  `yaml:"stop"`
	Observe        *streamScenarioStatus      `yaml:"observe"`
	Expect         *streamScenarioExpectation `yaml:"expect"`
}

// streamScenarioHold names one operation a hold catches: the node's
// application of a desired state (apply), the control plane reading what
// the node sends (receive), or the control plane answering a renewal
// (renewal_answer).
type streamScenarioHold struct {
	Operation string `yaml:"operation"`
}

type streamScenarioAddress struct {
	Address  string `yaml:"address"`
	Behavior string `yaml:"behavior"`
}

type streamScenarioRefusal struct {
	Address string `yaml:"address"`
	Code    string `yaml:"code"`
	// Reason is the refusal's ErrorInfo reason; absent, the status carries
	// no ErrorInfo (an unexpected refusal).
	Reason  string `yaml:"reason"`
	Message string `yaml:"message"`
}

// refusalStatus is the status a scripted refusal answers with.
func refusalStatus(code codes.Code, refusal streamScenarioRefusal) error {
	if refusal.Reason == "" {
		return status.Error(code, refusal.Message)
	}
	return nodeidentity.RefusalStatus(code, nodeidentity.Reason(refusal.Reason), refusal.Message, nil)
}

type streamScenarioMessage struct {
	Kind        string   `yaml:"kind"`
	ID          string   `yaml:"id"`
	Revision    uint64   `yaml:"revision"`
	Node        string   `yaml:"node"`
	TrustBundle string   `yaml:"trust_bundle"`
	Endpoints   []string `yaml:"endpoints"`
}

type streamScenarioEvent struct {
	Kind string `yaml:"kind"`
	ID   string `yaml:"id"`
}

type streamScenarioTransfer struct {
	ID string `yaml:"id"`
}

type streamScenarioWorkloads struct {
	Resources []streamScenarioResource `yaml:"resources"`
}

type streamScenarioResource struct {
	Kind  string `yaml:"kind"`
	ID    string `yaml:"id"`
	Phase string `yaml:"phase"`
}

type streamScenarioStatus struct {
	Connected            *bool   `yaml:"connected"`
	Address              *string `yaml:"address"`
	DesiredStateRevision *uint64 `yaml:"desired_state_revision"`
	Membership           *string `yaml:"membership"`
	Refusal              *bool   `yaml:"refusal"`
	Stopped              *bool   `yaml:"stopped"`
	StopReason           *string `yaml:"stop_reason"`
	CertificateRenewals  *uint64 `yaml:"certificate_renewals"`
}

type streamScenarioExpectation struct {
	Attempts          *[]string `yaml:"attempts"`
	AttemptsBetween   *[2]int   `yaml:"attempts_between"`
	AttemptsUnordered *[]string `yaml:"attempts_unordered"`
	// FirstAttemptsUnordered compares only the first len(list) attempts,
	// in any order: what one round tried, whatever a later draw of the
	// jittered wait added after it.
	FirstAttemptsUnordered *[]string           `yaml:"first_attempts_unordered"`
	Registrations          *int                `yaml:"registrations"`
	SentKinds              *[]string           `yaml:"sent_kinds"`
	Sent                   *[]string           `yaml:"sent"`
	Results                *[]string           `yaml:"results"`
	Events                 *[]string           `yaml:"events"`
	EventsByKind           map[string][]string `yaml:"events_by_kind"`
	Renewals               *int                `yaml:"renewals"`
	Held                   *[]string           `yaml:"held"`
	Applied                *[]string           `yaml:"applied"`
	StreamEndedClean       *bool               `yaml:"stream_ended_cleanly"`
	// ReachableAnnounced is the announced addresses whose check passed in the
	// latest snapshot on the live stream, sorted.
	ReachableAnnounced *[]string `yaml:"reachable_announced"`
	// UnreachableBecause maps an announced address to a fragment its failed
	// check's reason, in the same snapshot, must contain.
	UnreachableBecause map[string]string `yaml:"unreachable_because"`
}

func TestManagementStreamScenarios(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "scenarios", "*.yaml"))
	if err != nil {
		t.Fatalf("listing the scenario files: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("no scenario files under testdata/scenarios")
	}
	filter := os.Getenv("SCENARIO")
	for _, path := range paths {
		content, err := os.ReadFile(path) //nolint:gosec // a path this test globbed from its own testdata
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		var file streamScenarioFile
		if err := yaml.Unmarshal(content, &file); err != nil {
			t.Fatalf("parsing %s: %v", path, err)
		}
		for _, scenario := range file.Scenarios {
			if filter != "" && scenario.Name != filter {
				continue
			}
			dataDirectory := t.TempDir()
			name := strings.TrimSuffix(filepath.Base(path), ".yaml") + "/" + scenario.Name
			t.Run(name, func(t *testing.T) {
				if scenario.KnownDefect != "" && os.Getenv("KNOWN_DEFECTS") != "1" {
					t.Skipf("pins the known defect %s; run with KNOWN_DEFECTS=1", scenario.KnownDefect)
				}
				synctest.Test(t, func(t *testing.T) {
					runStreamScenario(t, dataDirectory, scenario)
				})
			})
		}
	}
}

// ---------------------------------------------------------------------------
// The scripted control plane.

const scenarioNodeID = "0b0e5c1a-0000-4000-8000-00000000a001"
const scenarioOtherNodeID = "0b0e5c1a-0000-4000-8000-00000000a002"

// scenarioOtherCertificateName is the only name a certificate_omits_address
// certificate holds: an address the node never dials.
const scenarioOtherCertificateName = "198.51.100.99"

// scriptedControlPlane is every address the scenario names, each its own
// in-memory listener behind one gRPC server per address.
type scriptedControlPlane struct {
	t         *testing.T
	authority *testpki.Authority
	cursors   map[string]uint64
	// refuseRenewals answers every renewal with a refusal.
	refuseRenewals bool
	// holds is shared with the node: one hold catches one operation.
	holds *streamHolds
	// issuer is the root renewals are issued from once the control plane
	// rotated to a new one (a desired state carrying it); the server
	// certificate stays the original root's, as during a rotation.
	issuer *testpki.Authority

	mu          sync.Mutex
	behaviors   map[string]string
	refusals    map[string]error
	listeners   map[string]*memoryListener
	servers     map[string]*grpc.Server
	attempts    []string
	connections []*recordedConnection
	live        *recordedConnection
	// lines is the node's side of every connection it opened, the stream's
	// and the checks': break_stream fails them all under both sides.
	lines    []net.Conn
	events   []string
	renewals int
}

// recordedConnection is what one stream carried, and how to end it.
type recordedConnection struct {
	address  string
	received []*platformv1.InferenceNodeMessage
	send     func(*platformv1.ControlPlaneMessage) error
	end      chan struct{}
	// done closes when the stream has ended, however it ended.
	done     chan struct{}
	cleanEnd bool
}

func newScriptedControlPlane(t *testing.T, authority *testpki.Authority, control streamScenarioControl) *scriptedControlPlane {
	plane := &scriptedControlPlane{
		t:         t,
		authority: authority,
		cursors:   control.EventCursors,
		behaviors: map[string]string{},
		refusals:  map[string]error{},
		listeners: map[string]*memoryListener{},
		servers:   map[string]*grpc.Server{},
		holds:     &streamHolds{},
	}
	plane.refuseRenewals = control.RefuseRenewals
	for _, operation := range control.Holds {
		plane.holds.arm(operation)
	}
	for address, behavior := range control.Addresses {
		plane.behaviors[address] = behavior
	}
	for address, refusal := range control.Refusals {
		code, ok := grpcCodeNames[refusal.Code]
		if !ok {
			t.Fatalf("%q is not a gRPC status code name", refusal.Code)
		}
		plane.behaviors[address] = "refuse_stream"
		plane.refusals[address] = refusalStatus(code, refusal)
	}
	return plane
}

// serverFor starts (once) the gRPC server an address answers with.
func (p *scriptedControlPlane) serverFor(address string) *memoryListener {
	p.mu.Lock()
	defer p.mu.Unlock()
	if listener, ok := p.listeners[address]; ok {
		return listener
	}
	// The certificate names the address the node dials, as the real control
	// plane's does: the client verifies the dialled address and sends no
	// server name for an IP address (nodeidentity, server verification).
	// certificate_omits_address presents one that names another address
	// instead: a control plane whose certificate stopped naming the address
	// the node dials (its names were edited, or it was replaced).
	// Chosen at every handshake from the address's behavior then, as the
	// edge proxy reloads a new certificate without dropping open streams.
	certificate, err := p.authority.ServerCertificate(nodeidentity.DialedHost(address))
	if err != nil {
		p.t.Fatalf("issuing the control plane's server certificate: %v", err)
	}
	otherCertificate, err := p.authority.ServerCertificate(scenarioOtherCertificateName)
	if err != nil {
		p.t.Fatalf("issuing the control plane's server certificate for another address: %v", err)
	}
	certificateFor := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.behaviors[address] == "certificate_omits_address" {
			return &otherCertificate, nil
		}
		return &certificate, nil
	}
	endpointCertificate, err := p.authority.ServerCertificate(transport.TransportEndpointURI)
	if err != nil {
		p.t.Fatalf("issuing the control plane's transport endpoint certificate: %v", err)
	}
	// The machine's inference port as the node meets it: the outer TLS and
	// the WebSocket upgrade (edge), the inner TLS with the node's
	// certificate (transport endpoint), and the gRPC service over it.
	listener := newMemoryListener()
	inner := newMemoryListener()
	roots := x509.NewCertPool()
	roots.AddCert(p.authority.Certificate)
	acceptor := &transport.Acceptor{Identity: scenarioIdentity{certificate: &endpointCertificate, roots: roots}}
	edge := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, GetCertificate: certificateFor,
			NextProtos: []string{"http/1.1"},
		},
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			accepted, err := acceptor.Accept(writer, request)
			if err != nil {
				return
			}
			if err := inner.offer(context.Background(), accepted); err != nil {
				_ = accepted.Close()
			}
		}),
	}
	server := grpc.NewServer()
	platformv1.RegisterInferenceManagementServiceServer(server, &scriptedService{plane: p, address: address})
	p.listeners[address] = listener
	p.servers[address] = server
	go func() { _ = edge.ServeTLS(listener, "", "") }()
	go func() { _ = server.Serve(inner) }()
	return listener
}

// scenarioNodeData is a node's own data in a scenario: an empty inventory
// and telemetry, so the node sends snapshots, and no other connection.
type scenarioNodeData struct{}

func (scenarioNodeData) CollectTelemetry(context.Context) (*platformv1.NodeTelemetry, error) {
	return &platformv1.NodeTelemetry{}, nil
}

func (scenarioNodeData) HardwareInventory(context.Context) (*platformv1.NodeHardwareInventory, error) {
	return &platformv1.NodeHardwareInventory{}, nil
}

func (scenarioNodeData) ConnectionStatuses() []*platformv1.ConnectionStatus { return nil }
func (scenarioNodeData) DataDirectory() string                              { return "" }
func (scenarioNodeData) CachedFileSetDirectory() string                     { return "" }

// scenarioIdentity is the transport endpoint's identity in a scenario.
type scenarioIdentity struct {
	certificate *tls.Certificate
	roots       *x509.CertPool
}

func (s scenarioIdentity) Certificate() (*tls.Certificate, error) { return s.certificate, nil }
func (s scenarioIdentity) InferenceNodeRoots() *x509.CertPool     { return s.roots }

// dial is the node's dialer: a connection to an address that accepts
// reaches its listener over an in-memory line, every other attempt fails
// at once as a refused connection does.
func (p *scriptedControlPlane) dial(ctx context.Context, target string) (net.Conn, error) {
	address := strings.TrimPrefix(target, "passthrough:///")
	p.mu.Lock()
	behavior := p.behaviors[address]
	p.attempts = append(p.attempts, address)
	p.mu.Unlock()
	if behavior == "" || behavior == "refuse_connection" {
		return nil, fmt.Errorf("dial tcp %s: connect: connection refused", address)
	}
	listener := p.serverFor(address)
	client, server := net.Pipe()
	if err := listener.offer(ctx, server); err != nil {
		return nil, err
	}
	line := newBufferedLine(client)
	p.mu.Lock()
	p.lines = append(p.lines, line)
	p.mu.Unlock()
	return line, nil
}

type scriptedService struct {
	platformv1.UnimplementedInferenceManagementServiceServer
	plane   *scriptedControlPlane
	address string
}

func (s *scriptedService) Connect(stream platformv1.InferenceManagementService_ConnectServer) error {
	p := s.plane
	p.mu.Lock()
	behavior := p.behaviors[s.address]
	refusal := p.refusals[s.address]
	p.mu.Unlock()
	if behavior == "refuse_stream" && refusal != nil {
		return refusal
	}
	connection := &recordedConnection{address: s.address, end: make(chan struct{}), done: make(chan struct{})}
	defer close(connection.done)
	var sendMu sync.Mutex
	connection.send = func(message *platformv1.ControlPlaneMessage) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(message)
	}
	// A node that hangs up before registering ends the stream with its
	// own cause; the control plane answers with it.
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	p.mu.Lock()
	connection.received = append(connection.received, first)
	p.connections = append(p.connections, connection)
	p.mu.Unlock()
	if first.GetHello() == nil {
		return status.Error(codes.FailedPrecondition, "the registration must come first")
	}
	switch behavior {
	case "close_before_confirmation":
		return nil
	case "confirm_other_first":
		_ = connection.send(scenarioDesiredState(1, scenarioNodeID, nil))
		<-stream.Context().Done()
		return nil
	}
	if err := connection.send(&platformv1.ControlPlaneMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.ControlPlaneMessage_Hello{Hello: &platformv1.ControlHello{
			InferenceNodeSessionId:                           uuid.NewString(),
			ControlPlaneVersion:                              "4.4.0",
			LastReceivedInferenceServiceReplicaEventSequence: p.cursors[nodeevents.PayloadKindReplicaEvent],
			LastReceivedErrorReportEventSequence:             p.cursors[nodeevents.PayloadKindErrorReport],
			LastReceivedSoftwareUpdateEventSequence:          p.cursors[nodeevents.PayloadKindSoftwareUpdate],
		}},
	}); err != nil {
		return err
	}
	if behavior == "close_after_confirmation" {
		return nil
	}
	p.mu.Lock()
	p.live = connection
	p.mu.Unlock()
	received := make(chan error, 1)
	go func() {
		for {
			message, err := stream.Recv()
			if err != nil {
				received <- err
				return
			}
			// A held receive stops the control plane taking in what the node
			// sends: this message and everything behind it wait unread, as
			// behind a stalled control plane, and are lost if the
			// connection ends first.
			if err := p.holds.wait(stream.Context().Done(), "receive"); err != nil {
				received <- err
				return
			}
			p.record(connection, message)
		}
	}()
	select {
	case err := <-received:
		p.mu.Lock()
		connection.cleanEnd = errors.Is(err, io.EOF)
		if p.live == connection {
			p.live = nil
		}
		p.mu.Unlock()
		return nil
	case <-connection.end:
		p.mu.Lock()
		if p.live == connection {
			p.live = nil
		}
		p.mu.Unlock()
		return nil
	}
}

// record keeps one message the node sent, and answers a renewal as the
// control plane does: a certificate for the node, from the root.
func (p *scriptedControlPlane) record(connection *recordedConnection, message *platformv1.InferenceNodeMessage) {
	p.mu.Lock()
	connection.received = append(connection.received, message)
	if event := message.GetEvent(); event != nil {
		if id := scenarioEventIDOf(event); id != "" {
			p.events = append(p.events, id)
		}
	}
	renewal := message.GetInferenceNodeCertificateRenewal()
	if renewal != nil {
		p.renewals++
	}
	issuer := p.issuer
	if issuer == nil {
		issuer = p.authority
	}
	p.mu.Unlock()
	if renewal == nil {
		return
	}
	// The answer goes out from its own goroutine, so a held answer keeps the
	// control plane reading meanwhile.
	go p.answerRenewal(connection, renewal, issuer)
}

// answerRenewal issues a certificate for the node, from the root, unless
// the connection ended while the answer was held.
func (p *scriptedControlPlane) answerRenewal(
	connection *recordedConnection,
	renewal *platformv1.InferenceNodeCertificateRenewal,
	issuer *testpki.Authority,
) {
	if err := p.holds.wait(connection.done, "renewal_answer"); err != nil {
		return
	}
	issued := &platformv1.InferenceNodeCertificateIssued{RequestId: renewal.GetRequestId()}
	if p.refuseRenewals {
		issued.Error = &platformv1.ErrorDetail{Code: "___probe___-renewal-refused", Message: "___probe___ refused"}
		_ = connection.send(&platformv1.ControlPlaneMessage{
			MessageId: uuid.NewString(),
			SentAt:    timestamppb.Now(),
			Payload:   &platformv1.ControlPlaneMessage_InferenceNodeCertificateIssued{InferenceNodeCertificateIssued: issued},
		})
		return
	}
	certificatePEM, err := issuer.IssueFromRequest(renewal.GetCertificateSigningRequestPem(), scenarioNodeID,
		time.Now().Add(-time.Minute), time.Now().Add(30*24*time.Hour))
	if err != nil {
		issued.Error = &platformv1.ErrorDetail{Code: nodeidentity.CodeCertificateSigningRequestInvalid, Message: err.Error()}
	} else {
		issued.InferenceNodeCertificatePem = certificatePEM
	}
	_ = connection.send(&platformv1.ControlPlaneMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload:   &platformv1.ControlPlaneMessage_InferenceNodeCertificateIssued{InferenceNodeCertificateIssued: issued},
	})
}

func (p *scriptedControlPlane) stop() {
	p.mu.Lock()
	servers := make([]*grpc.Server, 0, len(p.servers))
	for _, server := range p.servers {
		servers = append(servers, server)
	}
	listeners := p.listeners
	p.mu.Unlock()
	for _, server := range servers {
		server.Stop()
	}
	for _, listener := range listeners {
		_ = listener.Close()
	}
}

// bufferedLine is a pipe whose writes wait in a buffer, as a socket's do: on a
// bare pipe, closing a connection waits for a peer that is writing itself.
type bufferedLine struct {
	net.Conn
	writes chan []byte
	closed chan struct{}
	once   sync.Once
}

func newBufferedLine(pipe net.Conn) *bufferedLine {
	line := &bufferedLine{Conn: pipe, writes: make(chan []byte, 1024), closed: make(chan struct{})}
	go func() {
		for {
			select {
			case <-line.closed:
				return
			case data := <-line.writes:
				if _, err := pipe.Write(data); err != nil {
					return
				}
			}
		}
	}()
	return line
}

func (l *bufferedLine) Write(data []byte) (int, error) {
	select {
	case <-l.closed:
		return 0, net.ErrClosed
	case l.writes <- slices.Clone(data):
		return len(data), nil
	}
}

func (l *bufferedLine) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Conn.Close()
}

// memoryListener hands the server side of each pipe to the gRPC server.
type memoryListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func newMemoryListener() *memoryListener {
	return &memoryListener{connections: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *memoryListener) offer(ctx context.Context, connection net.Conn) error {
	select {
	case l.connections <- connection:
		return nil
	case <-l.closed:
		return net.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *memoryListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memoryListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *memoryListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443}
}

// ---------------------------------------------------------------------------
// The node.

// scenarioWorkloads is the node's workload observation a scenario scripts.
type scenarioWorkloads struct {
	mu        sync.Mutex
	resources []*platformv1.ResourceResult
	// holds lets a scenario hold one observation (operation observe).
	holds *streamHolds
}

func (w *scenarioWorkloads) ObserveWorkloads(ctx context.Context) (WorkloadObservation, error) {
	if w.holds != nil {
		if err := w.holds.wait(ctx.Done(), "observe"); err != nil {
			return WorkloadObservation{}, err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return WorkloadObservation{ResourceResults: slices.Clone(w.resources)}, nil
}

type streamHarness struct {
	applied   *appliedRevisions
	t         *testing.T
	scenario  streamScenario
	plane     *scriptedControlPlane
	authority *testpki.Authority
	store     *state.Store
	outbox    *nodeevents.Outbox
	client    *Client
	workloads *scenarioWorkloads
	transfers *scenarioTransfers
	cancel    context.CancelFunc
	done      chan error
	runResult *error
	eventIDs  map[string]string
	stopped   bool
}

func runStreamScenario(t *testing.T, dataDirectory string, scenario streamScenario) {
	// The scenarios drive the stream's timings themselves, and their
	// expectations record every message the node sends, so a heartbeat at
	// the contract's cadence would run between the steps' advances and
	// appear in every `sent` expectation, and the node's own silence rule
	// would end every stream to a scripted control plane that answers
	// nothing on its own. The scenario language has no heartbeat
	// vocabulary yet (the README, "What is not pinned"), so the runner pins
	// the interval beyond any scenario's virtual time; the heartbeat's
	// cadence and its silence rule are pinned by the client's own tests.
	previous := heartbeatInterval
	heartbeatInterval = 50 * 365 * 24 * time.Hour
	t.Cleanup(func() { heartbeatInterval = previous })
	authority, err := testpki.NewAuthority("___probe___ scenario root")
	if err != nil {
		t.Fatalf("creating the scenario's root: %v", err)
	}
	node := scenario.Node
	addresses := node.Addresses
	if len(addresses) == 0 {
		addresses = []string{"192.0.2.10:443"}
	}
	control := scenario.ControlPlane
	if control.Addresses == nil {
		control.Addresses = map[string]string{addresses[0]: "accept"}
	}
	plane := newScriptedControlPlane(t, authority, control)

	store, err := state.Open(filepath.Join(dataDirectory, "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	if _, err := store.Initialize(context.Background(), scenarioNodeID, addresses); err != nil {
		t.Fatalf("initializing the store: %v", err)
	}
	if node.DesiredStateRevision > 0 {
		if _, err := store.StoreDesiredState(context.Background(),
			scenarioDesiredState(node.DesiredStateRevision, scenarioNodeID, nil).GetDesiredState(), true); err != nil {
			t.Fatalf("storing the remembered desired state: %v", err)
		}
	}

	identity := nodeidentity.In(dataDirectory)
	if node.Joined == nil || *node.Joined {
		lifetime := 30 * 24 * time.Hour
		if node.CertificateLifetimeDays != nil {
			lifetime = time.Duration(*node.CertificateLifetimeDays * 24 * float64(time.Hour))
		}
		certificateNode := scenarioNodeID
		if node.CertificateNamesOtherNode {
			certificateNode = scenarioOtherNodeID
		}
		issued := time.Now().Add(-time.Hour)
		if identity, err = authority.NodeIdentityValid(dataDirectory, certificateNode, issued, issued.Add(lifetime)); err != nil {
			t.Fatalf("issuing the node's certificate: %v", err)
		}
	}

	settings := Settings{
		InferenceNodeID:             scenarioNodeID,
		DisplayName:                 "___probe___ node",
		BootID:                      "___probe___ boot",
		Version:                     "0.0.0-scenario",
		InitialDesiredStateRevision: node.DesiredStateRevision,
		ReconnectInitialSeconds:     1,
		ReconnectMaxSeconds:         30,
		SameEndpointRetryCount:      3,
		NodeIdentity:                identity,
		NetworkDial:                 plane.dial,
	}
	if node.SameEndpointRetries != nil {
		settings.SameEndpointRetryCount = *node.SameEndpointRetries
	}
	if node.ReconnectInitialSeconds != nil {
		settings.ReconnectInitialSeconds = *node.ReconnectInitialSeconds
	}
	if node.ReconnectMaxSeconds != nil {
		settings.ReconnectMaxSeconds = *node.ReconnectMaxSeconds
	}
	outbox := nodeevents.New(store, scenarioNodeID, nil)
	client := New(settings, store, outbox, nil)
	if node.ReportsSnapshots {
		client.SetNodeData(scenarioNodeData{})
	}
	workloads := &scenarioWorkloads{holds: plane.holds}
	if node.Workloads == nil || *node.Workloads {
		client.SetWorkloadObserver(workloads)
	}
	// The node's application of a desired state: instant, unless a hold
	// catches it, in which case it ends when released or when the call's
	// context ends, as a real reconciler's does.
	applied := &appliedRevisions{}
	client.SetDesiredStateObserver(func(ctx context.Context, desiredState *platformv1.DesiredState) *ApplyError {
		if err := plane.holds.wait(ctx.Done(), "apply"); err != nil {
			applied.record(desiredState.GetDesiredStateRevision(), false)
			return &ApplyError{Code: "___probe___-apply-given-up", Message: err.Error(), Retryable: true}
		}
		applied.record(desiredState.GetDesiredStateRevision(), true)
		return nil
	})
	transfers := &scenarioTransfers{running: map[string]chan struct{}{}}
	if node.TransfersTakeSeconds != nil {
		transfers.takes = time.Duration(*node.TransfersTakeSeconds * float64(time.Second))
	}
	client.SetFileTransferHandler(transfers)

	harness := &streamHarness{
		t: t, scenario: scenario, plane: plane, authority: authority, store: store,
		outbox: outbox, client: client, workloads: workloads, transfers: transfers, applied: applied, eventIDs: map[string]string{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	harness.cancel = cancel
	harness.done = make(chan error, 1)
	go func() { harness.done <- client.Run(ctx) }()
	synctest.Wait()

	for index, step := range scenario.Steps {
		harness.step(index+1, step)
		if t.Failed() {
			break
		}
	}
	harness.tearDown()
}

func (h *streamHarness) step(number int, step streamScenarioStep) {
	t := h.t
	switch {
	case step.Advance != nil:
		time.Sleep(time.Duration(*step.Advance * float64(time.Second)))
	case step.Address != nil:
		h.plane.mu.Lock()
		h.plane.behaviors[step.Address.Address] = step.Address.Behavior
		h.plane.mu.Unlock()
	case step.RefuseStream != nil:
		code, ok := grpcCodeNames[step.RefuseStream.Code]
		if !ok {
			t.Fatalf("step %d: %q is not a gRPC status code name", number, step.RefuseStream.Code)
		}
		h.plane.mu.Lock()
		h.plane.behaviors[step.RefuseStream.Address] = "refuse_stream"
		h.plane.refusals[step.RefuseStream.Address] = refusalStatus(code, *step.RefuseStream)
		h.plane.mu.Unlock()
	case step.CloseStream != nil:
		live := h.liveConnection(number)
		if live != nil {
			close(live.end)
		}
	case step.BreakStream != nil:
		if h.liveConnection(number) != nil {
			h.plane.mu.Lock()
			lines := slices.Clone(h.plane.lines)
			h.plane.mu.Unlock()
			for _, line := range lines {
				_ = line.Close()
			}
		}
	case step.Send != nil:
		h.send(number, *step.Send)
	case step.AppendEvent != nil:
		h.appendEvent(number, *step.AppendEvent)
	case step.SetWorkloads != nil:
		h.setWorkloads(number, *step.SetWorkloads)
	case step.FinishTransfer != nil:
		h.transfers.finish(step.FinishTransfer.ID)
	case step.Hold != nil:
		h.plane.holds.arm(step.Hold.Operation)
	case step.Release != nil:
		h.plane.holds.release(step.Release.Operation)
	case step.Stop != nil:
		h.stopNode()
	case step.Observe != nil:
		h.observe(number, *step.Observe)
	case step.Expect != nil:
		h.expect(number, *step.Expect)
		return
	default:
		t.Fatalf("step %d sets no known key", number)
	}
	synctest.Wait()
}

func (h *streamHarness) liveConnection(number int) *recordedConnection {
	h.plane.mu.Lock()
	defer h.plane.mu.Unlock()
	if h.plane.live == nil {
		h.t.Errorf("step %d: no stream is live", number)
	}
	return h.plane.live
}

func (h *streamHarness) send(number int, message streamScenarioMessage) {
	live := h.liveConnection(number)
	if live == nil {
		return
	}
	var outgoing *platformv1.ControlPlaneMessage
	switch message.Kind {
	case "desired_state":
		nodeID := scenarioNodeID
		if message.Node == "other" {
			nodeID = scenarioOtherNodeID
		}
		var trustBundle []string
		if message.TrustBundle == "new_root" {
			successor, err := testpki.NewAuthorityValidFrom("___probe___ successor root", time.Now())
			if err != nil {
				h.t.Fatalf("creating the successor root: %v", err)
			}
			trustBundle = []string{h.authority.PEM, successor.PEM}
			h.plane.mu.Lock()
			h.plane.issuer = successor
			h.plane.mu.Unlock()
		}
		outgoing = scenarioDesiredState(message.Revision, nodeID, trustBundle)
	case "topology":
		topology := &platformv1.ControlPlaneTopology{TopologyRevision: message.Revision}
		for index, endpoint := range message.Endpoints {
			host, port, err := net.SplitHostPort(endpoint)
			if err != nil {
				h.t.Fatalf("step %d: %q is not host:port: %v", number, endpoint, err)
			}
			var portNumber uint32
			if _, err := fmt.Sscan(port, &portNumber); err != nil {
				h.t.Fatalf("step %d: %q has no numeric port: %v", number, endpoint, err)
			}
			topology.Endpoints = append(topology.Endpoints, &platformv1.ControlPlaneEndpoint{
				ControlPlaneNodeId: fmt.Sprintf("0c0e5c1a-0000-4000-8000-%012d", index+1),
				Address:            host,
				ManagementPort:     portNumber,
				Enabled:            true,
			})
		}
		outgoing = &platformv1.ControlPlaneMessage{
			MessageId: uuid.NewString(), SentAt: timestamppb.Now(),
			Payload: &platformv1.ControlPlaneMessage_Topology{Topology: topology},
		}
	case "file_transfer_request":
		outgoing = &platformv1.ControlPlaneMessage{
			MessageId: uuid.NewString(), SentAt: timestamppb.Now(),
			Payload: &platformv1.ControlPlaneMessage_FileTransferRequest{FileTransferRequest: &platformv1.FileTransferRequest{
				FileTransferId: message.ID,
				ResourceName:   "___probe___resource",
				Deadline:       timestamppb.New(time.Now().Add(time.Hour)),
			}},
		}
	case "snapshot_request":
		outgoing = &platformv1.ControlPlaneMessage{
			MessageId: uuid.NewString(), SentAt: timestamppb.Now(),
			Payload: &platformv1.ControlPlaneMessage_SnapshotRequest{SnapshotRequest: &platformv1.SnapshotRequest{
				RequestId: uuid.NewString(), Reason: "___probe___",
			}},
		}
	default:
		h.t.Fatalf("step %d: %q is not a message kind", number, message.Kind)
	}
	if err := live.send(outgoing); err != nil {
		h.t.Errorf("step %d: the control plane could not send %s: %v", number, message.Kind, err)
	}
}

func scenarioDesiredState(revision uint64, nodeID string, trustBundle []string) *platformv1.ControlPlaneMessage {
	desiredState := &platformv1.DesiredState{InferenceNodeId: nodeID, DesiredStateRevision: revision}
	if len(trustBundle) > 0 {
		desiredState.Connections = &platformv1.ConnectionSpec{TrustBundlePem: trustBundle}
	}
	return &platformv1.ControlPlaneMessage{
		MessageId: uuid.NewString(), SentAt: timestamppb.Now(),
		Payload: &platformv1.ControlPlaneMessage_DesiredState{DesiredState: desiredState},
	}
}

func (h *streamHarness) appendEvent(number int, event streamScenarioEvent) {
	eventID := uuid.NewString()
	h.eventIDs[eventID] = event.ID
	nodeEvent := &platformv1.NodeEvent{EventId: eventID, OccurredAt: timestamppb.Now()}
	switch event.Kind {
	case nodeevents.PayloadKindReplicaEvent:
		nodeEvent.Payload = &platformv1.NodeEvent_InferenceServiceReplicaEvent{
			InferenceServiceReplicaEvent: &platformv1.InferenceServiceReplicaEvent{
				EventId:                   eventID,
				InferenceServiceReplicaId: "___probe___replica",
				OccurredAt:                timestamppb.Now(),
				Kind:                      "___probe___",
			}}
	case nodeevents.PayloadKindErrorReport:
		nodeEvent.Payload = &platformv1.NodeEvent_ErrorReport{ErrorReport: &platformv1.ErrorReport{
			ErrorReportId: eventID, OccurredAt: timestamppb.Now(), InferenceNodeId: scenarioNodeID,
			Domain: "___probe___", Operation: "___probe___",
		}}
	case nodeevents.PayloadKindSoftwareUpdate:
		nodeEvent.Payload = &platformv1.NodeEvent_SoftwareUpdate{SoftwareUpdate: &platformv1.SoftwareUpdateNotice{
			Phase: "___probe___", Message: "___probe___",
		}}
	default:
		h.t.Fatalf("step %d: %q is not an event kind", number, event.Kind)
	}
	if _, err := h.outbox.Append(context.Background(), nodeEvent, event.Kind, time.Now()); err != nil {
		h.t.Fatalf("step %d: appending event %s: %v", number, event.ID, err)
	}
}

func (h *streamHarness) setWorkloads(number int, workloads streamScenarioWorkloads) {
	resources := make([]*platformv1.ResourceResult, 0, len(workloads.Resources))
	for _, resource := range workloads.Resources {
		kind, ok := platformv1.ResourceKind_value["RESOURCE_KIND_"+resource.Kind]
		if !ok {
			h.t.Fatalf("step %d: %q is not a resource kind", number, resource.Kind)
		}
		phase, ok := platformv1.ResourcePhase_value["RESOURCE_PHASE_"+resource.Phase]
		if !ok {
			h.t.Fatalf("step %d: %q is not a resource phase", number, resource.Phase)
		}
		result := &platformv1.ResourceResult{
			ResourceId: resource.ID,
			Kind:       platformv1.ResourceKind(kind),
			Phase:      platformv1.ResourcePhase(phase),
		}
		if result.Phase == platformv1.ResourcePhase_RESOURCE_PHASE_FAILED {
			result.Error = &platformv1.ErrorDetail{Code: "___probe___-failed", Message: "___probe___"}
		}
		resources = append(resources, result)
	}
	h.workloads.mu.Lock()
	h.workloads.resources = resources
	h.workloads.mu.Unlock()
}

// stopNode runs the ordered shutdown the way the process does: the
// context handed to Run ends, and the step ends with Run's return.
func (h *streamHarness) stopNode() {
	if h.stopped {
		return
	}
	h.stopped = true
	h.cancel()
	if h.runResult == nil {
		err := <-h.done
		h.runResult = &err
	}
}

func (h *streamHarness) observe(number int, want streamScenarioStatus) {
	t := h.t
	where := fmt.Sprintf("step %d (observe)", number)
	got := h.client.Status()
	if want.Connected != nil && got.Connected != *want.Connected {
		t.Errorf("%s: connected = %t, want %t", where, got.Connected, *want.Connected)
	}
	if want.Address != nil && got.ControlPlaneAddress != *want.Address {
		t.Errorf("%s: address = %q, want %q", where, got.ControlPlaneAddress, *want.Address)
	}
	if want.DesiredStateRevision != nil && got.DesiredStateRevision != *want.DesiredStateRevision {
		t.Errorf("%s: desired state revision = %d, want %d", where, got.DesiredStateRevision, *want.DesiredStateRevision)
	}
	if want.Membership != nil {
		code := ""
		if got.Membership != nil {
			code = got.Membership.Code
		}
		if code != *want.Membership {
			t.Errorf("%s: membership stop = %q, want %q", where, code, *want.Membership)
		}
	}
	if want.Refusal != nil && (got.LastRefusal != "") != *want.Refusal {
		t.Errorf("%s: holds a refusal = %t (%q), want %t", where, got.LastRefusal != "", got.LastRefusal, *want.Refusal)
	}
	if want.CertificateRenewals != nil && got.CertificateRenewals != *want.CertificateRenewals {
		t.Errorf("%s: certificate renewals = %d, want %d", where, got.CertificateRenewals, *want.CertificateRenewals)
	}
	if want.Stopped != nil || want.StopReason != nil {
		var result error
		stopped := h.runResult != nil
		if !stopped {
			select {
			case err := <-h.done:
				h.runResult = &err
				stopped = true
			default:
			}
		}
		if stopped {
			result = *h.runResult
		}
		if want.Stopped != nil && stopped != *want.Stopped {
			t.Errorf("%s: the connection loop ended = %t, want %t", where, stopped, *want.Stopped)
		}
		if want.StopReason != nil {
			reason := "none"
			if errors.Is(result, ErrMembershipStopped) {
				reason = "membership"
			}
			if reason != *want.StopReason {
				t.Errorf("%s: the loop ended for %q (%v), want %q", where, reason, result, *want.StopReason)
			}
		}
	}
}

func (h *streamHarness) expect(number int, want streamScenarioExpectation) {
	t := h.t
	where := fmt.Sprintf("step %d (expect)", number)
	h.plane.mu.Lock()
	attempts := slices.Clone(h.plane.attempts)
	connections := slices.Clone(h.plane.connections)
	events := slices.Clone(h.plane.events)
	renewals := h.plane.renewals
	var lastReceived []*platformv1.InferenceNodeMessage
	var lastCleanEnd bool
	if len(connections) > 0 {
		last := connections[len(connections)-1]
		lastReceived = slices.Clone(last.received)
		lastCleanEnd = last.cleanEnd
	}
	h.plane.mu.Unlock()

	if want.Attempts != nil && !slices.Equal(attempts, *want.Attempts) {
		t.Errorf("%s: attempts = %v, want %v", where, attempts, *want.Attempts)
	}
	if want.AttemptsBetween != nil {
		if count := len(attempts); count < want.AttemptsBetween[0] || count > want.AttemptsBetween[1] {
			t.Errorf("%s: %d attempts, want between %d and %d", where, count, want.AttemptsBetween[0], want.AttemptsBetween[1])
		}
	}
	if want.AttemptsUnordered != nil {
		got, wanted := slices.Clone(attempts), slices.Clone(*want.AttemptsUnordered)
		slices.Sort(got)
		slices.Sort(wanted)
		if !slices.Equal(got, wanted) {
			t.Errorf("%s: attempts = %v, want %v in any order", where, attempts, *want.AttemptsUnordered)
		}
	}
	if want.FirstAttemptsUnordered != nil {
		wanted := slices.Clone(*want.FirstAttemptsUnordered)
		got := slices.Clone(attempts[:min(len(attempts), len(wanted))])
		slices.Sort(got)
		slices.Sort(wanted)
		if !slices.Equal(got, wanted) {
			t.Errorf("%s: attempts = %v, want them to begin with %v in any order", where, attempts, *want.FirstAttemptsUnordered)
		}
	}
	if want.Registrations != nil && len(connections) != *want.Registrations {
		t.Errorf("%s: registrations = %d, want %d", where, len(connections), *want.Registrations)
	}
	if want.Sent != nil {
		got := h.describeSent(lastReceived, want.SentKinds)
		if !slices.Equal(got, *want.Sent) {
			t.Errorf("%s: sent on the last connection =\n  %s\nwant\n  %s", where,
				strings.Join(got, "\n  "), strings.Join(*want.Sent, "\n  "))
		}
	}
	if want.Results != nil {
		var results []string
		for _, connection := range connections {
			for _, message := range connection.received {
				if result := message.GetDesiredStateResult(); result != nil {
					results = append(results, fmt.Sprintf("%s %d",
						strings.TrimPrefix(result.GetState().String(), "APPLY_STATE_"), result.GetDesiredStateRevision()))
				}
			}
		}
		if !slices.Equal(results, *want.Results) {
			t.Errorf("%s: desired state results = %v, want %v", where, results, *want.Results)
		}
	}
	if want.Events != nil {
		got := make([]string, 0, len(events))
		for _, id := range events {
			if name, ok := h.eventIDs[id]; ok {
				got = append(got, name)
			}
		}
		if !slices.Equal(got, *want.Events) {
			t.Errorf("%s: events received = %v, want %v", where, got, *want.Events)
		}
	}
	if want.EventsByKind != nil {
		got := map[string][]string{}
		for _, connection := range connections {
			for _, message := range connection.received {
				event := message.GetEvent()
				if event == nil {
					continue
				}
				_, text := h.describe(message)
				fields := strings.Fields(text)
				if len(fields) == 3 {
					got[fields[1]] = append(got[fields[1]], fields[2])
				}
			}
		}
		for kind, wantIDs := range want.EventsByKind {
			if !slices.Equal(got[kind], wantIDs) {
				t.Errorf("%s: %s events received = %v, want %v", where, kind, got[kind], wantIDs)
			}
		}
		for kind, gotIDs := range got {
			if _, named := want.EventsByKind[kind]; !named {
				t.Errorf("%s: %s events received = %v, and the expectation names none", where, kind, gotIDs)
			}
		}
	}
	if want.Held != nil {
		if got := h.plane.holds.held(); !slices.Equal(got, *want.Held) {
			t.Errorf("%s: held calls = %v, want %v", where, got, *want.Held)
		}
	}
	if want.Applied != nil {
		if got := h.applied.list(); !slices.Equal(got, *want.Applied) {
			t.Errorf("%s: applications = %v, want %v", where, got, *want.Applied)
		}
	}
	if want.Renewals != nil && renewals != *want.Renewals {
		t.Errorf("%s: renewals = %d, want %d", where, renewals, *want.Renewals)
	}
	if want.StreamEndedClean != nil && lastCleanEnd != *want.StreamEndedClean {
		t.Errorf("%s: the last stream ended cleanly = %t, want %t", where, lastCleanEnd, *want.StreamEndedClean)
	}
	if want.ReachableAnnounced != nil {
		var reported []string
		reasons := map[string]string{}
		found := false
		for _, message := range slices.Backward(lastReceived) {
			if snapshot := message.GetSnapshot(); snapshot != nil {
				for _, check := range snapshot.GetAnnouncedControlPlaneEndpointChecks() {
					if check.GetError() == nil {
						reported = append(reported, check.GetEndpoint())
					} else {
						reasons[check.GetEndpoint()] = check.GetError().GetMessage()
					}
				}
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s: the live stream carried no snapshot to read the reachable addresses from", where)
		} else if !slices.Equal(reported, *want.ReachableAnnounced) {
			t.Errorf("%s: reachable announced addresses = %v, want %v", where, reported, *want.ReachableAnnounced)
		}
		for address, fragment := range want.UnreachableBecause {
			if !strings.Contains(reasons[address], fragment) {
				t.Errorf("%s: the check of %s failed with %q, want a reason containing %q", where, address, reasons[address], fragment)
			}
		}
	}
}

// describeSent names each message the control plane received, keeping the
// kinds the expectation lists (or every kind but telemetry and connection
// status events).
func (h *streamHarness) describeSent(messages []*platformv1.InferenceNodeMessage, kinds *[]string) []string {
	var described []string
	for _, message := range messages {
		kind, text := h.describe(message)
		if kinds != nil {
			if !slices.Contains(*kinds, kind) {
				continue
			}
		} else if kind == "telemetry" || text == "event connection" {
			continue
		}
		described = append(described, text)
	}
	return described
}

func (h *streamHarness) describe(message *platformv1.InferenceNodeMessage) (string, string) {
	switch payload := message.GetPayload().(type) {
	case *platformv1.InferenceNodeMessage_Hello:
		return "hello", "hello"
	case *platformv1.InferenceNodeMessage_Snapshot:
		return "snapshot", "snapshot"
	case *platformv1.InferenceNodeMessage_Telemetry:
		return "telemetry", "telemetry"
	case *platformv1.InferenceNodeMessage_DesiredStateResult:
		return "desired_state_result", fmt.Sprintf("desired_state_result %s %d",
			strings.TrimPrefix(payload.DesiredStateResult.GetState().String(), "APPLY_STATE_"),
			payload.DesiredStateResult.GetDesiredStateRevision())
	case *platformv1.InferenceNodeMessage_InferenceNodeCertificateRenewal:
		return "certificate_renewal", "certificate_renewal"
	case *platformv1.InferenceNodeMessage_FileTransferCompleted:
		return "file_transfer_completed", "file_transfer_completed " + payload.FileTransferCompleted.GetFileTransferId()
	case *platformv1.InferenceNodeMessage_Event:
		event := payload.Event
		switch event.GetPayload().(type) {
		case *platformv1.NodeEvent_Transfer:
			return "event", "event transfer"
		case *platformv1.NodeEvent_InferenceServiceReplica:
			return "event", "event replica_status"
		case *platformv1.NodeEvent_Connection:
			return "event", "event connection"
		case *platformv1.NodeEvent_InferenceServiceReplicaEvent:
			return "event", "event " + nodeevents.PayloadKindReplicaEvent + " " + h.eventIDs[scenarioEventIDOf(event)]
		case *platformv1.NodeEvent_ErrorReport:
			return "event", "event " + nodeevents.PayloadKindErrorReport + " " + h.eventIDs[scenarioEventIDOf(event)]
		case *platformv1.NodeEvent_SoftwareUpdate:
			return "event", "event " + nodeevents.PayloadKindSoftwareUpdate + " " + h.eventIDs[scenarioEventIDOf(event)]
		}
		return "event", "event other"
	default:
		return "other", fmt.Sprintf("other %T", payload)
	}
}

// scenarioEventIDOf is the id an appended event is known by: the node
// event's own id.
func scenarioEventIDOf(event *platformv1.NodeEvent) string {
	return event.GetEventId()
}

func (h *streamHarness) tearDown() {
	h.plane.holds.releaseAll()
	h.stopNode()
	h.transfers.abandon()
	h.plane.stop()
	if err := h.store.Close(); err != nil {
		h.t.Errorf("closing the store: %v", err)
	}
	synctest.Wait()
}

var grpcCodeNames = map[string]codes.Code{
	"PERMISSION_DENIED":   codes.PermissionDenied,
	"UNAUTHENTICATED":     codes.Unauthenticated,
	"UNAVAILABLE":         codes.Unavailable,
	"FAILED_PRECONDITION": codes.FailedPrecondition,
	"RESOURCE_EXHAUSTED":  codes.ResourceExhausted,
}

// scenarioTransfers is the node's file transfers as a scenario scripts
// them: each one the control plane asks for runs until it finishes (on its
// own after the scripted time, or by a finish_transfer step) and then
// answers FileTransferCompleted on the connection it was attached to. What
// it lets a scenario pin: a transfer that finishes during the shutdown's
// drain still reaches the control plane before the stream ends.
type scenarioTransfers struct {
	mu        sync.Mutex
	sender    func(context.Context, *platformv1.InferenceNodeMessage) error
	takes     time.Duration
	running   map[string]chan struct{}
	accepting bool
	work      sync.WaitGroup
}

func (s *scenarioTransfers) HandleFileTransferRequest(_ context.Context, request *platformv1.FileTransferRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.accepting {
		return
	}
	id := request.GetFileTransferId()
	finished := make(chan struct{})
	s.running[id] = finished
	takes := s.takes
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		var timer <-chan time.Time
		if takes > 0 {
			timer = time.After(takes)
		}
		select {
		case <-finished:
		case <-timer:
		}
		s.mu.Lock()
		delete(s.running, id)
		sender := s.sender
		s.mu.Unlock()
		if sender != nil {
			_ = sender(context.Background(), &platformv1.InferenceNodeMessage{
				MessageId: uuid.NewString(), SentAt: timestamppb.Now(),
				Payload: &platformv1.InferenceNodeMessage_FileTransferCompleted{
					FileTransferCompleted: &platformv1.FileTransferCompleted{FileTransferId: id},
				},
			})
		}
	}()
}

func (s *scenarioTransfers) finish(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if finished, ok := s.running[id]; ok {
		close(finished)
		delete(s.running, id)
	}
}

// abandon ends every transfer still running, the way the process ending
// ends them, so the teardown leaves nothing behind.
func (s *scenarioTransfers) abandon() {
	s.mu.Lock()
	for id, finished := range s.running {
		close(finished)
		delete(s.running, id)
	}
	s.sender = nil
	s.mu.Unlock()
	s.work.Wait()
}

func (s *scenarioTransfers) Attach(sender func(context.Context, *platformv1.InferenceNodeMessage) error, _ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sender = sender
	s.accepting = true
}

func (s *scenarioTransfers) Detach() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sender = nil
}

func (s *scenarioTransfers) BeginShutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accepting = false
}

func (s *scenarioTransfers) Drain(_ context.Context, timeout time.Duration) []string {
	drained := make(chan struct{})
	go func() {
		s.work.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		return nil
	case <-time.After(timeout):
		s.mu.Lock()
		defer s.mu.Unlock()
		still := make([]string, 0, len(s.running))
		for id := range s.running {
			still = append(still, id)
		}
		slices.Sort(still)
		return still
	}
}

// appliedRevisions records how each application of a desired state ended:
// "<revision> applied" or "<revision> given up".
type appliedRevisions struct {
	mu      sync.Mutex
	entries []string
}

func (a *appliedRevisions) record(revision uint64, completed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	outcome := "applied"
	if !completed {
		outcome = "given up"
	}
	a.entries = append(a.entries, fmt.Sprintf("%d %s", revision, outcome))
}

func (a *appliedRevisions) list() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string{}, a.entries...)
}

// ---------------------------------------------------------------------------
// Holds: one call of an operation, blocked until the scenario releases it.

type streamHold struct {
	operation string
	released  chan struct{}
	// caught says the hold has caught a call; held lists only those.
	caught bool
}

type streamHolds struct {
	mu    sync.Mutex
	holds []*streamHold
}

func (h *streamHolds) arm(operation string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holds = append(h.holds, &streamHold{operation: operation, released: make(chan struct{})})
}

// release lets the held call (or, if none was caught yet, the next one)
// proceed.
func (h *streamHolds) release(operation string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	kept := h.holds[:0]
	for _, hold := range h.holds {
		if hold.operation == operation {
			close(hold.released)
			continue
		}
		kept = append(kept, hold)
	}
	h.holds = kept
}

func (h *streamHolds) releaseAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, hold := range h.holds {
		close(hold.released)
	}
	h.holds = nil
}

func (h *streamHolds) held() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	held := []string{}
	for _, hold := range h.holds {
		if hold.caught {
			held = append(held, hold.operation)
		}
	}
	slices.Sort(held)
	return held
}

// wait blocks one call of the operation while an armed hold catches it,
// until the release or until giveUp closes (the call's own end: its stream
// ended, its context was cancelled), which answers an error.
func (h *streamHolds) wait(giveUp <-chan struct{}, operation string) error {
	h.mu.Lock()
	var caught *streamHold
	for _, hold := range h.holds {
		if !hold.caught && hold.operation == operation {
			hold.caught = true
			caught = hold
			break
		}
	}
	h.mu.Unlock()
	if caught == nil {
		return nil
	}
	select {
	case <-caught.released:
		return nil
	case <-giveUp:
		h.mu.Lock()
		h.holds = slices.DeleteFunc(h.holds, func(hold *streamHold) bool { return hold == caught })
		h.mu.Unlock()
		return errors.New("the held call was given up")
	}
}
