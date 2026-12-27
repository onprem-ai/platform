package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
)

const configUsage = `Usage: onprem-ai-ctl config apply | check | show [--json]

  The settings of the control plane on this machine, as root. They are in the
  config file /etc/onprem-ai/control-plane/config.env: edit it, then apply it.

  onprem-ai-ctl config apply
      check the config file and apply it: the services whose settings changed
      are started again
  onprem-ai-ctl config check
      check the config file and show what config apply would change; changes
      nothing
  onprem-ai-ctl config show [--json]
      show each setting in effect, where it comes from, and the edits that are
      not applied yet; changes nothing

  Every start of the control plane applies the config file too, also after a
  reboot. A start with a mistake in the file runs with the last settings that
  worked; onprem-ai-ctl status names the mistake.

  'onprem-ai-ctl config COMMAND --help' explains one command.
`

const configApplyUsage = `Usage: onprem-ai-ctl config apply

  Apply the config file /etc/onprem-ai/control-plane/config.env, as root.
  It checks the whole file first: a file with a mistake changes nothing, and
  the command names the line and the fix. A name the file does not know is
  skipped with a warning. Then every service whose settings changed is started
  again, and the command waits until each is healthy. A file without changes
  restarts nothing. When the control plane does not become healthy with the
  new settings, it runs again with the previous ones, and the command says why.

  onprem-ai-ctl config check shows first what would change.

  Exit status: 0 applied (or nothing to apply), 1 not applied.
`

const configCheckUsage = `Usage: onprem-ai-ctl config check [--json]

  Check the config file /etc/onprem-ai/control-plane/config.env, as root, and
  show each setting that onprem-ai-ctl config apply would change, with its
  value now and after. Nothing is written or restarted. A sign-in in a proxy
  address is not shown.

  --json   the report of onprem-ai-ctl config show --json, for scripts

  Exit status: 0 the file can be applied, 1 it has a mistake.
`

const configShowUsage = `Usage: onprem-ai-ctl config show [--json]

  Show each setting the control plane on this machine runs with, as root: its
  value, whether it comes from the config file
  /etc/onprem-ai/control-plane/config.env or is the default, and the edits of
  the file that are not applied yet. Changes nothing. A sign-in in a proxy
  address is not shown.

  --json   the same as one JSON object, for scripts
`

func runConfigCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, configUsage)
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		_, _ = fmt.Fprint(stdout, configUsage)
		return 0
	case "apply":
		return runConfigApplyCommand(ctx, args[1:], environment, stdout, stderr)
	case "check":
		return runConfigCheckCommand(args[1:], environment, stdout, stderr)
	case "show":
		return runConfigShowCommand(args[1:], environment, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "Unknown command %q.\n\n%s", "config "+args[0], configUsage)
		return 2
	}
}

func runConfigApplyCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl config apply", flag.ContinueOnError)
	if refuseRemovedFlags("config apply", args, configApplyRemovedFlags, stderr) {
		return 2
	}
	if code, proceed := parseFlags(flags, args, configApplyUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "config apply", stderr) {
		return 1
	}
	result, err := newOperator(environment, stdout).Apply(ctx)
	if code := machineResult(err, "onprem-ai-ctl config apply", environment, stderr); code != 0 {
		return code
	}
	if result.Changed {
		_, _ = fmt.Fprintln(stdout, "==> The settings are applied, and the control plane runs with them.")
	}
	return 0
}

func runConfigCheckCommand(args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl config check", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "")
	if code, proceed := parseFlags(flags, args, configCheckUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "config check", stderr) {
		return 1
	}
	report, err := newOperator(environment, stdout).ReadSettings()
	if err != nil {
		return machineResult(err, "onprem-ai-ctl config check", environment, stderr)
	}
	if *asJSON {
		if code := printJSON(report, "onprem-ai-ctl config check", environment, stdout, stderr); code != 0 {
			return code
		}
	}
	if len(report.Mistakes) > 0 {
		return machineResult(controlplane.ConfigFileRefusal(&controlplane.ConfigFileError{Path: report.ConfigFile, Mistakes: report.Mistakes}),
			"onprem-ai-ctl config check", environment, stderr)
	}
	if *asJSON {
		return 0
	}
	if !report.ConfigFileExists {
		_, _ = fmt.Fprintf(stdout, "%s does not exist, so there is nothing to apply. The control plane runs with the settings that onprem-ai-ctl config show prints.\n", report.ConfigFile)
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "%s has no mistake.\n", report.ConfigFile)
	printConfigFileNotes(stdout, report)
	waiting := report.NotApplied()
	if len(waiting) == 0 {
		_, _ = fmt.Fprintln(stdout, "\nEvery setting of the file is in effect: config apply would change nothing.")
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "\nsudo onprem-ai-ctl config apply would change:\n")
	printEdits(stdout, waiting)
	_, _ = fmt.Fprintln(stdout, "\nNothing was changed.")
	return 0
}

func runConfigShowCommand(args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl config show", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "")
	if code, proceed := parseFlags(flags, args, configShowUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "config show", stderr) {
		return 1
	}
	report, err := newOperator(environment, stdout).ReadSettings()
	if err != nil {
		return machineResult(err, "onprem-ai-ctl config show", environment, stderr)
	}
	if *asJSON {
		return printJSON(report, "onprem-ai-ctl config show", environment, stdout, stderr)
	}
	_, _ = fmt.Fprintf(stdout, "The settings the control plane on this machine runs with.\nConfig file: %s\n\n", report.ConfigFile)
	table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "SETTING\tVALUE\tFROM")
	for _, setting := range report.Settings {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", setting.Name, valueWords(setting.Value), sourceWords(setting.Source))
	}
	_ = table.Flush()
	switch waiting := report.NotApplied(); {
	case !report.ConfigFileExists:
		_, _ = fmt.Fprintf(stdout, "\nThe config file does not exist: the control plane runs with the settings it has.\n")
	case len(report.Mistakes) > 0:
		_, _ = fmt.Fprintf(stdout, "\nThe config file has a mistake and cannot be applied:\n")
		for _, mistake := range report.Mistakes {
			_, _ = fmt.Fprintf(stdout, "  - %s\n", mistake)
		}
	case len(waiting) > 0:
		_, _ = fmt.Fprintf(stdout, "\nEdits of the config file that are not applied yet (sudo onprem-ai-ctl config apply):\n")
		printEdits(stdout, waiting)
	default:
		_, _ = fmt.Fprintf(stdout, "\nEvery setting of the config file is in effect.\n")
	}
	printConfigFileNotes(stdout, report)
	return 0
}

// printConfigFileNotes prints the lines of the config file that are skipped,
// the ones with a setting's earlier name, and the ones that change nothing.
func printConfigFileNotes(stdout io.Writer, report controlplane.SettingsReport) {
	for _, line := range report.SkippedLines {
		_, _ = fmt.Fprintf(stdout, "Warning: %s\n", line)
	}
	for _, line := range append(append([]string{}, report.RenamedLines...), report.LinesWithoutEffect...) {
		_, _ = fmt.Fprintf(stdout, "Note: %s.\n", line)
	}
}

func printEdits(stdout io.Writer, waiting []controlplane.SettingInEffect) {
	table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "SETTING\tNOW\tAFTER")
	for _, setting := range waiting {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", setting.Name, valueWords(setting.Value), valueWords(setting.ValueAfterApply))
	}
	_ = table.Flush()
}

func valueWords(value *string) string {
	if value == nil {
		return "(not set)"
	}
	return *value
}

func sourceWords(source string) string {
	switch source {
	case controlplane.SettingFromConfigFile:
		return "config file"
	case controlplane.SettingFromBefore:
		return "set before, not in the config file now"
	}
	return source
}

func printJSON(value any, command string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return machineResult(err, command, environment, stderr)
	}
	return 0
}
