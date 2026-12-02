package controlplane

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func ipNet(address string, bits int) net.Addr {
	return &net.IPNet{IP: net.ParseIP(address), Mask: net.CIDRMask(bits, 32)}
}

func TestTheAddressToOpenIsTheDefaultRoutesNeverADockerBridge(t *testing.T) {
	// The order host-a lists its interfaces in: the bridge sorts first by
	// address, the Wi-Fi before the cable, and the cable carries the default route.
	interfaces := []struct {
		name    string
		address string
	}{
		{"lo", "127.0.0.1"}, {"enp193s0", "192.168.0.193"}, {"wlp195s0", "192.168.0.147"},
		{"docker0", "172.17.0.1"}, {"br-aca4c970824a", "172.18.0.1"}, {"enp193s0", "fe80::1"},
	}
	addressesOf := map[string][]net.Addr{}
	var list []net.Interface
	for _, entry := range interfaces {
		flags := net.FlagUp
		if entry.name == "lo" {
			flags |= net.FlagLoopback
		}
		if _, known := addressesOf[entry.name]; !known {
			list = append(list, net.Interface{Name: entry.name, Flags: flags})
		}
		addressesOf[entry.name] = append(addressesOf[entry.name], ipNet(entry.address, 24))
	}
	detected := detectMachineAddresses(list, func(i net.Interface) ([]net.Addr, error) { return addressesOf[i.Name], nil },
		func() net.IP { return net.ParseIP("192.168.0.193") }, func() (string, error) { return "host-a", nil }, nil)
	got := detected.MachineAddresses

	want := []string{"192.168.0.193", "192.168.0.147", "host-a"}
	if !slices.Equal(got, want) {
		t.Fatalf("addresses %v, want %v", got, want)
	}
	if AddressToOpen(got) != "192.168.0.193" {
		t.Fatalf("the address to open is %s", AddressToOpen(got))
	}
	if detected.LANAddress != "192.168.0.193" {
		t.Fatalf("the LAN address is %q, want the default route's 192.168.0.193", detected.LANAddress)
	}
}

func TestWithoutADefaultRouteTheMachinesOwnAddressIsTheOneAndNeverABridge(t *testing.T) {
	list := []net.Interface{{Name: "docker0", Flags: net.FlagUp}, {Name: "eth0", Flags: net.FlagUp}}
	addressesOf := map[string][]net.Addr{
		"docker0": {ipNet("172.17.0.1", 16)},
		"eth0":    {ipNet("10.0.4.10", 24)},
	}
	detected := detectMachineAddresses(list, func(i net.Interface) ([]net.Addr, error) { return addressesOf[i.Name], nil },
		func() net.IP { return nil }, func() (string, error) { return "", errors.New("no hostname") }, nil)
	got := detected.MachineAddresses
	if AddressToOpen(got) != "10.0.4.10" || !slices.Equal(got, []string{"10.0.4.10"}) {
		t.Fatalf("addresses %v", got)
	}
	if detected.LANAddress != "10.0.4.10" {
		t.Fatalf("the LAN address is %q, want the machine's own 10.0.4.10", detected.LANAddress)
	}
}

// detectFrom runs the detection over named interfaces, each up, the loopback
// one flagged as such.
func detectFrom(interfaces map[string][]net.Addr, order []string, source string, hostname string) DetectedMachineAddresses {
	return detectFromWithRotating(interfaces, order, source, hostname, nil)
}

func detectFromWithRotating(
	interfaces map[string][]net.Addr, order []string, source string, hostname string, rotating map[string]bool,
) DetectedMachineAddresses {
	var list []net.Interface
	for _, name := range order {
		flags := net.FlagUp
		if name == "lo" {
			flags |= net.FlagLoopback
		}
		list = append(list, net.Interface{Name: name, Flags: flags})
	}
	return detectMachineAddresses(list, func(i net.Interface) ([]net.Addr, error) { return interfaces[i.Name], nil },
		func() net.IP { return net.ParseIP(source) }, func() (string, error) { return hostname, nil }, rotating)
}

func ipv6Net(address string) net.Addr {
	return &net.IPNet{IP: net.ParseIP(address), Mask: net.CIDRMask(64, 128)}
}

func TestADefaultRouteThroughAContainerBridgeIsNeverTheLANAddress(t *testing.T) {
	// A VPN or a misconfigured route can leave the default route's source on a
	// bridge; the LAN address is then the machine's own first IPv4 address.
	detected := detectFrom(map[string][]net.Addr{
		"docker0": {ipNet("172.17.0.1", 16)},
		"eth0":    {ipNet("10.0.4.10", 24)},
	}, []string{"docker0", "eth0"}, "172.17.0.1", "cp-1")
	if detected.LANAddress != "10.0.4.10" {
		t.Fatalf("the LAN address is %q, want 10.0.4.10", detected.LANAddress)
	}
	if !slices.Equal(detected.MachineAddresses, []string{"10.0.4.10", "cp-1"}) {
		t.Fatalf("addresses %v", detected.MachineAddresses)
	}
}

func TestAMachineWithOnlyIPv6HasItsFirstIPv6AddressAsTheLANAddress(t *testing.T) {
	detected := detectFrom(map[string][]net.Addr{
		"lo":   {ipNet("127.0.0.1", 8)},
		"eth0": {ipv6Net("fe80::1"), ipv6Net("2001:db8::10"), ipv6Net("2001:db8::11")},
	}, []string{"lo", "eth0"}, "", "cp-1")
	if detected.LANAddress != "2001:db8::10" {
		t.Fatalf("the LAN address is %q, want the first global IPv6 address", detected.LANAddress)
	}
}

func TestIPv4IsPreferredOverAnEarlierIPv6WithoutADefaultRoute(t *testing.T) {
	detected := detectFrom(map[string][]net.Addr{
		"eth0": {ipv6Net("2001:db8::10")},
		"eth1": {ipNet("10.0.4.10", 24)},
	}, []string{"eth0", "eth1"}, "", "cp-1")
	if detected.LANAddress != "10.0.4.10" {
		t.Fatalf("the LAN address is %q, want the first IPv4 address", detected.LANAddress)
	}
}

func TestAMachineWithOnlyBridgesAndLoopbackHasNoLANAddressAndNeverItsHostname(t *testing.T) {
	detected := detectFrom(map[string][]net.Addr{
		"lo":      {ipNet("127.0.0.1", 8)},
		"docker0": {ipNet("172.17.0.1", 16)},
		"br-1234": {ipNet("172.18.0.1", 16)},
	}, []string{"lo", "docker0", "br-1234"}, "172.17.0.1", "cp-1")
	if detected.LANAddress != "" {
		t.Fatalf("the LAN address is %q, want none", detected.LANAddress)
	}
	if !slices.Equal(detected.MachineAddresses, []string{"cp-1"}) {
		t.Fatalf("addresses %v", detected.MachineAddresses)
	}
}

// TestRotatingIPv6AddressesAreLeftOut: a temporary (privacy) address the
// kernel replaces every few hours, or a deprecated one it is about to drop,
// is neither the LAN address nor named in the certificates: both would go
// stale within hours. A unique local address is preferred over a global one.
func TestRotatingIPv6AddressesAreLeftOut(t *testing.T) {
	detected := detectFromWithRotating(map[string][]net.Addr{
		"eth0": {ipv6Net("2001:db8::aaaa"), ipv6Net("2001:db8::10"), ipv6Net("2001:db8::bbbb"), ipv6Net("fd00::10")},
	}, []string{"eth0"}, "", "cp-1", map[string]bool{"2001:db8::aaaa": true, "2001:db8::bbbb": true})
	if detected.LANAddress != "fd00::10" {
		t.Fatalf("the LAN address is %q, want the unique local fd00::10", detected.LANAddress)
	}
	if !slices.Equal(detected.MachineAddresses, []string{"2001:db8::10", "fd00::10", "cp-1"}) {
		t.Fatalf("addresses %v, want the rotating ones left out", detected.MachineAddresses)
	}
}

// TestTheKernelsIPv6FlagsNameTheRotatingAddresses reads the kernel's list
// the way /proc/net/if_inet6 spells it: a temporary (0x01) and a deprecated
// (0x20) address rotate; a permanent (0x80) and a stable one do not.
func TestTheKernelsIPv6FlagsNameTheRotatingAddresses(t *testing.T) {
	content := strings.Join([]string{
		"20010db8000000000000000000000010 02 40 00 80 eth0",
		"20010db800000000000000000000aaaa 02 40 00 01 eth0",
		"20010db800000000000000000000bbbb 02 40 00 20 eth0",
		"fd000000000000000000000000000010 02 40 00 00 eth0",
		"fe800000000000000000000000000001 02 40 20 80 eth0",
	}, "\n") + "\n"
	path := filepath.Join(t.TempDir(), "if_inet6")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	rotating, err := rotatingIPv6Addresses(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rotating) != 2 || !rotating["2001:db8::aaaa"] || !rotating["2001:db8::bbbb"] {
		t.Fatalf("rotating addresses %v, want 2001:db8::aaaa and 2001:db8::bbbb", rotating)
	}
}

// TestWithoutTheKernelsIPv6ListNoAddressRotates: a machine without IPv6, or
// not Linux, has no list; nothing is left out and detection goes on.
func TestWithoutTheKernelsIPv6ListNoAddressRotates(t *testing.T) {
	rotating, err := rotatingIPv6Addresses(filepath.Join(t.TempDir(), "missing"))
	if err != nil || len(rotating) != 0 {
		t.Fatalf("rotatingIPv6Addresses = %v, %v; want none and no error", rotating, err)
	}
}

// TestUnreadableIPv6FlagsFailTheDetectionWithTheReason: flags that cannot be
// read are a detection failure with the file and the value, never an empty
// answer that would let a rotating address into the certificates.
func TestUnreadableIPv6FlagsFailTheDetectionWithTheReason(t *testing.T) {
	_, err := parseRotatingIPv6Addresses(strings.NewReader("20010db8000000000000000000000010 02 40 00 zz eth0\n"), "/proc/net/if_inet6")
	if err == nil || !strings.Contains(err.Error(), "/proc/net/if_inet6") || !strings.Contains(err.Error(), `"zz"`) {
		t.Fatalf("the error %v does not name the file and the unreadable flags", err)
	}
}

// TestANewContainerNetworkDoesNotChangeTheMachinesAddresses: the certificates
// name the machine's addresses, and a certificate is replaced when they
// change. A container network anyone creates (Podman's podman1 when an
// inference node installs, a compose project's br-<id>) must not change them,
// or every open browser tab breaks on the new certificate. A bond and a bridge
// of the operator's own (br0) are the machine's and stay.
func TestANewContainerNetworkDoesNotChangeTheMachinesAddresses(t *testing.T) {
	before := detectFrom(map[string][]net.Addr{
		"bond0":   {ipNet("192.168.0.63", 24)},
		"br0":     {ipNet("10.20.0.5", 24)},
		"podman1": {ipNet("10.89.0.1", 24)},
	}, []string{"bond0", "br0", "podman1"}, "192.168.0.63", "host-c")
	after := detectFrom(map[string][]net.Addr{
		"bond0":           {ipNet("192.168.0.63", 24)},
		"br0":             {ipNet("10.20.0.5", 24)},
		"podman1":         {ipNet("10.89.0.1", 24)},
		"podman0":         {ipNet("10.88.0.1", 16)},
		"docker0":         {ipNet("172.17.0.1", 16)},
		"br-aca4c970824a": {ipNet("172.18.0.1", 16)},
		"veth1234":        {ipNet("172.18.0.2", 16)},
		"cni0":            {ipNet("10.22.0.1", 16)},
	}, []string{"bond0", "br0", "podman1", "podman0", "docker0", "br-aca4c970824a", "veth1234", "cni0"}, "192.168.0.63", "host-c")
	want := []string{"192.168.0.63", "10.20.0.5", "host-c"}
	if !slices.Equal(before.MachineAddresses, want) || !slices.Equal(after.MachineAddresses, want) {
		t.Fatalf("addresses before %v, after %v; want %v both times", before.MachineAddresses, after.MachineAddresses, want)
	}
}
