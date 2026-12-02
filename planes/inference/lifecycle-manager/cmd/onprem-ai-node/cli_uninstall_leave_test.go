package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
)

func leaveInventoryFor(t *testing.T, inferenceNodeID string, addresses ...string) uninstallInventory {
	t.Helper()
	dataDirectory := t.TempDir()
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.NodeIdentity(dataDirectory, inferenceNodeID); err != nil {
		t.Fatal(err)
	}
	return uninstallInventory{
		rootedDataDirectory:   dataDirectory,
		inferenceNodeID:       inferenceNodeID,
		controlPlaneAddresses: addresses,
	}
}

// closedAddress is a loopback address nothing listens on.
func closedAddress(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}

// TestLeaveRemovesTheNodeTheCertificateNames: the call over mutual TLS
// removes exactly the node its certificate names, after an unreachable
// endpoint was tried first.
func TestLeaveRemovesTheNodeTheCertificateNames(t *testing.T) {
	fake := startFakeForLeave(t)
	nodeID := "00000000-0000-4000-8000-00000000c001"
	unreachable := closedAddress(t)
	outcome := leaveControlPlaneWithin(context.Background(), leaveInventoryFor(t, nodeID, unreachable, fake.Address()), 10*time.Second)
	if !outcome.removed || outcome.controlPlaneAddress != fake.Address() {
		t.Fatalf("outcome = %+v, want removed at %s", outcome, fake.Address())
	}
	if leaves := fake.Leaves(); len(leaves) != 1 || leaves[0] != nodeID {
		t.Fatalf("leaves = %v, want %s", leaves, nodeID)
	}
}

// TestLeaveWithNoAnswerNamesTheEndpoint: an unreachable control plane is a
// reason with its endpoint, inside the budget.
func TestLeaveWithNoAnswerNamesTheEndpoint(t *testing.T) {
	unreachable := closedAddress(t)
	outcome := leaveControlPlaneWithin(context.Background(),
		leaveInventoryFor(t, "00000000-0000-4000-8000-00000000c003", unreachable), 5*time.Second)
	if outcome.removed || !strings.Contains(outcome.reason, unreachable) {
		t.Fatalf("outcome = %+v, want the endpoint in the reason", outcome)
	}
}

// TestLeaveWithoutACertificateKeepsTheManualReason: nothing to prove the
// node's identity with.
func TestLeaveWithoutACertificateKeepsTheManualReason(t *testing.T) {
	outcome := leaveControlPlaneWithin(context.Background(), uninstallInventory{
		rootedDataDirectory:   t.TempDir(),
		controlPlaneAddresses: []string{"cp.example.com:8451"},
	}, time.Second)
	if outcome.removed || outcome.reason != noCertificateLeaveReason || outcome.controlPlaneAddress != "cp.example.com:8451" {
		t.Fatalf("outcome = %+v", outcome)
	}
}

// TestUninstallTellsTheRealControlPlane: the uninstall's leave step with no
// seam calls the real LeaveInferenceNode, and the summary says the control
// plane removed the node.
func TestUninstallTellsTheRealControlPlane(t *testing.T) {
	fake := startFakeForLeave(t)
	fixture := newUninstallFixture(t)
	fixture.pointAt(t, fake.Address())
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.NodeIdentity(fixture.rootedDataDirectory(), fixture.nodeID); err != nil {
		t.Fatal(err)
	}
	fixture.useRealLeave = true
	if code := fixture.run(t, "--yes", "--remove-data"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "The control plane at "+fake.Address()+" removed it") {
		t.Fatalf("summary:\n%s", fixture.stdout.String())
	}
	if !fake.IsRemoved(fixture.nodeID) {
		t.Fatal("the control plane does not hold the node as removed")
	}
}

func startFakeForLeave(t *testing.T) *fakecontrolplane.Server {
	t.Helper()
	fake, err := fakecontrolplane.Start("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Stop)
	return fake
}
