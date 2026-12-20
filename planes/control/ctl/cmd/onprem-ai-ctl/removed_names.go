// The refusal of a flag, a command or a variable this program no longer
// takes. A renamed name is never accepted as a second spelling: it is
// refused, and the refusal names what replaced it, so a script breaks once
// with the fix in its output (docs/proposals/cli-names.md, rule 3).
package main

import (
	"fmt"
	"io"
	"strings"
)

// removedFlags maps a flag a command no longer takes (without its dashes)
// to the sentence that says what to use instead.
type removedFlags map[string]string

// Every flag removed from more than one command says the same thing, so the
// replacement of each is written once.
const (
	replacedByAdminAddress    = "use --control-plane-admin-address [HOST]:PORT"
	replacedBySoftwareRelease = "use --software-release-url URL"
)

// updateRemovedFlags are the flags update no longer takes: the release server names
// the release of every update (docs/architecture/updates.md, "The principle").
var updateRemovedFlags = removedFlags{
	"base-url":                replacedBySoftwareRelease,
	"version":                 replacedByReleaseServer,
	"manifest-sha256":         replacedByReleaseServer,
	"release":                 replacedByReleaseServer,
	"release-manifest-sha256": replacedByReleaseServer,
}

// replacedByReleaseServer is the refusal of a flag that named the release of an
// update: the release server names it.
const replacedByReleaseServer = "the release server names the next release: run onprem-ai-ctl update without it"

// The install takes no setting and no release as an option
// (docs/architecture/installation.md). A setting is a line of the config
// file, which a new install writes from the variables of the same names; the
// release is chosen in the one-line installer.
const (
	// settingsLocation says where a setting goes.
	settingsLocation = newInstallSettingsLocation

	replacedByOneLineInstaller = "this program installs only its own release; choose the release in the one-line installer: " +
		"curl -fsSL https://get.onprem.ai/control-plane | sh -s -- --release X.Y.Z"
	replacedByProxySetting     = "set HTTPS_PROXY=URL, " + settingsLocation
	replacedByProxyExceptions  = "set NO_PROXY=LIST, " + settingsLocation
	replacedByDistributionURL  = "set DISTRIBUTION_BASE_URL=URL, " + settingsLocation
	replacedByInferencePort    = "set INFERENCE_PORT=PORT, " + settingsLocation
	replacedByControlPlanePort = "set CONTROL_PLANE_PORT=PORT, " + settingsLocation
	replacedByGatewaySettings  = "for HOST[:PORT] set API_GATEWAY_PUBLIC_BASE_URL=https://HOST[:PORT] and CONTROL_PLANE_ADDRESS=HOST, " +
		"and INFERENCE_PORT=PORT for another port than 443, " + settingsLocation
	replacedByCertificateFile   = "set TLS_CERTIFICATE_FILE=PATH, " + settingsLocation
	replacedByPrivateKeyFile    = "set TLS_PRIVATE_KEY_FILE=PATH, " + settingsLocation
	replacedByPublicBaseSetting = "set API_GATEWAY_PUBLIC_BASE_URL=https://HOST[:PORT], " + settingsLocation
	replacedByAddressSetting    = "set CONTROL_PLANE_ADDRESS=HOST, " + settingsLocation
)

// installRemovedFlags are the flags install no longer takes.
var installRemovedFlags = removedFlags{
	"release":                       replacedByOneLineInstaller,
	"version":                       replacedByOneLineInstaller,
	"manifest-sha256":               "use --release-manifest-sha256 DIGEST",
	"software-release-url":          replacedByDistributionURL,
	"base-url":                      replacedByDistributionURL,
	"outbound-proxy-url":            replacedByProxySetting,
	"https-proxy":                   replacedByProxySetting,
	"outbound-proxy-exceptions":     replacedByProxyExceptions,
	"no-proxy":                      replacedByProxyExceptions,
	"control-plane-gateway-address": replacedByGatewaySettings,
	"control-plane-address":         replacedByAddressSetting,
	"api-gateway-public-base-url":   replacedByPublicBaseSetting,
	"inference-port":                replacedByInferencePort,
	"control-plane-admin-address":   replacedByControlPlanePort,
	"control-plane-port":            replacedByControlPlanePort,
	"tls-certificate-file":          replacedByCertificateFile,
	"tls-private-key-file":          replacedByPrivateKeyFile,
}

// recoverySignInLinkRemovedFlags are the flags recovery sign-in-link no
// longer takes.
var recoverySignInLinkRemovedFlags = removedFlags{
	"base-url": replacedByAdminAddress,
}

// refuseRemovedFlags prints the refusal of the first removed flag in args
// and says whether it refused. Only the words before a "--" terminator are
// flags.
func refuseRemovedFlags(command string, args []string, removed removedFlags, stderr io.Writer) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		bare := strings.TrimLeft(arg, "-")
		dashes := arg[:len(arg)-len(bare)]
		name, _, _ := strings.Cut(bare, "=")
		if replacement, found := removed[name]; found {
			_, _ = fmt.Fprintf(stderr, "Error: onprem-ai-ctl %s no longer takes %s%s: %s. Nothing was changed.\n",
				command, dashes, name, replacement)
			return true
		}
	}
	return false
}

// removedCommandRefusal is the message for a command this program no longer
// has, or "" for a name it never had.
func removedCommandRefusal(words []string) string {
	if len(words) < 2 || words[0] != "recovery" {
		return ""
	}
	switch words[1] {
	case "status":
		return "Error: onprem-ai-ctl recovery status is now onprem-ai-ctl recovery show-sign-in. Nothing was changed."
	case "api-key":
		return "Error: onprem-ai-ctl recovery api-key is now onprem-ai-ctl api-key create --bypass-sign-in " +
			"(--username NAME | --create-administrator NAME) --name KEY_NAME. Nothing was changed."
	}
	return ""
}
