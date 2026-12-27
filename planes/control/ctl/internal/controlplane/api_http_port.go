package controlplane

import "fmt"

// The API answers over HTTPS, and over plain HTTP too when the config file
// allows it: some API clients in closed networks cannot use HTTPS
// (docs/architecture/network-requirements.md, R2). Two settings, because a port
// number alone must never open an unencrypted port. The port is published by a
// service of its own (edge-api-http-port), and no other service reads it but the
// machine-address-detector, so a change restarts nothing that an inference node
// is connected through.

const (
	// DefaultAPIHTTPPort is the port of http:// addresses.
	DefaultAPIHTTPPort = 80

	apiTLSModeHTTPSOnly = "https-only"
	apiTLSModeAllowHTTP = "allow-http"
)

// apiHTTPPort is the plain HTTP port the file opens; 0 when it opens none.
func (s AdministratorConfig) apiHTTPPort() int {
	if s.Values["API_TLS_MODE"] != apiTLSModeAllowHTTP {
		return 0
	}
	return s.port("API_HTTP_PORT", DefaultAPIHTTPPort)
}

// apiTLSModeMistake is why the file's mode cannot be used; empty when it can.
func (s AdministratorConfig) apiTLSModeMistake() string {
	switch mode := s.Values["API_TLS_MODE"]; mode {
	case "", apiTLSModeHTTPSOnly, apiTLSModeAllowHTTP:
		return ""
	default:
		return fmt.Sprintf("API_TLS_MODE=%s is not a mode: write %s or %s", mode, apiTLSModeHTTPSOnly, apiTLSModeAllowHTTP)
	}
}

// apiHTTPPortWithoutEffect says that the file names a port and does not open it;
// empty when that is not so.
func (s AdministratorConfig) apiHTTPPortWithoutEffect() string {
	port := s.Values["API_HTTP_PORT"]
	if port == "" || s.Values["API_TLS_MODE"] == apiTLSModeAllowHTTP || s.apiTLSModeMistake() != "" {
		return ""
	}
	fix := "add the line API_TLS_MODE=" + apiTLSModeAllowHTTP
	if line := s.Lines["API_TLS_MODE"]; line != 0 {
		fix = fmt.Sprintf("write API_TLS_MODE=%s in line %d", apiTLSModeAllowHTTP, line)
	}
	return fmt.Sprintf("line %d: API_HTTP_PORT=%s opens no port, because plain HTTP is off. To switch it on, %s", s.Lines["API_HTTP_PORT"], port, fix)
}

// apiHTTPPortWords is what a start says about a plain HTTP port that it opened,
// changed or closed.
func apiHTTPPortWords(before, after ComposeEnvironment) []string {
	switch {
	case after.APIHTTPPort == before.APIHTTPPort:
		return nil
	case after.APIHTTPPort == 0:
		return []string{fmt.Sprintf("Plain HTTP is off: port %d is closed. An API client that used it needs an https:// base URL.", before.APIHTTPPort)}
	case before.APIHTTPPort == 0:
		return []string{fmt.Sprintf("Plain HTTP is on: the API answers on port %d too, without encryption. API keys, prompts and answers can be read on the network.", after.APIHTTPPort)}
	default:
		return []string{fmt.Sprintf("The plain HTTP port of the API is %d now, and no longer %d: change the base URL of every API client that uses port %d.",
			after.APIHTTPPort, before.APIHTTPPort, before.APIHTTPPort)}
	}
}

// apiHTTPInEffect are the two settings as the generated file gives them: it
// names the port only while plain HTTP is on.
func apiHTTPInEffect(name string, compose map[string]string) (value, fallback string) {
	port := compose["API_HTTP_PORT"]
	switch {
	case name == "API_TLS_MODE" && port != "":
		return apiTLSModeAllowHTTP, apiTLSModeHTTPSOnly
	case name == "API_TLS_MODE":
		return "", apiTLSModeHTTPSOnly
	case port != "":
		return port, fmt.Sprint(DefaultAPIHTTPPort)
	default:
		return "", ""
	}
}
