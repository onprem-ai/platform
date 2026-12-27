package controlplane

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// configFileHeader opens the administrator's config file as the install
// writes it: after it come the addresses and ports, commented out where nothing
// was set, and the other settings the install was given.
const configFileHeader = `# /etc/onprem-ai/control-plane/config.env
#
# The settings of the onprem.ai control plane on this machine. A setting that
# is not in this file, or is commented out, has its default.
#
# To change a setting, edit this file, then run:
#     sudo onprem-ai-ctl config apply
# It checks the whole file first. A file with a mistake changes nothing: the
# control plane keeps running with the settings it had, and the command names
# the line and the fix. Every start of the control plane applies the file too,
# also after a reboot.
#     sudo onprem-ai-ctl config check    what would change, without changing it
#     sudo onprem-ai-ctl config show     the settings in effect
#
# The web UI (Configuration, Network) and MCP change the addresses and ports in
# this file too: they write their lines and leave every other line as it is.
# When the file has edits that are not applied, they ask first, because the
# change applies these too. A tool that writes this file on its own (Ansible)
# writes its values over them.
#
# Every setting, with its explanation and an example line to copy, is in
#     /etc/onprem-ai/control-plane/config-help.env
#
# Format: NAME=value, one per line. A line that starts with "#" is a comment.
# Owner root, mode 0600: the proxy address can hold a password.
`

// earlierConfigFileHeaders are the SHA-256 digests of the headers that earlier
// releases wrote (testdata/config-file-headers): 5.7.0 to 5.8.0, and 5.8.1 to
// 5.10.8. Each ends with the same line as configFileHeader.
var earlierConfigFileHeaders = []string{
	"9c3eb19c1eb0f032c57af7b28214bd297919b54feb81473f2d0b672040c7efd0",
	"b7ab1c963d5e44bec83b4d82ae9e1e988bee4fbcb7ae337c4c3d6c87029630a3",
}

// withCurrentHeader is a config file's content with this release's header in
// place of an earlier release's. A header that somebody edited stays.
func withCurrentHeader(content string) string {
	const last = "# Owner root, mode 0600: the proxy address can hold a password.\n"
	start, rest, found := strings.Cut(content, last)
	digest := sha256.Sum256([]byte(start + last))
	if !found || !slices.Contains(earlierConfigFileHeaders, hex.EncodeToString(digest[:])) {
		return content
	}
	return configFileHeader + rest
}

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
#     sudo onprem-ai-ctl config apply
# A setting that is not in config.env has its default. Settings that are not
# listed here are chosen on the control plane's Configuration page. The addresses
# and ports can be changed there too: it writes them into config.env.
#
# config apply checks the whole file first. A file with a mistake changes
# nothing: the control plane keeps running with the settings it had, and the
# command names the line and the fix. A file without changes restarts nothing.
# Every start of the control plane applies the file too, also after a reboot.
# A start with a mistake in the file runs with the last settings that worked,
# and onprem-ai-ctl status names the mistake.
#     sudo onprem-ai-ctl config check    what would change, without changing it
#     sudo onprem-ai-ctl config show     the settings in effect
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

// configFileSections are the sections of config-help.env: a title, an
// explanation and each setting's commented line with its default or an
// example. A section with a text of its own for each setting is in every new
// config.env too: these are the settings an administrator looks for first.
var configFileSections = []struct {
	title, text string
	names       []string
	examples    map[string]string
	texts       map[string]string
}{
	{title: "Addresses and ports of this machine", text: `# An address is a host name or an IP address, without https:// and without a
# port. A router or firewall in front of this machine must forward each port
# to the same port number.`,
		names: []string{"API_ADDRESS", "API_HTTPS_PORT", "API_TLS_MODE", "API_HTTP_PORT", "NODE_CONNECT_ADDRESS", "NODE_CONNECT_HTTPS_PORT", "ADMIN_ADDRESS", "ADMIN_HTTPS_PORT"},
		examples: map[string]string{"API_ADDRESS": "ai.example.com", "API_HTTPS_PORT": "443", "API_TLS_MODE": "https-only", "API_HTTP_PORT": "80", "NODE_CONNECT_ADDRESS": "10.0.4.10", "NODE_CONNECT_HTTPS_PORT": "443",
			"ADMIN_ADDRESS": "admin.example.com", "ADMIN_HTTPS_PORT": "3443"},
		texts: map[string]string{
			"API_ADDRESS": `# The address that API clients use. Default: this machine's own addresses,
# which are detected.`,
			"API_HTTPS_PORT": `# The port for API clients, and for inference nodes when they have no port of
# their own. Default: 443`,
			"API_TLS_MODE": `# https-only (default), or allow-http: the API then answers on API_HTTP_PORT
# too, over plain HTTP, for API clients that cannot use HTTPS. API keys,
# prompts and answers cross the network without encryption there. HTTPS stays
# on, and nothing is redirected.`,
			"API_HTTP_PORT": `# The port for plain HTTP. It opens only with API_TLS_MODE=allow-http.
# Inference nodes never use it. Default: 80`,
			"NODE_CONNECT_ADDRESS": `# The address that inference nodes connect to. Default: this machine's own
# address, which is detected.`,
			"NODE_CONNECT_HTTPS_PORT": `# The port that inference nodes connect to. With another port than
# API_HTTPS_PORT, a firewall can let inference nodes in on one network and API
# clients on another: the API port then takes no inference nodes. Default: the
# value of API_HTTPS_PORT.
# After a change of their port, inference nodes move by themselves, and the port
# before stays open until every one has moved (onprem-ai-ctl status shows it).`,
			"ADMIN_ADDRESS": `# The address of the web UI, the control plane API and MCP, in every link the
# platform makes. Default: API_ADDRESS, or this machine's own address.`,
			"ADMIN_HTTPS_PORT": `# The port of the web UI, the control plane API and MCP. Default: 3443`,
		}},
	{title: "The outbound proxy", text: `# The proxy this machine reaches the internet through. The control plane's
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
		names: []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"},
		examples: map[string]string{"HTTPS_PROXY": "http://proxy.example.com:3128", "HTTP_PROXY": "http://proxy.example.com:3128",
			"ALL_PROXY": "http://proxy.example.com:3128", "NO_PROXY": "10.0.0.0/8,.example.com"}},
	{title: "The software release server", text: `# Where the control plane downloads its releases. Default: https://get.onprem.ai`,
		names: []string{"SOFTWARE_RELEASE_URL"}, examples: map[string]string{"SOFTWARE_RELEASE_URL": "https://get.onprem.ai"}},
	{title: "Host entries", text: `# Host names the control plane's services resolve without DNS, as
# HOST:ADDRESS, separated by commas.`,
		names: []string{"UPDATE_JOB_EXTRA_HOSTS"}, examples: map[string]string{"UPDATE_JOB_EXTRA_HOSTS": "mirror.example.com:10.0.0.5"}},
	{title: "An inbound proxy in front of the ports", text: `# The addresses of an inbound proxy (a load balancer, HAProxy, nginx) that
# sends the PROXY protocol: a list of addresses and networks, separated by
# commas. API_TRUSTED_PROXY_ADDRESSES is for every port of the API and of
# inference nodes. Empty (the default): no PROXY protocol.`,
		names:    []string{"API_TRUSTED_PROXY_ADDRESSES", "ADMIN_TRUSTED_PROXY_ADDRESSES"},
		examples: map[string]string{"API_TRUSTED_PROXY_ADDRESSES": "10.0.0.10", "ADMIN_TRUSTED_PROXY_ADDRESSES": "10.0.0.10"}},
	{title: "TLS", text: `# A server certificate this machine's own tooling manages: the PEM
# certificate with its chain, and its private key (paths on this machine).
# Empty: the control plane's own certificate. The minimum TLS version per
# port: 1.2 or 1.3. Default: 1.2.`,
		names: []string{"TLS_CERTIFICATE_FILE", "TLS_PRIVATE_KEY_FILE", "API_MINIMUM_TLS_VERSION", "ADMIN_MINIMUM_TLS_VERSION"},
		examples: map[string]string{"TLS_CERTIFICATE_FILE": "/etc/pki/onprem-ai/control-plane.crt", "TLS_PRIVATE_KEY_FILE": "/etc/pki/onprem-ai/control-plane.key",
			"API_MINIMUM_TLS_VERSION": "1.2", "ADMIN_MINIMUM_TLS_VERSION": "1.2"}},
	{title: "Sign-in", text: `# How people sign in (guide "Single sign-on"). Set here, the single sign-on
# settings are read only on the Configuration page. OIDC_CLIENT_SECRET_FILE
# names the client secret's file as the control plane sees it:
# /run/secrets/oidc_client_secret, the file secrets/oidc_client_secret in the
# install folder.`,
		names: []string{"LOGIN_METHODS", "AUTH_FORCE_LOCAL_LOGIN", "OIDC_ISSUER_URL", "OIDC_CLIENT_ID", "OIDC_CLIENT_SECRET_FILE",
			"OIDC_ALLOWED_GROUP", "OIDC_ADMINISTRATOR_GROUP", "OIDC_OPERATOR_GROUP", "OIDC_VIEWER_GROUP", "OIDC_DISPLAY_NAME",
			"OIDC_GROUPS_CLAIM", "OIDC_USERNAME_CLAIM", "OIDC_ACCOUNT_URL", "SECURE_COOKIES", "SESSION_MAX_AGE"},
		examples: map[string]string{"LOGIN_METHODS": "local,oidc", "AUTH_FORCE_LOCAL_LOGIN": "false", "OIDC_ISSUER_URL": "https://login.example.com/realms/company",
			"OIDC_CLIENT_ID": "onprem-ai", "OIDC_CLIENT_SECRET_FILE": "/run/secrets/oidc_client_secret", "OIDC_ALLOWED_GROUP": "ai-users",
			"OIDC_ADMINISTRATOR_GROUP": "ai-administrators", "OIDC_OPERATOR_GROUP": "ai-operators", "OIDC_VIEWER_GROUP": "ai-viewers",
			"OIDC_DISPLAY_NAME": "Company sign-in", "OIDC_GROUPS_CLAIM": "groups", "OIDC_USERNAME_CLAIM": "preferred_username",
			"OIDC_ACCOUNT_URL": "https://login.example.com/realms/company/account", "SECURE_COOKIES": "true", "SESSION_MAX_AGE": "28800"}},
	{title: "A control plane API key for provisioning", text: `# A key's digest, mounted as a file, gives a provisioning system API access
# from the first start (guide "Provisioning"):
# /run/secrets/control_plane_api_key_digest is secrets/control_plane_api_key_digest.`,
		names: []string{"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE", "PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME",
			"PROVISIONED_CONTROL_PLANE_API_KEY_NAME", "PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES", "PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR"},
		examples: map[string]string{"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE": "/run/secrets/control_plane_api_key_digest",
			"PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME": "provisioning", "PROVISIONED_CONTROL_PLANE_API_KEY_NAME": "provisioning",
			"PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES": "all-of-account", "PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR": "false"}},
	{title: "Catalogs", text: `# How long one catalog download may take, and how often catalogs are checked
# for updates, in seconds.`,
		names:    []string{"CATALOG_GIT_TIMEOUT_SECONDS", "CATALOG_UPDATE_CHECK_INTERVAL_SECONDS"},
		examples: map[string]string{"CATALOG_GIT_TIMEOUT_SECONDS": "120", "CATALOG_UPDATE_CHECK_INTERVAL_SECONDS": "3600"}},
	{title: "External object storage", text: `# An S3-compatible object storage of your own, in place of the control plane's
# own. Empty (the default): the control plane's own.`,
		names:    []string{"OBJECT_STORAGE_ENDPOINT_URL", "OBJECT_STORAGE_BUCKET", "OBJECT_STORAGE_REGION"},
		examples: map[string]string{"OBJECT_STORAGE_ENDPOINT_URL": "https://s3.example.com", "OBJECT_STORAGE_BUCKET": "onprem-ai", "OBJECT_STORAGE_REGION": "us-east-1"}},
}

// AdministratorConfigFileContent is the config file the install writes
// when the machine has none: the header, the sections whose settings have a
// text of their own (each setting commented out unless active gives it), and
// every other setting in active as a line, in the order of config-help.env.
func AdministratorConfigFileContent(active map[string]string) []byte {
	var content, others strings.Builder
	content.WriteString(configFileHeader)
	for _, section := range configFileSections {
		if section.texts != nil {
			content.WriteString(sectionTitle(section.title, section.text))
		}
		for _, name := range section.names {
			value, set := active[name]
			switch {
			case section.texts != nil && set:
				fmt.Fprintf(&content, "\n%s\n%s=%s\n", section.texts[name], name, value)
			case section.texts != nil:
				fmt.Fprintf(&content, "\n%s\n#%s=%s\n", section.texts[name], name, section.examples[name])
			case set:
				fmt.Fprintf(&others, "%s=%s\n", name, value)
			}
		}
	}
	if others.Len() > 0 {
		content.WriteString("\n# ---- Other settings, explained in config-help.env\n" + others.String())
	}
	return []byte(content.String())
}

func sectionTitle(title, text string) string {
	return fmt.Sprintf("\n# ---- %s %s\n%s\n", title, strings.Repeat("-", max(3, 72-len(title))), text)
}

// AdministratorConfigHelpContent is config-help.env: every setting as a
// commented example with its explanation.
func AdministratorConfigHelpContent() []byte {
	var content strings.Builder
	content.WriteString(configHelpHeader)
	for _, section := range configFileSections {
		content.WriteString(sectionTitle(section.title, section.text))
		for _, name := range section.names {
			if text := section.texts[name]; text != "" {
				content.WriteString("\n" + text + "\n")
			}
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

// refreshConfigHelpFile keeps config-help.env this release's. The file is only
// for reading, so a write that fails stops nothing.
func (m Machine) refreshConfigHelpFile(layout Layout, say func(format string, arguments ...any)) {
	if _, err := m.WriteConfigHelpFile(layout); err != nil {
		say("Warning: could not write %s (%v). Everything else goes on.", layout.AdministratorConfigHelpFile(), err)
	}
}
