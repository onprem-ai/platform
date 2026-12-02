package controlplane

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// The two addresses of the control plane's edge proxy, as the operator names
// them at install (docs/proposals/cli-names.md, "Networking flags";
// docs/architecture/network-requirements.md, R2). Each is one port this machine
// listens on; a router in front must forward it unchanged.
//
//   - The gateway address, HOST[:PORT]: what inference nodes and inference API
//     clients dial. Its port is the inference port (INFERENCE_PORT); its host,
//     with the port, is the API gateway's public base URL
//     (API_GATEWAY_PUBLIC_BASE_URL, https://HOST[:PORT]) and this machine's
//     address for inference nodes (CONTROL_PLANE_ADDRESS), which the control
//     plane adopts at its first start.
//   - The admin address, [HOST]:PORT: the admin UI, the control plane's API and
//     MCP. Its port is the control plane port (CONTROL_PLANE_PORT); its host is
//     only the address the install prints.

// GatewayAddressFlag and AdminAddressFlag are the flags' names, which every
// refusal of their values names.
const (
	GatewayAddressFlag = "--control-plane-gateway-address"
	AdminAddressFlag   = "--control-plane-admin-address"
)

// InstallAddress is one parsed address: Host is empty when the address names
// only a port (the admin address may); Port is always set.
type InstallAddress struct {
	Host string
	Port int
}

// HostPort is the address as a person writes it: an IPv6 host in brackets,
// no port when the address names no host.
func (a InstallAddress) HostPort() string {
	if a.Host == "" {
		return ":" + strconv.Itoa(a.Port)
	}
	return net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
}

// PublicBaseURL is https://HOST[:PORT], the port left out when it is 443:
// the API gateway's public base URL, spelled as the control plane stores it.
func (a InstallAddress) PublicBaseURL() string {
	host := a.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if a.Port == DefaultInferencePort {
		return "https://" + host
	}
	return "https://" + host + ":" + strconv.Itoa(a.Port)
}

// ParseGatewayAddress reads --control-plane-gateway-address HOST[:PORT] or
// :PORT: the port is 443 when left out. :PORT changes only the port, and
// inference nodes and API clients keep this machine's own network address.
// Empty is no address.
func ParseGatewayAddress(text string) (*InstallAddress, error) {
	return parseInstallAddress(GatewayAddressFlag, text, false, DefaultInferencePort,
		"for example 192.0.2.10, platform.example.com:8443, :8443 or [fd00::10]")
}

// ParseAdminAddress reads --control-plane-admin-address [HOST]:PORT: the port
// is required, the host may be left out. Empty is no address.
func ParseAdminAddress(text string) (*InstallAddress, error) {
	return parseInstallAddress(AdminAddressFlag, text, false, 0,
		"for example :3443, 192.0.2.10:3443 or [fd00::10]:3443")
}

func parseInstallAddress(flagName, text string, hostRequired bool, defaultPort int, example string) (*InstallAddress, error) {
	value := strings.TrimSpace(text)
	if value == "" {
		return nil, nil
	}
	refuse := func(why string) (*InstallAddress, error) {
		return nil, Expected(strings.TrimPrefix(flagName, "--")+"-invalid", fmt.Sprintf(
			"%s %q is not usable: %s (%s). Nothing was changed.", flagName, text, why, example))
	}
	if strings.Contains(value, "://") || strings.ContainsAny(value, "/?#@ \t") {
		return refuse("give a host and a port only, without a scheme, a path or a login")
	}
	host, portText, hasPort, err := splitInstallAddress(value)
	if err != nil {
		return refuse(err.Error())
	}
	if host == "" && hostRequired {
		return refuse("it names no host")
	}
	if host != "" {
		if _, err := netip.ParseAddr(host); err != nil && !validHostName(host) {
			return refuse(fmt.Sprintf("%q is not a host name or an IP address", host))
		}
	}
	port := defaultPort
	if hasPort {
		number, err := strconv.Atoi(portText)
		if err != nil || number < 1 || number > 65535 {
			return refuse(fmt.Sprintf("the port %q is not a number from 1 to 65535", portText))
		}
		port = number
	} else if defaultPort == 0 {
		return refuse("it names no port")
	}
	return &InstallAddress{Host: host, Port: port}, nil
}

// splitInstallAddress separates the host from the port: [IPv6], [IPv6]:PORT,
// a bare IPv6 address (no port), HOST, HOST:PORT and :PORT.
func splitInstallAddress(value string) (host, port string, hasPort bool, err error) {
	switch {
	case strings.HasPrefix(value, "["):
		if strings.HasSuffix(value, "]") {
			host = strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
		} else if host, port, err = net.SplitHostPort(value); err != nil {
			return "", "", false, fmt.Errorf("it is not [IPv6 address]:PORT")
		} else {
			hasPort = true
		}
		if address, parseErr := netip.ParseAddr(host); parseErr != nil || !address.Is6() {
			return "", "", false, fmt.Errorf("%q in brackets is not an IPv6 address", host)
		}
		return host, port, hasPort, nil
	case net.ParseIP(value) != nil:
		return value, "", false, nil
	case strings.Count(value, ":") == 1:
		host, port, _ = strings.Cut(value, ":")
		return host, port, true, nil
	case strings.Contains(value, ":"):
		return "", "", false, fmt.Errorf("an IPv6 address with a port is written in brackets")
	default:
		return value, "", false, nil
	}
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

// hostNameCharacter is a letter, a digit or a hyphen.
func hostNameCharacter(character rune) bool {
	return character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
		character >= '0' && character <= '9' || character == '-'
}
