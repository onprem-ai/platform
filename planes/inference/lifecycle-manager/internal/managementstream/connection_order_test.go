package managementstream

import (
	"slices"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

func endpointAt(address string, connected bool) state.Endpoint {
	return state.Endpoint{ControlPlaneAddress: address, Connected: connected}
}

func TestTheAttemptOrderRotatesOnlyWithinTheAnnouncedListBeforeRecovery(t *testing.T) {
	candidates := state.ConnectionCandidates{
		Announced: []state.Endpoint{endpointAt("192.168.0.245:8451", false), endpointAt("10.0.0.6:8451", false)},
		Recovery:  []state.Endpoint{endpointAt("127.0.0.1:8451", true)},
	}
	order := connectionAttemptOrder(candidates, "", 3)
	if len(order) != 3 || order[2] != "127.0.0.1:8451" {
		t.Fatalf("order = %v, want both announced addresses, then the recovery one last", order)
	}
	if !slices.Contains(order[:2], "192.168.0.245:8451") || !slices.Contains(order[:2], "10.0.0.6:8451") {
		t.Fatalf("order = %v, want the announced addresses first", order)
	}
}

func TestAfterARestartTheMostRecentlySuccessfulAnnouncedAddressGoesFirst(t *testing.T) {
	candidates := state.ConnectionCandidates{
		// The store lists the most recently successful first.
		Announced: []state.Endpoint{endpointAt("192.168.0.245:8451", true), endpointAt("10.0.0.6:8451", false), endpointAt("10.0.0.7:8451", false)},
	}
	for range 20 {
		if order := connectionAttemptOrder(candidates, "", 3); order[0] != "192.168.0.245:8451" {
			t.Fatalf("order = %v, want the last working address first", order)
		}
	}
}

func TestTheLastConnectedAnnouncedAddressIsRetriedFirst(t *testing.T) {
	candidates := state.ConnectionCandidates{
		Announced: []state.Endpoint{endpointAt("10.0.0.5:8451", false), endpointAt("10.0.0.6:8451", false)},
	}
	order := connectionAttemptOrder(candidates, "10.0.0.6:8451", 3)
	if !slices.Equal(order, []string{"10.0.0.6:8451", "10.0.0.6:8451", "10.0.0.6:8451", "10.0.0.5:8451"}) {
		t.Fatalf("order = %v", order)
	}
}

func TestALastConnectedAddressNoLongerAnnouncedIsNotRetriedFirst(t *testing.T) {
	candidates := state.ConnectionCandidates{
		Announced: []state.Endpoint{endpointAt("192.168.0.245:8451", false)},
		Recovery:  []state.Endpoint{endpointAt("127.0.0.1:8451", true)},
	}
	order := connectionAttemptOrder(candidates, "127.0.0.1:8451", 3)
	if !slices.Equal(order, []string{"192.168.0.245:8451", "127.0.0.1:8451"}) {
		t.Fatalf("order = %v, want the announced address first and the old one only for recovery", order)
	}
}
