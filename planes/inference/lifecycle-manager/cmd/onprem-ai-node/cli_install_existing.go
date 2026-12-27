// What the one-line installer does when this machine already runs an
// installed inference node: it says what is installed and which release this
// installer offers, then asks the operator what to do -- restart, reinstall, or
// reset -- instead of reinstalling over a working node. It never updates the
// node: an inference node is updated only from its control plane, to the
// control plane's release (docs/architecture/updates.md, "Carrying out one step"). A run
// without a terminal to ask on changes nothing and names the flag that
// answers the question (--if-installed), so automation never wipes or
// replaces a node by accident.
//
// Every action is an existing command's implementation, never a copy:
// reinstall is the install path itself (download by digest, switch, health
// gate, rollback); restart is the service restart the install uses; reset is `onprem-ai-node remove-data` (it asks for the machine's
// name, keeps the node's identity), after which the install continues and
// brings the node back as the same inference node.
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// existingNodeAction is what the operator chose for an installed node.
type existingNodeAction string

const (
	// existingNodeRestart restarts the service and changes nothing else.
	existingNodeRestart existingNodeAction = "restart"
	// existingNodeReinstall installs the release over the installed one,
	// whatever its version, and keeps the node's data.
	existingNodeReinstall existingNodeAction = "reinstall"
	// existingNodeReset removes everything the node holds (what
	// remove-data removes, keeping its identity) and installs it again, so
	// it comes back as the same node.
	existingNodeReset existingNodeAction = "reset"
	// existingNodeQuit changes nothing.
	existingNodeQuit existingNodeAction = "quit"
)

// parseExistingNodeAction reads the --if-installed flag: empty means "ask".
func parseExistingNodeAction(value string) (existingNodeAction, bool) {
	switch existingNodeAction(strings.TrimSpace(value)) {
	case "":
		return "", true
	case existingNodeRestart:
		return existingNodeRestart, true
	case existingNodeReinstall:
		return existingNodeReinstall, true
	case existingNodeReset:
		return existingNodeReset, true
	default:
		return "", false
	}
}

// existingNode is the installed node the installer found.
type existingNode struct {
	installed version.ReleaseVersion
	latest    version.ReleaseVersion
	healthy   bool
}

// describeExistingNode prints what is installed, whether it runs, and
// whether a newer release exists.
func describeExistingNode(out io.Writer, layout installer.Layout, node existingNode) {
	health := "running and healthy"
	if !node.healthy {
		health = "installed, but not answering its health check"
	}
	_, _ = fmt.Fprintf(out, "==> An inference node is already installed on this machine: version %s, %s.\n", node.installed.Exact(), health)
	_, _ = fmt.Fprintf(out, "    active:        %s -> %s\n", layout.CurrentLink(), node.installed.Exact())
	_, _ = fmt.Fprintf(out, "    configuration: %s\n", layout.EnvFile)
	_, _ = fmt.Fprintf(out, "==> This installer offers %s. It never updates an installed node: its control plane does, from the Updates page.\n", node.latest.Exact())
}

// existingNodeChoices are the choices offered, in order: update only when a
// newer release exists.
func existingNodeChoices(node existingNode) []existingNodeAction {
	return []existingNodeAction{existingNodeRestart, existingNodeReinstall, existingNodeReset, existingNodeQuit}
}

// existingNodeChoiceText is one menu line, in operator words.
func existingNodeChoiceText(action existingNodeAction, node existingNode) string {
	switch action {
	case existingNodeRestart:
		return "Restart the inference node service, and change nothing else"
	case existingNodeReinstall:
		return fmt.Sprintf("Reinstall %s over the installed version, and keep this inference node's data", node.latest.Exact())
	case existingNodeReset:
		return "Reset: remove everything this inference node holds (models, model weights and images, its data) and install it again; it comes back as the same inference node"
	default:
		return "Quit, and change nothing"
	}
}

// askExistingNodeAction prints the menu and reads the operator's choice by
// number. An answer outside the menu asks again; end of input quits.
func askExistingNodeAction(out io.Writer, in io.Reader, node existingNode) existingNodeAction {
	choices := existingNodeChoices(node)
	reader := bufio.NewReader(in)
	for {
		_, _ = fmt.Fprintln(out, "What do you want to do?")
		for index, choice := range choices {
			_, _ = fmt.Fprintf(out, "  %d) %s\n", index+1, existingNodeChoiceText(choice, node))
		}
		_, _ = fmt.Fprintf(out, "Choose 1-%d: ", len(choices))
		answer, err := reader.ReadString('\n')
		answer = strings.TrimSpace(answer)
		for index, choice := range choices {
			if answer == fmt.Sprint(index+1) || answer == string(choice) {
				return choice
			}
		}
		if err != nil {
			_, _ = fmt.Fprintln(out)
			return existingNodeQuit
		}
		_, _ = fmt.Fprintf(out, "%q is not one of the choices.\n", answer)
	}
}

// existingNodeSeams are what the decision reads besides the installer: the
// terminal check and the input it asks on.
type existingNodeSeams struct {
	interactive func() bool
	stdin       io.Reader
}

// decideExistingNodeAction returns the action to take on an installed node:
// the --if-installed flag when given, otherwise the operator's answer. Without a
// terminal and without the flag, it refuses (ok false) after naming the flag.
func decideExistingNodeAction(stdout, stderr io.Writer, flagAction existingNodeAction, node existingNode, seams existingNodeSeams) (existingNodeAction, bool) {
	if flagAction != "" {
		return flagAction, true
	}
	interactive := seams.interactive
	if interactive == nil {
		interactive = stdinIsTerminal
	}
	if !interactive() {
		choices := []string{}
		for _, choice := range existingNodeChoices(node) {
			if choice != existingNodeQuit {
				choices = append(choices, string(choice))
			}
		}
		_, _ = fmt.Fprintf(stderr, "Error: nothing was changed. An inference node is already installed here, and there is no terminal to ask what to do; "+
			"run the command again with --if-installed %s.\n", strings.Join(choices, "|"))
		return "", false
	}
	stdin := seams.stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	return askExistingNodeAction(stdout, stdin, node), true
}

// restartExistingNode restarts the service and waits for it to answer its
// health check, the same restart and gate the update uses.
func restartExistingNode(ctx context.Context, install *installer.Installer, layout installer.Layout, stdout, stderr io.Writer) (int, error) {
	_, _ = fmt.Fprintln(stdout, "==> Restarting the inference node service")
	if err := install.RestartWithConfiguration(ctx); err != nil {
		return installFailureExit(stderr, err)
	}
	_, _ = fmt.Fprintln(stdout, "==> Waiting for the inference node to answer its health endpoint")
	if install.WaitHealthy(ctx, install.ConfiguredHealthEndpoint(), 30) {
		_, _ = fmt.Fprintln(stdout, "Restarted; the inference node is running and healthy.")
		return 0, nil
	}
	_, _ = fmt.Fprintf(stderr, "Error: the inference node did not become healthy in time after the restart. The service log has the complete reason:\n%s", install.ServiceLogExcerpt(ctx))
	_, _ = fmt.Fprintf(stderr, "Error: check the log. If it names a setting, correct it in %s and run %s\n", layout.EnvFile, operatormessage.ConfigApplyCommand)
	return 1, nil
}

// resetExistingNode runs `onprem-ai-node remove-data` (keeping the node's identity) through
// its own implementation, with the same root, runner and terminal; it asks
// for the machine's name unless --yes was given. On success the install
// continues and brings the node back.
func resetExistingNode(settings config.Settings, seams installSeams, existing existingNodeSeams, yes bool) int {
	args := []string{}
	if yes {
		args = append(args, "--yes")
	}
	return runRemoveDataCommandWith(settings, args, uninstallSeams{
		layout:         seams.layout,
		fsRoot:         seams.fsRoot,
		runner:         seams.runner,
		sleep:          seams.sleep,
		isRoot:         seams.isRoot,
		stdout:         seams.stdout,
		stderr:         seams.stderr,
		stdin:          existing.stdin,
		interactive:    existing.interactive,
		http:           seams.http,
		docker:         seams.resetDocker,
		hostname:       seams.hostname,
		serviceAccount: seams.serviceAccount,
	})
}
