// The machine followers' tests: the inference API tunnel and the metrics
// writes dial the control-plane machine the management stream connected
// through, sending its host name as the TLS server name (none for an IP
// address), and move with it when the management stream rotates to another
// machine; the desired state only switches them on and off.
package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/controlplanemachine"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel/fakegateway"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testedge"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// desiredStateSwitching builds a desired state whose connections switch
// the inference API tunnel and the metrics writes, with the URLs the
// control plane derives; the node reads only the switches.
func desiredStateSwitching(gateway, metrics bool) *platformv1.DesiredState {
	return &platformv1.DesiredState{
		InferenceNodeId: "node-wire-1",
		Connections: &platformv1.ConnectionSpec{
			InferenceApiTunnelEnabled: gateway,
			MetricsForwardingEnabled:  metrics,
		},
	}
}

// gatewayMachine is a fake API gateway's inference port from the fakes'
// shared test root, the root the node identities are issued by, for a test
// that dials the gateway directly: the edge certificate names the loopback
// address the test dials, and the transport endpoint's certificate and the
// node's verification come from the same root.
func gatewayMachine(t *testing.T) *fakegateway.Machine {
	t.Helper()
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := authority.ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatalf("issuing the fake machine's edge certificate: %v", err)
	}
	endpointCertificate, err := authority.ServerCertificate(transport.TransportEndpointURI)
	if err != nil {
		t.Fatalf("issuing the fake machine's endpoint certificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(authority.Certificate)
	return &fakegateway.Machine{Certificate: certificate, EndpointCertificate: endpointCertificate, ClientRoots: roots}
}

// testNodeIdentity writes a node identity from the fakes' shared root.
func testNodeIdentity(t *testing.T, dataDirectory, inferenceNodeID string) nodeidentity.Directory {
	t.Helper()
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentity(dataDirectory, inferenceNodeID)
	if err != nil {
		t.Fatalf("writing the node identity: %v", err)
	}
	return identity
}

// writeFakeVmagent is a vmagent stand-in that prints its arguments and
// waits to be stopped.
func writeFakeVmagent(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vmagent")
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\necho \"vmagent $*\"; sleep 30\n"), 0o755); err != nil { //nolint:gosec // an executable test script
		t.Fatalf("writing the fake vmagent: %v", err)
	}
	return path
}

// controlPlaneMachine is one control-plane machine as a node meets it: the
// fake control plane behind its edge, and a fake API gateway the edge routes
// the tunnel's path to.
type controlPlaneMachine struct {
	controlPlane *fakecontrolplane.Server
	gateway      *fakegateway.Server
}

func startControlPlaneMachine(t *testing.T) *controlPlaneMachine {
	t.Helper()
	controlPlane, err := fakecontrolplane.Start("")
	if err != nil {
		t.Fatalf("starting the fake control plane: %v", err)
	}
	t.Cleanup(controlPlane.Stop)
	// Behind the edge: plain HTTP/2, the edge terminating the node's TLS.
	gateway, err := fakegateway.Start("tcp", "127.0.0.1:0", nil)
	if err != nil {
		t.Fatalf("starting the fake API gateway: %v", err)
	}
	t.Cleanup(gateway.Stop)
	controlPlane.Edge().Route(testedge.PathInferenceAPITunnel, gateway.Target(), true)
	return &controlPlaneMachine{controlPlane: controlPlane, gateway: gateway}
}

// address is the machine's address as the node dials it: by host name, so
// the server name the node sends is visible on the machine's edge.
func (m *controlPlaneMachine) address() string {
	_, port, err := net.SplitHostPort(m.controlPlane.Address())
	if err != nil {
		panic(fmt.Sprintf("the fake control plane's address %q has no port: %v", m.controlPlane.Address(), err))
	}
	return net.JoinHostPort("localhost", port)
}

// serverNames are the server names the machine's edge saw, one per
// connection.
func (m *controlPlaneMachine) serverNames() []string { return m.controlPlane.Edge().ServerNames() }

// followedNode is a management client, the tunnel, and the metrics writes
// composed with the followers the way runNode composes them.
type followedNode struct {
	client  *managementstream.Client
	tunnel  *inferenceapitunnel.TunnelClient
	vmagent *telemetry.VmagentReconciler
	machine *controlplanemachine.Current
}

// runFollowedNode runs a followed node whose endpoints are the addresses
// until the test ends.
func runFollowedNode(t *testing.T, desiredState *platformv1.DesiredState, addresses ...string) *followedNode {
	t.Helper()
	return runFollowedNodeWithTopology(t, desiredState, nil, addresses...)
}

// runFollowedNodeWithTopology is runFollowedNode with a control-plane
// topology stored before the node starts (nil stores none).
func runFollowedNodeWithTopology(
	t *testing.T, desiredState *platformv1.DesiredState, topology *platformv1.ControlPlaneTopology, addresses ...string,
) *followedNode {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dataDirectory := t.TempDir()
	store, err := state.Open(filepath.Join(dataDirectory, "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	inferenceNodeID, err := store.Initialize(ctx, "", addresses)
	if err != nil {
		t.Fatal(err)
	}
	if topology != nil {
		if _, err := store.StoreControlPlaneTopology(ctx, topology); err != nil {
			t.Fatalf("storing the control-plane topology: %v", err)
		}
	}
	identity := testNodeIdentity(t, dataDirectory, inferenceNodeID)
	logger := slog.New(slog.DiscardHandler)
	node := &followedNode{machine: controlplanemachine.New()}
	node.client = managementstream.New(managementstream.Settings{
		InferenceNodeID:         inferenceNodeID,
		DisplayName:             "followed-node",
		BootID:                  "boot",
		Version:                 "3.1.0-test",
		ReconnectInitialSeconds: 0.02,
		ReconnectMaxSeconds:     0.1,
		SameEndpointRetryCount:  1,
		NodeIdentity:            identity,
		ControlPlaneMachine:     node.machine,
	}, store, nodeevents.New(store, inferenceNodeID, logger), logger)
	node.tunnel = inferenceapitunnel.NewTunnelClient(inferenceNodeID, "v1",
		func() []inferenceapitunnel.ReplicaForRoutes { return nil }, logger,
		grpctransport.FromDirectory(identity, nil))
	fakeVmagent := writeFakeVmagent(t)
	node.vmagent, err = telemetry.NewVmagentReconciler(dataDirectory, diagnostics.SocketPath(dataDirectory),
		telemetry.NewMetricsRelay(identity, logger), func() string { return fakeVmagent }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	followers := &machineFollowers{machine: node.machine, tunnel: node.tunnel, vmagent: node.vmagent, logger: logger}
	followers.reconcileInferenceAPITunnel(desiredState)
	if _, err := node.vmagent.Reconcile(ctx, desiredState); err != nil {
		t.Fatalf("switching the metrics writes: %v", err)
	}

	loops := []func(){
		func() { _ = node.client.Run(ctx) },
		func() { _ = node.tunnel.Run(ctx) },
		func() { followers.run(ctx, node.client.CredentialsChanged()) },
	}
	done := make(chan struct{}, len(loops))
	for _, loop := range loops {
		go func() { loop(); done <- struct{}{} }()
	}
	t.Cleanup(func() {
		node.tunnel.Stop()
		cancel()
		for range loops {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("a run loop did not end within 5 seconds of cancellation")
			}
		}
		_ = node.vmagent.Close(context.Background())
		_ = store.Close()
	})
	return node
}

// followsTo reports whether every connection is on the machine at address:
// the management stream, the tunnel, and the metrics writes.
func (n *followedNode) followsTo(address string) bool {
	status := n.client.Status()
	tunnel := n.tunnel.ConnectionStatus()
	// The metrics writes go through the relay, so their destination is the
	// metrics connection on the machine, and vmagent writes to the relay.
	writeDestination := "https://" + address + "/inference-node/v1/connect/metrics"
	return status.Connected && status.ControlPlaneAddress == address && n.machine.Address() == address &&
		tunnel.GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED &&
		tunnel.GetEndpoint() == "grpcs://"+address &&
		n.vmagent.ConnectionStatus().GetEndpoint() == writeDestination &&
		strings.Contains(n.vmagent.State().Stdout, "-remoteWrite.url=http://127.0.0.1:8430/api/v1/write")
}

// TestEveryConnectionFollowsTheManagementStreamToAnotherMachine is the
// rotation: the management stream connects through one control-plane
// machine, the inference API tunnel and the metrics writes go to the same
// machine, every connection sending the machine's host name as its server
// name, and when that machine goes away the stream rotates to the other one
// and both follow it together.
func TestEveryConnectionFollowsTheManagementStreamToAnotherMachine(t *testing.T) {
	first, second := startControlPlaneMachine(t), startControlPlaneMachine(t)
	node := runFollowedNode(t, desiredStateSwitching(true, true), first.address(), second.address())

	testwait.Eventually(t, func() bool { return node.client.Status().Connected }, "the management stream to connect")
	current, other := first, second
	if node.client.Status().ControlPlaneAddress == second.address() {
		current, other = second, first
	}
	// The tunnel's and the metrics writes' work runs in goroutines and a
	// real child process: the deadline-bounded poll is the join.
	testwait.Eventually(t, func() bool { return node.followsTo(current.address()) },
		"the tunnel and the metrics writes to follow the management stream's machine")
	// Two connections at least -- the management stream's and the
	// tunnel's -- every one sending the dialled host name.
	testwait.Eventually(t, func() bool { return len(current.serverNames()) >= 2 },
		"the machine's edge to see the management stream's and the tunnel's connections")
	for _, name := range current.serverNames() {
		if name != "localhost" {
			t.Fatalf("server names = %v, want the dialled host name localhost on every connection", current.serverNames())
		}
	}
	// The other machine is announced, so the node checks that it can reach it
	// (a short connection, closed before any registration): it serves the
	// node nothing before the rotation, no management stream and no tunnel.
	if registered := other.controlPlane.Registrations(); len(registered) != 0 {
		t.Fatalf("the other machine took %d registrations before the rotation, want none", len(registered))
	}
	if hellos := other.gateway.Hellos(); len(hellos) != 0 {
		t.Fatalf("the other machine's gateway saw %d tunnels before the rotation, want none", len(hellos))
	}

	// The machine goes away: every connection moves to the other one.
	current.controlPlane.Stop()
	testwait.Eventually(t, func() bool { return node.followsTo(other.address()) },
		"the management stream, the tunnel, and the metrics writes to move to the other machine together")
	for _, name := range other.serverNames() {
		if name != "localhost" {
			t.Fatalf("server names = %v, want the dialled host name localhost on every connection", other.serverNames())
		}
	}
	if hellos := other.gateway.Hellos(); len(hellos) == 0 {
		t.Fatal("the other machine's API gateway saw no tunnel hello")
	}
}

// TestTheTunnelNamesTheMachineTheTopologyNamesForItsAddress: the stored
// topology names a machine for the address the management stream connects
// through, and the inference API tunnel's hello says it meant to reach that
// machine.
func TestTheTunnelNamesTheMachineTheTopologyNamesForItsAddress(t *testing.T) {
	const machineID = "4cbf4a5d-a831-4ed5-8d0f-7f5738559e13"
	machine := startControlPlaneMachine(t)
	host, port, err := net.SplitHostPort(machine.address())
	if err != nil {
		t.Fatal(err)
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	topology := &platformv1.ControlPlaneTopology{
		TopologyRevision: 1,
		Endpoints: []*platformv1.ControlPlaneEndpoint{{
			ControlPlaneNodeId: machineID, Address: host, ManagementPort: uint32(portNumber), Enabled: true,
		}},
	}
	node := runFollowedNodeWithTopology(t, desiredStateSwitching(true, false), topology, machine.address())
	testwait.Eventually(t, func() bool { return node.machine.ControlPlaneNodeID() == machineID },
		"the management stream to record the machine the topology names for its address")
	testwait.Eventually(t, func() bool {
		hellos := machine.gateway.Hellos()
		return len(hellos) >= 1 && hellos[len(hellos)-1].GetDialedControlPlaneNodeId() == machineID
	}, "the tunnel's hello to name the machine")
}

// TestATopologyArrivingAfterTheHandshakeNamesTheMachine: a node that joined
// through an install address learns its machine from the first topology,
// which arrives on the stream already open; the tunnel dials that machine
// from then on, without waiting for the stream to reconnect.
func TestATopologyArrivingAfterTheHandshakeNamesTheMachine(t *testing.T) {
	const machineID = "4cbf4a5d-a831-4ed5-8d0f-7f5738559e13"
	machine := startControlPlaneMachine(t)
	host, port, err := net.SplitHostPort(machine.address())
	if err != nil {
		t.Fatal(err)
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	node := runFollowedNode(t, desiredStateSwitching(true, false), machine.address())
	testwait.Eventually(t, func() bool { return node.client.Status().Connected }, "the management stream to connect")
	if node.machine.ControlPlaneNodeID() != "" {
		t.Fatalf("the install address names machine %q before any topology", node.machine.ControlPlaneNodeID())
	}
	machine.controlPlane.PushTopology(&platformv1.ControlPlaneTopology{
		TopologyRevision: 1,
		Endpoints: []*platformv1.ControlPlaneEndpoint{{
			ControlPlaneNodeId: machineID, Address: host, ManagementPort: uint32(portNumber), Enabled: true,
		}},
	})
	testwait.Eventually(t, func() bool { return node.machine.ControlPlaneNodeID() == machineID },
		"the topology on the open stream to name the machine")
	testwait.Eventually(t, func() bool {
		hellos := machine.gateway.Hellos()
		return len(hellos) >= 1 && hellos[len(hellos)-1].GetDialedControlPlaneNodeId() == machineID
	}, "the tunnel to dial the machine the topology named")
}

// TestADisabledTunnelStaysDisconnectedOnTheCurrentMachine: the desired
// state's switch decides whether the tunnel connects at all; with it off
// the tunnel idles disconnected whatever machine the stream is on, and
// switching it on connects to that machine.
func TestADisabledTunnelStaysDisconnectedOnTheCurrentMachine(t *testing.T) {
	gateway, err := fakegateway.Start("tcp", "127.0.0.1:0", gatewayMachine(t))
	if err != nil {
		t.Fatalf("starting the fake API gateway: %v", err)
	}
	t.Cleanup(gateway.Stop)
	logger := slog.New(slog.DiscardHandler)
	identity := testNodeIdentity(t, t.TempDir(), "0b5f1c9e-0000-4000-8000-0000000000c2")
	tunnel := inferenceapitunnel.NewTunnelClient("node-wire-2", "v1",
		func() []inferenceapitunnel.ReplicaForRoutes { return nil }, logger,
		grpctransport.FromDirectory(identity, nil))
	machine := controlplanemachine.New()
	followers := &machineFollowers{machine: machine, tunnel: tunnel, logger: logger}
	ctx, cancel := context.WithCancel(context.Background())
	tunnelDone := make(chan error, 1)
	go func() { tunnelDone <- tunnel.Run(ctx) }()
	t.Cleanup(func() {
		tunnel.Stop()
		cancel()
		<-tunnelDone
	})

	// The machine is known, the switch is off: nothing is dialled.
	machine.Set(gateway.Target(), "")
	followers.reconcileInferenceAPITunnel(desiredStateSwitching(false, false))
	if status := tunnel.ConnectionStatus(); status.GetPhase() != platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED {
		t.Fatalf("connection phase = %v, want DISCONNECTED while switched off", status.GetPhase())
	}

	// Switched on: the tunnel connects to the machine.
	followers.reconcileInferenceAPITunnel(desiredStateSwitching(true, false))
	testwait.Eventually(t, func() bool {
		return tunnel.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED
	}, "the tunnel to connect once switched on")
	if status := tunnel.ConnectionStatus(); status.GetEndpoint() != "grpcs://"+gateway.Target() {
		t.Fatalf("tunnel endpoint = %q, want the current machine", status.GetEndpoint())
	}

	// Switched off again: the tunnel disconnects and the gateway sees no
	// further connection.
	followers.reconcileInferenceAPITunnel(desiredStateSwitching(false, false))
	testwait.Eventually(t, func() bool {
		return tunnel.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED
	}, "the tunnel to disconnect once switched off")
	if opened := gateway.StreamsOpened(); opened != 1 {
		t.Fatalf("streams opened = %d, want 1 (the loop idles while switched off)", opened)
	}
}
