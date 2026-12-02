package controlplane

import (
	"fmt"
	"path/filepath"
	"strings"
)

// configFileHeader opens the administrator's config file as the install
// writes it: the file holds only the settings the administrator set.
const configFileHeader = `# /etc/onprem-ai/control-plane/config.env
#
# The settings of the onprem.ai control plane on this machine.
#
# This file is yours. The platform reads it and never changes it: no update,
# no command and no page of the control plane writes here. A setting that is
# not in this file has its default.
#
# Every setting, with its explanation and an example line to copy, is in
#     /etc/onprem-ai/control-plane/config-help.env
#
# To change a setting, edit this file, then run:
#     sudo onprem-ai-ctl apply
# It checks the whole file first. A file with a mistake changes nothing: the
# control plane keeps running with the settings it had, and the command names
# the line and the fix. To see the settings in effect: sudo onprem-ai-ctl doctor
#
# Format: NAME=value, one per line. A line that starts with "#" is a comment.
# Owner root, mode 0600: the proxy address can hold a password.
`

// configHelpHeader opens config-help.env: every setting as a commented
// example. Nothing reads the file; each release writes it again.
const configHelpHeader = `# /etc/onprem-ai/control-plane/config-help.env
#
# Every setting of the onprem.ai control plane's config file, with its
# explanation and an example. The control plane does not read this file, and
# onprem-ai-ctl writes it again with every release: do not edit it.
#
# To set a setting, copy its line into
#     /etc/onprem-ai/control-plane/config.env
# remove the "#", give it your value, then run:
#     sudo onprem-ai-ctl apply
# A setting that is not in config.env has its default. Settings that are not
# listed here are chosen on the control plane's Configuration page.
#
# apply checks the whole file first. A file with a mistake changes nothing:
# the control plane keeps running with the settings it had, and the command
# names the line and the fix. A file without changes restarts nothing. An edit
# takes effect only when you run apply, onprem-ai-ctl restart or
# onprem-ai-ctl install. A reboot and onprem-ai-ctl start keep the settings in
# effect. To see the settings in effect: sudo onprem-ai-ctl doctor
#
# Format of config.env: the syntax of a systemd EnvironmentFile (man
# systemd.exec). NAME=value, one per line. Spaces around "=" are allowed. A
# value may stand in double or single quotes. A line that starts with "#" or
# ";" is a comment. $VARIABLES are not expanded. There are no comments after
# a value. Two differences: a line that is not NAME=value, or a name the file
# does not know, is skipped with a warning that names the line (and the
# closest known name). A name set twice is refused, because nothing says
# which value you mean.
`

// configFileSections are the config file's sections: a title, an
// explanation and each setting's commented line with its default.
var configFileSections = []struct {
	title, text string
	names       []string
	examples    map[string]string
}{
	{"The outbound proxy", `# The proxy this machine reaches the internet through. The control plane's
# services, its downloads and its updates use it. HTTPS_PROXY is the one most
# proxies need; HTTP_PROXY is for plain http:// addresses; ALL_PROXY is used
# for every scheme when HTTPS_PROXY is not set (an http:// proxy; SOCKS is not
# supported). NO_PROXY lists the hosts, domains and networks reached
# directly, separated by commas. Upper case or lower case: both are read, and
# two spellings of one name with different values are refused.
# A proxy that decrypts TLS: put its certificate authority into this
# machine's trust store (guide "Outbound proxy").
# Docker downloads the images with its own proxy setting, not this one: set
# it too (guide "Outbound proxy"); onprem-ai-ctl doctor compares the two.`,
		[]string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"},
		map[string]string{"HTTPS_PROXY": "http://proxy.example.com:3128", "HTTP_PROXY": "http://proxy.example.com:3128",
			"ALL_PROXY": "http://proxy.example.com:3128", "NO_PROXY": "10.0.0.0/8,.example.com"}},
	{"The software release server", `# Where the control plane downloads its releases. Default: https://get.onprem.ai`,
		[]string{"DISTRIBUTION_BASE_URL"}, map[string]string{"DISTRIBUTION_BASE_URL": "https://get.onprem.ai"}},
	{"Host entries", `# Host names the control plane's services resolve without DNS, as
# HOST:ADDRESS, separated by commas.`,
		[]string{"UPDATE_JOB_EXTRA_HOSTS"}, map[string]string{"UPDATE_JOB_EXTRA_HOSTS": "mirror.example.com:10.0.0.5"}},
	{"The ports of this machine", `# INFERENCE_PORT: the port inference nodes and API clients connect to.
# Default: 443. CONTROL_PLANE_PORT: the port of the web UI and the control
# plane's API. Default: 3443. The two must differ. A firewall in front must
# let both through.`,
		[]string{"INFERENCE_PORT", "CONTROL_PLANE_PORT"}, map[string]string{"INFERENCE_PORT": "443", "CONTROL_PLANE_PORT": "3443"}},
	{"An inbound proxy in front of the ports", `# The addresses of an inbound proxy (a load balancer, HAProxy, nginx) that
# sends the PROXY protocol, one setting per port: a list of addresses and
# networks, separated by commas. Empty (the default): no PROXY protocol.`,
		[]string{"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT", "TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT"},
		map[string]string{"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT": "10.0.0.10", "TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT": "10.0.0.10"}},
	{"TLS", `# A server certificate this machine's own tooling manages: the PEM
# certificate with its chain, and its private key (paths on this machine).
# Empty: the control plane's own certificate. The minimum TLS version per
# port: 1.2 or 1.3. Default: 1.2.`,
		[]string{"TLS_CERTIFICATE_FILE", "TLS_PRIVATE_KEY_FILE", "MINIMUM_TLS_VERSION_INFERENCE_PORT", "MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT"},
		map[string]string{"TLS_CERTIFICATE_FILE": "/etc/pki/onprem-ai/control-plane.crt", "TLS_PRIVATE_KEY_FILE": "/etc/pki/onprem-ai/control-plane.key",
			"MINIMUM_TLS_VERSION_INFERENCE_PORT": "1.2", "MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT": "1.2"}},
	{"Sign-in", `# How people sign in (guide "Single sign-on"). Set here, the single sign-on
# settings are read only on the Configuration page. OIDC_CLIENT_SECRET_FILE
# names the client secret's file as the control plane sees it:
# /run/secrets/oidc_client_secret, the file secrets/oidc_client_secret in the
# install folder.`,
		[]string{"LOGIN_METHODS", "AUTH_FORCE_LOCAL_LOGIN", "OIDC_ISSUER_URL", "OIDC_CLIENT_ID", "OIDC_CLIENT_SECRET_FILE",
			"OIDC_ALLOWED_GROUP", "OIDC_ADMINISTRATOR_GROUP", "OIDC_OPERATOR_GROUP", "OIDC_VIEWER_GROUP", "OIDC_DISPLAY_NAME",
			"OIDC_GROUPS_CLAIM", "OIDC_USERNAME_CLAIM", "OIDC_ACCOUNT_URL", "SECURE_COOKIES", "SESSION_MAX_AGE"},
		map[string]string{"LOGIN_METHODS": "local,oidc", "AUTH_FORCE_LOCAL_LOGIN": "false", "OIDC_ISSUER_URL": "https://login.example.com/realms/company",
			"OIDC_CLIENT_ID": "onprem-ai", "OIDC_CLIENT_SECRET_FILE": "/run/secrets/oidc_client_secret", "OIDC_ALLOWED_GROUP": "ai-users",
			"OIDC_ADMINISTRATOR_GROUP": "ai-administrators", "OIDC_OPERATOR_GROUP": "ai-operators", "OIDC_VIEWER_GROUP": "ai-viewers",
			"OIDC_DISPLAY_NAME": "Company sign-in", "OIDC_GROUPS_CLAIM": "groups", "OIDC_USERNAME_CLAIM": "preferred_username",
			"OIDC_ACCOUNT_URL": "https://login.example.com/realms/company/account", "SECURE_COOKIES": "true", "SESSION_MAX_AGE": "28800"}},
	{"A control plane API key for provisioning", `# A key's digest, mounted as a file, gives a provisioning system API access
# from the first start (guide "Provisioning"):
# /run/secrets/control_plane_api_key_digest is secrets/control_plane_api_key_digest.`,
		[]string{"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE", "PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME",
			"PROVISIONED_CONTROL_PLANE_API_KEY_NAME", "PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES", "PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR"},
		map[string]string{"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE": "/run/secrets/control_plane_api_key_digest",
			"PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME": "provisioning", "PROVISIONED_CONTROL_PLANE_API_KEY_NAME": "provisioning",
			"PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES": "all-of-account", "PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR": "false"}},
	{"Catalogs", `# How long one catalog download may take, and how often catalogs are checked
# for updates, in seconds.`,
		[]string{"CATALOG_GIT_TIMEOUT_SECONDS", "CATALOG_UPDATE_CHECK_INTERVAL_SECONDS"},
		map[string]string{"CATALOG_GIT_TIMEOUT_SECONDS": "120", "CATALOG_UPDATE_CHECK_INTERVAL_SECONDS": "3600"}},
	{"External object storage", `# An S3-compatible object storage of your own, in place of the control plane's
# own. Empty (the default): the control plane's own.`,
		[]string{"OBJECT_STORAGE_ENDPOINT_URL", "OBJECT_STORAGE_BUCKET", "OBJECT_STORAGE_REGION"},
		map[string]string{"OBJECT_STORAGE_ENDPOINT_URL": "https://s3.example.com", "OBJECT_STORAGE_BUCKET": "onprem-ai", "OBJECT_STORAGE_REGION": "us-east-1"}},
	{"Addresses at the first start", `# The address inference nodes and API clients use, adopted at the first
# start only; after that it is chosen on the Configuration page.
# API_GATEWAY_PUBLIC_BASE_URL is https://HOST[:PORT] and CONTROL_PLANE_ADDRESS
# is HOST: the name or IP address other machines reach this machine at.`,
		[]string{"API_GATEWAY_PUBLIC_BASE_URL", "CONTROL_PLANE_ADDRESS"},
		map[string]string{"API_GATEWAY_PUBLIC_BASE_URL": "https://ai.example.com", "CONTROL_PLANE_ADDRESS": "ai.example.com"}},
}

// AdministratorConfigFileContent is the config file the install writes
// when the machine has none: the header and each setting in active as a
// line, in the order of config-help.env.
func AdministratorConfigFileContent(active map[string]string) []byte {
	var content strings.Builder
	content.WriteString(configFileHeader)
	first := true
	for _, section := range configFileSections {
		for _, name := range section.names {
			value, set := active[name]
			if !set {
				continue
			}
			if first {
				content.WriteString("\n")
				first = false
			}
			fmt.Fprintf(&content, "%s=%s\n", name, value)
		}
	}
	return []byte(content.String())
}

// AdministratorConfigHelpContent is config-help.env: every setting as a
// commented example with its explanation.
func AdministratorConfigHelpContent() []byte {
	var content strings.Builder
	content.WriteString(configHelpHeader)
	for _, section := range configFileSections {
		fmt.Fprintf(&content, "\n# ---- %s %s\n%s\n", section.title, strings.Repeat("-", max(3, 72-len(section.title))), section.text)
		for _, name := range section.names {
			fmt.Fprintf(&content, "#%s=%s\n", name, section.examples[name])
		}
	}
	return []byte(content.String())
}

// WriteConfigHelpFile writes config-help.env beside the administrator's
// config file when its content differs from this release's. It answers
// whether it wrote the file.
func (m Machine) WriteConfigHelpFile(layout Layout) (bool, error) {
	content := AdministratorConfigHelpContent()
	if before, err := m.ReadFile(layout.AdministratorConfigHelpFile()); err == nil && string(before) == string(content) {
		return false, nil
	}
	directory := layout.AdministratorConfigDirectory()
	for _, folder := range []string{filepath.Dir(directory), directory} {
		if !m.Exists(folder) {
			if err := m.Directory(folder, 0o755); err != nil {
				return false, err
			}
		}
	}
	return true, m.WriteFile(layout.AdministratorConfigHelpFile(), content, 0o644)
}
