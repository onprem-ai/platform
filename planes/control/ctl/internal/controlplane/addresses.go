package controlplane

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
)

// containerBridgePrefixes name the interfaces container engines create for
// their own networks: docker0, br-<id>, veth<id>, podman0, podman1, cni0.
// Their addresses are never the machine's: no browser, API client or
// inference node reaches the control plane there (a node on this machine
// dials 127.0.0.1 or the LAN address), and they come and go with every
// container network anyone creates. So they are left out of the machine's
// addresses: a certificate naming them was replaced, and every open browser
// tab broke, each time a container network appeared. A bond, or a bridge of
// the operator's own such as br0, is the machine's and stays.
var containerBridgePrefixes = []string{"docker", "br-", "veth", "podman", "cni"}

// DetectedMachineAddresses is what this machine's network says about itself.
type DetectedMachineAddresses struct {
	// LANAddress is the address other machines on the local network reach this
	// machine at: the source address of the default route when an interface
	// of the machine's own holds it, else the machine's first IPv4 address,
	// else its first IPv6 address. Never a container bridge's address, never
	// the hostname. Empty when the machine has no such address.
	LANAddress string
	// MachineAddresses are every IP address of the machine and its hostname,
	// in the order MachineAddresses documents.
	MachineAddresses []string
}

// MachineAddresses are this machine's IP addresses and its hostname. The edge
// proxy's certificates name them, so a client dialling any of them by IP trusts
// the certificate (docs/architecture/network-requirements.md, R1). A process in
// a bridged container cannot see them: the machine-address-detector service,
// which runs with the machine's network, detects them at runtime, and the
// installer uses them for the address it prints.
//
// The first address is the one the machine reaches other networks from (the
// source address of its default route), the address most people open; the
// machine's other addresses follow in the order the operating system lists its
// interfaces, and the hostname last. Container networks' bridge addresses are
// never among them (containerBridgePrefixes). A machine whose interfaces cannot be listed answers its hostname only.
func MachineAddresses() []string {
	// An error leaves the hostname alone in the list, which is still the best
	// answer the installer can print.
	detected, _ := DetectMachineAddresses()
	return detected.MachineAddresses
}

// DetectMachineAddresses detects the machine's LAN address and all its
// addresses with one walk over its interfaces. An error says the interfaces
// could not be listed; the answer then holds the hostname only.
func DetectMachineAddresses() (DetectedMachineAddresses, error) {
	list, err := net.Interfaces()
	rotating, rotatingErr := rotatingIPv6Addresses(ipv6AddressFlagsFile)
	detected := detectMachineAddresses(list, func(i net.Interface) ([]net.Addr, error) { return i.Addrs() },
		defaultRouteSource, os.Hostname, rotating)
	if err != nil {
		return detected, fmt.Errorf("could not list this machine's network interfaces: %w", err)
	}
	if rotatingErr != nil {
		return detected, rotatingErr
	}
	return detected, nil
}

// ipv6AddressFlagsFile is where Linux lists every IPv6 address with its
// flags. Kernel memory: reading it cannot block.
const ipv6AddressFlagsFile = "/proc/net/if_inet6"

// The IPv6 address flags (linux/if_addr.h) of an address that rotates: a
// temporary (privacy) address the kernel replaces every few hours, and a
// deprecated one it is about to drop.
const (
	ipv6AddressFlagTemporary  = 0x01
	ipv6AddressFlagDeprecated = 0x20
)

// rotatingIPv6Addresses are the machine's temporary and deprecated IPv6
// addresses, read from path (ipv6AddressFlagsFile). They are left out of the
// detection: a certificate or an announced address naming one goes stale
// within hours, and inference nodes would be told to dial an address that is
// about to disappear. A machine without the file (no IPv6, or not Linux) has
// none. Each line is: address (32 hex digits), interface index, prefix
// length, scope, flags (hex), interface name.
func rotatingIPv6Addresses(path string) (map[string]bool, error) {
	file, err := os.Open(path) //nolint:gosec // a fixed kernel file, never operator input
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read this machine's IPv6 address flags from %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	return parseRotatingIPv6Addresses(file, path)
}

func parseRotatingIPv6Addresses(content io.Reader, path string) (map[string]bool, error) {
	rotating := map[string]bool{}
	scanner := bufio.NewScanner(content)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 5 || len(fields[0]) != 32 {
			continue
		}
		flags, err := strconv.ParseUint(fields[4], 16, 32)
		if err != nil {
			return nil, fmt.Errorf("%s holds an IPv6 address with unreadable flags %q: %w", path, fields[4], err)
		}
		if flags&(ipv6AddressFlagTemporary|ipv6AddressFlagDeprecated) == 0 {
			continue
		}
		raw := make(net.IP, net.IPv6len)
		for index := range net.IPv6len {
			octet, err := strconv.ParseUint(fields[0][2*index:2*index+2], 16, 8)
			if err != nil {
				return nil, fmt.Errorf("%s holds an unreadable IPv6 address %q: %w", path, fields[0], err)
			}
			raw[index] = byte(octet)
		}
		rotating[raw.String()] = true
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("could not read this machine's IPv6 address flags from %s: %w", path, err)
	}
	return rotating, nil
}

func detectMachineAddresses(
	list []net.Interface,
	addressesOf func(net.Interface) ([]net.Addr, error),
	defaultSource func() net.IP,
	hostname func() (string, error),
	rotating map[string]bool,
) DetectedMachineAddresses {
	own := interfaceAddresses(list, addressesOf, rotating)
	source := defaultSource()
	lan := lanAddress(own, source)

	addresses := []string{}
	seen := map[string]bool{}
	add := func(address string) {
		if address != "" && !seen[address] {
			seen[address] = true
			addresses = append(addresses, address)
		}
	}
	// The default route's source leads only when an interface of the
	// machine's own holds it; then it is also the LAN address.
	if source != nil && slices.Contains(own, source.String()) {
		add(source.String())
	}
	for _, address := range own {
		add(address)
	}
	if name, err := hostname(); err == nil {
		add(name)
	}
	return DetectedMachineAddresses{LANAddress: lan, MachineAddresses: addresses}
}

// interfaceAddresses are the addresses of the machine's own interfaces that
// are up, in the order the system lists them: without loopback, link-local
// and rotating IPv6 addresses (temporary or deprecated,
// rotatingIPv6Addresses), and without container bridges
// (containerBridgePrefixes).
func interfaceAddresses(
	list []net.Interface, addressesOf func(net.Interface) ([]net.Addr, error), rotating map[string]bool,
) (own []string) {
	for _, networkInterface := range list {
		if networkInterface.Flags&net.FlagUp == 0 || networkInterface.Flags&net.FlagLoopback != 0 {
			continue
		}
		assigned, err := addressesOf(networkInterface)
		if err != nil {
			continue
		}
		for _, address := range assigned {
			network, ok := address.(*net.IPNet)
			if !ok || network.IP.IsLinkLocalUnicast() || network.IP.IsLoopback() || rotating[network.IP.String()] {
				continue
			}
			if !isContainerBridge(networkInterface.Name) {
				own = append(own, network.IP.String())
			}
		}
	}
	return own
}

// lanAddress picks the LAN address from the machine's own interfaces'
// addresses (bridges and rotating IPv6 addresses are left out already): the
// default route's source when one of them holds it, else the first IPv4,
// else the first unique local IPv6 address (fc00::/7, stable and local by
// design), else the first IPv6, else none.
func lanAddress(own []string, defaultSource net.IP) string {
	if defaultSource != nil && slices.Contains(own, defaultSource.String()) {
		return defaultSource.String()
	}
	for _, address := range own {
		if ip := net.ParseIP(address); ip != nil && ip.To4() != nil {
			return address
		}
	}
	for _, address := range own {
		if ip := net.ParseIP(address); ip != nil && ip.IsPrivate() {
			return address
		}
	}
	for _, address := range own {
		if ip := net.ParseIP(address); ip != nil {
			return address
		}
	}
	return ""
}

func isContainerBridge(name string) bool {
	for _, prefix := range containerBridgePrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// defaultRouteSource is the address this machine sends from towards other
// networks: a UDP "connection" sends nothing, it only asks the kernel which
// source address its routing table picks. nil when the machine has no route.
func defaultRouteSource() net.IP {
	connection, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return nil
	}
	defer func() { _ = connection.Close() }()
	local, ok := connection.LocalAddr().(*net.UDPAddr)
	if !ok {
		return nil
	}
	return local.IP
}

// AddressToOpen is the address the operator opens: this machine's first IPv4
// address, or its hostname.
func AddressToOpen(addresses []string) string {
	for _, address := range addresses {
		if ip := net.ParseIP(address); ip != nil && ip.To4() != nil {
			return address
		}
	}
	for _, address := range addresses {
		if ip := net.ParseIP(address); ip != nil {
			return "[" + address + "]"
		}
	}
	if len(addresses) > 0 {
		return addresses[len(addresses)-1]
	}
	return "localhost"
}
