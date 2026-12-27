// The `onprem-ai-node config` commands: apply, check and show, the same three
// as the control plane's program has. The settings are in one file only root
// may read; the service takes it at its start, so an edit waits until config
// apply restarts the service or something else does.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"text/tabwriter"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

const (
	configUsage = `Usage: onprem-ai-node config apply | check | show [--json]

  The settings of the inference node on this machine, as root. They are in the
  config file /etc/onprem-ai/inference-node/config.env (macOS:
  /Library/Application Support/onprem.ai/inference-node.env): edit it, then
  apply it.

  onprem-ai-node config apply
      check the config file and restart the inference node service with it; the
      models keep running
  onprem-ai-node config check
      check the config file and show what config apply would change; changes
      nothing
  onprem-ai-node config show [--json]
      show each setting in effect, where it comes from, and the edits that are
      not applied yet; changes nothing

  Every start of the service takes the config file too, also after a reboot. On
  macOS only 'config apply' and 'onprem-ai-node start' take an edit.
  'onprem-ai-node config COMMAND --help' explains one command.`

	configApplyUsage = `Usage: onprem-ai-node config apply

  Apply the config file of the inference node on this machine, as root. It
  checks the whole file first: a file with a mistake changes nothing, and the
  command names the line and the fix. Then it restarts the inference node
  service and waits until it is healthy. A file without changes restarts
  nothing. The model containers keep running; for some seconds, until the
  service is connected again, the inference node takes no requests, and requests
  under way end with an error.

  onprem-ai-node config check shows first what would change.

  Exit status: 0 applied (or nothing to apply), 1 not applied.`

	configCheckUsage = `Usage: onprem-ai-node config check [--json]

  Check the config file of the inference node on this machine, as root, and
  show each setting that onprem-ai-node config apply would change, with its
  value now and after. Nothing is written or restarted. A sign-in in a proxy
  address is not shown.

  --json   the report of onprem-ai-node config show --json, for scripts

  Exit status: 0 the file can be applied, 1 it has a mistake.`

	configShowUsage = `Usage: onprem-ai-node config show [--json]

  Show each setting the inference node on this machine runs with, as root: its
  value, whether it comes from the config file or is the default, and the edits
  of the file that are not applied yet. Changes nothing. A sign-in in a proxy
  address is not shown.

  --json   the same as one JSON object, for scripts`
)

func runConfigCommand(args []string) int {
	return runConfigCommandWith(args, uninstallSeams{})
}

func runConfigCommandWith(args []string, seams uninstallSeams) int {
	stdout, stderr := commandOutputs(seams)
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, configUsage)
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		_, _ = fmt.Fprintln(stdout, configUsage)
		return 0
	case "apply":
		return runCommandWithoutSettings("config apply", configApplyUsage, args[1:], seams, (*membershipCommand).configApply)
	case "check":
		return runCommandWithoutSettings("config check", configCheckUsage, args[1:], seams, (*membershipCommand).configCheck)
	case "show":
		return runCommandWithoutSettings("config show", configShowUsage, args[1:], seams, (*membershipCommand).configShow)
	default:
		_, _ = fmt.Fprintf(stderr, "Unknown command %q.\n\n%s\n", "config "+args[0], configUsage)
		return 2
	}
}

// runCommandWithoutSettings runs a command that answers for the configuration
// file itself: it starts also with a file whose settings cannot be loaded, and
// loads them only for an error report.
func runCommandWithoutSettings(name, usage string, args []string, seams uninstallSeams,
	work func(*membershipCommand, []string) (int, error),
) int {
	command := &membershipCommand{name: name, usage: usage, seams: seams}
	command.stdout, command.stderr = commandOutputs(seams)
	if len(args) == 1 && slices.Contains([]string{"help", "--help", "-h"}, args[0]) {
		_, _ = fmt.Fprintln(command.stdout, usage)
		return 0
	}
	return runCLICommandReportingTo("onprem-ai-node "+name, func() (int, error) { return work(command, args) },
		func() (config.Settings, error) {
			settings, err := loadCLISettings()
			if err != nil {
				return settings, err
			}
			return uninstallReportSettings(settings, command.stderr)
		})
}

func commandOutputs(seams uninstallSeams) (stdout, stderr io.Writer) {
	stdout, stderr = seams.stdout, seams.stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	return stdout, stderr
}

// configApply is `onprem-ai-node config apply`.
func (c *membershipCommand) configApply(args []string) (int, error) {
	flags := flag.NewFlagSet("onprem-ai-node config apply", flag.ContinueOnError)
	if !c.parse(flags, args, removedFlags{"dry-run": "use onprem-ai-node config check"}) {
		return 2, nil
	}
	install, layout, report, code, err := c.readSettings("it reads the settings and restarts the inference node service")
	if install == nil {
		return code, err
	}
	ctx := context.Background()
	if len(report.Mistakes) > 0 {
		return c.refuseConfigFile(report), nil
	}
	if !report.ConfigFileExists {
		return c.refuse(operatormessage.Message{
			What:  fmt.Sprintf("Nothing was changed: the config file %s does not exist.", report.ConfigFile),
			Cause: []string{"No inference node is installed on this machine, or its config file was removed."},
			Fix:   []string{"Run the install command from the control plane: Servers, Add Inference Node"},
		}), nil
	}
	if install.ServiceStopped(ctx) {
		return c.refuse(operatormessage.Message{
			What:  "Nothing was changed: the inference node is stopped.",
			Cause: []string{"config apply does not start a stopped inference node. Its next start takes the config file."},
			Fix:   []string{"Start it: sudo onprem-ai-node start"},
		}), nil
	}
	c.printConfigFileNotes(report)
	waiting := report.NotApplied()
	if report.InferenceNodeRunning && len(waiting) == 0 {
		_, _ = fmt.Fprintf(c.stdout, "Every setting of %s is in effect. Nothing was restarted.\n", report.ConfigFile)
		return 0, nil
	}
	if len(waiting) > 0 {
		c.printEdits(waiting)
	}
	_, _ = fmt.Fprintln(c.stdout, "==> Restarting the inference node service")
	if err := install.RestartWithConfiguration(ctx); err != nil {
		return installFailureExit(c.stderr, err)
	}
	if !c.waitHealthy(ctx, install, layout) {
		return 1, nil
	}
	_, _ = fmt.Fprintln(c.stdout, "==> The settings are applied, and the inference node runs with them.")
	return 0, nil
}

// waitHealthy waits for the service that was just started, and prints its log
// and the next step when it does not become healthy.
func (c *membershipCommand) waitHealthy(ctx context.Context, install *installer.Installer, layout installer.Layout) bool {
	_, _ = fmt.Fprintln(c.stdout, "==> Waiting for the inference node to answer its health endpoint")
	if install.WaitHealthy(ctx, install.ConfiguredHealthEndpoint(), 30) {
		return true
	}
	_, _ = fmt.Fprintf(c.stderr, "Error: the inference node service started but did not become healthy in time. The service log has the complete reason:\n%s\n",
		install.ServiceLogExcerpt(ctx))
	_, _ = fmt.Fprintf(c.stderr, "Error: check the log. If it names a setting, correct it in %s and run %s\n",
		layout.EnvFile, operatormessage.ConfigApplyCommand)
	return false
}

// configCheck is `onprem-ai-node config check`.
func (c *membershipCommand) configCheck(args []string) (int, error) {
	flags := flag.NewFlagSet("onprem-ai-node config check", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "")
	if !c.parse(flags, args, removedFlags{}) {
		return 2, nil
	}
	install, _, report, code, err := c.readSettings("only root can read the config file")
	if install == nil {
		return code, err
	}
	if *asJSON {
		if err := c.printSettingsJSON(report); err != nil {
			return 1, err
		}
	}
	switch {
	case len(report.Mistakes) > 0:
		return c.refuseConfigFile(report), nil
	case *asJSON:
		return 0, nil
	case !report.ConfigFileExists:
		_, _ = fmt.Fprintf(c.stdout, "%s does not exist, so there is nothing to apply.\n", report.ConfigFile)
		return 0, nil
	}
	_, _ = fmt.Fprintf(c.stdout, "%s has no mistake.\n", report.ConfigFile)
	c.printConfigFileNotes(report)
	waiting := report.NotApplied()
	switch {
	case !report.InferenceNodeRunning:
		_, _ = fmt.Fprintln(c.stdout, "\nThe inference node does not run. Its next start takes the config file.")
	case len(waiting) == 0:
		_, _ = fmt.Fprintln(c.stdout, "\nEvery setting of the file is in effect: config apply would change nothing.")
	default:
		_, _ = fmt.Fprintf(c.stdout, "\n%s would change:\n", operatormessage.ConfigApplyCommand)
		c.printEdits(waiting)
		_, _ = fmt.Fprintln(c.stdout, "\nNothing was changed.")
	}
	return 0, nil
}

// configShow is `onprem-ai-node config show`.
func (c *membershipCommand) configShow(args []string) (int, error) {
	flags := flag.NewFlagSet("onprem-ai-node config show", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "")
	if !c.parse(flags, args, removedFlags{}) {
		return 2, nil
	}
	install, _, report, code, err := c.readSettings("only root can read the config file")
	if install == nil {
		return code, err
	}
	if *asJSON {
		if err := c.printSettingsJSON(report); err != nil {
			return 1, err
		}
		return 0, nil
	}
	heading := "The settings the inference node on this machine runs with."
	if !report.InferenceNodeRunning {
		heading = "The inference node does not run. The settings of its next start:"
	}
	_, _ = fmt.Fprintf(c.stdout, "%s\nConfig file: %s\n\n", heading, report.ConfigFile)
	table := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "SETTING\tVALUE\tFROM")
	for _, setting := range report.Settings {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", setting.Name, settingValueWords(setting.Value), settingSourceWords(setting.Source))
	}
	_ = table.Flush()
	_, _ = fmt.Fprintln(c.stdout)
	switch waiting := report.NotApplied(); {
	case !report.ConfigFileExists:
		_, _ = fmt.Fprintln(c.stdout, "The config file does not exist: every setting has its default.")
	case len(report.Mistakes) > 0:
		_, _ = fmt.Fprintln(c.stdout, "The config file has a mistake and cannot be applied:")
		for _, mistake := range report.Mistakes {
			_, _ = fmt.Fprintf(c.stdout, "  - %s\n", mistake)
		}
	case len(waiting) > 0:
		_, _ = fmt.Fprintf(c.stdout, "Edits of the config file that are not applied yet (%s):\n", operatormessage.ConfigApplyCommand)
		c.printEdits(waiting)
	case report.InferenceNodeRunning:
		_, _ = fmt.Fprintln(c.stdout, "Every setting of the config file is in effect.")
	}
	c.printConfigFileNotes(report)
	return 0, nil
}

// readSettings is the start of every config command: root, the installed
// layout and the report. A nil installer ends the command with the returned
// exit code and error.
func (c *membershipCommand) readSettings(reason string) (*installer.Installer, installer.Layout, config.SettingsReport, int, error) {
	if !c.requireRoot(reason) {
		return nil, installer.Layout{}, config.SettingsReport{}, 1, nil
	}
	layout, install, code, err := c.newInstaller()
	if install == nil {
		return nil, layout, config.SettingsReport{}, code, err
	}
	report, err := install.SettingsReport(context.Background())
	if err != nil {
		code, reportable := installFailureExit(c.stderr, err)
		return nil, layout, report, code, reportable
	}
	return install, layout, report, 0, nil
}

// refuseConfigFile prints why the config file cannot be applied.
func (c *membershipCommand) refuseConfigFile(report config.SettingsReport) int {
	return c.refuse(operatormessage.Message{
		What:  fmt.Sprintf("Nothing was changed: the settings in %s cannot be applied.", report.ConfigFile),
		Cause: report.Mistakes,
		Fix:   []string{"Correct the file", "Apply it: " + operatormessage.ConfigApplyCommand},
	})
}

func (c *membershipCommand) refuse(message operatormessage.Message) int {
	for _, line := range message.Lines("Error: ") {
		_, _ = fmt.Fprintln(c.stderr, line)
	}
	return 1
}

// printConfigFileNotes prints the lines of the config file that are not used,
// and the ones with a setting's earlier name.
func (c *membershipCommand) printConfigFileNotes(report config.SettingsReport) {
	for _, line := range report.SkippedLines {
		_, _ = fmt.Fprintf(c.stdout, "Warning: %s.\n", line)
	}
	for _, line := range report.RenamedLines {
		_, _ = fmt.Fprintf(c.stdout, "Note: %s.\n", line)
	}
}

func (c *membershipCommand) printEdits(waiting []config.SettingInEffect) {
	table := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "SETTING\tNOW\tAFTER")
	for _, setting := range waiting {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", setting.Name, settingValueWords(setting.Value), settingValueWords(setting.ValueAfterApply))
	}
	_ = table.Flush()
}

func (c *membershipCommand) printSettingsJSON(report config.SettingsReport) error {
	encoder := json.NewEncoder(c.stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(report)
}

func settingValueWords(value *string) string {
	if value == nil {
		return "(not set)"
	}
	return *value
}

func settingSourceWords(source string) string {
	switch source {
	case config.SettingFromConfigFile:
		return "config file"
	case config.SettingFromBefore:
		return "set before, not in the config file now"
	case config.SettingFromDefault:
		return "default"
	}
	return source
}
