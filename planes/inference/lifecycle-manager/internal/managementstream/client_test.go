package managementstream

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func testSettings(inferenceNodeID string) Settings {
	return Settings{
		InferenceNodeID:         inferenceNodeID,
		DisplayName:             "test-node",
		BootID:                  "test-boot-id",
		Version:                 "3.1.0-test",
		ReconnectInitialSeconds: 0.02,
		ReconnectMaxSeconds:     0.1,
		SameEndpointRetryCount:  3,
	}
}

// withNodeIdentity gives the settings a real membership from the fakes'
// shared test root, unless the test wrote its own: every connection a
// client opens is mutual TLS, as against the control plane.
func withNodeIdentity(t *testing.T, settings Settings) Settings {
	t.Helper()
	if settings.NodeIdentity.Path() != "" {
		return settings
	}
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentity(t.TempDir(), settings.InferenceNodeID)
	if err != nil {
		t.Fatalf("writing the node identity: %v", err)
	}
	settings.NodeIdentity = identity
	return settings
}

func startFake(t *testing.T, options ...fakecontrolplane.Option) *fakecontrolplane.Server {
	t.Helper()
	fake, err := fakecontrolplane.Start("", options...)
	if err != nil {
		t.Fatalf("fakecontrolplane.Start() error = %v, want nil", err)
	}
	t.Cleanup(fake.Stop)
	return fake
}

func openStoreWithEndpoints(t *testing.T, addresses ...string) (*state.Store, string, string) {
	t.Helper()
	databasePath := filepath.Join(t.TempDir(), "inference-node.sqlite")
	store, err := state.Open(databasePath)
	if err != nil {
		t.Fatalf("state.Open() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	nodeID, err := store.Initialize(context.Background(), "", addresses)
	if err != nil {
		t.Fatalf("Initialize() error = %v, want nil", err)
	}
	return store, nodeID, databasePath
}

// openInspection opens a second connection to the same database file for
// assertions and fixture adjustments, the way an operator with sqlite3 would.
func openInspection(t *testing.T, databasePath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+databasePath)
	if err != nil {
		t.Fatalf("opening an inspection connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func endpointColumn(t *testing.T, db *sql.DB, address, column string) (string, bool) {
	t.Helper()
	var value sql.NullString
	err := db.QueryRowContext(
		context.Background(),
		"SELECT "+column+" FROM control_plane_endpoints WHERE control_plane_address = ?",
		address,
	).Scan(&value)
	if err != nil {
		t.Fatalf("reading %s for %s: %v", column, address, err)
	}
	return value.String, value.Valid
}

// startClient runs the client against a store; the optional configure
// functions attach seams (SetNodeCapabilities and the like) before Run
// starts, the way the composition root does.
func startClient(
	t *testing.T, store *state.Store, settings Settings,
	configure ...func(*Client),
) (*Client, context.CancelFunc, <-chan error) {
	t.Helper()
	settings = withNodeIdentity(t, settings)
	ctx, cancel := context.WithCancel(context.Background())
	outbox := nodeevents.New(store, settings.InferenceNodeID, nil)
	client := New(settings, store, outbox, nil)
	for _, attach := range configure {
		if attach != nil {
			attach(client)
		}
	}
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		done <- client.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Error("the client did not stop within 5 seconds of cancellation")
		}
	})
	return client, cancel, done
}

func TestClientRegistersAndHoldsTheConnection(t *testing.T) {
	fake := startFake(t)
	store, nodeID, databasePath := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))

	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")
	clientStatus := client.Status()
	if clientStatus.ControlPlaneAddress != fake.Address() {
		t.Fatalf("connected address = %q, want %q", clientStatus.ControlPlaneAddress, fake.Address())
	}
	if clientStatus.ControlPlaneVersion != fakecontrolplane.ControlPlaneVersion {
		t.Fatalf("control plane version = %q, want %q", clientStatus.ControlPlaneVersion, fakecontrolplane.ControlPlaneVersion)
	}
	if !isValidUUID(clientStatus.InferenceNodeSessionID) {
		t.Fatalf("session id = %q, want a UUID", clientStatus.InferenceNodeSessionID)
	}

	registrations := fake.Registrations()
	if len(registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(registrations))
	}
	registration := registrations[0]
	if registration.GetInferenceNodeId() != nodeID {
		t.Fatalf("registered inference_node_id = %q, want %q", registration.GetInferenceNodeId(), nodeID)
	}
	if registration.GetBootId() != "test-boot-id" {
		t.Fatalf("registered boot_id = %q, want the configured one", registration.GetBootId())
	}
	if registration.GetLifecycleManagerVersion() != "3.1.0-test" {
		t.Fatalf("registered lifecycle_manager_version = %q, want the configured one", registration.GetLifecycleManagerVersion())
	}
	capabilities := registration.GetCapabilities()
	if capabilities.GetHostname() != "test-node" {
		t.Fatalf("capabilities hostname = %q, want the configured display name", capabilities.GetHostname())
	}
	// No capabilities were attached: the never-set default, the nil-probe
	// branch.
	if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_DIRECT_PROCESS {
		t.Fatalf("execution class = %v, want direct-process (the never-set default)", capabilities.GetExecutionClass())
	}
	if capabilities.GetContainerRuntimeError().GetCode() != "docker-probe-failed" {
		t.Fatalf("container runtime error code = %q, want the never-set default's probe-did-not-run reason", capabilities.GetContainerRuntimeError().GetCode())
	}
	if registration.GetObservedStateRevision() != 0 || registration.GetAppliedDesiredStateRevision() != 0 {
		t.Fatalf("revisions = %d/%d, want 0/0 in the read-only phase",
			registration.GetObservedStateRevision(), registration.GetAppliedDesiredStateRevision())
	}

	inspection := openInspection(t, databasePath)
	lastSuccess, ok := endpointColumn(t, inspection, fake.Address(), "last_successful_connection_at")
	if !ok || lastSuccess == "" {
		t.Fatalf("last_successful_connection_at = %q, want a recorded timestamp", lastSuccess)
	}
	lastError, ok := endpointColumn(t, inspection, fake.Address(), "last_connection_error")
	if ok {
		t.Fatalf("last_connection_error = %q, want it cleared after a successful connection", lastError)
	}
}

// TestClientRegistersTheInjectedCapabilities asserts the capabilities the
// composition root builds and injects survive onto the wire hello
// unchanged: the fake control plane records exactly what the node
// registered, and every one of the builder's branches
// must arrive as built — the client adds,
// drops, and fabricates nothing.
func TestClientRegistersTheInjectedCapabilities(t *testing.T) {
	availableProbe := &containers.ProbeResult{
		ExecutionClass:      containers.ExecutionClassContainer,
		NodeStatus:          containers.NodeStatusAvailable,
		Retryable:           true,
		DockerAPIVersion:    "1.55",
		DockerServerVersion: "29.6.1",
	}
	failedProbe := &containers.ProbeResult{
		ExecutionClass:   containers.ExecutionClassDirectProcess,
		NodeStatus:       containers.NodeStatusMisconfigured,
		ReasonCode:       "docker-daemon-not-running",
		Message:          "could not reach the Docker daemon: connect: connection refused",
		Retryable:        true,
		DockerAPIVersion: "1.44",
		Trace: []containers.CheckResult{
			{Name: "host-platform-supports-containers", Status: containers.CheckStatusPassed},
			{Name: "docker-daemon-reachable", Status: containers.CheckStatusFailed},
		},
	}
	tests := []struct {
		name string
		// configure attaches the capabilities before Run, the way the
		// composition root does; nil means never set.
		configure func(client *Client)
		assert    func(t *testing.T, capabilities *platformv1.NodeCapabilities)
	}{
		{
			name: "container probe",
			configure: func(client *Client) {
				client.SetNodeCapabilities(BuildNodeCapabilities("test-node", availableProbe, "auto", nil, nil))
			},
			assert: func(t *testing.T, capabilities *platformv1.NodeCapabilities) {
				if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_CONTAINER {
					t.Fatalf("execution class = %v, want the container class the probe declared", capabilities.GetExecutionClass())
				}
				if capabilities.GetContainerRuntime() != "docker" {
					t.Fatalf("container runtime = %q, want docker", capabilities.GetContainerRuntime())
				}
				if capabilities.GetContainerRuntimeVersion() != "29.6.1" {
					t.Fatalf("container runtime version = %q, want the probe's docker server version", capabilities.GetContainerRuntimeVersion())
				}
				if capabilities.GetContainerRuntimeError() != nil {
					t.Fatalf("container runtime error = %v, want none for a probe that passed", capabilities.GetContainerRuntimeError())
				}
			},
		},
		{
			name: "direct-process pin on a container-capable host",
			configure: func(client *Client) {
				client.SetNodeCapabilities(BuildNodeCapabilities("test-node", availableProbe, "direct-process", nil, nil))
			},
			assert: func(t *testing.T, capabilities *platformv1.NodeCapabilities) {
				if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_DIRECT_PROCESS {
					t.Fatalf("execution class = %v, want the pinned direct-process class", capabilities.GetExecutionClass())
				}
				if capabilities.GetContainerRuntime() != "" {
					t.Fatalf("container runtime = %q, want none for a deliberate direct-process pin", capabilities.GetContainerRuntime())
				}
				if capabilities.GetContainerRuntimeError() != nil {
					t.Fatalf("container runtime error = %v, want none fabricated for a deliberate operator choice", capabilities.GetContainerRuntimeError())
				}
			},
		},
		{
			name: "failed probe",
			configure: func(client *Client) {
				client.SetNodeCapabilities(BuildNodeCapabilities("test-node", failedProbe, "auto", nil, nil))
			},
			assert: func(t *testing.T, capabilities *platformv1.NodeCapabilities) {
				if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_DIRECT_PROCESS {
					t.Fatalf("execution class = %v, want direct-process for a failed probe", capabilities.GetExecutionClass())
				}
				probeError := capabilities.GetContainerRuntimeError()
				if probeError == nil {
					t.Fatal("container runtime error = nil, want the probe's own honest reason")
				}
				if probeError.GetCode() != "docker-daemon-not-running" {
					t.Fatalf("container runtime error code = %q, want the probe's reason code", probeError.GetCode())
				}
				if !probeError.GetRetryable() {
					t.Fatal("container runtime error retryable = false, want the probe's own retryable verdict")
				}
				if probeError.GetContext()["docker_api_version"] != "1.44" {
					t.Fatalf("docker_api_version context = %q, want the probed API version", probeError.GetContext()["docker_api_version"])
				}
				if probeError.GetContext()["checks_failed"] != "1" {
					t.Fatalf("checks_failed context = %q, want the one failed check counted", probeError.GetContext()["checks_failed"])
				}
			},
		},
		{
			name:      "never set",
			configure: nil,
			assert: func(t *testing.T, capabilities *platformv1.NodeCapabilities) {
				if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_DIRECT_PROCESS {
					t.Fatalf("execution class = %v, want the never-set default's direct-process class", capabilities.GetExecutionClass())
				}
				probeError := capabilities.GetContainerRuntimeError()
				if probeError == nil {
					t.Fatal("container runtime error = nil, want the never-set default's probe-did-not-run reason")
				}
				if probeError.GetCode() != "docker-probe-failed" || !probeError.GetRetryable() {
					t.Fatalf("container runtime error = %v, want the retryable docker-probe-failed default", probeError)
				}
				if capabilities.GetHostname() != "test-node" {
					t.Fatalf("capabilities hostname = %q, want the configured display name even in the default", capabilities.GetHostname())
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := startFake(t)
			store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
			client, _, _ := startClient(t, store, testSettings(nodeID), test.configure)
			testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")
			registrations := fake.Registrations()
			if len(registrations) != 1 {
				t.Fatalf("registrations = %d, want 1", len(registrations))
			}
			test.assert(t, registrations[0].GetCapabilities())
		})
	}
}

func TestClientRefusesAConfirmationThatIsNotFirst(t *testing.T) {
	fake := startFake(t, fakecontrolplane.WithConfirmationAfter(
		func(sessionID string) *platformv1.ControlPlaneMessage {
			return &platformv1.ControlPlaneMessage{
				MessageId: "not-a-confirmation",
				Payload: &platformv1.ControlPlaneMessage_DesiredState{DesiredState: &platformv1.DesiredState{
					InferenceNodeId:      "nobody",
					DesiredStateRevision: 1,
				}},
			}
		},
	))
	store, nodeID, databasePath := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))

	inspection := openInspection(t, databasePath)
	testwait.Eventually(t, func() bool {
		lastError, ok := endpointColumn(t, inspection, fake.Address(), "last_connection_error")
		return ok && strings.Contains(lastError, "did not confirm the registration first")
	}, "the protocol violation to be recorded")
	if client.Status().Connected {
		t.Fatal("the client connected despite a confirmation that was not first")
	}
}

func TestClientTreatsACloseBeforeConfirmationAsAFailure(t *testing.T) {
	fake := startFake(t, fakecontrolplane.WithCloseBeforeConfirmation())
	store, nodeID, databasePath := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))

	inspection := openInspection(t, databasePath)
	testwait.Eventually(t, func() bool {
		lastError, ok := endpointColumn(t, inspection, fake.Address(), "last_connection_error")
		return ok && strings.Contains(lastError, "closed the node's connection before confirming")
	}, "the premature close to be recorded")
	if client.Status().Connected {
		t.Fatal("the client connected despite the stream closing before the confirmation")
	}
}

func TestClientReconnectsAfterTheStreamEnds(t *testing.T) {
	fake := startFake(t, fakecontrolplane.WithCloseAfterConfirmation())
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))

	testwait.Eventually(t, func() bool { return fake.ConnectionCount() >= 3 }, "at least three reconnect attempts")
	if len(fake.Registrations()) < 3 {
		t.Fatalf("registrations = %d, want at least 3 (one per connection)", len(fake.Registrations()))
	}
	if client.Status().Handshakes < 2 {
		t.Fatalf("handshakes = %d, want at least 2 completed cycles", client.Status().Handshakes)
	}
}

func TestClientSkipsAFailingEndpointAndConnectsToAUsableOne(t *testing.T) {
	fake := startFake(t)
	// Port 1 on loopback has no listener: connection refused, fast.
	store, nodeID, _ := openStoreWithEndpoints(t, "127.0.0.1:1", fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))

	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to reach the usable endpoint")
	if client.Status().ControlPlaneAddress != fake.Address() {
		t.Fatalf("connected address = %q, want the fake control plane at %q",
			client.Status().ControlPlaneAddress, fake.Address())
	}
}

func testTopology(revision uint64, addresses ...string) *platformv1.ControlPlaneMessage {
	endpoints := make([]*platformv1.ControlPlaneEndpoint, 0, len(addresses))
	for _, address := range addresses {
		endpoints = append(endpoints, &platformv1.ControlPlaneEndpoint{
			ControlPlaneNodeId: fakecontrolplane.ControlPlaneNodeID,
			Address:            address,
			ManagementPort:     8451,
			Enabled:            true,
		})
	}
	return &platformv1.ControlPlaneMessage{Payload: &platformv1.ControlPlaneMessage_Topology{
		Topology: &platformv1.ControlPlaneTopology{TopologyRevision: revision, Endpoints: endpoints}}}
}

func testDesiredState(inferenceNodeID string, revision uint64) *platformv1.ControlPlaneMessage {
	return &platformv1.ControlPlaneMessage{Payload: &platformv1.ControlPlaneMessage_DesiredState{
		DesiredState: &platformv1.DesiredState{
			InferenceNodeId:      inferenceNodeID,
			DesiredStateRevision: revision,
		}}}
}

func appendTestEvent(t *testing.T, store *state.Store, eventID string) {
	t.Helper()
	event := &platformv1.NodeEvent{
		EventId:               eventID,
		ObservedStateRevision: 1,
		OccurredAt:            timestamppb.Now(),
		Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{InferenceServiceReplicaEvent: &platformv1.InferenceServiceReplicaEvent{
			EventId:                   eventID,
			InferenceServiceReplicaId: "replica-1",
			Kind:                      "phase-changed",
		}},
	}
	outbox := nodeevents.New(store, "unused-node-id", nil)
	if _, err := outbox.Append(context.Background(), event, nodeevents.PayloadKindReplicaEvent, time.Now().UTC()); err != nil {
		t.Fatalf("appending the test event %s: %v", eventID, err)
	}
}

func TestClientStoresTopologyAndPersistsDesiredState(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	fake.SetMessagesAfterConfirmation(
		testTopology(7, "10.0.0.5"),
		testDesiredState(nodeID, 5),
		testDesiredState(nodeID, 4),
	)
	client, _, _ := startClient(t, store, testSettings(nodeID))

	testwait.Eventually(t, func() bool { return client.Status().ReceivedTopologyMessages >= 1 }, "a topology message")
	testwait.Eventually(t, func() bool { return client.Status().ReceivedDesiredStateMessages >= 2 }, "two desired-state messages")

	candidates, err := store.ControlPlaneConnectionCandidates(context.Background())
	if err != nil {
		t.Fatalf("ControlPlaneConnectionCandidates() error = %v, want nil", err)
	}
	endpoints := candidates.Announced
	var discovered []string
	for _, endpoint := range endpoints {
		if endpoint.Source == "discovered" {
			discovered = append(discovered, endpoint.ControlPlaneAddress)
		}
	}
	if strings.Join(discovered, ",") != "10.0.0.5:8451" {
		t.Fatalf("discovered endpoints = %v, want the topology's endpoint stored", discovered)
	}

	persisted, err := store.LoadDesiredState(context.Background())
	if err != nil {
		t.Fatalf("LoadDesiredState() error = %v, want nil", err)
	}
	if persisted.GetDesiredStateRevision() != 5 {
		t.Fatalf("persisted revision = %d, want 5 (the older revision 4 must be ignored)", persisted.GetDesiredStateRevision())
	}
	// The desired-state results: revision 5 ACCEPTED then RECONCILING; the
	// older revision 4 REJECTED as stale before it is stored.
	testwait.Eventually(t, func() bool { return len(fake.ReceivedDesiredStateResults()) >= 3 }, "the desired-state results")
	results := fake.ReceivedDesiredStateResults()
	if len(results) != 3 {
		t.Fatalf("desired-state results = %+v, want three", results)
	}
	if results[0].DesiredStateRevision != 5 || results[0].State != "APPLY_STATE_ACCEPTED" {
		t.Fatalf("first result = %+v, want revision 5 ACCEPTED", results[0])
	}
	if results[1].DesiredStateRevision != 5 || results[1].State != "APPLY_STATE_RECONCILING" {
		t.Fatalf("second result = %+v, want revision 5 RECONCILING", results[1])
	}
	if results[2].DesiredStateRevision != 4 || results[2].State != "APPLY_STATE_REJECTED" {
		t.Fatalf("third result = %+v, want revision 4 REJECTED", results[2])
	}
	if results[2].ErrorCode != "stale-desired-state-revision" {
		t.Fatalf("rejection code = %q, want the stale-revision code", results[2].ErrorCode)
	}
	// The reported revision is the APPLIED one: nothing is applied without
	// a workload observer — with no reconciler attached, nothing applies.
	if client.Status().DesiredStateRevision != 0 {
		t.Fatalf("client revision = %d, want 0 (nothing has been applied)", client.Status().DesiredStateRevision)
	}
	if !client.Status().Connected {
		t.Fatal("the connection dropped after messages this phase handles")
	}
}

func TestClientRefusesDesiredStateForADifferentNode(t *testing.T) {
	fake := startFake(t,
		fakecontrolplane.WithMessagesAfterConfirmation(testDesiredState("another-node", 5)),
	)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))

	testwait.Eventually(t, func() bool { return !client.Status().Connected }, "the connection to end on the mismatched node id")
	if _, err := store.LoadDesiredState(context.Background()); err != nil {
		t.Fatalf("LoadDesiredState() error = %v, want nil", err)
	}
}

func TestClientSendsRetainedEventsAboveTheCursor(t *testing.T) {
	fake := startFake(t, fakecontrolplane.WithLastReceivedEventSequences(fakecontrolplane.EventSequences{ReplicaEvents: 1}))
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	appendTestEvent(t, store, "event-1")
	appendTestEvent(t, store, "event-2")
	appendTestEvent(t, store, "event-3")
	startClient(t, store, testSettings(nodeID))

	testwait.Eventually(t, func() bool { return len(fake.ReceivedEvents()) >= 2 }, "the events above the cursor")
	received := fake.ReceivedEvents()
	if len(received) != 2 {
		t.Fatalf("received events = %d (%v), want exactly the two above the cursor", len(received), received)
	}
	if received[0].EventID != "event-2" || received[0].EventSequence != 2 ||
		received[1].EventID != "event-3" || received[1].EventSequence != 3 {
		t.Fatalf("received events = %v, want event-2 (sequence 2) then event-3 (sequence 3), in order", received)
	}
}

func TestARestartedClientResumesFromTheControlPlaneCursorWithoutDuplicates(t *testing.T) {
	firstFake := startFake(t, fakecontrolplane.WithLastReceivedEventSequences(fakecontrolplane.EventSequences{}))
	store, nodeID, databasePath := openStoreWithEndpoints(t, firstFake.Address())
	appendTestEvent(t, store, "event-1")
	appendTestEvent(t, store, "event-2")
	appendTestEvent(t, store, "event-3")

	_, cancel, _ := startClient(t, store, testSettings(nodeID))
	testwait.Eventually(t, func() bool { return len(firstFake.ReceivedEvents()) >= 3 }, "all three events on the first connection")
	cancel()

	// The control plane now says it holds 1 and 2; only 3 may be replayed. The
	// node rotates to the new endpoint, and the old one is disabled so the
	// outcome does not depend on connection order.
	secondFake := startFake(t, fakecontrolplane.WithLastReceivedEventSequences(fakecontrolplane.EventSequences{ReplicaEvents: 2}))
	inspection := openInspection(t, databasePath)
	if _, err := inspection.ExecContext(
		context.Background(),
		"UPDATE control_plane_endpoints SET enabled = 0 WHERE control_plane_address = ?",
		firstFake.Address(),
	); err != nil {
		t.Fatalf("disabling the first endpoint: %v", err)
	}
	if _, err := inspection.ExecContext(
		context.Background(),
		`INSERT INTO control_plane_endpoints (
			control_plane_address, control_plane_node_id, endpoint_source, topology_revision, enabled
		) VALUES (?, NULL, 'bootstrap', NULL, 1)
		ON CONFLICT(control_plane_address) DO UPDATE SET enabled = 1`,
		secondFake.Address(),
	); err != nil {
		t.Fatalf("enabling the second endpoint: %v", err)
	}

	secondClient, secondCancel, _ := startClient(t, store, testSettings(nodeID))
	testwait.Eventually(t, func() bool { return secondClient.Status().Connected }, "the second connection")
	testwait.Eventually(t, func() bool { return len(secondFake.ReceivedEvents()) >= 1 }, "the resumed event")
	received := secondFake.ReceivedEvents()
	if len(received) != 1 {
		t.Fatalf("received events = %d (%v), want only the one event above the cursor, no duplicates", len(received), received)
	}
	if received[0].EventID != "event-3" || received[0].EventSequence != 3 {
		t.Fatalf("received event = %v, want event-3 (sequence 3)", received[0])
	}
	secondCancel()
}

func TestRegistrationCarriesTheAppliedDesiredStateRevision(t *testing.T) {
	fake := startFake(t)
	store, nodeID, databasePath := openStoreWithEndpoints(t, fake.Address())
	desiredState := testDesiredState(nodeID, 5)
	settings := progressTestSettings(nodeID)
	observer := &fakeWorkloadObserver{observation: WorkloadObservation{
		ResourceResults: []*platformv1.ResourceResult{{
			ResourceId: "victoria-metrics",
			Kind:       platformv1.ResourceKind_RESOURCE_KIND_CONNECTION,
			Phase:      platformv1.ResourcePhase_RESOURCE_PHASE_READY,
		}},
	}}
	client, _ := startClientPrepared(t, store, settings, func(client *Client) {
		client.SetWorkloadObserver(observer)
	})
	fake.SetMessagesAfterConfirmation(desiredState)

	testwait.Eventually(t, func() bool { return client.Status().DesiredStateRevision == 5 }, "the accepted revision to be applied")
	// Rotate to a second control plane: the next registration is the first
	// message on a fresh connection, and it carries the applied revision.
	second := startFake(t, fakecontrolplane.WithDesiredState(desiredState.GetDesiredState()))
	defer second.Stop()
	rotateControlPlane(t, databasePath, fake.Address(), second.Address(), fake)
	testwait.Eventually(t, func() bool { return len(second.Registrations()) >= 1 }, "the registration on the second control plane")
	registrations := second.Registrations()
	registration := registrations[len(registrations)-1]
	if registration.GetObservedStateRevision() != 5 || registration.GetAppliedDesiredStateRevision() != 5 {
		t.Fatalf("registration revisions = %d/%d, want the applied 5/5",
			registration.GetObservedStateRevision(), registration.GetAppliedDesiredStateRevision())
	}
}

func TestClientCountsMessagesItDoesNotHandleYet(t *testing.T) {
	fake := startFake(t,
		fakecontrolplane.WithMessagesAfterConfirmation(
			&platformv1.ControlPlaneMessage{Payload: &platformv1.ControlPlaneMessage_SnapshotRequest{
				SnapshotRequest: &platformv1.SnapshotRequest{}}},
		),
	)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))

	testwait.Eventually(t, func() bool { return client.Status().ReceivedSnapshotRequests >= 1 }, "a snapshot request")
	if !client.Status().Connected {
		t.Fatal("the connection dropped after a message the client does not handle yet")
	}
}

func TestClientStopsOnContextCancellation(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, cancel, done := startClient(t, store, testSettings(nodeID))
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() = %v after cancellation, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not return within 5 seconds of cancellation")
	}
}

func isValidUUID(value string) bool {
	return len(value) == 36 && strings.Count(value, "-") == 4
}

// fakeNodeData is a scriptable NodeData for the telemetry and snapshot
// tests; its mutable fields are guarded because the client reads them from
// its own goroutines.
type fakeNodeData struct {
	mu                     sync.Mutex
	host                   *platformv1.HostTelemetry
	gpus                   []*platformv1.GpuTelemetry
	collectErr             error
	inventory              *platformv1.NodeHardwareInventory
	inventoryErr           error
	statuses               []*platformv1.ConnectionStatus
	dataDirectory          string
	cachedFileSetDirectory string
	collectCalls           int
}

func (f *fakeNodeData) SetCollectError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.collectErr = err
}

func (f *fakeNodeData) SetStatuses(statuses []*platformv1.ConnectionStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = statuses
}

func (f *fakeNodeData) CollectCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.collectCalls
}

func (f *fakeNodeData) CollectTelemetry(context.Context) (*platformv1.NodeTelemetry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.collectCalls++
	if f.collectErr != nil {
		return nil, f.collectErr
	}
	return &platformv1.NodeTelemetry{Host: f.host, GpuDevices: f.gpus}, nil
}

func (f *fakeNodeData) HardwareInventory(context.Context) (*platformv1.NodeHardwareInventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inventory, f.inventoryErr
}

func (f *fakeNodeData) ConnectionStatuses() []*platformv1.ConnectionStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*platformv1.ConnectionStatus(nil), f.statuses...)
}

func (f *fakeNodeData) DataDirectory() string { return f.dataDirectory }

func (f *fakeNodeData) CachedFileSetDirectory() string { return f.cachedFileSetDirectory }

func vmagentStatus(phase platformv1.ConnectionPhase) *platformv1.ConnectionStatus {
	return &platformv1.ConnectionStatus{
		Kind:     platformv1.ConnectionKind_CONNECTION_KIND_VICTORIA_METRICS,
		Phase:    phase,
		Endpoint: "configured",
	}
}

func TestClientSendsTelemetryEveryInterval(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	settings := testSettings(nodeID)
	settings.TelemetryIntervalSeconds = 0.05
	client, _, _ := startClient(t, store, settings)
	nodeData := &fakeNodeData{
		host:          &platformv1.HostTelemetry{CpuUtilizationPercent: 42.5, MemoryTotalBytes: 100},
		gpus:          []*platformv1.GpuTelemetry{{GpuUuid: "GPU-1", VramUsedBytes: 10}},
		inventory:     &platformv1.NodeHardwareInventory{SchemaVersion: 2},
		dataDirectory: "/data",
		statuses:      []*platformv1.ConnectionStatus{vmagentStatus(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED)},
	}
	client.SetNodeData(nodeData)

	testwait.Eventually(t, func() bool { return len(fake.ReceivedTelemetries()) >= 2 }, "at least two telemetry messages")
	telemetries := fake.ReceivedTelemetries()
	if telemetries[0].Sequence != 0 || telemetries[1].Sequence != 1 {
		t.Fatalf("telemetry sequences = %d, %d; want 0, 1 (per connection)", telemetries[0].Sequence, telemetries[1].Sequence)
	}
	if telemetries[0].HostCPUPercent != 42.5 || telemetries[0].GPUDeviceCount != 1 {
		t.Fatalf("telemetry content = %+v, want the collected sample", telemetries[0])
	}

	// The snapshot went out right after the confirmation.
	testwait.Eventually(t, func() bool { return len(fake.ReceivedSnapshots()) >= 1 }, "the post-handshake snapshot")
	snapshot := fake.ReceivedSnapshots()[0]
	if !snapshot.HasHardwareInventory || snapshot.DataDirectory != "/data" {
		t.Fatalf("snapshot = %+v, want the inventory and data directory", snapshot)
	}
}

func TestClientSuppressesTelemetryWhenCollectionFails(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	settings := testSettings(nodeID)
	settings.TelemetryIntervalSeconds = 0.05
	client, _, _ := startClient(t, store, settings)
	nodeData := &fakeNodeData{
		host:          &platformv1.HostTelemetry{CpuUtilizationPercent: 10},
		inventory:     &platformv1.NodeHardwareInventory{SchemaVersion: 2},
		dataDirectory: "/data",
		statuses:      []*platformv1.ConnectionStatus{vmagentStatus(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED)},
	}
	client.SetNodeData(nodeData)

	// Let two successful rounds pass, then break collection.
	testwait.Eventually(t, func() bool { return len(fake.ReceivedTelemetries()) >= 2 }, "two telemetry messages")
	nodeData.SetCollectError(fmt.Errorf("psutil exploded"))
	sentBeforeFailure := len(fake.ReceivedTelemetries())
	callsBeforeFailure := nodeData.CollectCalls()
	// Two more collection rounds after the failure began: the file's own
	// generous deadline, not a local one-second window -- a slow runner
	// under the race detector was exactly the case that exceeded it.
	testwait.Eventually(t, func() bool {
		return nodeData.CollectCalls() >= callsBeforeFailure+2
	}, "the collection loop to keep trying after the failure")
	if calls := nodeData.CollectCalls(); calls < callsBeforeFailure+2 {
		t.Fatalf("collection was called %d times after the failure, want the loop to keep trying", calls-callsBeforeFailure)
	}
	if sent := len(fake.ReceivedTelemetries()); sent != sentBeforeFailure {
		t.Fatalf("telemetry messages = %d after failures began (was %d), want none sent while collection fails", sent, sentBeforeFailure)
	}
}

func TestClientAnswersSnapshotRequests(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	// The scripted request rides right behind the confirmation; the client's
	// own post-handshake snapshot lands first, then its answer to the request.
	fake.SetMessagesAfterConfirmation(
		&platformv1.ControlPlaneMessage{Payload: &platformv1.ControlPlaneMessage_SnapshotRequest{
			SnapshotRequest: &platformv1.SnapshotRequest{RequestId: "snap-2", Reason: "operator asked"}}},
	)
	client, _, _ := startClient(t, store, testSettings(nodeID))
	nodeData := &fakeNodeData{
		inventory:     &platformv1.NodeHardwareInventory{SchemaVersion: 2},
		dataDirectory: "/data",
		statuses:      []*platformv1.ConnectionStatus{vmagentStatus(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED)},
	}
	client.SetNodeData(nodeData)
	testwait.Eventually(t, func() bool { return len(fake.ReceivedSnapshots()) >= 2 },
		"the post-handshake snapshot and the answer to the request")
}

func TestClientReportsItsOwnManagementConnectionInTheSnapshot(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))
	nodeData := &fakeNodeData{
		inventory:     &platformv1.NodeHardwareInventory{SchemaVersion: 2},
		dataDirectory: "/data",
		statuses:      []*platformv1.ConnectionStatus{vmagentStatus(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED)},
	}
	client.SetNodeData(nodeData)
	testwait.Eventually(t, func() bool { return len(fake.ReceivedSnapshots()) >= 1 }, "the post-handshake snapshot")

	// The client's own status: the management stream, connected, at the
	// address it dialed with the gRPC scheme prefixed.
	status := client.ConnectionStatus()
	if status.GetKind() != platformv1.ConnectionKind_CONNECTION_KIND_MANAGEMENT ||
		status.GetPhase() != platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED ||
		status.GetEndpoint() != "grpcs://"+fake.Address() {
		t.Fatalf("management status = %+v, want connected at grpcs://%s", status, fake.Address())
	}

	// The snapshot carries the management status first, before the ones the
	// adapter reported.
	snapshot := fake.ReceivedSnapshots()[0]
	if len(snapshot.Connections) != 2 ||
		snapshot.Connections[0].Kind != "CONNECTION_KIND_MANAGEMENT" ||
		snapshot.Connections[0].Endpoint != "grpcs://"+fake.Address() ||
		snapshot.Connections[1].Kind != "CONNECTION_KIND_VICTORIA_METRICS" {
		t.Fatalf("snapshot connections = %+v, want the management status first then the adapter's", snapshot.Connections)
	}
}

func TestGrpcEndpointLabel(t *testing.T) {
	cases := []struct{ address, want string }{
		{"", ""},
		{"host.docker.internal:8451", "grpcs://host.docker.internal:8451"},
		{"grpc://control-plane:9318", "grpc://control-plane:9318"},
	}
	for _, testCase := range cases {
		if got := GrpcEndpointLabel(testCase.address); got != testCase.want {
			t.Fatalf("GrpcEndpointLabel(%q) = %q, want %q", testCase.address, got, testCase.want)
		}
	}
}

func TestClientReportsConnectionStatusChangesAsEvents(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))
	nodeData := &fakeNodeData{
		inventory:     &platformv1.NodeHardwareInventory{SchemaVersion: 2},
		dataDirectory: "/data",
		statuses:      []*platformv1.ConnectionStatus{vmagentStatus(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED)},
	}
	client.SetNodeData(nodeData)
	testwait.Eventually(t, func() bool { return len(fake.ReceivedSnapshots()) >= 1 }, "the connection to settle")

	nodeData.SetStatuses([]*platformv1.ConnectionStatus{vmagentStatus(platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED)})
	testwait.Eventually(t, func() bool {
		for _, event := range fake.ReceivedEvents() {
			if event.PayloadKind == "connection" {
				return true
			}
		}
		return false
	}, "the connection status change event")
}

// fakeFileTransferHandler records how the client drives the transfer
// handler through the connection lifecycle, with the drains observing
// whether the stream is still up — the property the ordered stop exists
// for.
type fakeFileTransferHandler struct {
	mu            sync.Mutex
	attached      bool
	attachAddress string
	detached      bool
	beganShutdown bool
	drainTimeout  time.Duration
	stillRunning  []string
}

func (h *fakeFileTransferHandler) HandleFileTransferRequest(
	context.Context, *platformv1.FileTransferRequest,
) {
}

func (h *fakeFileTransferHandler) Attach(
	sender func(context.Context, *platformv1.InferenceNodeMessage) error,
	controlPlaneAddress string,
) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.attached = true
	h.attachAddress = controlPlaneAddress
}

func (h *fakeFileTransferHandler) Detach() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.detached = true
}

func (h *fakeFileTransferHandler) BeginShutdown() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beganShutdown = true
}

func (h *fakeFileTransferHandler) Drain(ctx context.Context, timeout time.Duration) []string {
	h.mu.Lock()
	h.drainTimeout = timeout
	h.mu.Unlock()
	return h.stillRunning
}

func (h *fakeFileTransferHandler) calls() (attached bool, address string, detached, beganShutdown bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.attached, h.attachAddress, h.detached, h.beganShutdown
}

// fakeComputeDeviceProcessHandler records the same for the compute-device
// command handler, including whether the stream was still up while it
// drained.
type fakeComputeDeviceProcessHandler struct {
	mu                    sync.Mutex
	attached              bool
	detached              bool
	drained               bool
	drainTimeout          time.Duration
	connectedAtDrain      func() bool
	connectedWhileDrained []bool
}

func (h *fakeComputeDeviceProcessHandler) HandleInspection(
	*platformv1.ComputeDeviceProcessRequest,
) {
}

func (h *fakeComputeDeviceProcessHandler) HandleTermination(
	*platformv1.TerminateComputeDeviceProcessRequest,
) {
}

func (h *fakeComputeDeviceProcessHandler) Attach(
	deliver func(context.Context, *platformv1.InferenceNodeMessage) error,
) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.attached = true
}

func (h *fakeComputeDeviceProcessHandler) Detach() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.detached = true
}

// isAttached / hasDetached / hasDrained read the flags under the mutex: the
// test polls them from its own goroutine while the client's connection
// goroutine sets them.
func (h *fakeComputeDeviceProcessHandler) isAttached() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.attached
}

func (h *fakeComputeDeviceProcessHandler) hasDetached() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.detached
}

func (h *fakeComputeDeviceProcessHandler) hasDrained() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.drained
}

func (h *fakeComputeDeviceProcessHandler) Drain(timeout time.Duration) {
	// The one property this handler exists to check: the drain runs while
	// the stream is still up. The observation is recorded and the
	// assertion reads it afterwards — failing the test from inside the
	// client's goroutine would only surface as a drain that never
	// returned.
	h.mu.Lock()
	h.drained = true
	h.drainTimeout = timeout
	observer := h.connectedAtDrain
	h.mu.Unlock()
	if observer != nil {
		connected := observer()
		h.mu.Lock()
		h.connectedWhileDrained = append(h.connectedWhileDrained, connected)
		h.mu.Unlock()
	}
}

func TestTheHandlersAreAttachedPerConnectionAndDetachedAtItsEnd(t *testing.T) {
	fake := startFake(t, fakecontrolplane.WithCloseAfterConfirmation())
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	transfer := &fakeFileTransferHandler{}
	commands := &fakeComputeDeviceProcessHandler{}
	client, _, _ := startClient(t, store, testSettings(nodeID))
	client.SetFileTransferHandler(transfer)
	client.SetComputeDeviceProcessHandler(commands)

	testwait.Eventually(t, func() bool {
		attached, address, _, _ := transfer.calls()
		return attached && address == fake.Address()
	}, "the transfer handler to be attached to the connection's address")
	testwait.Eventually(t, func() bool { return commands.isAttached() }, "the command handler to be attached")

	// The connection ends (the fake closes after the hello) and the
	// teardown order runs: the compute-device commands drain and detach,
	// then the transfer client detaches, cancelling what is in flight.
	testwait.Eventually(t, func() bool {
		_, _, detached, _ := transfer.calls()
		return detached && commands.hasDetached() && commands.hasDrained()
	}, "both handlers to be drained and detached at the connection's end")
}

func TestStopRunsTheReferenceOrderWhileTheStreamIsStillUp(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	transfer := &fakeFileTransferHandler{stillRunning: []string{"transfer-1"}}
	commands := &fakeComputeDeviceProcessHandler{}
	client, _, _ := startClient(t, store, testSettings(nodeID))
	client.SetFileTransferHandler(transfer)
	client.SetComputeDeviceProcessHandler(commands)
	commands.connectedAtDrain = func() bool { return client.Status().Connected }
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")

	// The ordered stop: the
	// compute-device commands drain and detach first, then the transfers
	// stop accepting and drain bounded — every step while the stream is
	// still up — and only then does the run end.
	client.Stop()

	testwait.Eventually(t, func() bool {
		_, _, detached, beganShutdown := transfer.calls()
		return commands.hasDrained() && commands.hasDetached() && beganShutdown && detached
	}, "the ordered shutdown to drain and detach both handlers")
	// The first drain observation is the ordered Stop's, and it must have
	// seen the stream still up; the connection teardown's own drain comes
	// after the stream ended, which is its observation to make.
	commands.mu.Lock()
	observations := append([]bool(nil), commands.connectedWhileDrained...)
	commands.mu.Unlock()
	if len(observations) == 0 || !observations[0] {
		t.Fatalf("the drain observations = %v, want the ordered Stop's drain to run while the stream was still up", observations)
	}
	if transfer.drainTimeout != transferDrainTimeout {
		t.Fatalf("the transfer drain timeout = %v, want %v", transfer.drainTimeout, transferDrainTimeout)
	}
	if commands.drainTimeout != commandDrainTimeout {
		t.Fatalf("the command drain timeout = %v, want %v", commands.drainTimeout, commandDrainTimeout)
	}
}

// recordingConnectionRecorder captures everything the client feeds the
// rings' connection ring.
type recordingConnectionRecorder struct {
	mu        sync.Mutex
	events    []string
	messages  []string
	byteSizes []int
}

func (r *recordingConnectionRecorder) RecordConnection(event, _, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recordingConnectionRecorder) RecordMessage(direction, messageType string, byteSize int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, direction+" "+messageType)
	r.byteSizes = append(r.byteSizes, byteSize)
}

func (r *recordingConnectionRecorder) snapshot() (events, messages []string, sizes []int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...),
		append([]string(nil), r.messages...), append([]int(nil), r.byteSizes...)
}

func TestTheConnectionRingFeedRecordsTheLifecycleAndEveryMessage(t *testing.T) {
	fake := startFake(t, fakecontrolplane.WithCloseAfterConfirmation())
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	recorder := &recordingConnectionRecorder{}
	client, cancel, _ := startClient(t, store, testSettings(nodeID))
	client.SetConnectionRecorder(recorder)

	testwait.Eventually(t, func() bool {
		events, _, _ := recorder.snapshot()
		return len(events) >= 4
	}, "attempt, connected and disconnected events to be recorded")
	cancel()

	events, messages, sizes := recorder.snapshot()
	var sawAttempt, sawConnected, sawDisconnected bool
	for _, event := range events {
		switch event {
		case "connection-attempt":
			sawAttempt = true
		case "connected":
			sawConnected = true
		case "disconnected":
			sawDisconnected = true
		}
	}
	if !sawAttempt || !sawConnected || !sawDisconnected {
		t.Fatalf("the recorded connection events = %v, want attempt, connected and disconnected", events)
	}
	sawReceivedHello, sawSentHello := false, false
	for _, message := range messages {
		if message == "received hello" {
			sawReceivedHello = true
		}
		if message == "sent hello" {
			sawSentHello = true
		}
	}
	if !sawReceivedHello || !sawSentHello {
		t.Fatalf("the recorded messages = %v, want the hello both directions", messages)
	}
	for _, size := range sizes {
		if size <= 0 {
			t.Fatalf("a message was recorded with byte size %d, want a real size", size)
		}
	}
}

func TestTheDeliveryGateRefusesSendsAfterTheConnectionEnds(t *testing.T) {
	gate := &deliveryGate{}
	if err := gate.enter(); err != nil {
		t.Fatalf("enter() on an open gate: %v", err)
	}
	gate.leave()
	gate.closeAndWait()
	if err := gate.enter(); err == nil {
		t.Fatal("enter() after closeAndWait = nil, want the stream-ended error")
	}
}

func TestStopBoundsTheWaitAndNamesTheTransferItGaveUpOn(t *testing.T) {
	// The drain bound is a variable for exactly this: this test shortens it
	// to 50 milliseconds so a drain that gives up is observable quickly.
	originalTimeout := transferDrainTimeout
	transferDrainTimeout = 50 * time.Millisecond
	t.Cleanup(func() { transferDrainTimeout = originalTimeout })

	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	transfer := &fakeFileTransferHandler{stillRunning: []string{"transfer-9", "transfer-1"}}
	client, _, _ := startClient(t, store, testSettings(nodeID))
	client.SetFileTransferHandler(transfer)
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")

	warnings := &logRecorder{}
	client.log = slog.New(warnings)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		client.Stop()
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop() did not return within 5 seconds; a stuck transfer must not hold shutdown open")
	}
	warnings.mu.Lock()
	text := warnings.String()
	warnings.mu.Unlock()
	if !strings.Contains(text, "transfer-9") || !strings.Contains(text, "transfer-1") {
		t.Fatalf("the give-up warning = %q, want it to name every transfer still running", text)
	}
	if !strings.Contains(text, "2 inference node file transfer(s) still running") {
		t.Fatalf("the give-up warning = %q, want it to name the count", text)
	}
}

// logRecorder captures the records a logger received, for asserting the
// operator-facing lines the client emits.
type logRecorder struct {
	mu      sync.Mutex
	builder strings.Builder
}

func (l *logRecorder) Enabled(ctx context.Context, level slog.Level) bool {
	return true
}

func (l *logRecorder) Handle(ctx context.Context, record slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.builder.WriteString(record.Message)
	l.builder.WriteString("\n")
	record.Attrs(func(attr slog.Attr) bool {
		l.builder.WriteString(" ")
		l.builder.WriteString(attr.Value.String())
		return true
	})
	return nil
}

func (l *logRecorder) WithAttrs(attrs []slog.Attr) slog.Handler { return l }
func (l *logRecorder) WithGroup(name string) slog.Handler       { return l }

func (l *logRecorder) String() string { return l.builder.String() }

// recordingCapture records every call the unexpected-exception capture
// wrapped, and the error each call's work ended with.
type recordingCapture struct {
	mu         sync.Mutex
	operations []string
	errors     []error
}

func (r *recordingCapture) capture(
	ctx context.Context, operation string, work func(ctx context.Context) error,
) error {
	err := work(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.operations = append(r.operations, operation)
	r.errors = append(r.errors, err)
	return err
}

func (r *recordingCapture) snapshot() (operations []string, errors []error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.operations...), append([]error(nil), r.errors...)
}

// TestTheHandlingOfEveryMessageIsWrappedInTheUnexpectedExceptionCapture pins
// the capture wrapper: the handling of each control-plane message
// runs under the capture, the operation names the connection and the payload,
// and the error is returned unchanged — it still ends the connection; only a
// report is added.
func TestTheHandlingOfEveryMessageIsWrappedInTheUnexpectedExceptionCapture(t *testing.T) {
	fake := startFake(t,
		fakecontrolplane.WithMessagesAfterConfirmation(testDesiredState("another-node", 5)),
	)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	capture := &recordingCapture{}
	settings := testSettings(nodeID)
	// No second connection, which would handle the message again.
	settings.ReconnectInitialSeconds, settings.ReconnectMaxSeconds = 60, 60
	client, cancel, _ := startClient(t, store, settings)
	client.SetUnexpectedExceptionCapture(capture.capture)

	testwait.Eventually(t, func() bool {
		operations, _ := capture.snapshot()
		return len(operations) >= 1
	}, "the mismatched desired state to reach the wrapped handling")
	cancel()

	operations, errors := capture.snapshot()
	if len(operations) != 1 {
		t.Fatalf("the capture wrapped %d handlings (%v), want exactly the one message", len(operations), operations)
	}
	if operations[0] != "node connection to the control plane: desired_state" {
		t.Fatalf("the capture's operation = %q, want the connection and the payload named", operations[0])
	}
	if errors[0] == nil {
		t.Fatal("the wrapped handling reported no error; the mismatched node id must still fail")
	}
	if !strings.Contains(errors[0].Error(), "another-node") {
		t.Fatalf("the wrapped error = %q, want the handler's own reason carried through unchanged", errors[0].Error())
	}
}

// recordingFailureRecorder records every call the unexpected-exception
// recorder made on this client's behalf.
type recordingFailureRecorder struct {
	mu         sync.Mutex
	operations []string
	errors     []error
}

func (r *recordingFailureRecorder) record(
	ctx context.Context, err error, operation string,
) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.operations = append(r.operations, operation)
	r.errors = append(r.errors, err)
	return ""
}

func (r *recordingFailureRecorder) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.operations)
}

func (r *recordingFailureRecorder) recorded() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.operations) != 1 {
		return "", nil
	}
	return r.operations[0], r.errors[0]
}

// all returns every recorded operation and error, in order.
func (r *recordingFailureRecorder) all() ([]string, []error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.operations...), append([]error(nil), r.errors...)
}

// first is the streak's opening failure, for the sites that report every
// pass.
func (r *recordingFailureRecorder) first() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.operations) == 0 {
		return "", nil
	}
	return r.operations[0], r.errors[0]
}

// TestADeliveryFailureIsReportedOncePerStreamNotOncePerRetry pins the rule
// the stuck notice broke: a delivery failure that lasts is one error report
// and one log line per stream when it starts, a reminder while it lasts,
// never one line per retry. The store underneath is closed -- the shape of
// a persistently locked database -- so every round of every stream fails.
func TestADeliveryFailureIsReportedOncePerStreamNotOncePerRetry(t *testing.T) {
	// The timings are variables for exactly this: this test shortens them
	// so a streak and its reminders are observable in bounded time.
	originalRetry, originalMax, originalReminder := deliveryRetry, deliveryRetryMax, deliveryStillFailingReminder
	deliveryRetry, deliveryRetryMax, deliveryStillFailingReminder = time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() {
		deliveryRetry, deliveryRetryMax, deliveryStillFailingReminder = originalRetry, originalMax, originalReminder
	})

	store, nodeID, _ := openStoreWithEndpoints(t, "127.0.0.1:1")
	outbox := nodeevents.New(store, nodeID, nil)
	appendTestEvent(t, store, "event-1")
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	recorder := &recordingFailureRecorder{}
	client := New(testSettings(nodeID), store, outbox, nil)
	client.SetUnexpectedExceptionRecorder(recorder.record)
	deliveryLog := &logRecorder{}
	client.log = slog.New(deliveryLog)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	outbound := make(chan *platformv1.InferenceNodeMessage, 32)
	deliveryDone := make(chan struct{})
	go func() {
		defer close(deliveryDone)
		client.deliverNodeEvents(ctx, outbound, nodeevents.Cursors{})
	}()

	// The reminders are the evidence the rounds keep failing: each one
	// follows at least one more failed round. The loops are real
	// goroutine work against a real failing store -- the sanctioned
	// deadline-bounded poll.
	testwait.Eventually(t, func() bool {
		deliveryLog.mu.Lock()
		defer deliveryLog.mu.Unlock()
		return strings.Count(deliveryLog.String(), "still could not deliver") >= 9
	}, "the failing streams to keep failing and remind")
	cancel()
	select {
	case <-deliveryDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery loops did not stop within 5 seconds of cancellation")
	}

	if calls := recorder.calls(); calls != len(nodeevents.PayloadKinds()) {
		t.Fatalf("the recorder was called %d times, want one report per failing stream (%d)",
			calls, len(nodeevents.PayloadKinds()))
	}
	operations, recordedErrors := recorder.all()
	for index, operation := range operations {
		if operation != "deliver this inference node's events to the control plane" {
			t.Fatalf("the recorded operation = %q, want the delivery loop's own", operation)
		}
		if !strings.Contains(recordedErrors[index].Error(), "closed") {
			t.Fatalf("the recorded error = %v, want the store's own reason for refusing", recordedErrors[index])
		}
	}
	deliveryLog.mu.Lock()
	defer deliveryLog.mu.Unlock()
	if starts := strings.Count(deliveryLog.String(), "could not deliver this inference node's events to the control plane; retrying"); starts != len(nodeevents.PayloadKinds()) {
		t.Fatalf("the failure start was logged %d times, want once per stream:\n%s", starts, deliveryLog.String())
	}
}

// TestASetAsideEventIsReportedOnceAndTheStreamCarriesOn: an event this node
// can never deliver is one error report naming it, and the stream's later
// events reach the control plane.
func TestASetAsideEventIsReportedOnceAndTheStreamCarriesOn(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	// A row another release wrote: an error-report row whose message
	// carries a replica event, which this reader can never deliver.
	poison, err := proto.Marshal(&platformv1.NodeEvent{
		EventId: "poison",
		Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{
			InferenceServiceReplicaEvent: &platformv1.InferenceServiceReplicaEvent{EventId: "poison"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNodeEvent(context.Background(), "poison", nodeevents.PayloadKindErrorReport, poison, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	report := &platformv1.NodeEvent{
		EventId:    "report-2",
		OccurredAt: timestamppb.Now(),
		Payload: &platformv1.NodeEvent_ErrorReport{ErrorReport: &platformv1.ErrorReport{
			ErrorReportId: "___probe___-report-2", InferenceNodeId: nodeID,
		}},
	}
	if _, err := nodeevents.New(store, nodeID, nil).Append(
		context.Background(), report, nodeevents.PayloadKindErrorReport, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	recorder := &recordingFailureRecorder{}
	startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetUnexpectedExceptionRecorder(recorder.record)
	})

	testwait.Eventually(t, func() bool { return len(fake.ReceivedEvents()) >= 1 }, "the report behind the set-aside event")
	received := fake.ReceivedEvents()
	if received[0].EventID != "report-2" || received[0].EventSequence != 2 {
		t.Fatalf("received %v, want report-2 at sequence 2", received)
	}
	testwait.Eventually(t, func() bool { return recorder.calls() >= 1 }, "the set-aside report")
	_, recorded := recorder.recorded()
	if recorded == nil || !strings.Contains(recorded.Error(), "error-report event 1 can never be delivered and was set aside") {
		t.Fatalf("the recorded error = %v, want the set-aside naming the event", recorded)
	}
}

// TestANodeWithoutATransferClientSaysSoAndAnswersNothing pins the
// no-transfer-client refusal: a client built without a transfer
// client logs the transfer it cannot serve — naming it — rather than dropping
// it in silence, and answers nothing; the control plane's deadline closes the
// transfer.
func TestANodeWithoutATransferClientSaysSoAndAnswersNothing(t *testing.T) {
	client := New(testSettings("node-without-a-transfer-client"), nil, nil, nil)
	warnings := &logRecorder{}
	client.log = slog.New(warnings)
	outbound := make(chan *platformv1.InferenceNodeMessage, 32)
	perConnection := &connectionState{outbound: outbound}

	request := &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_FileTransferRequest{
			FileTransferRequest: &platformv1.FileTransferRequest{
				FileTransferId: "transfer-7",
				Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
				ResourceName: "inference-nodes/0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c10/" +
					"error-reports/0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c11/package.zip",
			},
		},
	}
	if err := client.handleControlPlaneMessage(context.Background(), request, perConnection); err != nil {
		t.Fatalf("the unservable request ended the connection: %v", err)
	}

	warnings.mu.Lock()
	text := warnings.String()
	warnings.mu.Unlock()
	if !strings.Contains(text, "transfer-7") {
		t.Fatalf("the refusal = %q, want it to name the transfer it is refusing", text)
	}
	if !strings.Contains(text, "without a file transfer client") {
		t.Fatalf("the refusal = %q, want it to say why nothing was uploaded", text)
	}
	if len(outbound) != 0 {
		t.Fatalf("the unservable request queued %d message(s), want nothing answered", len(outbound))
	}
}

// recordingReconciliationFailureRecorder records every rejected
// desired-state record the client made on the recorder seam.
type recordingReconciliationFailureRecorder struct {
	mu       sync.Mutex
	failures []ReconciliationFailure
}

func (r *recordingReconciliationFailureRecorder) record(
	_ context.Context, failure ReconciliationFailure,
) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, failure)
	return ""
}

func (r *recordingReconciliationFailureRecorder) recorded() []ReconciliationFailure {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ReconciliationFailure(nil), r.failures...)
}

// TestRejectedDesiredStatesAreDurablyRecorded pins the durable rejection
// record: a desired state this node
// refuses is not merely answered REJECTED and forgotten — the refusal is
// durably recorded with the same code and message the result carries,
// naming this node and the rejected revision, so an operator can find the
// rejection in the node's error reports after the fact: the stale
// revision, refused after persistence.
func TestRejectedDesiredStatesAreDurablyRecorded(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	recorder := &recordingReconciliationFailureRecorder{}
	_, _, _ = startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetReconciliationFailureRecorder(recorder.record)
	})

	fake.SetMessagesAfterConfirmation(
		testDesiredState(nodeID, 5),
		testDesiredState(nodeID, 4),
	)
	testwait.Eventually(t, func() bool {
		return len(fake.ReceivedDesiredStateResults()) >= 3
	}, "the acceptance and the stale rejection")

	recorded := recorder.recorded()
	if len(recorded) != 1 || recorded[0].Code != "stale-desired-state-revision" {
		t.Fatalf("recorded rejections = %+v, want exactly the stale rejection", recorded)
	}
	stale := recorded[0]
	if stale.Domain != "inference-nodes" || stale.Operation != "apply desired state" {
		t.Fatalf("the stale record = %+v, want the rejection record's domain and operation", stale)
	}
	if stale.InvolvedObjectIDs["inference_node_id"] != nodeID || stale.InvolvedObjectIDs["desired_state_revision"] != "4" {
		t.Fatalf("the stale record's involved ids = %v, want this node and revision 4", stale.InvolvedObjectIDs)
	}
	if !strings.Contains(stale.Message, "older than the last accepted revision") {
		t.Fatalf("the stale record's message = %q, want the stale-revision reason", stale.Message)
	}
	// The record says exactly what the result on the wire says.
	var rejectedResultMessage string
	for _, result := range fake.ReceivedDesiredStateResults() {
		if result.DesiredStateRevision == 4 && result.State == "APPLY_STATE_REJECTED" {
			rejectedResultMessage = result.ErrorMessage
		}
	}
	if rejectedResultMessage == "" || rejectedResultMessage != stale.Message {
		t.Fatalf("the result's message = %q, want the record's %q", rejectedResultMessage, stale.Message)
	}
	// Only the rejections are recorded: the accepted revision 5 leaves no
	// refusal behind.
	for _, failure := range recorder.recorded() {
		if failure.InvolvedObjectIDs["desired_state_revision"] == "5" {
			t.Fatalf("the accepted revision was recorded as a refusal: %+v", failure)
		}
	}
}

func TestNextReconnectBackoffDoublesAndCaps(t *testing.T) {
	settings := Settings{ReconnectInitialSeconds: 1, ReconnectMaxSeconds: 10}

	cases := []struct {
		name            string
		current         float64
		completed       bool
		stayedUpSeconds float64
		want            float64
	}{
		{"doubles after a failed cycle", 1, false, 0, 2},
		{"caps at the maximum", 8, false, 0, 10},
		{"stays at the maximum", 10, false, 0, 10},
		{
			"a completed connection resets to the floor",
			10, true, 10, 1,
		},
		{
			"a connection that only flapped keeps the accumulated backoff",
			10, true, 9.9, 10,
		},
		{
			"a failed cycle ignores the stayed-up value",
			10, false, 300, 10,
		},
	}
	for _, testCase := range cases {
		if got := nextReconnectBackoff(testCase.current, testCase.completed, testCase.stayedUpSeconds, settings); got != testCase.want {
			t.Errorf("%s: nextReconnectBackoff(%v, %v, %v) = %v, want %v",
				testCase.name, testCase.current, testCase.completed, testCase.stayedUpSeconds, got, testCase.want)
		}
	}
}

// recordedLogs is a slog handler that keeps every record's message, so a
// test can wait for a fact the client logs from its own goroutine.
type recordedLogs struct {
	mu       sync.Mutex
	messages []string
}

func (r *recordedLogs) Enabled(context.Context, slog.Level) bool { return true }

func (r *recordedLogs) Handle(_ context.Context, record slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, record.Message)
	return nil
}

func (r *recordedLogs) WithAttrs(attrs []slog.Attr) slog.Handler { return r }
func (r *recordedLogs) WithGroup(name string) slog.Handler       { return r }

func (r *recordedLogs) has(message string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.messages, message)
}

// TestAStableConnectionResetsTheReconnectBackoff: the fake flaps first
// (every confirmed connection closes at once, so the backoff accumulates),
// then holds every confirmed connection open past ReconnectMaxSeconds, and
// the cycle that follows the first stable connection must log the reset and
// carry the floor backoff into it.
func TestAStableConnectionResetsTheReconnectBackoff(t *testing.T) {
	settings := testSettings("reset-test-node")
	fake := startFake(t, fakecontrolplane.WithCloseAfterConfirmation())
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	settings.InferenceNodeID = nodeID
	settings = withNodeIdentity(t, settings)

	logs := &recordedLogs{}
	outbox := nodeevents.New(store, nodeID, nil)
	client := New(settings, store, outbox, slog.New(logs))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = client.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Error("the client did not stop within 5 seconds of cancellation")
		}
	})

	// Flap until several failed-to-hold cycles have grown the backoff.
	testwait.Eventually(t, func() bool { return fake.ConnectionCount() >= 4 }, "the flapping connections to accumulate a backoff")

	// Every later connection is a stable one: held open past
	// ReconnectMaxSeconds (0.1s in testSettings), then closed.
	fake.HoldStreamsFor(150 * time.Millisecond)

	testwait.Eventually(t, func() bool {
		return logs.has("the reconnect backoff reset after a stable connection")
	}, "the stable connection to reset the reconnect backoff")
	if client.Status().Handshakes < 2 {
		t.Fatalf("handshakes = %d, want the reconnect after the stable connection to complete", client.Status().Handshakes)
	}
}

// TestStopHalfClosesTheStreamInsteadOfResettingIt: Stop ends the management
// stream with a clean half-close the control plane reads as io.EOF, never a
// reset, right after the drains queued their messages (#112). CloseSend only
// queues END_STREAM; a cancel that reached the transport first dropped it
// and wrote RST_STREAM in about 4 of 10 stops. Every stop is repeated so the
// race, when present, shows.
func TestStopHalfClosesTheStreamInsteadOfResettingIt(t *testing.T) {
	const stops = 50
	for attempt := range stops {
		fake := startFake(t)
		store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
		// A transfer that finishes during the drain: its completion is the
		// last message queued before the half-close, the case the issue
		// measured.
		transfer := &completingFileTransferHandler{}
		client, _, done := startClient(t, store, testSettings(nodeID))
		client.SetFileTransferHandler(transfer)
		testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")

		client.Stop()
		if err := <-done; err != nil {
			t.Fatalf("stop %d: Run() = %v, want nil", attempt+1, err)
		}
		testwait.Eventually(t, func() bool { return len(fake.StreamEnds()) == 1 },
			"the fake control plane to record how the stream ended")
		if end := fake.StreamEnds()[0]; end != fakecontrolplane.StreamEndHalfClosed {
			t.Fatalf("stop %d of %d: the control plane read the stream end as %q, want %q",
				attempt+1, stops, end, fakecontrolplane.StreamEndHalfClosed)
		}
	}
}

// completingFileTransferHandler sends one transfer completion on the
// connection from inside the drain, the way a transfer that finishes while
// Stop drains queues its completion last.
type completingFileTransferHandler struct {
	fakeFileTransferHandler
	senderMu sync.Mutex
	sender   func(context.Context, *platformv1.InferenceNodeMessage) error
}

func (h *completingFileTransferHandler) Attach(
	sender func(context.Context, *platformv1.InferenceNodeMessage) error,
	controlPlaneAddress string,
) {
	h.fakeFileTransferHandler.Attach(sender, controlPlaneAddress)
	h.senderMu.Lock()
	h.sender = sender
	h.senderMu.Unlock()
}

func (h *completingFileTransferHandler) Drain(ctx context.Context, timeout time.Duration) []string {
	h.senderMu.Lock()
	sender := h.sender
	h.senderMu.Unlock()
	if sender != nil {
		_ = sender(ctx, &platformv1.InferenceNodeMessage{
			MessageId: "___probe___-transfer-completion",
			Payload: &platformv1.InferenceNodeMessage_FileTransferCompleted{
				FileTransferCompleted: &platformv1.FileTransferCompleted{FileTransferId: "___probe___-transfer"},
			},
		})
	}
	return h.fakeFileTransferHandler.Drain(ctx, timeout)
}
