// The membership commands an operator runs on an installed inference node:
// `onprem-ai-node connect` (join a control plane again, or another one),
// `onprem-ai-node disconnect` (leave the current control plane), and
// `onprem-ai-node remove-data` (remove everything the node holds and keep the
// installed software), plus the one wipe step the three share with each
// other and with the uninstall's removal steps. docs/architecture/certificate-management.md, "Runtime".
//
// The wipe removes everything the node holds: the models, their containers
// and networks, their images and weights, everything in the data directory
// (the database with the desired state, the audit log and the history, the
// error reports, the console logs) and everything in the cache directory
// (the update cache). The
// software, the service definitions, the service account and the
// configuration file stay. By default the node's identity stays too
// (node-identity: its key, its certificate, its trust bundle and pinned
// root), and its id is recorded again in the fresh database, so the machine
// can come back as the same inference node: by starting the service when the
// control plane still lists it, or with `onprem-ai-node connect` and a new join token
// when it was removed, proving it holds the key. --reset-identity removes the
// identity as well, leaving exactly a freshly installed node that has joined
// nothing. Every step treats "already gone" as done and the order keeps the
// facts a later step needs until it ran, so running the same command again
// finishes a wipe that stopped part way.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
)

const (
	connectUsage = "Usage: onprem-ai-node connect --control-plane-addresses HOST[:PORT][,HOST[:PORT]...] [--dry-run]\n" +
		"           Connects this inference node through another address of its control plane. It needs no join token\n" +
		"           and keeps everything it holds. The addresses replace the ones it has. One of them must answer now,\n" +
		"           and all that answer must be this node's control plane; otherwise nothing changes.\n" +
		"       onprem-ai-node connect --control-plane-root-certificate-sha256 HEX --join-token TOKEN [--control-plane-addresses HOST[:PORT][,HOST[:PORT]...]]\n" +
		"           [--remove-data [--reset-identity]] [--dry-run] [-y|--yes]\n" +
		"       onprem-ai-node connect --join-token-file PATH [--control-plane-addresses HOST[:PORT][,HOST[:PORT]...]] [--remove-data [--reset-identity]] [--dry-run] [-y|--yes]"
	disconnectUsage = "Usage: onprem-ai-node disconnect [--remove-data [--reset-identity]] [--dry-run] [-y|--yes]"
	removeDataUsage = "Usage: onprem-ai-node remove-data [--reset-identity] [--keep-model-weights] [--keep-model-images] [--dry-run] [-y|--yes]\n" +
		"  Stops this inference node and its running models, then removes everything it holds: its models, their\n" +
		"  containers, images and weights, and its database, audit log, error reports and console logs. The installed\n" +
		"  software stays. The node stays stopped until onprem-ai-node start, and the control plane keeps listing it\n" +
		"  until it is removed there."
)

// The removed flags of the membership commands.
var (
	connectRemovedFlags    = joinRemovedFlags.with(removedFlags{"wipe": replacedByRemoveData})
	disconnectRemovedFlags = removedFlags{"wipe": replacedByRemoveData}
)

// removeDataFlagUsage is the help text of --remove-data on connect and
// disconnect: the same removal remove-data does.
const removeDataFlagUsage = "also remove everything this inference node holds, as onprem-ai-node remove-data does: " +
	"its models, their containers, images and weights, and its database, audit log, error reports and console logs. " +
	"The installed software stays"

// connectReadinessWait is how long `onprem-ai-node connect` waits for the restarted
// node to report its connection; it exits 0 either way, the node keeps
// retrying on its own.
const connectReadinessWait = 60

// membershipCommand is one of the three, with the uninstall's seams.
type membershipCommand struct {
	name     string // "connect", "disconnect", "remove-data"
	usage    string
	settings config.Settings
	seams    uninstallSeams
	stdout   io.Writer
	stderr   io.Writer
}

func runMembershipCommand(name, usage string, settings config.Settings, args []string, seams uninstallSeams,
	work func(*membershipCommand, []string) (int, error),
) int {
	command := &membershipCommand{name: name, usage: usage, settings: settings, seams: seams}
	command.stdout, command.stderr = commandOutputs(seams)
	return runCLICommandReportingTo("onprem-ai-node "+name, func() (int, error) {
		return work(command, args)
	}, func() (config.Settings, error) {
		// A wipe removes the data directory: a defect reported while it
		// is gone must not re-create it (see uninstallReportSettings).
		return uninstallReportSettings(settings, command.stderr)
	})
}

func runConnectCommand(settings config.Settings, args []string) int {
	return runConnectCommandWith(settings, args, uninstallSeams{})
}

func runConnectCommandWith(settings config.Settings, args []string, seams uninstallSeams) int {
	return runMembershipCommand("connect", connectUsage, settings, args, seams, (*membershipCommand).connect)
}

func runDisconnectCommand(settings config.Settings, args []string) int {
	return runDisconnectCommandWith(settings, args, uninstallSeams{})
}

func runDisconnectCommandWith(settings config.Settings, args []string, seams uninstallSeams) int {
	return runMembershipCommand("disconnect", disconnectUsage, settings, args, seams, (*membershipCommand).disconnect)
}

func runRemoveDataCommand(settings config.Settings, args []string) int {
	return runRemoveDataCommandWith(settings, args, uninstallSeams{})
}

func runRemoveDataCommandWith(settings config.Settings, args []string, seams uninstallSeams) int {
	return runMembershipCommand("remove-data", removeDataUsage, settings, args, seams, (*membershipCommand).removeData)
}

// prepare checks root and builds the run every command drives: the
// uninstall's run, so the inventory, the workload removal, the image and
// weights removal and the leave step exist once.
func (c *membershipCommand) prepare(options uninstallOptions) (*uninstallRun, int, error) {
	if !options.dryRun && !c.requireRoot("it stops the inference node service and changes its data directory") {
		return nil, 1, nil
	}
	layout, install, code, err := c.newInstaller()
	if install == nil {
		return nil, code, err
	}
	run := &uninstallRun{settings: c.settings, seams: c.seams, options: options, layout: layout, install: install,
		stdout: c.stdout, stderr: c.stderr, command: c.name}
	inventory, err := run.readInventory(context.Background())
	if err != nil {
		code, reportable := installFailureExit(c.stderr, err)
		return nil, code, reportable
	}
	run.inventory = inventory
	return run, 0, nil
}

// requireRoot says whether the command runs as root, and refuses with the
// reason and the command to type when it does not.
func (c *membershipCommand) requireRoot(reason string) bool {
	isRoot := c.seams.isRoot
	if isRoot == nil {
		isRoot = func() bool { return os.Geteuid() == 0 }
	}
	if isRoot() {
		return true
	}
	_, _ = fmt.Fprintf(c.stderr, "Error: nothing was changed. onprem-ai-node %s must run as root, because %s: sudo onprem-ai-node %s\n",
		c.name, reason, c.name)
	return false
}

// newInstaller builds the installer every command drives the service
// through. A nil installer means the command ends with the returned exit
// code and error.
func (c *membershipCommand) newInstaller() (installer.Layout, *installer.Installer, int, error) {
	layout, err := installLayout(installSeams{layout: c.seams.layout})
	if err != nil {
		code, reportable := installFailureExit(c.stderr, err)
		return layout, nil, code, reportable
	}
	runner := c.seams.runner
	if runner == nil {
		runner = installer.OSRunner{}
	}
	install, err := installer.New(layout, installer.Dependencies{
		Runner:         runner,
		HTTP:           c.seams.http,
		Say:            func(format string, args ...any) { _, _ = fmt.Fprintf(c.stdout, "==> "+format+"\n", args...) },
		Sleep:          c.seams.sleep,
		FSRoot:         c.seams.fsRoot,
		ServiceAccount: c.seams.serviceAccount,
		SELinuxEnabled: c.seams.selinuxEnabled,
	})
	if err != nil {
		return layout, nil, 1, err
	}
	return layout, install, 0, nil
}

// resetIdentityUsage is the flag's help text, the same on every command.
const resetIdentityUsage = "the removal keeps the node's identity (its key and certificate) unless this flag is set; " +
	"with it, the identity is removed too, and the machine joins a control plane again only as a new inference node, with a new command from Servers, Add Inference Node (onprem-ai-node connect)"

// parse reads the flags; a usage error prints the usage and exits 2. A flag
// the command no longer takes is refused with its replacement.
func (c *membershipCommand) parse(flags *flag.FlagSet, args []string, removed removedFlags) bool {
	flags.SetOutput(c.stderr)
	if refuseRemovedFlags(c.name, args, removed, c.stderr) {
		_, _ = fmt.Fprintln(c.stderr, c.usage)
		return false
	}
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		_, _ = fmt.Fprintln(c.stderr, c.usage)
		return false
	}
	return true
}

// removeData is `onprem-ai-node remove-data`: the wipe alone. The service
// stays stopped.
func (c *membershipCommand) removeData(args []string) (int, error) {
	flags := flag.NewFlagSet("onprem-ai-node remove-data", flag.ContinueOnError)
	var options uninstallOptions
	flags.BoolVar(&options.resetIdentity, "reset-identity", false, resetIdentityUsage)
	flags.BoolVar(&options.keepModelWeights, "keep-model-weights", false, "keep the model weights. "+
		"Refused when they are inside the data directory, which this command empties: "+
		"it keeps only weights in a directory set with onprem-ai-node cached-file-set-dir set")
	flags.BoolVar(&options.keepModelImages, "keep-model-images", false, "keep the model container images in Docker")
	flags.BoolVar(&options.dryRun, "dry-run", false, "print what would be removed and change nothing")
	flags.BoolVar(&options.yes, "yes", false, "confirm without asking for the machine's name")
	flags.BoolVar(&options.yes, "y", false, "short for --yes")
	if !c.parse(flags, args, removedFlags{}) {
		return 2, nil
	}
	run, code, err := c.prepare(options)
	if run == nil {
		return code, err
	}
	if options.keepModelWeights && run.weightsInsideDataDirectory() {
		return installFailureExit(c.stderr, &installer.Failure{Code: "keep-model-weights-inside-data-directory", Expected: true, Message: fmt.Sprintf(
			"--keep-model-weights cannot keep the model weights in %s: they are inside the data directory %s, which "+
				"remove-data empties. Nothing was changed. Run the command again without --keep-model-weights to remove "+
				"the weights too.", run.inventory.cachedFileSetDirectory, run.inventory.dataDirectory)})
	}
	run.printWipePlan("remove-data", false)
	if options.dryRun {
		_, _ = fmt.Fprintln(c.stdout, "Dry run: nothing was changed.")
		return 0, nil
	}
	if confirmed, code := run.confirm("remove the data"); !confirmed {
		return code, nil
	}
	if code, err := run.refuseBeforeWipe(); code != 0 || err != nil {
		return code, err
	}
	if code, err := run.stopService(); code != 0 || err != nil {
		return code, err
	}
	if code, err := run.wipe(); code != 0 || err != nil {
		return code, err
	}
	run.printWipeSummary()
	if run.keptIdentityID != "" {
		_, _ = fmt.Fprintf(c.stdout, "    The inference node service stays stopped. To bring this machine back as inference node %s:\n", run.keptIdentityID)
		_, _ = fmt.Fprintf(c.stdout, "    - if it was not removed in the control plane, start the service (sudo %s): it reconnects as the same inference node, and the control plane sends its configuration again;\n",
			run.layout.StartCommand)
		_, _ = fmt.Fprintln(c.stdout, "    - if it was removed there, open the control plane, go to Servers, choose List removed nodes in the page menu, then Add back..., and run the onprem-ai-node connect command it shows here: "+
			"it comes back as the same inference node.")
		return 0, nil
	}
	_, _ = fmt.Fprintln(c.stdout, "    The inference node service stays stopped. To join a control plane, open it, go to Servers, Add Inference Node, "+
		"and run the command it shows here (sudo onprem-ai-node connect --control-plane-addresses HOST[:PORT][,HOST[:PORT]...] "+
		"--control-plane-root-certificate-sha256 HEX --join-token TOKEN).")
	if run.inventory.inferenceNodeID != "" {
		_, _ = fmt.Fprintf(c.stdout, "    The control plane this node was connected to still lists inference node %s until it is removed there: Servers, the node's menu, Remove.\n",
			run.inventory.inferenceNodeID)
	}
	return 0, nil
}

// disconnect is `onprem-ai-node disconnect`: tell the control plane the node is
// leaving and stop the service; with --remove-data, wipe after that.
func (c *membershipCommand) disconnect(args []string) (int, error) {
	flags := flag.NewFlagSet("onprem-ai-node disconnect", flag.ContinueOnError)
	var options uninstallOptions
	wipe := flags.Bool("remove-data", false, removeDataFlagUsage)
	flags.BoolVar(&options.resetIdentity, "reset-identity", false, resetIdentityUsage+" (with --remove-data)")
	flags.BoolVar(&options.dryRun, "dry-run", false, "print what would happen and change nothing")
	flags.BoolVar(&options.yes, "yes", false, "confirm without asking for the machine's name")
	flags.BoolVar(&options.yes, "y", false, "short for --yes")
	if !c.parse(flags, args, disconnectRemovedFlags) || !c.resetIdentityNeedsWipe(options, *wipe) {
		return 2, nil
	}
	run, code, err := c.prepare(options)
	if run == nil {
		return code, err
	}
	_, _ = fmt.Fprintln(c.stdout, "==> onprem.ai inference node disconnect")
	if run.inventory.inferenceNodeID != "" {
		_, _ = fmt.Fprintf(c.stdout, "    inference node:  %s\n", run.inventory.inferenceNodeID)
	}
	_, _ = fmt.Fprintln(c.stdout, "This removes this inference node from its control plane and stops the inference node service.")
	if *wipe {
		run.printWipePlan("disconnect", true)
	} else {
		_, _ = fmt.Fprintln(c.stdout, "The node's data stays: a later onprem-ai-node connect with a new join token brings it back as the same inference node.")
	}
	if options.dryRun {
		_, _ = fmt.Fprintln(c.stdout, "Dry run: nothing was changed.")
		return 0, nil
	}
	if confirmed, code := run.confirm("disconnect"); !confirmed {
		return code, nil
	}
	if *wipe {
		if code, err := run.refuseBeforeWipe(); code != 0 || err != nil {
			return code, err
		}
	}
	if code, err := run.stopService(); code != 0 || err != nil {
		return code, err
	}
	leave := run.tellControlPlane(context.Background())
	if *wipe {
		if code, err := run.wipe(); code != 0 || err != nil {
			return code, err
		}
		run.printWipeSummary()
	}
	run.printLeaveOutcome(leave)
	if !*wipe || run.keptIdentityID != "" {
		_, _ = fmt.Fprintln(c.stdout, "    The inference node service stays stopped. To bring this machine back as the same inference node, open the control plane, "+
			"go to Servers, choose List removed nodes in the page menu, then Add back..., and run the onprem-ai-node connect command it shows here.")
		return 0, nil
	}
	_, _ = fmt.Fprintln(c.stdout, "    The inference node service stays stopped. To join a control plane, run onprem-ai-node connect with a join token from Servers, Add Inference Node.")
	return 0, nil
}

// connect is `onprem-ai-node connect`: stop the service, join with the join token
// (with --remove-data: leave the old control plane best effort and wipe
// first), point the configuration at the control plane, start the service,
// and wait for the connection. A machine that holds its identity and joins
// the control plane that identity belongs to comes back as the same
// inference node, proving it with its key; one without an identity, or
// joining another control plane after --remove-data, joins as a new
// inference node. A node its control plane still lists joins nothing: only its
// addresses change, and without a join token that is all connect does
// (changeAddresses). --dry-run prints what the command would do; it reads no
// join token file, because reading one deletes it.
func (c *membershipCommand) connect(args []string) (int, error) {
	flags := flag.NewFlagSet("onprem-ai-node connect", flag.ContinueOnError)
	var options uninstallOptions
	join := registerJoinFlags(flags)
	controlPlaneAddress := flags.String("control-plane-addresses", "", controlPlaneAddressesUsage+"; without it, the configured addresses stay")
	wipe := flags.Bool("remove-data", false, removeDataFlagUsage+". It runs before the join")
	flags.BoolVar(&options.resetIdentity, "reset-identity", false, resetIdentityUsage+" (with --remove-data)")
	flags.BoolVar(&options.dryRun, "dry-run", false, "print what would happen and change nothing; a join token file is not read")
	flags.BoolVar(&options.yes, "yes", false, "confirm without asking for the machine's name (only --remove-data asks)")
	flags.BoolVar(&options.yes, "y", false, "short for --yes")
	if !c.parse(flags, args, connectRemovedFlags) || !c.resetIdentityNeedsWipe(options, *wipe) {
		return 2, nil
	}
	if options.dryRun {
		return c.connectDryRun(join, options, *controlPlaneAddress, *wipe)
	}
	credentials, err := join.credentials()
	if errors.Is(err, errJoinUsage) {
		_, _ = fmt.Fprintln(c.stderr, "Error: --join-token-file replaces --join-token and --control-plane-root-certificate-sha256; pass one or the other.")
		_, _ = fmt.Fprintln(c.stderr, c.usage)
		return 2, nil
	}
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	if credentials == nil && (*wipe || strings.TrimSpace(*controlPlaneAddress) == "") {
		return installFailureExit(c.stderr, notJoinedFailure("onprem-ai-node connect"))
	}
	run, code, err := c.prepare(options)
	if run == nil {
		return code, err
	}
	sayIgnoredShellProxy(c.stdout, c.settings.OutboundProxy, c.seams.getenv, run.layout)
	if credentials == nil {
		return c.changeAddresses(run, *controlPlaneAddress)
	}
	// Refused before anything on the node changes: an unusable address, and
	// an address of another control plane.
	addresses, err := c.connectAddresses(*controlPlaneAddress)
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	ctx := context.Background()
	address, err := controlPlaneAddressesCheck{
		addresses:             addresses,
		pinnedRootFingerprint: credentials.pinnedRootFingerprint,
		proxy:                 c.settings.OutboundProxy,
		nothingChanged:        "Nothing was changed.",
		stdout:                c.stdout,
		stderr:                c.stderr,
	}.joinAddress(ctx)
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	if *wipe {
		run.printWipePlan("connect", true)
		if confirmed, code := run.confirm("connect"); !confirmed {
			return code, nil
		}
		if code, err := run.refuseBeforeWipe(); code != 0 || err != nil {
			return code, err
		}
		// Data is removed only for a join the control plane takes. Asked last: a
		// join token can expire while the question above waits.
		if err := checkJoin(ctx, address, *credentials, c.settings.OutboundProxy); err != nil {
			return installFailureExit(c.stderr, err)
		}
	}
	outliveTheTerminal()
	if *wipe {
		if code, err := run.stopService(); code != 0 || err != nil {
			return code, err
		}
	} else {
		_, _ = fmt.Fprintln(c.stdout, "==> Stopping the inference node service")
		if err := run.install.PauseService(ctx); err != nil {
			return installFailureExit(c.stderr, err)
		}
	}
	var leave *leaveOutcome
	if *wipe {
		// The old control plane is told first, while the certificate that
		// proves who is leaving still exists; it never holds the move up.
		if joined, _ := hasNodeCertificate(run.inventory.rootedDataDirectory); joined {
			outcome := run.tellControlPlane(ctx)
			leave = &outcome
		}
		if code, err := run.wipe(); code != 0 || err != nil {
			return code, err
		}
	}
	inferenceNodeID, err := joinAsServiceAccount(ctx, run.install, joinStepInput{
		ControlPlaneAddress:   address,
		JoinToken:             credentials.joinToken,
		PinnedRootFingerprint: credentials.pinnedRootFingerprint,
		DataDirectory:         run.inventory.rootedDataDirectory,
		DatabasePath:          run.install.Path(run.inventory.databasePath),
		AsNewNode:             *wipe,
		// The join dials the way the check before it did: through the
		// forward proxy the node's configuration names.
		OutboundProxy: proxyStepInputOf(c.settings.OutboundProxy),
	}, c.stdout, c.stderr)
	stillMember := isStillMember(err)
	if material, loadErr := nodeidentity.In(run.inventory.rootedDataDirectory).Load(); stillMember && loadErr == nil {
		// Listed, but it cannot connect as that node any more.
		if problem := expiredCertificate(material); problem != nil {
			stillMember, err = false, &installer.Failure{Code: problem.Code, Expected: true, Message: problem.Message}
		}
	}
	if stillMember {
		// The control plane still lists this node, so there is nothing to
		// join: it connects as the node it is.
		_, _ = fmt.Fprintf(c.stdout, "==> This machine is still inference node %s of this control plane: it connects as that node, "+
			"and the join token was not used\n", run.inventory.inferenceNodeID)
		inferenceNodeID, err = run.inventory.inferenceNodeID, nil
	}
	if err != nil {
		code, reportable := installFailureExit(c.stderr, err)
		if !*wipe {
			// Nothing changed on the node: it goes back to running as it
			// did before the command, with its previous membership.
			_, _ = fmt.Fprintln(c.stdout, "==> Starting the inference node service again; nothing was changed")
			c.startAgain(ctx, run)
		}
		return code, reportable
	}
	if err := run.pointAtControlPlane(ctx, addresses, stillMember); err != nil {
		code, reportable := installFailureExit(c.stderr, err)
		_, _ = fmt.Fprintln(c.stdout, "==> Starting the inference node service again")
		c.startAgain(ctx, run)
		return code, reportable
	}
	return c.startConnected(ctx, run, inferenceNodeID, address, leave)
}

// startAgain starts the service a failed command stopped.
func (c *membershipCommand) startAgain(ctx context.Context, run *uninstallRun) {
	if err := run.install.StartService(ctx); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "Error: the inference node service did not start again: %v. Start it with: %s\n",
			err, run.layout.RestartCommand)
	}
}

// outliveTheTerminal lets the command finish after the terminal it was typed in
// is gone: the address of the machine may be what is changing, and the service
// must not stay stopped.
func outliveTheTerminal() { signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE) }

// startConnected starts the node, or restarts it when it runs, and waits for its
// connection.
func (c *membershipCommand) startConnected(
	ctx context.Context, run *uninstallRun, inferenceNodeID, address string, leave *leaveOutcome,
) (int, error) {
	_, _ = fmt.Fprintln(c.stdout, "==> Starting the inference node service")
	if err := run.install.StartService(ctx); err != nil {
		return installFailureExit(c.stderr, err)
	}
	_, _ = fmt.Fprintln(c.stdout, "==> Waiting for the inference node to connect to the control plane")
	readiness := run.install.WaitControlPlaneConnection(ctx, run.install.ConfiguredHealthEndpoint(), connectReadinessWait)
	if leave != nil {
		run.printLeaveOutcome(*leave)
	}
	switch {
	case readiness.ManagementConnected:
		_, _ = fmt.Fprintf(c.stdout, "Connected: inference node %s is connected to the control plane at %s.\n",
			inferenceNodeID, cmp.Or(readiness.ControlPlaneAddress, address))
	case readiness.Membership != nil:
		return installFailureExit(c.stderr, &installer.Failure{Code: readiness.Membership.Code, Expected: true, Message: readiness.Membership.Message})
	default:
		_, _ = fmt.Fprintf(c.stdout, "Joined: inference node %s joined the control plane at %s and is still connecting; it keeps retrying on its own, and onprem-ai-node doctor shows its state.\n",
			inferenceNodeID, address)
	}
	return 0, nil
}

// isStillMember says whether the control plane refused a join because it holds
// this node as an active member.
func isStillMember(err error) bool {
	var failure *installer.Failure
	return errors.As(err, &failure) && failure.Code == nodeidentity.CodeInferenceNodeStillMember
}

// changeAddresses is connect without a join token: the node stays a member of
// its control plane and reaches it through other addresses. One of them must take
// this node's own connection before anything changes. The node runs until it is
// restarted with the new addresses, and the ones it connected through before stay
// behind them.
func (c *membershipCommand) changeAddresses(run *uninstallRun, addressFlag string) (int, error) {
	material, err := nodeidentity.In(run.inventory.rootedDataDirectory).Load()
	if errors.Is(err, nodeidentity.ErrNoCertificate) {
		return installFailureExit(c.stderr, notJoinedFailure("onprem-ai-node connect"))
	}
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	addresses, err := parseControlPlaneFlag(addressFlag)
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	if problem := expiredCertificate(material); problem != nil {
		return installFailureExit(c.stderr, &installer.Failure{Code: problem.Code, Expected: true, Message: problem.Message + " Nothing was changed."})
	}
	ctx := context.Background()
	address, err := c.memberAddress(ctx, run, material, addresses)
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	if run.options.dryRun {
		_, _ = fmt.Fprintf(c.stdout, "This writes %s into %s and restarts the inference node service. The node stays inference node %s and keeps its data.\n"+
			"Dry run: nothing was changed.\n", strings.Join(addresses, ", "), run.layout.EnvFile, material.InferenceNodeID)
		return 0, nil
	}
	outliveTheTerminal()
	if err := run.pointAtControlPlane(ctx, addresses, true); err != nil {
		return installFailureExit(c.stderr, err)
	}
	return c.startConnected(ctx, run, material.InferenceNodeID, address, nil)
}

// memberAddress is the first address that takes this node's management
// connection: the control plane proves itself with its own root there, and the node
// with its certificate. A certificate this machine trusts is not enough, because
// any web server can have one.
func (c *membershipCommand) memberAddress(
	ctx context.Context, run *uninstallRun, material *nodeidentity.Material, addresses []string,
) (string, error) {
	_, _ = fmt.Fprintln(c.stdout, "==> Checking that the address belongs to this inference node's control plane")
	dialer := grpctransport.ConnectionDialer(transport.ConnectionManagement,
		nodeidentity.In(run.inventory.rootedDataDirectory), c.settings.OutboundProxy)
	checks := checkControlPlaneAddresses(ctx, addresses, func(ctx context.Context, address string) error {
		return openAndClose(ctx, dialer, address)
	})
	check := controlPlaneAddressesCheck{nothingChanged: "Nothing was changed."}
	if len(material.TrustBundleCertificates) > 0 {
		check.pinnedRootFingerprint = nodeidentity.Fingerprint(material.TrustBundleCertificates[0])
	}
	if refusal := check.foreignAddressesRefusal(checks); refusal != nil {
		return "", refusal
	}
	address, answered := firstThatPassed(checks)
	if !answered {
		return "", noAddressAnswered(checks, check.nothingChanged)
	}
	warnOfUncheckedAddresses(c.stderr, checks, address, "now")
	return address, nil
}

// connectAddresses are the control-plane addresses connect joins through and
// writes: the flag's, or the configured ones when the flag is not given.
func (c *membershipCommand) connectAddresses(flagValue string) ([]string, error) {
	if strings.TrimSpace(flagValue) == "" {
		return c.settings.ControlPlaneAddresses, nil
	}
	return parseControlPlaneFlag(flagValue)
}

// connectDryRun prints what connect would do and changes nothing. The flags
// are checked as the real run checks them, except that a join token file is
// only named: reading it deletes it.
func (c *membershipCommand) connectDryRun(join joinFlags, options uninstallOptions, addressFlag string, wipe bool) (int, error) {
	joinFrom, err := join.dryRunSource()
	if errors.Is(err, errJoinUsage) {
		_, _ = fmt.Fprintln(c.stderr, "Error: --join-token-file replaces --join-token and --control-plane-root-certificate-sha256; pass one or the other.")
		_, _ = fmt.Fprintln(c.stderr, c.usage)
		return 2, nil
	}
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	if joinFrom == "" && (wipe || strings.TrimSpace(addressFlag) == "") {
		return installFailureExit(c.stderr, notJoinedFailure("onprem-ai-node connect"))
	}
	run, code, err := c.prepare(options)
	if run == nil {
		return code, err
	}
	if joinFrom == "" {
		return c.changeAddresses(run, addressFlag)
	}
	addresses, err := c.connectAddresses(addressFlag)
	if err != nil {
		return installFailureExit(c.stderr, err)
	}
	_, _ = fmt.Fprintln(c.stdout, "==> onprem.ai inference node connect")
	if run.inventory.inferenceNodeID != "" {
		_, _ = fmt.Fprintf(c.stdout, "    inference node:  %s\n", run.inventory.inferenceNodeID)
	}
	_, _ = fmt.Fprintln(c.stdout, "This stops the inference node service.")
	if wipe {
		_, _ = fmt.Fprintln(c.stdout, "It tells the control plane this inference node is leaving, then:")
		run.printWipePlan("connect", true)
	}
	_, _ = fmt.Fprintf(c.stdout, "It checks that every control plane address (%s) presents the root certificate the command pins, "+
		"joins the control plane through the first address that passes with %s, writes these addresses into %s, "+
		"starts the service and waits up to %d seconds for the connection.\n",
		strings.Join(addresses, ", "), joinFrom, run.layout.EnvFile, connectReadinessWait)
	_, _ = fmt.Fprintln(c.stdout, "Dry run: nothing was changed.")
	return 0, nil
}

// resetIdentityNeedsWipe refuses --reset-identity without --remove-data:
// the identity goes only with everything else.
func (c *membershipCommand) resetIdentityNeedsWipe(options uninstallOptions, wipe bool) bool {
	if options.resetIdentity && !wipe {
		_, _ = fmt.Fprintln(c.stderr, "Error: --reset-identity removes the node's identity together with everything else, so it needs --remove-data.")
		_, _ = fmt.Fprintln(c.stderr, c.usage)
		return false
	}
	return true
}

// stopService stops the node and the services beside it.
func (r *uninstallRun) stopService() (int, error) {
	_, _ = fmt.Fprintln(r.stdout, "==> Stopping the inference node services")
	if err := r.install.StopService(context.Background()); err != nil {
		return installFailureExit(r.stderr, err)
	}
	return 0, nil
}

// wipe removes what the node holds and keeps the installed software, the
// service definitions, the service account and the configuration file, and,
// unless --reset-identity, the node's identity. The order: the workloads
// first (Docker unreachable while the node recorded containers stops here,
// before anything is removed), then the images and the tracked weights, then
// the data directory's contents, which hold the facts the earlier steps
// read, and the cache directory's. The data directory itself stays (or is
// created again) owned by the service account, the directories its containers
// read are made again with the label containers may read, as the install
// makes them (L6), and a kept identity's id is recorded in a fresh database
// written as the service account, so the restarted node says hello as the
// inference node its certificate names.
func (r *uninstallRun) wipe() (int, error) {
	ctx := context.Background()
	if code, err := r.refuseBeforeWipe(); code != 0 || err != nil {
		return code, err
	}
	if code, err := r.stopWorkloads(ctx); code != 0 || err != nil {
		return code, err
	}
	if !r.options.keepModelImages {
		r.removeModelImages(ctx)
	}
	if !r.options.keepModelWeights || r.weightsInsideDataDirectory() {
		if err := r.removeModelWeights(); err != nil {
			return installFailureExit(r.stderr, err)
		}
	}
	keep := ""
	if r.keptIdentityID != "" {
		keep = nodeidentity.DirectoryName
		_, _ = fmt.Fprintf(r.stdout, "==> Removing everything in the data directory %s except the node's identity\n", r.inventory.dataDirectory)
	} else {
		_, _ = fmt.Fprintf(r.stdout, "==> Removing everything in the data directory %s\n", r.inventory.dataDirectory)
	}
	if err := emptyDirectory(r.inventory.rootedDataDirectory, keep); err != nil {
		return installFailureExit(r.stderr, &installer.Failure{Code: "wipe-path-not-removed", Expected: true, Message: fmt.Sprintf(
			"could not remove everything in the data directory %s: %v. Fix the reason and run the %s again.",
			r.inventory.dataDirectory, err, r.commandWord())})
	}
	if cache := r.layout.CacheDirectory; cache != "" {
		if err := emptyDirectory(r.install.Path(cache), ""); err != nil {
			return installFailureExit(r.stderr, &installer.Failure{Code: "wipe-path-not-removed", Expected: true, Message: fmt.Sprintf(
				"could not remove everything in the cache directory %s: %v. Fix the reason and run the %s again.",
				cache, err, r.commandWord())})
		}
	}
	if err := r.install.EnsureServiceOwnedDirectory(ctx, r.inventory.dataDirectory); err != nil {
		return installFailureExit(r.stderr, err)
	}
	// Without this, a directory the restarted node makes under the emptied data
	// directory takes the data directory's var_lib_t, the machine's rule for it
	// notwithstanding, and on a machine that enforces SELinux on containers the
	// GPU health monitoring exporter may not read its counters file.
	if err := labelContainerReadDirectories(ctx, r.install, r.inventory.dataDirectory, "the "+r.commandWord()); err != nil {
		return installFailureExit(r.stderr, err)
	}
	if r.keptIdentityID != "" {
		if err := runServiceAccountStep(ctx, r.install, stepRecordInferenceNodeID, inferenceNodeIDStepInput{
			DatabasePath: r.install.Path(r.inventory.databasePath), InferenceNodeID: r.keptIdentityID,
		}, nil, r.stdout, r.stderr); err != nil {
			return installFailureExit(r.stderr, err)
		}
	}
	return 0, nil
}

// refuseBeforeWipe runs every check that must pass before the wipe changes
// anything: the weights it would remove are not named by a database row
// root must not trust, and the identity it keeps is safe to keep.
func (r *uninstallRun) refuseBeforeWipe() (int, error) {
	if code, err := r.refuseUntrustedWeights(); code != 0 || err != nil {
		return code, err
	}
	if err := r.identityToKeep(); err != nil {
		return installFailureExit(r.stderr, err)
	}
	return 0, nil
}

// identityToKeep decides the identity the wipe keeps and records its id in
// keptIdentityID: none with --reset-identity or when the machine holds no
// key and certificate. The node-identity directory belongs to the service
// account, so before root keeps it, it must be a real directory holding only
// regular files with one link each (no symbolic link, no hard link to a file
// elsewhere): the wipe hands it over to the service account again, and root
// must never change the owner of a file outside the data directory.
func (r *uninstallRun) identityToKeep() error {
	r.keptIdentityID = ""
	if r.options.resetIdentity {
		return nil
	}
	directory := nodeidentity.In(r.inventory.rootedDataDirectory)
	if err := refuseUnsafeTree(directory.Path()); err != nil {
		return identityRefusal(err)
	}
	material, err := directory.Load()
	switch {
	case errors.Is(err, nodeidentity.ErrNoCertificate):
		return nil
	case err != nil:
		return &installer.Failure{Code: "inference-node-identity-unreadable", Expected: true, Message: fmt.Sprintf(
			"could not read this inference node's identity in %s, so it cannot be kept, and nothing was changed: %v. "+
				"Fix the reason and run the %s again, or add --reset-identity to remove the identity too: the machine "+
				"then joins a control plane as a new inference node.",
			filepath.Join(r.inventory.dataDirectory, nodeidentity.DirectoryName), err, r.commandWord())}
	}
	r.keptIdentityID = material.InferenceNodeID
	return nil
}

// identityRefusal adds the --reset-identity way out to an unsafe-entry
// refusal of the identity directory.
func identityRefusal(err error) error {
	var failure *installer.Failure
	if errors.As(err, &failure) {
		return &installer.Failure{Code: failure.Code, Expected: failure.Expected, Message: failure.Message +
			" The wipe keeps the node's identity there; with --reset-identity it removes it instead without following the link."}
	}
	return err
}

// wipeRemovesWeights says whether the wipe removes the model weights.
func (r *uninstallRun) wipeRemovesWeights() bool {
	return !r.options.keepModelWeights || r.weightsInsideDataDirectory()
}

// refuseUntrustedWeights stops a wipe before anything changed when the
// weights it would remove are named by a database row root must not trust.
func (r *uninstallRun) refuseUntrustedWeights() (int, error) {
	if r.inventory.modelWeightsRefusal != nil && r.wipeRemovesWeights() && !r.weightsInsideDataDirectory() {
		return installFailureExit(r.stderr, r.inventory.modelWeightsRefusal)
	}
	return 0, nil
}

// emptyDirectory removes everything inside the directory except the entry
// named keep (none when empty), and keeps the directory itself; one that
// does not exist has nothing to remove. The removal goes through an os.Root
// opened on the directory, which never follows a link out of it: a link the
// service account placed there is removed as a link.
func emptyDirectory(directory, keep string) error {
	root, err := os.OpenRoot(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if keep != "" && entry.Name() == keep {
			continue
		}
		if err := root.RemoveAll(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// pointAtControlPlane writes the control plane's addresses into the database, as
// the service account, and into the configuration file (root's file in /etc). The
// endpoints of before are forgotten: they are another control plane's. With
// sameControlPlane they stay behind the given ones. The database comes first: a
// failure in between leaves a node that knows more addresses, not fewer.
func (r *uninstallRun) pointAtControlPlane(ctx context.Context, addresses []string, sameControlPlane bool) error {
	if err := runServiceAccountStep(ctx, r.install, stepReplaceControlPlaneAddresses, controlPlaneAddressesStepInput{
		DatabasePath: r.install.Path(r.inventory.databasePath), Addresses: addresses, KeepKnown: sameControlPlane,
	}, nil, r.stdout, r.stderr); err != nil {
		return err
	}
	return r.install.SetControlPlaneAddresses(addresses)
}

// keptIdentityPlan is how the plans and summaries name a kept identity.
const keptIdentityPlan = "the node's identity (its key and certificate), so it can come back as the same inference node"

// printWipePlan lists what the wipe removes and what it keeps.
func (r *uninstallRun) printWipePlan(command string, joinsAfterwards bool) {
	out := r.stdout
	if command == "remove-data" {
		_, _ = fmt.Fprintln(out, "==> onprem.ai inference node remove-data")
		if r.inventory.inferenceNodeID != "" {
			_, _ = fmt.Fprintf(out, "    inference node:  %s\n", r.inventory.inferenceNodeID)
		}
	}
	// The plan names the identity as it is now; the wipe checks it again
	// before it changes anything.
	identityErr := r.identityToKeep()
	_, _ = fmt.Fprintln(out, "This removes:")
	_, _ = fmt.Fprintln(out, "  - every model this inference node runs on this machine, with its containers and networks")
	if !r.options.keepModelImages {
		_, _ = fmt.Fprintf(out, "  - %d model container image(s) this node downloaded\n", len(r.inventory.modelImages))
	}
	if !r.options.keepModelWeights || r.weightsInsideDataDirectory() {
		size := directorySizeForPlan(r.install.Path(r.inventory.cachedFileSetDirectory))
		_, _ = fmt.Fprintf(out, "  - %s of model weights in %s\n", humanBytes(size), r.inventory.cachedFileSetDirectory)
	}
	_, _ = fmt.Fprintf(out, "  - everything else in %s: its database (the desired state, the audit log and the history), error reports and console logs\n",
		r.inventory.dataDirectory)
	if r.layout.CacheDirectory != "" {
		_, _ = fmt.Fprintf(out, "  - the downloaded software updates in %s\n", r.layout.CacheDirectory)
	}
	if r.options.resetIdentity {
		_, _ = fmt.Fprintln(out, "  - the node's identity (its key and certificate) (--reset-identity)")
	}
	_, _ = fmt.Fprintln(out, "Kept:")
	switch {
	case identityErr != nil:
		_, _ = fmt.Fprintf(out, "  - not the node's identity: %v\n", identityErr)
	case r.keptIdentityID != "":
		_, _ = fmt.Fprintf(out, "  - %s (inference node %s); --reset-identity removes it too\n", keptIdentityPlan, r.keptIdentityID)
	case !r.options.resetIdentity:
		_, _ = fmt.Fprintln(out, "  - no identity: this machine holds no key and certificate of an inference node")
	}
	_, _ = fmt.Fprintln(out, "  - the installed software, the service definitions, the service account, and the configuration file")
	if r.options.keepModelWeights {
		_, _ = fmt.Fprintf(out, "  - the model weights in %s (--keep-model-weights)\n", r.inventory.cachedFileSetDirectory)
	}
	if r.options.keepModelImages {
		_, _ = fmt.Fprintf(out, "  - %d model container image(s) (--keep-model-images)\n", len(r.inventory.modelImages))
	}
	if !joinsAfterwards {
		_, _ = fmt.Fprintln(out, "The inference node service stays stopped, and the control plane keeps listing this inference node until it is removed there.")
	}
	if joinsAfterwards && command == "connect" {
		if r.keptIdentityID != "" {
			_, _ = fmt.Fprintln(out, "Afterwards this machine joins the control plane: as the same inference node when the join command is from the control plane its identity belongs to, else as a new inference node.")
		} else {
			_, _ = fmt.Fprintln(out, "Afterwards this machine joins the control plane as a new inference node.")
		}
	}
}

func (r *uninstallRun) printWipeSummary() {
	if r.keptIdentityID != "" {
		_, _ = fmt.Fprintf(r.stdout, "==> This machine is now an installed inference node that holds nothing but its identity: inference node %s.\n", r.keptIdentityID)
		_, _ = fmt.Fprintf(r.stdout, "    kept:    %s\n", keptIdentityPlan)
	} else {
		_, _ = fmt.Fprintln(r.stdout, "==> This machine is now an installed inference node that has not joined a control plane.")
	}
	for _, kept := range r.kept {
		_, _ = fmt.Fprintf(r.stdout, "    kept:    %s\n", kept)
	}
}

// printLeaveOutcome says how telling the control plane went, with the
// manual step when it could not be told.
func (r *uninstallRun) printLeaveOutcome(leave leaveOutcome) {
	switch {
	case leave.removed:
		_, _ = fmt.Fprintf(r.stdout, "    The control plane at %s removed inference node %s.\n", leave.controlPlaneAddress, r.inventory.inferenceNodeID)
	case r.inventory.inferenceNodeID == "":
		_, _ = fmt.Fprintf(r.stdout, "    The control plane was not told: %s.\n", leave.reason)
	default:
		_, _ = fmt.Fprintf(r.stdout, "    The control plane could not be told (%s), so it still lists inference node %s as disconnected. Remove it there: Servers, the node's menu, Remove.\n",
			leave.reason, r.inventory.inferenceNodeID)
	}
}
