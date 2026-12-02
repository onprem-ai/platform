package hardware

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
)

func addresses(t *testing.T, texts ...string) []netip.Addr {
	t.Helper()
	parsed := make([]netip.Addr, 0, len(texts))
	for _, text := range texts {
		parsed = append(parsed, netip.MustParseAddr(text))
	}
	return parsed
}

func TestNetworkInterfaceAddressesKeepsThePhysicalInterfacesThatAreUp(t *testing.T) {
	interfaces := []networkInterfaceObservation{
		{up: true, physical: true, addresses: addresses(t,
			"192.168.0.17", "fe80::1c2b:3aff:fe4d:5e6f", "2001:0db8:0000:0000:0000:0000:0000:0042", "169.254.10.2")},
		{up: true, physical: true, addresses: addresses(t, "10.0.0.5", "::ffff:10.0.0.9", "fe80::1%eth1")},
		// Loopback, a container bridge, a veth: no device link.
		{up: true, physical: false, addresses: addresses(t, "127.0.0.1", "::1")},
		{up: true, physical: false, addresses: addresses(t, "172.17.0.1")},
		{up: true, physical: false, addresses: addresses(t, "172.18.0.1", "fd00::1")},
		// A physical interface that is down.
		{up: false, physical: true, addresses: addresses(t, "192.168.1.40")},
		// A physical interface carrying the same address twice, and the
		// addresses no machine is reached by.
		{up: true, physical: true, addresses: addresses(t, "10.0.0.5", "0.0.0.0", "ff02::1")},
	}

	got := networkInterfaceAddresses(interfaces)

	want := []string{"10.0.0.5", "10.0.0.9", "192.168.0.17", "2001:db8::42"}
	if !slices.Equal(got, want) {
		t.Fatalf("networkInterfaceAddresses = %v, want %v", got, want)
	}
}

func TestNetworkInterfaceAddressesIsAnEmptyListWhenNoneCanBeRead(t *testing.T) {
	if got := networkInterfaceAddresses(nil); got == nil || len(got) != 0 {
		t.Fatalf("networkInterfaceAddresses(nil) = %#v, want an empty list", got)
	}
	original := netInterfacesList
	netInterfacesList = func() ([]net.Interface, error) { return nil, errors.New("___probe___ interface table unreadable") }
	t.Cleanup(func() { netInterfacesList = original })
	if observed := observeNetworkInterfaces(); len(observed) != 0 {
		t.Fatalf("observeNetworkInterfaces = %v, want none", observed)
	}
}

func TestInterfaceAddressesReadsTheOperatingSystemsAddressShapes(t *testing.T) {
	got := interfaceAddresses([]net.Addr{
		&net.IPNet{IP: net.ParseIP("192.168.0.17"), Mask: net.CIDRMask(24, 32)},
		&net.IPAddr{IP: net.ParseIP("2001:db8::42")},
		&net.TCPAddr{IP: net.ParseIP("10.9.9.9")},
	})
	want := addresses(t, "::ffff:192.168.0.17", "2001:db8::42")
	if !slices.Equal(got, want) {
		t.Fatalf("interfaceAddresses = %v, want %v", got, want)
	}
}

func TestToProtobufCarriesTheInterfaceAddresses(t *testing.T) {
	inventory := Inventory{NetworkInterfaceAddresses: []string{"10.0.0.5", "2001:db8::42"}}
	message := inventory.ToProtobuf()
	if !slices.Equal(message.NetworkInterfaceAddresses, []string{"10.0.0.5", "2001:db8::42"}) {
		t.Fatalf("NetworkInterfaceAddresses = %v", message.NetworkInterfaceAddresses)
	}
}
