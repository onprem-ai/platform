// onprem-ai-ctl is the control plane's program: every command that acts on a
// control plane through its admin API, as the person signed in with `login`,
// from any machine that reaches it (docs/architecture/installation.md, Two programs, one per plane).
// The inference node's program is onprem-ai-node; the two share no commands.
package main

import (
	"context"
	"fmt"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/terminalcolor"
	"io"
	"os"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/version"
)

const usageText = `onprem-ai-ctl: the onprem.ai control plane's command line.

On the control plane's machine, as root (sudo):
  onprem-ai-ctl install
      install this program's own release here, or put the installed release back
  onprem-ai-ctl update
      update it one step, to the release the release server names, going back if it fails
  onprem-ai-ctl uninstall [--remove-data]
      remove it; the data stays unless --remove-data
  onprem-ai-ctl config apply | check | show
      the settings in /etc/onprem-ai/control-plane/config.env: apply an edit,
      show what it would change, show the settings in effect
  onprem-ai-ctl doctor
      check it and name the next step for each finding
  onprem-ai-ctl join-token
      a join token for an inference node on this machine
  onprem-ai-ctl recovery show-sign-in | sign-in-link
      get back in when nobody can sign in
  onprem-ai-ctl api-key create --bypass-sign-in
      (--username NAME | --create-administrator NAME) --name KEY_NAME
      a control plane API key, made without signing in
  onprem-ai-ctl api-key revoke (--username NAME --name KEY_NAME | --id ID)
      stop a control plane API key from working

From any machine that reaches the control plane's admin address, as you:
  onprem-ai-ctl login CONTROL_PLANE_ADMIN_ADDRESS [--control-plane-ca-file PATH]
      sign in with a control plane API key
  onprem-ai-ctl logout
  onprem-ai-ctl api METHOD PATH [--data JSON | --data @FILE | --data -]
      any route of its API; PATH starts with /api/

On any machine, about this program itself:
  onprem-ai-ctl error-reports list
  onprem-ai-ctl error-reports export ERROR_REPORT_ID [DESTINATION]
      this program's own error reports, not the control plane's
  onprem-ai-ctl version | --version [--build]
      the release version; with --build, also the release candidate this
      program was built as

  The commands on the machine work on the control plane installed here, in
  /opt/onprem-ai/control-plane (/Users/Shared/onprem-ai/control-plane on macOS),
  through its container engine (Docker or Podman). The control plane's own pages update it too (Updates); use
  these when the pages cannot be reached, or to install.

  The other commands act on a control plane through its admin address (the
  address you open its pages at, for example https://10.0.4.10:3443), as you.
  'login' asks for a control plane API key (create one under Settings → MCP
  access; the key acts as your account, and the control plane's audit log names
  you), checks it, and stores the address and the key in
  ~/.config/onprem-ai/control-plane.json, readable only by you. Every other such
  command uses them. On an inference node CONTROL_PLANE_ADMIN_ADDRESS defaults
  to the control plane the node is connected to, though that machine's network
  may allow only the API port: then run them from the machine you use the
  control plane's pages on. 'logout' removes the stored sign-in; the key keeps
  working until you revoke it under Settings → MCP access. 'api' sends any route
  of the control plane's API with that sign-in, so everything its pages do is
  possible from a shell, within the key's scopes.

  When onprem-ai-ctl itself fails because of a defect in it, it writes an error
  report: the error and its stack trace, with keys, passwords and signed addresses
  removed. The error line names the report's id. The report is kept on this machine
  and, when you are signed in, also sent to that control plane, where it is listed
  under Error reports. 'error-reports' lists the kept ones and writes one into a
  file for support.

  'onprem-ai-ctl COMMAND --help' explains one command.
`

func main() {
	stdout, stderr := terminalcolor.Wrap(os.Stdout), terminalcolor.Wrap(os.Stderr)
	code := run(os.Args[1:], controlPlaneEnvironment(), os.Stdin, stdout, stderr)
	for _, stream := range []io.Writer{stdout, stderr} {
		if colored, ok := stream.(*terminalcolor.Writer); ok {
			_ = colored.Flush()
		}
	}
	os.Exit(code)
}

// run dispatches one command line and answers the exit code: 0 done, 1 failed,
// 2 a usage error.
func run(args []string, environment controlPlaneEnvironmentValues, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usageText)
		return 2
	}
	ctx := context.Background()
	switch args[0] {
	case "help", "--help", "-h":
		_, _ = fmt.Fprint(stdout, usageText)
		return 0
	case "version", "--version":
		// The first form is read by programs (onprem-ai-ctl X.Y.Z) and
		// stays as it is. --build adds the release candidate this program
		// was built as, the exact build.
		if len(args) == 2 && args[1] == "--build" {
			_, _ = fmt.Fprintf(stdout, "onprem-ai-ctl %s\n", buildIdentity())
			return 0
		}
		_, _ = fmt.Fprintf(stdout, "onprem-ai-ctl %s\n", version.StableReleaseVersion)
		return 0
	case "-v":
		_, _ = fmt.Fprintf(stderr, "Error: onprem-ai-ctl no longer takes -v: use onprem-ai-ctl --version. Nothing was changed.\n")
		return 2
	case "login":
		return runReportingDefects("onprem-ai-ctl login", environment, stderr, func() int {
			return runLoginCommand(ctx, args[1:], environment, stdin, stdout, stderr)
		})
	case "logout":
		return runReportingDefects("onprem-ai-ctl logout", environment, stderr, func() int {
			return commandResult(controlPlaneLogout(environment, stdout), stderr)
		})
	case "catalog":
		// Every catalog is a git repository on the control plane now: git clone and
		// git push replace catalog pull and catalog push.
		_, _ = fmt.Fprintln(stderr, "Error: onprem-ai-ctl catalog push and catalog pull are removed: every catalog is a git "+
			"repository. Clone it with git (the clone command is in the catalog's Edit dialog under "+
			"Configuration -> Catalogs), change it, and push it with git. Nothing was changed.")
		return 2
	case "api":
		return runReportingDefects("onprem-ai-ctl api", environment, stderr, func() int {
			return runControlPlaneAPICommand(ctx, args[1:], environment, stdin, stdout, stderr)
		})
	case "recovery":
		return runReportingDefects("onprem-ai-ctl recovery", environment, stderr, func() int {
			return runRecoveryCommand(ctx, args[1:], environment, stdin, stdout, stderr)
		})
	case "api-key":
		return runReportingDefects("onprem-ai-ctl api-key", environment, stderr, func() int {
			return runAPIKeyCommand(ctx, args[1:], environment, stdin, stdout, stderr)
		})
	case "install":
		return runReportingDefects("onprem-ai-ctl install", environment, stderr, func() int {
			return runInstallCommand(ctx, args[1:], environment, stdout, stderr)
		})
	case "update":
		return runReportingDefects("onprem-ai-ctl update", environment, stderr, func() int {
			return runUpdateCommand(ctx, args[1:], environment, stdout, stderr)
		})
	// The update job's entry: started by the container-admission-control for the update the
	// control plane asked for, never by hand; absent from the usage.
	case "update-job":
		return runReportingDefects("onprem-ai-ctl update-job", environment, stderr, func() int {
			return runUpdateJob(ctx, environment, stdout, stderr)
		})
	case "uninstall":
		return runReportingDefects("onprem-ai-ctl uninstall", environment, stderr, func() int {
			return runUninstallCommand(ctx, args[1:], environment, stdin, stdout, stderr)
		})
	case "doctor":
		return runReportingDefects("onprem-ai-ctl doctor", environment, stderr, func() int {
			return runDoctorCommand(ctx, args[1:], environment, stdout, stderr)
		})
	case "start":
		return runReportingDefects("onprem-ai-ctl start", environment, stderr, func() int {
			return runStartCommand(ctx, args[1:], environment, stdout, stderr)
		})
	case "stop":
		return runReportingDefects("onprem-ai-ctl stop", environment, stderr, func() int {
			return runStopCommand(ctx, args[1:], environment, stdout, stderr)
		})
	case "config":
		return runReportingDefects("onprem-ai-ctl config", environment, stderr, func() int {
			return runConfigCommand(ctx, args[1:], environment, stdout, stderr)
		})
	case "apply":
		_, _ = fmt.Fprintln(stderr, removedCommandRefusal(args))
		return 2
	case "restart":
		return runReportingDefects("onprem-ai-ctl restart", environment, stderr, func() int {
			return runRestartCommand(ctx, args[1:], environment, stdout, stderr)
		})
	case "status":
		return runReportingDefects("onprem-ai-ctl status", environment, stderr, func() int {
			return runStatusCommand(ctx, args[1:], environment, stdout, stderr)
		})
	// The keeper's entry: run by the systemd unit only; it refuses a terminal.
	case "run":
		return runReportingDefects("onprem-ai-ctl run", environment, stderr, func() int {
			return runKeeperCommand(ctx, args[1:], environment, stdout, stderr)
		})
	// The keeper's units of this release: run by the keeper through
	// systemd-run only; absent from the usage.
	case "keeper-unit":
		return runReportingDefects("onprem-ai-ctl keeper-unit", environment, stderr, func() int {
			return runKeeperUnitCommand(ctx, environment, stdout, stderr)
		})
	// The stop at shutdown: run by onprem-ai-control-plane-shutdown.service
	// only; absent from the usage.
	case "shutdown-stop":
		return runReportingDefects("onprem-ai-ctl shutdown-stop", environment, stderr, func() int {
			return runShutdownStop(ctx, environment, stdout, stderr)
		})
	case "join-token":
		return runReportingDefects("onprem-ai-ctl join-token", environment, stderr, func() int {
			return runJoinTokenCommand(ctx, args[1:], environment, stdout, stderr)
		})
	case "error-reports":
		return runErrorReportsCommand(args[1:], environment, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "Unknown command %q.\n\n", args[0])
		_, _ = fmt.Fprint(stderr, usageText)
		return 2
	}
}

// buildIdentity names this program's build for a person: the stable release
// version, and the release candidate it was built as when it is one. A build
// that is not a release candidate says so; it has no candidate version.
func buildIdentity() string {
	if version.ReleaseCandidateVersion == "" {
		return version.StableReleaseVersion + " (not built as a release candidate)"
	}
	return version.StableReleaseVersion + " (built as " + version.ReleaseCandidateVersion + ")"
}
