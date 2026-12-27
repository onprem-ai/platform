package controlplane

import (
	"net"
	"strconv"
	"strings"
)

// The addresses of a control plane machine, as its settings hold them
// (docs/architecture/network-requirements.md, R2): a host name or an IP
// address, without a protocol and without a port. The ports are settings of
// their own; a router in front must forward each port unchanged.
//
//   - API_ADDRESS: the address API clients use. Without it they use this
//     machine's detected LAN addresses.
//   - NODE_CONNECT_ADDRESS: the address inference nodes connect to. Without it
//     they use this machine's detected address.
//   - ADMIN_ADDRESS: the address of the web UI, the control plane API and MCP,
//     in every link the platform builds itself. Without it API_ADDRESS.

// adminURL is the web UI's address, https://HOST:PORT/, without the port when
// it is HTTPS' own.
func adminURL(host string, port int) string {
	if port == DefaultAPIHTTPSPort {
		if strings.Contains(host, ":") { // an IPv6 address
			host = "[" + host + "]"
		}
		return "https://" + host + "/"
	}
	return "https://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/"
}

// AdminAddress is the address of the web UI that the file names: ADMIN_ADDRESS,
// or API_ADDRESS without it; empty when it names neither.
func (s AdministratorConfig) AdminAddress() string {
	if address := s.Values["ADMIN_ADDRESS"]; address != "" {
		return address
	}
	return s.Values["API_ADDRESS"]
}

// validHostName is a DNS name: labels of letters, digits and hyphens.
func validHostName(host string) bool {
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(strings.TrimSuffix(host, "."), ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, character := range label {
			if !hostNameCharacter(character) {
				return false
			}
		}
	}
	return true
}

// hostNameCharacter is a letter, a digit or a hyphen, or an underscore: DNS
// names no host with one, and local networks do.
func hostNameCharacter(character rune) bool {
	return character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
		character >= '0' && character <= '9' || character == '-' || character == '_'
}
