package installer

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// RunHeader opens every install with everything a developer needs from a
// pasted transcript of a failure and nothing an operator would not want
// to paste: no host names, no user names, no hardware identifiers. Every
// probe is best effort; a missing answer degrades its line, never the
// install.
func (i *Installer) RunHeader(ctx context.Context, out io.Writer, options Options, binaryVersion string) {
	_, _ = fmt.Fprintln(out, "==> onprem.ai inference-node installer")
	_, _ = fmt.Fprintf(out, "    installer:        onprem-ai-node install, version %s\n", binaryVersion)
	_, _ = fmt.Fprintf(out, "    download source:  %s\n", options.BaseURL)
	arguments := options.Arguments
	if arguments == "" {
		arguments = "(none)"
	}
	_, _ = fmt.Fprintf(out, "    arguments:        %s\n", arguments)
	system := i.systemLine(ctx)
	_, _ = fmt.Fprintf(out, "    system:           %s, %s\n", system, runtime.GOARCH)
	_, _ = fmt.Fprintf(out, "    build target:     %s\n", options.Target)
}

func (i *Installer) systemLine(ctx context.Context) string {
	var system string
	if i.layout.OS == "darwin" {
		product, _ := i.run(ctx, "sw_vers", "-productVersion")
		build, _ := i.run(ctx, "sw_vers", "-buildVersion")
		product, build = strings.TrimSpace(product), strings.TrimSpace(build)
		switch {
		case product == "" && build == "":
			system = "macOS (version unknown)"
		default:
			system = fmt.Sprintf("macOS %s (build %s)", orUnknown(product), orUnknown(build))
		}
	} else {
		system = "Linux (distribution unknown)"
		if content, err := os.ReadFile(i.path("/etc/os-release")); err == nil {
			if pretty := readEnvFileValues(string(content))["PRETTY_NAME"]; pretty != "" {
				system = strings.Trim(pretty, `"`)
			}
		}
		if output, err := i.run(ctx, "systemctl", "--version"); err == nil {
			if first, _, _ := strings.Cut(output, "\n"); strings.TrimSpace(first) != "" {
				system += ", " + strings.TrimSpace(first)
			}
		}
	}
	if kernel, err := i.run(ctx, "uname", "-r"); err == nil && strings.TrimSpace(kernel) != "" {
		system += ", kernel " + strings.TrimSpace(kernel)
	}
	return system
}

func orUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func readEnvFileValues(content string) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		if key, value, found := strings.Cut(line, "="); found && !strings.HasPrefix(line, "#") {
			if _, seen := values[key]; !seen {
				values[key] = value
			}
		}
	}
	return values
}

// LinuxPreflight checks the service-management floor before any byte is
// downloaded: systemd 235 (StateDirectory= and CacheDirectory=, tmpfiles.d,
// enable --now) and the shadow utilities; busybox-only systems are a named
// gap. The recursive repair of a wrong owner in those directories needs 242;
// the RHEL 8 family runs 239 and is supported, so the floor stays at what
// the units need to work at all.
func (i *Installer) LinuxPreflight(ctx context.Context) error {
	if i.layout.OS != "linux" {
		return nil
	}
	output, err := i.run(ctx, "systemctl", "--version")
	if err != nil {
		return expected("systemd-missing",
			"this installer manages the inference node through systemd, and systemctl is not present. Use a distribution with systemd (Debian 11+, Ubuntu 20.04+, the RHEL 8+ family, SLES 15+).")
	}
	first, _, _ := strings.Cut(output, "\n")
	fields := strings.Fields(first)
	if len(fields) < 2 {
		return defect("systemd-version-unreadable",
			"could not read the systemd version from 'systemctl --version' (got %q), so the systemd floor cannot be checked.", first)
	}
	var major int
	if _, scanErr := fmt.Sscanf(fields[1], "%d", &major); scanErr != nil {
		return defect("systemd-version-unreadable",
			"could not read the systemd version from 'systemctl --version' (got %q), so the systemd floor cannot be checked.", first)
	}
	if major < 235 {
		return expected("systemd-below-floor",
			"systemd 235 or newer is required (the service definitions let systemd create the inference node's directories for its service account); this machine runs systemd %d, and systems below the floor, such as RHEL 7, are not supported. Use a supported distribution.", major)
	}
	if _, err := i.run(ctx, "useradd", "--help"); err != nil {
		return expected("account-utilities-missing",
			"this distribution does not provide the account-creation utilities useradd and groupadd. Busybox-based systems such as Alpine are not supported yet; the busybox-native installation path is a named gap (install-compatibility.md, entry 7). Use a supported distribution for now.")
	}
	if _, err := i.run(ctx, "groupadd", "--help"); err != nil {
		return expected("account-utilities-missing",
			"this distribution does not provide the account-creation utilities useradd and groupadd. Busybox-based systems such as Alpine are not supported yet; the busybox-native installation path is a named gap (install-compatibility.md, entry 7). Use a supported distribution for now.")
	}
	return nil
}

// SuccessSummary is the one line a stressed operator reads first, then
// what was verified on this machine, then the next step in operator terms.
//
// requestedControlPlane are the addresses the operator named; the address the
// node reports its connection to is shown instead once it reports one.
func (i *Installer) SuccessSummary(out io.Writer, release, previous version.ReleaseVersion, target string, readiness Readiness, requestedControlPlane []string) {
	display := readiness.ControlPlaneAddress
	if display == "" {
		display = strings.Join(requestedControlPlane, ", ")
	}
	_, _ = fmt.Fprintf(out, "SUCCESS: the onprem.ai inference node %s (%s) is installed, running, and healthy.\n", release.Exact(), target)
	_, _ = fmt.Fprintf(out, "  version directory: %s\n", i.layout.VersionDir(release))
	_, _ = fmt.Fprintf(out, "  active:            %s -> %s\n", i.layout.CurrentLink(), release.Exact())
	if !previous.IsZero() {
		_, _ = fmt.Fprintf(out, "  previous kept:     %s (the automatic rollback of a failed update goes back to it)\n", previous.Exact())
	}
	_, _ = fmt.Fprintf(out, "  configuration:     %s\n", i.layout.EnvFile)
	_, _ = fmt.Fprintf(out, "  data directory:    %s\n", i.layout.DataDirectory)
	switch {
	case readiness.ManagementConnected && display != "":
		_, _ = fmt.Fprintf(out, "  control plane:     connected; the node reports its connection to %s as established\n", display)
	case readiness.ManagementConnected:
		_, _ = fmt.Fprintln(out, "  control plane:     connected; the node reports the connection as established")
	case display != "":
		_, _ = fmt.Fprintf(out, "  control plane:     not connected yet; the node keeps retrying %s on its own\n", display)
		_, _ = fmt.Fprintf(out, "If it does not appear in the control plane UI: check that the control plane is reachable at %s; the service log names every retry.\n", display)
	default:
		_, _ = fmt.Fprintln(out, "  control plane:     not connected yet; the node keeps retrying on its own")
	}
	_, _ = fmt.Fprintln(out, "Next: open the control plane UI and confirm this inference node appears in the inference-node list.")
	// The node learns the control plane's later addresses on its own; moving
	// it to another control plane is the connect command, whose --help says how.
	_, _ = fmt.Fprintln(out, "To move it to another control plane: onprem-ai-node connect --help")
}
