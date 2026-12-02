package managementstream

import (
	"context"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// The recovery-list fallback (docs/architecture/inference-mesh-connectivity.md):
// a node whose announced address does not work connects through an address it
// used before, reports why, records the switch in its audit ledger, keeps
// trying the announced address in the background, and switches back to it
// without a restart once it works.

// recordedSwitches collects the audit ledger's switch records.
type recordedSwitches struct {
	mu       sync.Mutex
	switches []ControlPlaneAddressSwitch
}

func (r *recordedSwitches) record(_ context.Context, change ControlPlaneAddressSwitch) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.switches = append(r.switches, change)
	return nil
}

func (r *recordedSwitches) all() []ControlPlaneAddressSwitch {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.switches)
}

// recoveryScenario is a node whose accepted topology announces one control
// plane (announced) and which connected through another before (recovery),
// which the topology no longer announces.
func recoveryScenario(t *testing.T) (announced, recovery *fakecontrolplane.Server, store *state.Store, nodeID string) {
	t.Helper()
	announced = startFake(t)
	recovery = startFake(t)
	announced.SetRefuseRegistrations(true)
	store, nodeID, _ = openStoreWithEndpoints(t, recovery.Address())
	ctx := context.Background()
	if err := store.RecordSuccessfulConnection(ctx, recovery.Address()); err != nil {
		t.Fatalf("recording the earlier connection: %v", err)
	}
	host, portText, err := net.SplitHostPort(announced.Address())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreControlPlaneTopology(ctx, &platformv1.ControlPlaneTopology{
		TopologyRevision: 1,
		Endpoints: []*platformv1.ControlPlaneEndpoint{{
			ControlPlaneNodeId: fakecontrolplane.ControlPlaneNodeID,
			Address:            host,
			ManagementPort:     uint32(port), //nolint:gosec // a loopback listener's port
			Enabled:            true,
		}},
	}); err != nil {
		t.Fatalf("storing the topology: %v", err)
	}
	candidates, err := store.ControlPlaneConnectionCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates.Announced) != 1 || candidates.Announced[0].ControlPlaneAddress != announced.Address() ||
		len(candidates.Recovery) != 1 || candidates.Recovery[0].ControlPlaneAddress != recovery.Address() {
		t.Fatalf("candidates = %+v, want the announced fake announced and the other on the recovery list", candidates)
	}
	return announced, recovery, store, nodeID
}

func startRecoveryClient(
	t *testing.T, store *state.Store, nodeID string, switches *recordedSwitches,
) *Client {
	t.Helper()
	client, _, _ := startClient(t, store, testSettings(nodeID), func(client *Client) {
		client.SetNodeData(&fakeNodeData{
			inventory:     &platformv1.NodeHardwareInventory{SchemaVersion: 2},
			dataDirectory: "/data",
		})
		client.SetControlPlaneAddressSwitchRecorder(switches.record)
	})
	return client
}

func TestANodeOnItsRecoveryAddressReportsWhyAndSwitchesBackWhenTheAnnouncedAddressWorks(t *testing.T) {
	announced, recovery, store, nodeID := recoveryScenario(t)
	switches := &recordedSwitches{}
	client := startRecoveryClient(t, store, nodeID, switches)

	// The announced address refuses; the node connects through the
	// recovery address and its first snapshot there says so.
	testwait.Eventually(t, func() bool { return len(recovery.ReceivedSnapshots()) >= 1 },
		"the snapshot sent through the recovery address")
	snapshot := recovery.ReceivedSnapshots()[0]
	if snapshot.ThroughRecoveryEndpoint == nil || !*snapshot.ThroughRecoveryEndpoint {
		t.Fatalf("snapshot through recovery = %v, want true", snapshot.ThroughRecoveryEndpoint)
	}
	if !slices.Equal(snapshot.UnreachableAnnounced, []string{announced.Address()}) || !snapshot.UnreachableSinceSet {
		t.Fatalf("snapshot unreachable = %v since set %v, want the announced address and its time",
			snapshot.UnreachableAnnounced, snapshot.UnreachableSinceSet)
	}
	if got := switches.all(); len(got) != 1 || !got[0].ToRecovery || got[0].Address != recovery.Address() ||
		!slices.Equal(got[0].UnreachableAnnounced, []string{announced.Address()}) || got[0].UnreachableSince.IsZero() {
		t.Fatalf("switches = %+v, want one switch to the recovery address naming the announced one", got)
	}

	// The announced address starts working: the background attempt
	// switches the node to it, without a restart and without a new cycle
	// through the recovery address.
	announced.SetRefuseRegistrations(false)
	testwait.Eventually(t, func() bool { return len(announced.ReceivedSnapshots()) >= 1 },
		"the snapshot sent through the announced address after the switch")
	back := announced.ReceivedSnapshots()[0]
	if back.ThroughRecoveryEndpoint == nil || *back.ThroughRecoveryEndpoint || len(back.UnreachableAnnounced) != 0 ||
		back.UnreachableSinceSet {
		t.Fatalf("snapshot after the switch = %+v, want the fallback cleared", back)
	}
	testwait.Eventually(t, func() bool { return len(recovery.StreamEnds()) == 1 },
		"the recovery stream to end once the announced one took over")
	status := client.Status()
	if !status.Connected || status.ControlPlaneAddress != announced.Address() {
		t.Fatalf("status = %+v, want connected through %s", status, announced.Address())
	}
	if recovery.ConnectionCount() != 1 {
		t.Fatalf("recovery connections = %d, want 1: the switch is a handover, never a reconnect cycle",
			recovery.ConnectionCount())
	}
	if throughRecovery, unreachable, since := client.RecoveryFallback(); throughRecovery || unreachable != nil || !since.IsZero() {
		t.Fatalf("fallback after the switch = %v %v %v, want cleared", throughRecovery, unreachable, since)
	}
	got := switches.all()
	if len(got) != 2 || got[1].ToRecovery || got[1].Address != announced.Address() ||
		!slices.Equal(got[1].UnreachableAnnounced, []string{announced.Address()}) {
		t.Fatalf("switches = %+v, want the switch back recorded once", got)
	}
}

func TestANodeOnItsRecoveryAddressKeepsServingWhileTheAnnouncedAddressStaysUnreachable(t *testing.T) {
	announced, recovery, store, nodeID := recoveryScenario(t)
	switches := &recordedSwitches{}
	client := startRecoveryClient(t, store, nodeID, switches)

	testwait.Eventually(t, func() bool { return len(recovery.ReceivedSnapshots()) >= 1 },
		"the snapshot sent through the recovery address")
	refusalsBefore := announced.ConnectionCount()
	// The background attempt keeps trying the announced address on the
	// reconnect cadence: three more refused attempts after the connection.
	testwait.Eventually(t, func() bool { return announced.ConnectionCount() >= refusalsBefore+3 },
		"three background attempts on the announced address")

	status := client.Status()
	if !status.Connected || status.ControlPlaneAddress != recovery.Address() {
		t.Fatalf("status = %+v, want still connected through %s", status, recovery.Address())
	}
	if recovery.ConnectionCount() != 1 || len(recovery.StreamEnds()) != 0 {
		t.Fatalf("recovery connections = %d ends = %v, want the one stream still serving",
			recovery.ConnectionCount(), recovery.StreamEnds())
	}
	if len(announced.SessionIDs()) != 0 {
		t.Fatalf("announced sessions = %v, want none admitted", announced.SessionIDs())
	}
	throughRecovery, unreachable, since := client.RecoveryFallback()
	if !throughRecovery || !slices.Equal(unreachable, []string{announced.Address()}) || since.IsZero() {
		t.Fatalf("fallback = %v %v %v, want still reported", throughRecovery, unreachable, since)
	}
	if got := switches.all(); len(got) != 1 {
		t.Fatalf("switches = %+v, want one: a retry is not a switch", got)
	}
}

func TestANodeOnAnAnnouncedAddressReportsNoFallback(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	switches := &recordedSwitches{}
	startRecoveryClient(t, store, nodeID, switches)
	testwait.Eventually(t, func() bool { return len(fake.ReceivedSnapshots()) >= 1 }, "the snapshot")
	snapshot := fake.ReceivedSnapshots()[0]
	if snapshot.ThroughRecoveryEndpoint == nil || *snapshot.ThroughRecoveryEndpoint ||
		len(snapshot.UnreachableAnnounced) != 0 || snapshot.UnreachableSinceSet {
		t.Fatalf("snapshot = %+v, want an explicit false and nothing else", snapshot)
	}
	if got := switches.all(); len(got) != 0 {
		t.Fatalf("switches = %+v, want none", got)
	}
}
