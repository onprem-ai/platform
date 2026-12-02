package hardware

import (
	"net"
	"net/netip"
	"path/filepath"
	"slices"
)

// networkInterfaceObservation is what the node read about one network
// interface: whether it is up, whether it is physical (the MAC addresses'
// rule: sysfs carries its device link), and the addresses on it.
type networkInterfaceObservation struct {
	up        bool
	physical  bool
	addresses []netip.Addr
}

// networkInterfaceAddresses decides which of the observed addresses the
// inventory reports: the addresses of the physical interfaces that are up,
// loopback and link-local (169.254.0.0/16, fe80::/10) excluded, each in its
// canonical text form (IPv4 dotted, IPv6 as RFC 5952 writes it, an
// IPv4-mapped IPv6 address as the IPv4 address, no zone), deduplicated and
// sorted in address order (IPv4 before IPv6). The interface rule is the one
// the MAC addresses use: bridges (docker0, br-*), veths, bonds, tun/tap and
// containers' interfaces carry no device link and are not listed.
func networkInterfaceAddresses(interfaces []networkInterfaceObservation) []string {
	kept := make([]netip.Addr, 0, len(interfaces))
	for _, observed := range interfaces {
		if !observed.up || !observed.physical {
			continue
		}
		for _, address := range observed.addresses {
			address = address.Unmap().WithZone("")
			if !address.IsValid() || address.IsLoopback() || address.IsLinkLocalUnicast() ||
				address.IsUnspecified() || address.IsMulticast() {
				continue
			}
			kept = append(kept, address)
		}
	}
	slices.SortFunc(kept, netip.Addr.Compare)
	kept = slices.Compact(kept)
	texts := make([]string, 0, len(kept))
	for _, address := range kept {
		texts = append(texts, address.String())
	}
	return texts
}

// netInterfacesList is the operating system's interface table read seam,
// injectable for tests.
var netInterfacesList = net.Interfaces

// observeNetworkInterfaces reads the interface table: an interface whose
// addresses cannot be read contributes none, and a table that cannot be read
// is the empty list; the rest of the inventory is published either way.
func observeNetworkInterfaces() []networkInterfaceObservation {
	interfaces, err := netInterfacesList()
	if err != nil {
		return nil
	}
	observations := make([]networkInterfaceObservation, 0, len(interfaces))
	for _, networkInterface := range interfaces {
		observation := networkInterfaceObservation{
			up:       networkInterface.Flags&net.FlagUp != 0,
			physical: netInterfaceStatExists(filepath.Join("/sys/class/net", networkInterface.Name, "device")),
		}
		addresses, err := networkInterface.Addrs()
		if err == nil {
			observation.addresses = interfaceAddresses(addresses)
		}
		observations = append(observations, observation)
	}
	return observations
}

func interfaceAddresses(addresses []net.Addr) []netip.Addr {
	parsed := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		var ip net.IP
		switch typed := address.(type) {
		case *net.IPNet:
			ip = typed.IP
		case *net.IPAddr:
			ip = typed.IP
		default:
			continue
		}
		if value, ok := netip.AddrFromSlice(ip); ok {
			parsed = append(parsed, value)
		}
	}
	return parsed
}
