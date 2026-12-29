package controlplane

import (
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// renamedSettings maps the earlier name of a setting to its name. A config
// file with an earlier name keeps working for good, so an update never needs
// an edit; onprem-ai-ctl names the new name. The files the platform writes
// itself hold the earlier names for one reason only: an update that is taken
// back runs the release before on them (ComposeEnvironment.Render).
var renamedSettings = map[string]string{
	"INFERENCE_PORT":                             "API_HTTPS_PORT",
	"CONTROL_PLANE_PORT":                         "ADMIN_HTTPS_PORT",
	earlierPublicBaseURL:                         "API_ADDRESS",
	"CONTROL_PLANE_ADDRESS":                      "NODE_CONNECT_ADDRESS",
	"DISTRIBUTION_BASE_URL":                      "SOFTWARE_RELEASE_URL",
	"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT":     "API_TRUSTED_PROXY_ADDRESSES",
	"TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT": "ADMIN_TRUSTED_PROXY_ADDRESSES",
	"MINIMUM_TLS_VERSION_INFERENCE_PORT":         "API_MINIMUM_TLS_VERSION",
	"MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT":     "ADMIN_MINIMUM_TLS_VERSION",
}

// earlierPublicBaseURL is the one earlier name whose value has another form:
// https://HOST[:PORT], where API_ADDRESS is HOST.
const earlierPublicBaseURL = "API_GATEWAY_PUBLIC_BASE_URL"

// addressPortSettings are the settings that hold an address, a host name or an
// IP address alone, each with the setting that holds its port.
var addressPortSettings = map[string]string{
	"API_ADDRESS":          "API_HTTPS_PORT",
	"NODE_CONNECT_ADDRESS": "NODE_CONNECT_HTTPS_PORT",
	"ADMIN_ADDRESS":        "ADMIN_HTTPS_PORT",
}

// isAddressSetting says whether the setting holds an address.
func isAddressSetting(name string) bool {
	_, isAddress := addressPortSettings[name]
	return isAddress
}

// settingOf is the setting that a name of a config file or a variable means,
// in the spelling this release uses.
func settingOf(name string) string {
	if upper := strings.ToUpper(name); slices.Contains(proxyNames, upper) {
		return upper
	}
	if current, renamed := renamedSettings[name]; renamed {
		return current
	}
	return name
}

// hostOfEarlierPublicBaseURL is the host and the port of https://HOST[:PORT].
func hostOfEarlierPublicBaseURL(value string) (host string, port int, err error) {
	if value == "" {
		return "", 0, nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" {
		return "", 0, fmt.Errorf("%s=%s names no host: write API_ADDRESS=HOST, a host name or an IP address alone", earlierPublicBaseURL, RedactProxySetting(value))
	}
	port = 443
	if parsed.Scheme == "http" {
		port = 80
	}
	if text := parsed.Port(); text != "" {
		if port, err = strconv.Atoi(text); err != nil {
			return "", 0, fmt.Errorf("%s=%s names no usable port: write API_ADDRESS=%s", earlierPublicBaseURL, RedactProxySetting(value), parsed.Hostname())
		}
	}
	return parsed.Hostname(), port, nil
}

// withCurrentNames gives the values of a generated file under the names this
// release uses: the release before wrote the earlier ones. A file that holds
// both has the value under the current name.
func withCurrentNames(values map[string]string) map[string]string {
	for earlier, name := range renamedSettings {
		value, set := values[earlier]
		if !set {
			continue
		}
		delete(values, earlier)
		if _, both := values[name]; both {
			continue
		}
		if earlier == earlierPublicBaseURL {
			// A URL no release could use is no address either.
			value, _, _ = hostOfEarlierPublicBaseURL(value)
		}
		values[name] = value
	}
	return values
}

// bareAddress is an address without the brackets an IPv6 address may stand in.
func bareAddress(value string) string {
	if inner, bracketed := strings.CutPrefix(value, "["); bracketed {
		if inner, closed := strings.CutSuffix(inner, "]"); closed {
			if address, err := netip.ParseAddr(inner); err == nil && address.Is6() {
				return inner
			}
		}
	}
	return value
}

// addressMistake says what is wrong with the value of an address setting, and
// the lines to write; empty when the value is a host name or an IP address.
func addressMistake(name, value string) string {
	if value == "" {
		return ""
	}
	if _, err := netip.ParseAddr(value); err == nil || validHostName(value) {
		return ""
	}
	shown := RedactProxySetting(value)
	notAnAddress := fmt.Sprintf("%s=%s is not a host name or an IP address: write one of the two, without a protocol and without a port", name, shown)
	var holds []string
	text := value
	if !strings.Contains(text, "://") {
		text = "//" + text
	} else {
		holds = append(holds, "a protocol")
	}
	parsed, err := url.Parse(text)
	if err != nil {
		return notAnAddress
	}
	host := parsed.Hostname()
	if _, err := netip.ParseAddr(host); err != nil && !validHostName(host) {
		return notAnAddress
	}
	lines := fmt.Sprintf("%s=%s", name, host)
	if port := parsed.Port(); port != "" {
		holds = append(holds, "a port")
		lines += fmt.Sprintf(" and %s=%s", addressPortSettings[name], port)
	}
	if strings.Trim(parsed.Path, "/") != "" {
		holds = append(holds, "a path")
	}
	if parsed.User != nil {
		holds = append(holds, "a sign-in")
	}
	if len(holds) == 0 {
		return notAnAddress
	}
	return fmt.Sprintf("%s=%s holds %s: write %s", name, shown, listWords(holds), lines)
}

// listWords is "a, b and c".
func listWords(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}
