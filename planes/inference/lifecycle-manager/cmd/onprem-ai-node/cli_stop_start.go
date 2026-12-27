// The operator-facing `onprem-ai-node stop` and `onprem-ai-node start`
// commands. stop stops everything the inference node runs on this machine
// and keeps it stopped, also after a restart of the machine, until start:
// the service and the services beside it, the model containers, the engines
// started as processes, and the GPU health monitoring container, so the GPUs
// are free. It reuses the uninstall's two steps (StopService and
// stopWorkloads), never a copy of them. Stopping only the service is not
// offered: it would leave the models holding the GPUs with no traffic.
// start enables and starts the services again; the node then starts its
// models again from the configuration the control plane last sent.
package main

import (
	"context"
	"fmt"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

const (
	stopUsage = "Usage: onprem-ai-node stop\n" +
		"  Stops everything this inference node runs on this machine: the inference node service and the services\n" +
		"  beside it, the model containers, the engines started as processes, and the GPU health monitoring\n" +
		"  container, so the GPUs are free. The node stays stopped, also after a restart of this machine, until\n" +
		"  onprem-ai-node start. The control plane shows it as not connected. Nothing is deleted: the model weights,\n" +
		"  the model images and the node's data stay. Runs as root."
	startUsage = "Usage: onprem-ai-node start\n" +
		"  Starts the inference node service and the services beside it after onprem-ai-node stop, and starts them\n" +
		"  again at every restart of this machine. It takes the node's config file as it is now; a file with a mistake\n" +
		"  starts nothing, and the command names the line. The node starts its models again from the configuration the\n" +
		"  control plane last sent, also while the control plane cannot be reached, and connects to it when it can.\n" +
		"  Runs as root."
)

func runStopCommand(settings config.Settings, args []string) int {
	return runStopCommandWith(settings, args, uninstallSeams{})
}

func runStopCommandWith(settings config.Settings, args []string, seams uninstallSeams) int {
	return runMembershipCommand("stop", stopUsage, settings, args, seams, (*membershipCommand).stop)
}

func runStartCommand(args []string) int {
	return runStartCommandWith(args, uninstallSeams{})
}

// runStartCommandWith runs start without loading the settings first: a mistake
// in the configuration file is start's own answer.
func runStartCommandWith(args []string, seams uninstallSeams) int {
	return runCommandWithoutSettings("start", startUsage, args, seams, (*membershipCommand).start)
}

// stop is `onprem-ai-node stop`.
func (c *membershipCommand) stop(args []string) (int, error) {
	if !c.parseNoArguments(args) {
		return 2, nil
	}
	if !c.requireRoot("it stops the inference node's services, models and containers") {
		return 1, nil
	}
	run, code, err := c.prepare(uninstallOptions{})
	if run == nil {
		return code, err
	}
	if code, err := run.stopService(); code != 0 || err != nil {
		return code, err
	}
	if code, err := run.stopWorkloads(context.Background()); code != 0 || err != nil {
		return code, err
	}
	for _, kept := range run.kept {
		_, _ = fmt.Fprintf(c.stdout, "    not stopped: %s\n", kept)
	}
	_, _ = fmt.Fprintln(c.stdout, "==> The inference node is stopped: its service, its models and the GPU health monitoring container. "+
		"It stays stopped after a restart of this machine. The control plane shows it as not connected.")
	_, _ = fmt.Fprintln(c.stdout, "    To start it again: sudo onprem-ai-node start")
	return 0, nil
}

// start is `onprem-ai-node start`.
func (c *membershipCommand) start(args []string) (int, error) {
	if !c.parseNoArguments(args) {
		return 2, nil
	}
	if !c.requireRoot("it starts the inference node's services") {
		return 1, nil
	}
	layout, install, code, err := c.newInstaller()
	if install == nil {
		return code, err
	}
	ctx := context.Background()
	report, err := install.SettingsReport(ctx)
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	if len(report.Mistakes) > 0 {
		return c.refuse(operatormessage.Message{
			What:  fmt.Sprintf("Nothing was started: the settings in %s cannot be used.", report.ConfigFile),
			Cause: report.Mistakes,
			Fix:   []string{"Correct the file", "Start the inference node: sudo onprem-ai-node start"},
		}), nil
	}
	_, _ = fmt.Fprintln(c.stdout, "==> Starting the inference node services")
	if err := install.RefreshServiceDefinition(); err != nil {
		return installFailureExit(c.stderr, err)
	}
	if err := install.StartService(ctx); err != nil {
		return installFailureExit(c.stderr, err)
	}
	if !c.waitHealthy(ctx, install, layout) {
		return 1, nil
	}
	_, _ = fmt.Fprintln(c.stdout, "Started: the inference node is running and healthy, and it starts again after a restart of this machine. "+
		"It connects to the control plane and starts its models again; onprem-ai-node doctor shows its state.")
	return 0, nil
}

// parseNoArguments refuses any argument: stop and start take none.
func (c *membershipCommand) parseNoArguments(args []string) bool {
	if len(args) == 0 {
		return true
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		_, _ = fmt.Fprintln(c.stdout, c.usage)
		return false
	}
	_, _ = fmt.Fprintln(c.stderr, c.usage)
	return false
}
