package controlplanemachine

import "testing"

func TestSetBroadcastsAChangeAndIgnoresTheSameAddress(t *testing.T) {
	current := New()
	if current.Address() != "" {
		t.Fatalf("a new machine is %q, want none", current.Address())
	}
	first, second := current.Changed(), current.Changed()
	current.Set("10.0.0.1:443", "")
	for _, changed := range []<-chan struct{}{first, second} {
		select {
		case <-changed:
		default:
			t.Fatal("a follower was not woken by the change")
		}
	}
	if current.Address() != "10.0.0.1:443" {
		t.Fatalf("Address() = %q", current.Address())
	}
	unchanged := current.Changed()
	current.Set("10.0.0.1:443", "")
	select {
	case <-unchanged:
		t.Fatal("setting the same machine woke the followers")
	default:
	}
	current.Set("10.0.0.2:443", "")
	select {
	case <-unchanged:
	default:
		t.Fatal("moving to another machine did not wake the followers")
	}
}

func TestTheMachineIdTravelsWithTheAddressAndALearnedIdIsAChange(t *testing.T) {
	current := New()
	current.Set("10.0.0.1:443", "")
	learned := current.Changed()
	// The same address, now known by its machine: the topology arrived.
	current.Set("10.0.0.1:443", "4cbf4a5d-a831-4ed5-8d0f-7f5738559e13")
	select {
	case <-learned:
	default:
		t.Fatal("learning the machine of the same address did not wake the followers")
	}
	if current.ControlPlaneNodeID() != "4cbf4a5d-a831-4ed5-8d0f-7f5738559e13" || current.Address() != "10.0.0.1:443" {
		t.Fatalf("got %q on %q", current.ControlPlaneNodeID(), current.Address())
	}
}
