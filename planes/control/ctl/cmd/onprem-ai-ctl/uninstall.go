package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
)

const uninstallUsage = `Usage: onprem-ai-ctl uninstall [--remove-data] [--dry-run] [-y|--yes]

  Remove the control plane from this machine, as root. It stops and removes
  its containers and its release files, and the files
  onprem-ai-trusted-certificate-authorities.crt it wrote into
  /etc/docker/certs.d and /etc/containers/certs.d (every other file there
  stays). It keeps the data, the control plane's images, this program and
  your certificate authorities in
  /etc/onprem-ai/trusted-certificate-authorities/ (even with --remove-data:
  the folder is the machine's, shared with an inference node on it).
  sudo onprem-ai-ctl install later comes back as the
  same control plane, with its accounts, inference nodes and history; the
  inference nodes connect again on their own.

  --remove-data also removes all of the control plane's data, and cannot be
  undone. It removes:
    - the database: accounts, API keys, inference nodes, deployments, settings,
      the audit log, and the root certificate with its private key
    - the object storage: model catalogs, deployment plans, console log
      archives and error report packages
    - the metrics and the alert state
    - the secrets, the settings and the certificate files in the install
      directory, and the certificates the control plane made for its two ports
    - the control plane's Docker images, this program, its command links and
      the install directory (/opt/onprem-ai/control-plane;
      /Users/Shared/onprem-ai/control-plane on macOS)
  An install afterwards (with the one-line installer, install.sh control-plane,
  because this program is gone) is a new control plane with a new root certificate. The
  inference nodes that joined this one can no longer connect: connect each one
  to another control plane (onprem-ai-node connect) or uninstall it.

  It shows the plan and asks you to type this machine's name as hostname
  prints it. --yes confirms without asking, for scripts. --dry-run shows the
  plan and changes nothing. It removes no inference node on this machine: that
  is sudo onprem-ai-node uninstall.
`

func runUninstallCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl uninstall", flag.ContinueOnError)
	removeData := flags.Bool("remove-data", false, "")
	dryRun := flags.Bool("dry-run", false, "")
	yes := flags.Bool("yes", false, "")
	flags.BoolVar(yes, "y", false, "")
	if code, proceed := parseFlags(flags, args, uninstallUsage, stdout, stderr); !proceed {
		return code
	}
	if !*dryRun && !requireMachine(environment, "uninstall", stderr) {
		return 1
	}
	uninstaller := controlplane.Uninstaller{
		Layout: environment.machine.layout, Machine: environment.machine.machine,
		Stack: environment.machine.stackOn(false), Engine: environment.machine.engine,
		Keeper:   environment.machine.keeper(),
		Firewall: controlplane.FirewallCommand{},
		Labels:   environment.machine.containerLabels(),
		Say:      func(format string, arguments ...any) { _, _ = fmt.Fprintf(stdout, "==> "+format+"\n", arguments...) },
	}
	plan, err := uninstaller.Plan(*removeData)
	if err != nil {
		return machineResult(err, "onprem-ai-ctl uninstall", environment, stderr)
	}
	_, _ = fmt.Fprintln(stdout, "==> onprem.ai control plane uninstall")
	_, _ = fmt.Fprintln(stdout, "This removes:")
	for _, part := range plan.Removed {
		_, _ = fmt.Fprintf(stdout, "  - %s\n", part)
	}
	if len(plan.Kept) > 0 {
		_, _ = fmt.Fprintln(stdout, "This keeps, so a later install comes back as the same control plane:")
		for _, part := range plan.Kept {
			_, _ = fmt.Fprintf(stdout, "  - %s\n", part)
		}
	}
	if *dryRun {
		_, _ = fmt.Fprintln(stdout, "Dry run: nothing was changed.")
		return 0
	}
	if !*yes {
		if !environment.stdinIsTerminal {
			_, _ = fmt.Fprintln(stderr, "Error: nothing was changed. This command asks for a confirmation and has no terminal to ask on; pass --yes to uninstall without asking.")
			return 1
		}
		hostname, _ := os.Hostname()
		_, _ = fmt.Fprintf(stdout, "Type the name of this machine (%s) to uninstall: ", hostname)
		answer, _ := bufio.NewReader(stdin).ReadString('\n')
		if strings.TrimSpace(answer) != hostname {
			_, _ = fmt.Fprintln(stderr, "Error: the name did not match, so nothing was changed.")
			return 1
		}
	}
	if code := machineResult(uninstaller.Uninstall(ctx, plan), "onprem-ai-ctl uninstall", environment, stderr); code != 0 {
		return code
	}
	if plan.RemoveData {
		_, _ = fmt.Fprintln(stdout, "==> This machine no longer runs a control plane, and its data is removed.")
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "==> This machine no longer runs a control plane. Its data stays in %s and in Docker's volumes: "+
		"sudo onprem-ai-ctl install brings it back, and sudo onprem-ai-ctl uninstall --remove-data removes it.\n", environment.machine.layout.Directory)
	return 0
}

const doctorUsage = `Usage: onprem-ai-ctl doctor [--json]

  Check the control plane installed on this machine, as root, and change
  nothing: the installed release, Docker, the secrets (present, owned by the
  service that reads each, mode 0400), every service's state and health, the
  saved forward proxy (its password never shown) with one request through it
  to the software release URL, the certificate authorities in
  /etc/onprem-ai/trusted-certificate-authorities/ (on a Mac:
  /Users/Shared/onprem-ai/trusted-certificate-authorities/; each file's
  certificate, or why it cannot be used), and the registries whose certs.d
  folder holds the file onprem-ai-ctl wrote from them. Each finding that does not hold names the next step. It exits 1
  when one does not hold. --json prints the findings as JSON, with the saved
  proxy and the trusted certificate authorities as fields of their own.
`

func runDoctorCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl doctor", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "")
	if code, proceed := parseFlags(flags, args, doctorUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "doctor", stderr) {
		return 1
	}
	report := controlplane.Doctor(ctx, environment.machine.stackOn(false), environment.machine.machine, environment.machine.layout, controlplane.FirewallCommand{}, environment.machine.keeper())
	failed := 0
	for _, check := range report.Checks {
		if !check.OK {
			failed++
		}
	}
	// The one request through the saved proxy failed with a failure that
	// also keeps an error report for support: write it, and name its id on
	// the check that failed, the way every command answers a failure that
	// wrote one -- as the check's Report line, with the report's
	// whereabouts and the command that writes it into a file as the lines
	// under it, instead of a line after the findings. A report that could
	// not be written keeps its line after the findings.
	var reportLine string
	if report.OutboundProxyFailure != nil {
		var failure *controlplane.Failure
		errors.As(report.OutboundProxyFailure, &failure)
		answer := recordAndSubmit(environment, reportedFailure("onprem-ai-ctl doctor", report.OutboundProxyFailure, failure))
		for position := range report.Checks {
			if report.Checks[position].Name == controlplane.OutboundProxyCheckName {
				report.Checks[position].Report = answer.id
				if report.Checks[position].Message != nil {
					report.Checks[position].Message.Report = answer.reportBlock()
				}
			}
		}
		if report.OutboundProxyCheck != nil {
			report.OutboundProxyCheck.Report = answer.id
			if report.OutboundProxyCheck.Message != nil {
				report.OutboundProxyCheck.Message.Report = answer.reportBlock()
			}
		}
		if answer.id == "" {
			reportLine = answer.line
		}
	}
	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(map[string]any{
			"ok":                              failed == 0,
			"checks":                          report.Checks,
			"outbound_proxy_url":              report.OutboundProxyURL,
			"outbound_proxy_exceptions":       report.OutboundProxyExceptions,
			"outbound_proxy_check":            report.OutboundProxyCheck,
			"trusted_certificate_authorities": report.TrustedCertificateAuthorities,
		})
	} else {
		for _, check := range report.Checks {
			mark := "ok  "
			if !check.OK {
				mark = "FAIL"
			}
			if check.Message != nil && !check.OK {
				// The finding's message in the project's layout, under the
				// check line: what failed on the line itself, the cause in
				// keywords, the numbered fix steps and the error report
				// under it.
				lines := strings.Split(check.Message.Render(), "\n")
				_, _ = fmt.Fprintf(stdout, "%s %s: %s\n", mark, check.Name, lines[0])
				for _, line := range lines[1:] {
					_, _ = fmt.Fprintf(stdout, "     %s\n", line)
				}
				continue
			}
			_, _ = fmt.Fprintf(stdout, "%s %s: %s\n", mark, check.Name, check.Detail)
			if check.Fix != "" {
				_, _ = fmt.Fprintf(stdout, "     %s\n", check.Fix)
			}
		}
		if reportLine != "" {
			_, _ = fmt.Fprintln(stdout, reportLine)
		}
		if failed == 0 {
			_, _ = fmt.Fprintln(stdout, "The control plane on this machine is working as installed.")
		} else {
			_, _ = fmt.Fprintf(stdout, "%d finding(s) need attention; the next step is under each.\n", failed)
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}
