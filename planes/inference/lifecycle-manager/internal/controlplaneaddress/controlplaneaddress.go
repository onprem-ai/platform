// Package controlplaneaddress reads the address of a control-plane machine
// the way an operator writes it: an IP address or a host name, with an
// optional port (docs/architecture/network-requirements.md, R1 and R2).
//
// Every connection this inference node opens to the control plane -- joining,
// the management stream and its file transfers, leaving, the inference API
// tunnel, and the metrics writes -- dials one control-plane machine on one
// port, the inference port. The host is the TLS server name the node sends
// (none for an IP address) and the name the server certificate must carry;
// the edge proxy there terminates TLS and routes each connection by its path.
// So an address names a machine and a port, nothing else: no scheme, no path.
package controlplaneaddress

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// defaultPort is the control plane's inference port when an address names
// none: the edge proxy's published port for the inference API and every
// inference node connection.
const defaultPort = 443

// example is what every refusal shows an operator.
const example = "for example 192.168.0.250, 192.168.0.250:443, or [fd00::250]:443 for an IPv6 address"

// parse reads one control-plane address, host[:port], and answers the
// dialable host:port: the default port 443 when none is written, an IPv6
// address in brackets (written with or without them; with a port it must be
// bracketed, since the colons are otherwise ambiguous). A refusal names
// what is wrong and where the right address comes from.
func parse(text string) (string, error) {
	address := strings.TrimSpace(text)
	if address == "" {
		return "", refusal(text, "it is empty")
	}
	if strings.Contains(address, "://") || strings.ContainsAny(address, "/?#@ \t") {
		return "", refusal(text, "it must name only a machine and an optional port, without a scheme, a path, or a login")
	}
	host, port, err := split(address)
	if err != nil {
		return "", refusal(text, err.Error())
	}
	if host == "" {
		return "", refusal(text, "it names no machine")
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", refusal(text, fmt.Sprintf("the port %q is not a TCP port (1-65535)", port))
	}
	return net.JoinHostPort(host, strconv.Itoa(number)), nil
}

// split separates the host from the port, defaulting the port.
func split(address string) (host, port string, err error) {
	portText := strconv.Itoa(defaultPort)
	switch {
	case strings.HasPrefix(address, "["):
		if strings.HasSuffix(address, "]") {
			host = strings.TrimSuffix(strings.TrimPrefix(address, "["), "]")
			port = portText
		} else if host, port, err = net.SplitHostPort(address); err != nil {
			return "", "", fmt.Errorf("it is not [IPv6 address]:port")
		}
		if ip := net.ParseIP(host); ip == nil || ip.To4() != nil {
			return "", "", fmt.Errorf("%q in brackets is not an IPv6 address", host)
		}
		return host, port, nil
	case net.ParseIP(address) != nil:
		// A bare IP address, IPv4 or IPv6 (whose colons are not a port).
		return address, portText, nil
	case strings.Count(address, ":") == 1:
		host, port, err = net.SplitHostPort(address)
		if err != nil {
			return "", "", fmt.Errorf("it is not host:port")
		}
		return host, port, nil
	case strings.Contains(address, ":"):
		return "", "", fmt.Errorf("an IPv6 address with a port is written in brackets")
	default:
		return address, portText, nil
	}
}

func refusal(text, reason string) error {
	return fmt.Errorf("the control-plane address %q is not usable: %s (%s). "+
		"Copy the complete command from Servers, Add Inference Node", text, reason, example)
}

// parseAll reads a list of control-plane addresses, refusing the first
// unusable one.
func parseAll(texts []string) ([]string, error) {
	addresses := make([]string, 0, len(texts))
	for _, text := range texts {
		address, err := parse(text)
		if err != nil {
			return nil, err
		}
		addresses = append(addresses, address)
	}
	return addresses, nil
}

// ParseList reads a comma-separated list of control-plane addresses, the
// spelling the install and connect commands' --control-plane-gateway-address
// and the configuration file's BOOTSTRAP_CONTROL_PLANE_ADDRESSES share
// ("10.0.0.5,10.0.0.6:8443,[fd00::10]"). Every entry is read by parse, in the
// given order; empty entries (a trailing comma) are skipped, and an address
// given twice is kept once, where it first appears. A list that names no
// address answers none; the first unusable entry is refused by its text.
func ParseList(text string) ([]string, error) {
	var entries []string
	for entry := range strings.SplitSeq(text, ",") {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			entries = append(entries, trimmed)
		}
	}
	addresses, err := parseAll(entries)
	if err != nil {
		return nil, err
	}
	unique := make([]string, 0, len(addresses))
	seen := make(map[string]bool, len(addresses))
	for _, address := range addresses {
		if !seen[address] {
			seen[address] = true
			unique = append(unique, address)
		}
	}
	return unique, nil
}
