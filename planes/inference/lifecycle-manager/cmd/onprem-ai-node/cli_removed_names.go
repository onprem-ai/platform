// The refusal of a flag or a command this program no longer takes. A renamed
// name is never accepted as a second spelling: it is refused, and the
// refusal names what replaced it, so a script breaks once with the fix in
// its output (docs/architecture/installation.md).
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
	replacedByControlPlaneAddresses = "use --control-plane-addresses HOST[:PORT][,HOST[:PORT]...]"
	replacedBySoftwareRelease       = "use --software-release-url URL"
	replacedByRootCertificate       = "use --control-plane-root-certificate-sha256 HEX"
	replacedByRelease               = "this program installs only its own release; name the release in the one-line installer's address: curl -fsSL https://get.onprem.ai/node/vX.Y.Z | sh"
	replacedByReleaseManifest       = "use --release-manifest-sha256 DIGEST"
	replacedByProxyVariable         = "set the variable HTTPS_PROXY=http://HOST:PORT for the install command"
	replacedByNoProxyVariable       = "set the variable NO_PROXY=LIST for the install command"
	replacedByRemoveData            = "use --remove-data"
	replacedByDiagnosticsSocket     = "it is removed: no address is needed any more; the node serves its health and status endpoints on the Unix socket diagnostics.sock in its data directory"
	replacedByIfInstalled           = "use --if-installed restart|reinstall|reset"
	replacedByIfInstalledAgain      = "use --if-installed reinstall"
)

// joinRemovedFlags are the removed flags of every command that joins a
// control plane.
var joinRemovedFlags = removedFlags{
	"ca-sha256":                     replacedByRootCertificate,
	"control-plane-gateway-address": replacedByControlPlaneAddresses,
	"control-plane-address":         replacedByControlPlaneAddresses,
	"cp":                            replacedByControlPlaneAddresses,
}

// with is the set extended by more removed flags.
func (r removedFlags) with(more removedFlags) removedFlags {
	merged := removedFlags{}
	for name, replacement := range r {
		merged[name] = replacement
	}
	for name, replacement := range more {
		merged[name] = replacement
	}
	return merged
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
			_, _ = fmt.Fprintf(stderr, "Error: onprem-ai-node %s no longer takes %s%s: %s. Nothing was changed.\n",
				command, dashes, name, replacement)
			return true
		}
	}
	return false
}

// removedCommandRefusal is the message for a command this program no longer
// has, or "" for a name it never had.
func removedCommandRefusal(words []string) string {
	if len(words) == 0 {
		return ""
	}
	switch words[0] {
	case "update":
		return "Error: onprem-ai-node update is removed: an inference node is updated only from its control plane " +
			"(Updates page), to the control plane's release. A broken inference node is uninstalled " +
			"(sudo onprem-ai-node uninstall) and installed again with the command from Servers, Add Inference Node; " +
			"its cached model weights stay. Nothing was changed."
	case "reset":
		return "Error: onprem-ai-node reset is now onprem-ai-node remove-data. Nothing was changed."
	case "model-dir":
		return "Error: onprem-ai-node model-dir is now onprem-ai-node cached-file-set-dir (get, set PATH): the " +
			"directory holds model weights and benchmark files. Nothing was changed."
	case "error-reports":
		if len(words) > 1 && words[1] == "show" {
			return "Error: onprem-ai-node error-reports show is removed: onprem-ai-node error-reports list prints every " +
				"report with its package path, and onprem-ai-node error-reports export ID writes one package into a zip file."
		}
	}
	return ""
}
