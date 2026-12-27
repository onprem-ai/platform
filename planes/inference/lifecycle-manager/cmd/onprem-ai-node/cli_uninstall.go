// The operator-facing `onprem-ai-node uninstall` command: the reverse of `node
// install`. It stops the services, stops and removes the workloads the node
// deliberately keeps running across its own restarts (model containers,
// their networks, direct-process engines, the GPU health monitoring
// container), tells the control plane the node is leaving, removes the
// files the installation wrote. The node's data, its model weights and its
// model images stay, and the control plane keeps the node's record, as
// enterprise software keeps data on uninstall: a later install comes back as
// the same inference node. --remove-data also removes all of them, the
// service account, and the node's record in the control plane.
//
// Every step treats "already gone" as done, so a run that stopped part way
// is finished by running the command again. The order is chosen for that:
// the inventory is read before anything is removed, the services stop
// first so nothing re-creates what the next steps remove, and the node's
// identity and control-plane addresses survive until the control plane was
// told. Expected failures print their operator wording and exit 1 without
// an error report; defects return through the wrapper and generate one.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

const uninstallUsage = "Usage: onprem-ai-node uninstall [--remove-data] [--dry-run] [-y|--yes] [--json]"

// uninstallDocker is the Docker surface the uninstall uses: the node's
// labelled containers and networks, and the model images it pulled.
type uninstallDocker interface {
	ListContainers(ctx context.Context, label string) ([]containers.ListedContainer, error)
	RemoveContainer(ctx context.Context, containerID string, force bool) error
	ListNetworks(ctx context.Context, label string) ([]containers.ListedNetwork, error)
	RemoveNetwork(ctx context.Context, networkID string) error
	RemoveImage(ctx context.Context, reference string) error
}

// uninstallSeams are the effects the uninstall's tests replace, the
// install command's seams' shape.
type uninstallSeams struct {
	layout *installer.Layout
	fsRoot string
	runner installer.Runner
	sleep  func(context.Context, time.Duration) error
	isRoot func() bool
	stdout io.Writer
	stderr io.Writer
	stdin  io.Reader
	// interactive says whether stdin is a terminal an operator can answer.
	interactive func() bool
	// docker connects to the Docker daemon; nil result with an error means
	// Docker is not reachable.
	docker func() (uninstallDocker, error)
	// terminate stops one direct-process engine's process group; startTicks
	// is the identity read before the ownership check.
	terminate func(ctx context.Context, pid int, startTicks int64) error
	// processOwner reads who owns a process; nil is processgroup.OwnerOf.
	processOwner func(pid int) (processgroup.Owner, error)
	// processIdentity reads a process's start identity; nil is
	// processgroup.Identity.
	processIdentity func(pid int) (int64, bool)
	// serviceAccountUID is the service account's user id; nil looks the
	// layout's account up.
	serviceAccountUID func(account string) (uint32, error)
	// hostname is what the interactive confirmation asks the operator to
	// type.
	hostname func() string
	// leave tells the control plane this inference node is leaving.
	leave func(ctx context.Context, inventory uninstallInventory) leaveOutcome
	// http probes the node's readiness endpoint after `node
	// connect` started the service.
	http *http.Client
	// serviceAccount runs the steps that write as the service account; nil
	// is the layout's real account.
	serviceAccount installer.ServiceAccount
	// selinuxEnabled answers whether the machine runs SELinux, the fact that
	// decides whether this installation can have left a container label rule
	// to remove; nil asks the machine.
	selinuxEnabled func() bool
	// getenv is the operator's shell; nil is os.Getenv.
	getenv func(string) string
}

// uninstallOptions are the operator's flags.
type uninstallOptions struct {
	keepData         bool
	keepModelWeights bool
	keepModelImages  bool
	dryRun           bool
	yes              bool
	// json prints the plan or the result as one JSON document on standard
	// output; the progress lines go to standard error.
	json bool
	// resetIdentity makes the membership commands' wipe remove the node's
	// identity too (--reset-identity); the uninstall ignores it.
	resetIdentity bool
}

// uninstallInventory is everything read before the first removal: the
// node's own facts from its configuration and its database.
type uninstallInventory struct {
	dataDirectory string
	// rootedDataDirectory is the data directory on this filesystem (under
	// the tests' root): where the node's certificate is read from.
	rootedDataDirectory   string
	databasePath          string
	inferenceNodeID       string
	controlPlaneAddresses []string
	// outboundProxy is the node's forward proxy the leave call dials
	// through (nil for none).
	outboundProxy          *outboundproxy.Proxy
	cachedFileSetDirectory string
	// weightDirectories are the tracked model weight directories, relative
	// to cachedFileSetDirectory, each validated.
	weightDirectories []string
	// modelWeightsRefusal says why the weights the database names must not
	// be removed by root; nil when they may.
	modelWeightsRefusal error
	modelImages         []state.ModelImageRow
	enginePIDs          map[string]recordedEngine
	databasePresent     bool
}

// leaveOutcome is how telling the control plane went.
type leaveOutcome struct {
	// removed is set when the control plane removed the node.
	removed bool
	// controlPlaneAddress is the control plane that answered, or the one
	// tried last.
	controlPlaneAddress string
	// reason says why the control plane was not told, in operator terms.
	reason string
}

func runUninstallCommand(settings config.Settings, args []string) int {
	return runUninstallCommandWith(settings, args, uninstallSeams{})
}

func runUninstallCommandWith(settings config.Settings, args []string, seams uninstallSeams) int {
	return runCLICommandReportingTo("onprem-ai-node uninstall", func() (int, error) {
		return uninstallCommand(settings, args, seams)
	}, func() (config.Settings, error) {
		return uninstallReportSettings(settings, seams.stderr)
	})
}

// uninstallReportSettings are the settings a defect during the uninstall is
// reported under. While the node's data directory exists, the report goes
// where every other report of this node goes. Once the uninstall removed
// it, building the writer there would re-create the directory it just
// removed, so the report goes into a new temporary directory, and its path
// is printed so the operator can hand the package over.
func uninstallReportSettings(settings config.Settings, stderr io.Writer) (config.Settings, error) {
	if stderr == nil {
		stderr = os.Stderr
	}
	if _, err := os.Stat(settings.InferenceNodeDataDirectory); err == nil {
		return settings, nil
	}
	directory, err := os.MkdirTemp("", "onprem-ai-uninstall-report-")
	if err != nil {
		return settings, fmt.Errorf("could not create a directory for the error report: %w", err)
	}
	_, _ = fmt.Fprintf(stderr, "The error report is written under %s, because this inference node's data directory is already removed.\n", directory)
	settings.InferenceNodeDataDirectory = directory
	settings.InferenceNodeDatabasePath = filepath.Join(directory, "inference-node.sqlite")
	return settings, nil
}

func uninstallCommand(settings config.Settings, args []string, seams uninstallSeams) (int, error) {
	stdout, stderr := seams.stdout, seams.stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	flags := flag.NewFlagSet("onprem-ai-node uninstall", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var options uninstallOptions
	var removeData bool
	flags.BoolVar(&removeData, "remove-data", false, "also remove the node's data, model weights and model images, "+
		"the service account, and the node's record in the control plane")
	flags.BoolVar(&options.dryRun, "dry-run", false, "print what would be removed and change nothing")
	flags.BoolVar(&options.yes, "yes", false, "confirm without asking for the machine's name")
	flags.BoolVar(&options.yes, "y", false, "short for --yes")
	flags.BoolVar(&options.json, "json", false, "print what was removed and kept (with --dry-run: what would be) as one JSON document "+
		"on standard output; the progress lines go to standard error")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, uninstallUsage)
		return 2, nil //nolint:nilerr // the usage error is reported to the operator and the exit code carries it
	}
	// The data is kept unless it is asked away by name.
	options.keepData = !removeData
	options.keepModelWeights = !removeData
	options.keepModelImages = !removeData

	isRoot := seams.isRoot
	if isRoot == nil {
		isRoot = func() bool { return os.Geteuid() == 0 }
	}
	if !isRoot() && !options.dryRun {
		_, _ = fmt.Fprintln(stderr, "Error: uninstalling removes the system directories, the service definitions and the service account, so it must run as root: sudo onprem-ai-node uninstall")
		return 1, nil
	}
	layout, err := installLayout(installSeams{layout: seams.layout})
	if err != nil {
		return installFailureExit(stderr, err)
	}
	runner := seams.runner
	if runner == nil {
		runner = installer.OSRunner{}
	}
	install, err := installer.New(layout, installer.Dependencies{
		Runner:         runner,
		Say:            func(format string, args ...any) { _, _ = fmt.Fprintf(stdout, "==> "+format+"\n", args...) },
		Sleep:          seams.sleep,
		FSRoot:         seams.fsRoot,
		ServiceAccount: seams.serviceAccount,
		SELinuxEnabled: seams.selinuxEnabled,
	})
	if err != nil {
		return 1, err
	}
	// With --json, standard output carries the one JSON document alone: the
	// progress and the confirmation go to standard error.
	progress := stdout
	if options.json {
		progress = stderr
		install, err = installer.New(layout, installer.Dependencies{
			Runner:         runner,
			Say:            func(format string, args ...any) { _, _ = fmt.Fprintf(progress, "==> "+format+"\n", args...) },
			Sleep:          seams.sleep,
			FSRoot:         seams.fsRoot,
			ServiceAccount: seams.serviceAccount,
			SELinuxEnabled: seams.selinuxEnabled,
		})
		if err != nil {
			return 1, err
		}
	}
	run := &uninstallRun{settings: settings, seams: seams, options: options, layout: layout, install: install, stdout: progress, stderr: stderr,
		jsonOutput: stdout}
	return run.execute()
}

// uninstallRun is one uninstall's state.
type uninstallRun struct {
	settings  config.Settings
	seams     uninstallSeams
	options   uninstallOptions
	layout    installer.Layout
	install   *installer.Installer
	stdout    io.Writer
	stderr    io.Writer
	inventory uninstallInventory
	kept      []string
	// keptIdentityID is the inference node whose identity the membership
	// commands' wipe keeps; empty when it removes the identity or there is
	// none.
	keptIdentityID string
	// command names the command in its re-run instructions ("uninstall",
	// "remove-data"); empty means the uninstall.
	command string
	// jsonOutput is where --json prints its one document.
	jsonOutput io.Writer
}

// commandWord is how the re-run instructions name this command.
func (r *uninstallRun) commandWord() string {
	if r.command == "" {
		return "uninstall"
	}
	return r.command
}

func (r *uninstallRun) execute() (int, error) {
	ctx := context.Background()
	inventory, err := r.readInventory(ctx)
	if err != nil {
		return installFailureExit(r.stderr, err)
	}
	r.inventory = inventory
	if r.inventory.modelWeightsRefusal != nil && !r.keepWeights() {
		return installFailureExit(r.stderr, r.inventory.modelWeightsRefusal)
	}
	r.printPlan()
	if r.options.dryRun {
		_, _ = fmt.Fprintln(r.stdout, "Dry run: nothing was changed.")
		return r.printJSONResult(nil, nil)
	}
	if confirmed, code := r.confirm("uninstall"); !confirmed {
		return code, nil
	}

	_, _ = fmt.Fprintln(r.stdout, "==> Stopping the inference node services")
	if err := r.install.StopService(ctx); err != nil {
		return installFailureExit(r.stderr, err)
	}
	if code, err := r.stopWorkloads(ctx); code != 0 || err != nil {
		return code, err
	}
	leave := leaveOutcome{reason: "the uninstall kept this node's data, so the control plane keeps its record"}
	if !r.options.keepData {
		leave = r.tellControlPlane(ctx)
	}
	if !r.options.keepModelImages {
		r.removeModelImages(ctx)
	}
	if !r.keepWeights() {
		if err := r.removeModelWeights(); err != nil {
			return installFailureExit(r.stderr, err)
		}
	}
	// The install of a machine whose runtime enforces SELinux on containers
	// recorded a label rule for the weights directory (L6); a rule naming a
	// directory this machine no longer runs a node on must not outlive the
	// node. The default directory is offered even when the operator moved the
	// weights: the install added the rule for it, and a rule that is not
	// there is the nothing this step wants.
	// A node installed before 5.6.0 has its rule under the earlier default
	// directory's name (<data directory>/model-weights) as well.
	if err := r.install.RemoveCachedFileSetFileContext(ctx, append(
		installer.ContainerReadDirectories(r.layout.DataDirectory), r.inventory.cachedFileSetDirectory,
		modelweights.EarlierDefaultDirectory(r.layout.DataDirectory))); err != nil {
		return installFailureExit(r.stderr, err)
	}
	_, _ = fmt.Fprintln(r.stdout, "==> Removing the installed files")
	removals, err := r.install.RemovePaths(r.install.UninstallPaths(inventory.dataDirectory, r.keepDataDirectory()))
	if err != nil {
		return installFailureExit(r.stderr, err)
	}
	if err := r.install.ReloadServiceManager(ctx); err != nil {
		return installFailureExit(r.stderr, err)
	}
	if !r.keepDataDirectory() {
		_, _ = fmt.Fprintln(r.stdout, "==> Removing the service account")
		if err := r.install.RemoveServiceAccount(ctx); err != nil {
			return installFailureExit(r.stderr, err)
		}
	} else {
		r.kept = append(r.kept, fmt.Sprintf("the service account %s, which owns the kept data directory", r.layout.ServiceAccount))
	}
	r.printSummary(removals, leave)
	return r.printJSONResult(removals, &leave)
}

// uninstallJSONResult is the document --json prints: with --dry-run what
// the uninstall would remove and keep, else what it removed and kept and
// what the control plane answered.
type uninstallJSONResult struct {
	DryRun          bool    `json:"dry_run"`
	RemoveData      bool    `json:"remove_data"`
	InferenceNodeID *string `json:"inference_node_id"`
	// Paths are the paths the uninstall removes (dry run) or removed.
	Paths []string `json:"paths"`
	// Kept are the things the uninstall keeps, each with its reason.
	Kept                   []string                   `json:"kept"`
	ModelImageCount        int                        `json:"model_image_count"`
	CachedFileSetDirectory string                     `json:"cached_file_set_directory"`
	ModelWeightsRemoved    bool                       `json:"model_weights_removed"`
	ControlPlane           *uninstallJSONControlPlane `json:"control_plane"`
}

// uninstallJSONControlPlane is how telling the control plane went; absent
// on a dry run.
type uninstallJSONControlPlane struct {
	Removed bool    `json:"removed"`
	Address *string `json:"address"`
	Reason  *string `json:"reason"`
}

// printJSONResult prints the --json document; without --json it prints
// nothing.
func (r *uninstallRun) printJSONResult(removals []installer.Removal, leave *leaveOutcome) (int, error) {
	if !r.options.json {
		return 0, nil
	}
	result := uninstallJSONResult{
		DryRun:                 r.options.dryRun,
		RemoveData:             !r.options.keepData,
		InferenceNodeID:        optionalText(r.inventory.inferenceNodeID),
		Paths:                  []string{},
		Kept:                   append([]string{}, r.kept...),
		CachedFileSetDirectory: r.inventory.cachedFileSetDirectory,
		ModelWeightsRemoved:    !r.keepWeights(),
	}
	if !r.options.keepModelImages {
		result.ModelImageCount = len(r.inventory.modelImages)
	}
	if r.options.dryRun {
		result.Paths = append(result.Paths, r.install.UninstallPaths(r.inventory.dataDirectory, r.keepDataDirectory())...)
	}
	for _, removal := range removals {
		if removal.Removed {
			result.Paths = append(result.Paths, removal.Path)
		}
	}
	if r.options.keepData {
		result.Kept = append(result.Kept, "the data directory "+r.inventory.dataDirectory+", the model weights and the model container images")
	}
	if leave != nil {
		result.ControlPlane = &uninstallJSONControlPlane{
			Removed: leave.removed,
			Address: optionalText(leave.controlPlaneAddress),
			Reason:  optionalText(leave.reason),
		}
	}
	if err := printJSONTo(r.jsonOutput, result); err != nil {
		return 1, err
	}
	return 0, nil
}

// optionalText is nil for an empty text: the JSON says null, never an
// invented value.
func optionalText(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// keepWeights says whether the model weights stay: asked for, or inside a
// data directory that stays.
func (r *uninstallRun) keepWeights() bool {
	if r.options.keepModelWeights {
		return true
	}
	return r.options.keepData && r.weightsInsideDataDirectory()
}

// keepDataDirectory says whether the data directory stays: asked for, or it
// holds the model weights the operator keeps.
func (r *uninstallRun) keepDataDirectory() bool {
	return r.options.keepData || (r.options.keepModelWeights && r.weightsInsideDataDirectory())
}

func (r *uninstallRun) weightsInsideDataDirectory() bool {
	return isWithin(r.inventory.cachedFileSetDirectory, r.inventory.dataDirectory)
}

// isWithin says whether path is the directory or below it.
func isWithin(path, directory string) bool {
	relative, err := filepath.Rel(directory, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// readInventory reads the node's facts before anything is removed. The
// database is read as the service account without Initialize: an uninstall
// creates no state. The database is the service account's, so nothing read
// from it is acted on as root unchecked: a database file that is a link is not opened, the model
// weights directory and every tracked directory are validated
// (modelWeightsRefusal), and the engine pids are checked before any signal
// (stopWorkloads).
func (r *uninstallRun) readInventory(ctx context.Context) (uninstallInventory, error) {
	inventory := uninstallInventory{
		dataDirectory: r.settings.InferenceNodeDataDirectory,
		databasePath:  r.settings.InferenceNodeDatabasePath,
		outboundProxy: r.settings.OutboundProxy,
		enginePIDs:    map[string]recordedEngine{},
	}
	if inventory.dataDirectory == "" {
		inventory.dataDirectory = r.layout.DataDirectory
	}
	if inventory.databasePath == "" {
		inventory.databasePath = filepath.Join(inventory.dataDirectory, "inference-node.sqlite")
	}
	inventory.rootedDataDirectory = r.install.Path(inventory.dataDirectory)
	inventory.cachedFileSetDirectory = modelweights.DefaultDirectory(inventory.dataDirectory)
	fullDatabase := r.install.Path(inventory.databasePath)
	if err := refuseUnsafeDatabase(fullDatabase); err != nil {
		return inventory, err
	}
	if !errorReportDatabaseExists(fullDatabase) {
		return inventory, nil
	}
	// The database is the service account's: it is read as that account
	// (opening it writes SQLite's journal files), and every value is
	// validated below before root acts on it.
	facts, err := readNodeDatabaseAs(ctx, r.install, fullDatabase, r.stdout, r.stderr)
	if err != nil {
		return inventory, err
	}
	inventory.databasePresent = facts.Present
	inventory.inferenceNodeID = facts.InferenceNodeID
	inventory.controlPlaneAddresses = facts.ControlPlaneAddresses
	defaultWeightsDirectory := inventory.cachedFileSetDirectory
	if facts.CachedFileSetDirectory != "" {
		inventory.cachedFileSetDirectory = facts.CachedFileSetDirectory
	}
	if inventory.cachedFileSetDirectory != defaultWeightsDirectory {
		inventory.modelWeightsRefusal = r.trustCachedFileSetDirectory(inventory.cachedFileSetDirectory, defaultWeightsDirectory)
	}
	for _, directory := range facts.ModelWeights {
		relative, refusal := trackedWeightDirectory(directory.Provider, directory.ModelWeightsCacheKey, r.keepWeightsInstead())
		if refusal != nil {
			if inventory.modelWeightsRefusal == nil {
				inventory.modelWeightsRefusal = refusal
			}
			continue
		}
		inventory.weightDirectories = append(inventory.weightDirectories, relative)
	}
	for _, image := range facts.ModelImages {
		inventory.modelImages = append(inventory.modelImages, state.ModelImageRow{ImageReference: image.ImageReference, ExpectedDigest: image.ExpectedDigest})
	}
	for _, engine := range facts.Engines {
		inventory.enginePIDs[engine.InferenceServiceReplicaID] = recordedEngine{pid: engine.PID, startTicks: engine.StartTicks}
	}
	return inventory, nil
}

func (r *uninstallRun) printPlan() {
	out := r.stdout
	_, _ = fmt.Fprintln(out, "==> onprem.ai inference node uninstall")
	if r.inventory.inferenceNodeID != "" {
		_, _ = fmt.Fprintf(out, "    inference node:  %s\n", r.inventory.inferenceNodeID)
	}
	_, _ = fmt.Fprintln(out, "This removes:")
	_, _ = fmt.Fprintln(out, "  - the inference node services and every model it runs on this machine")
	if !r.options.keepModelImages {
		_, _ = fmt.Fprintf(out, "  - %d model container image(s) this node downloaded\n", len(r.inventory.modelImages))
	}
	if !r.keepWeights() {
		size := directorySizeForPlan(r.install.Path(r.inventory.cachedFileSetDirectory))
		_, _ = fmt.Fprintf(out, "  - and %s of model weights in %s\n", humanBytes(size), r.inventory.cachedFileSetDirectory)
	}
	for _, path := range r.install.UninstallPaths(r.inventory.dataDirectory, r.keepDataDirectory()) {
		_, _ = fmt.Fprintf(out, "  - %s\n", path)
	}
	if !r.keepDataDirectory() {
		_, _ = fmt.Fprintf(out, "  - the service account %s\n", r.layout.ServiceAccount)
		_, _ = fmt.Fprintln(out, "  - this inference node from the control plane")
	}
	if r.options.keepData {
		_, _ = fmt.Fprintf(out, "Kept: the data directory %s, the model weights in %s and the model container images, so a later install comes back as the same inference node.\n",
			r.inventory.dataDirectory, r.inventory.cachedFileSetDirectory)
		_, _ = fmt.Fprintln(out, "The control plane keeps this inference node and shows it as not connected. To remove all of it too, run with --remove-data.")
	}
	_, _ = fmt.Fprintln(out, "To repair this inference node instead, run the install command with --if-installed reinstall.")
}

// confirm asks the operator to type the hostname, unless --yes was given.
// A run with no terminal to ask is refused with the flag that answers it.
// The action names what is confirmed ("uninstall", "remove the data").
func (r *uninstallRun) confirm(action string) (bool, int) {
	if r.options.yes {
		return true, 0
	}
	interactive := r.seams.interactive
	if interactive == nil {
		interactive = stdinIsTerminal
	}
	if !interactive() {
		_, _ = fmt.Fprintf(r.stderr, "Error: nothing was changed. This command asks for a confirmation and has no terminal to ask on; pass --yes to %s without asking.\n", action)
		return false, 1
	}
	hostname := r.seams.hostname
	if hostname == nil {
		hostname = func() string { name, _ := os.Hostname(); return name }
	}
	name := hostname()
	stdin := r.seams.stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	_, _ = fmt.Fprintf(r.stdout, "Type the name of this machine (%s) to %s: ", name, action)
	answer, _ := bufio.NewReader(stdin).ReadString('\n')
	if strings.TrimSpace(answer) != name {
		_, _ = fmt.Fprintln(r.stderr, "Error: the name did not match, so nothing was changed.")
		return false, 1
	}
	return true, 0
}

func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// stopWorkloads stops and removes what the node keeps running across its
// own restarts. Docker that cannot be reached is an expected failure only
// when the node has containers to remove; nothing is removed yet, so the
// re-run has every fact it needs.
func (r *uninstallRun) stopWorkloads(ctx context.Context) (int, error) {
	_, _ = fmt.Fprintln(r.stdout, "==> Stopping the models this inference node runs")
	terminate := r.seams.terminate
	if terminate == nil {
		terminate = func(ctx context.Context, pid int, ticks int64) error {
			return processgroup.Terminate(ctx, pid, ticks, 30*time.Second, func() bool { return !processgroup.AliveIdentified(pid, ticks) }, nil)
		}
	}
	for replicaID, engine := range r.inventory.enginePIDs {
		pid := engine.pid
		ticks, signal, skipped := r.engineToSignal(engine)
		if skipped != nil {
			r.kept = append(r.kept, fmt.Sprintf("the process %d recorded for inference service replica %s: %v", pid, replicaID, skipped))
			continue
		}
		if !signal {
			continue
		}
		if err := terminate(ctx, pid, ticks); err != nil {
			return installFailureExit(r.stderr, &installer.Failure{Code: "uninstall-engine-not-stopped", Expected: true, Message: fmt.Sprintf(
				"could not stop the model process %d (inference service replica %s): %v. Stop it by hand, then run the "+r.commandWord()+" again.", pid, replicaID, err)})
		}
	}
	docker, err := r.connectDocker()
	if err != nil {
		if r.inventory.inferenceNodeID == "" || len(r.inventory.modelImages) == 0 && !r.inventory.databasePresent {
			_, _ = fmt.Fprintf(r.stdout, "==> Docker is not reachable (%v); this node recorded no containers, so there is nothing in Docker to remove\n", err)
			return 0, nil
		}
		return installFailureExit(r.stderr, &installer.Failure{Code: "uninstall-docker-unreachable", Expected: true, Message: fmt.Sprintf(
			"Docker is not running or not reachable (%v), so the model containers this inference node started could not be removed. Nothing was removed yet. Start Docker and run the "+r.commandWord()+" again.", err)})
	}
	labels := []string{dcgm.ContainerOwnershipLabel}
	if r.inventory.inferenceNodeID != "" {
		labels = append([]string{containers.LabelInferenceNodeID + "=" + r.inventory.inferenceNodeID}, labels...)
	}
	for _, label := range labels {
		listed, err := docker.ListContainers(ctx, label)
		if err != nil {
			return installFailureExit(r.stderr, &installer.Failure{Code: "uninstall-docker-refused", Expected: true, Message: fmt.Sprintf(
				"Docker refused to list this inference node's containers: %v. Run the "+r.commandWord()+" again once Docker answers.", err)})
		}
		for _, container := range listed {
			id := container.ContainerID
			if id == "" {
				continue
			}
			if err := docker.RemoveContainer(ctx, id, true); err != nil && !isDockerNotFound(err) {
				return installFailureExit(r.stderr, &installer.Failure{Code: "uninstall-container-not-removed", Expected: true, Message: fmt.Sprintf(
					"Docker refused to remove the container %s: %v. Remove it with 'docker rm -f %s', then run the "+r.commandWord()+" again.", shortID(id), err, shortID(id))})
			}
		}
	}
	if r.inventory.inferenceNodeID != "" {
		networks, err := docker.ListNetworks(ctx, containers.LabelInferenceNodeID+"="+r.inventory.inferenceNodeID)
		if err != nil {
			return installFailureExit(r.stderr, &installer.Failure{Code: "uninstall-docker-refused", Expected: true, Message: fmt.Sprintf(
				"Docker refused to list this inference node's networks: %v. Run the "+r.commandWord()+" again once Docker answers.", err)})
		}
		for _, network := range networks {
			id := network.NetworkID
			if id == "" {
				continue
			}
			if err := docker.RemoveNetwork(ctx, id); err != nil {
				return installFailureExit(r.stderr, &installer.Failure{Code: "uninstall-network-not-removed", Expected: true, Message: fmt.Sprintf(
					"Docker refused to remove the network %s: %v. Remove it with 'docker network rm %s', then run the "+r.commandWord()+" again.", shortID(id), err, shortID(id))})
			}
		}
	}
	return 0, nil
}

// recordedEngine is one engine process the node's database records: its pid
// and the start identity read when the pid was recorded (0: not recorded,
// on a platform without /proc).
type recordedEngine struct {
	pid        int
	startTicks int64
}

// engineToSignal decides whether root signals the process group a recorded
// engine pid names, with the start identity read before the ownership check
// so the signal can only reach the process that was checked. When the
// database recorded the engine's start identity, the process holding the pid
// now must have started at that moment: a pid the kernel handed to another
// process after the engine died is not signalled. The ownership checks (the
// service account owns it, it leads its process group, pid 2 or above) hold
// either way, and are all there is for a row without a recorded identity.
func (r *uninstallRun) engineToSignal(engine recordedEngine) (int64, bool, error) {
	identity := r.seams.processIdentity
	if identity == nil {
		identity = processgroup.Identity
	}
	ticks, _ := identity(engine.pid)
	ownerOf := r.seams.processOwner
	if ownerOf == nil {
		ownerOf = processgroup.OwnerOf
	}
	uid, err := r.serviceAccountUID()
	if err != nil {
		return 0, false, err
	}
	signal, err := engineProcessRefusal(engine.pid, uid, ownerOf)
	if err != nil || !signal {
		return ticks, signal, err
	}
	if engine.startTicks != 0 && ticks != engine.startTicks {
		return ticks, false, fmt.Errorf("the process %d started at another moment than the model this node recorded under "+
			"that process id, so it is another process that took the id over and was not signalled", engine.pid)
	}
	return ticks, true, nil
}

// serviceAccountUID is the service account's user id.
func (r *uninstallRun) serviceAccountUID() (uint32, error) {
	lookup := r.seams.serviceAccountUID
	if lookup == nil {
		lookup = lookupServiceAccountUID
	}
	return lookup(r.layout.ServiceAccount)
}

// trustCachedFileSetDirectory checks a cached file set directory the database
// moved away from the default before root removes anything in it.
func (r *uninstallRun) trustCachedFileSetDirectory(directory, defaultDirectory string) error {
	uid, err := r.serviceAccountUID()
	if err != nil {
		return &installer.Failure{Code: "cached-file-set-directory-untrusted", Expected: true, Message: fmt.Sprintf(
			"This inference node's database names %s as its cached file set directory, and its owner could not be "+
				"checked (%v), so nothing was removed and nothing else was changed; %s", directory, err, r.keepWeightsInstead())}
	}
	return trustedCachedFileSetDirectory(directory, defaultDirectory, r.install.Path(directory), uid, r.keepWeightsInstead())
}

// keepWeightsInstead is how to finish when the model weights cannot be
// removed safely: the uninstall keeps them unless asked otherwise, remove-data
// has a flag for it.
func (r *uninstallRun) keepWeightsInstead() string {
	if r.commandWord() == "uninstall" {
		return "run the uninstall again without --remove-data, which keeps the model weights, and remove them by hand."
	}
	return "run the command again with --keep-model-weights and remove the weights by hand."
}

func (r *uninstallRun) connectDocker() (uninstallDocker, error) {
	if r.seams.docker != nil {
		return r.seams.docker()
	}
	// The command runs as root and the proxy is stopped, so it reaches the
	// container engine's own socket directly, skipping the proxy candidate:
	// the engine this node runs on (its configuration), at the socket that
	// engine serves, unless DOCKER_HOST or DOCKER_API_SOCKET_PATH names one.
	engine, _ := r.install.ContainerEngine()
	socket := containers.ResolveSocket(func(name string) string {
		switch name {
		case "CONTAINER_ADMISSION_CONTROL_SOCKET_PATH":
			return ""
		case "DOCKER_API_SOCKET_PATH":
			if value := os.Getenv(name); value != "" {
				return value
			}
			if engine == config.EnginePodman && os.Getenv("DOCKER_HOST") == "" {
				return engine.Socket()
			}
			return ""
		}
		return os.Getenv(name)
	})
	client, err := containers.Dial(socket, 60*time.Second)
	if err != nil {
		return nil, err
	}
	if err := client.Ping(context.Background()); err != nil {
		return nil, err
	}
	return client, nil
}

func isDockerNotFound(err error) bool {
	var notFound *containers.DockerNotFoundError
	return errors.As(err, &notFound)
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// tellControlPlane removes this inference node from the control plane. It
// never stops the uninstall: a machine being taken out of service is not
// held back by a network path, and the summary names the manual step.
func (r *uninstallRun) tellControlPlane(ctx context.Context) leaveOutcome {
	if r.inventory.inferenceNodeID == "" {
		return leaveOutcome{reason: "this machine has no inference node identity, so the control plane has no record of it"}
	}
	leave := r.seams.leave
	if leave == nil {
		leave = leaveControlPlane
	}
	_, _ = fmt.Fprintln(r.stdout, "==> Telling the control plane this inference node is leaving")
	return leave(ctx, r.inventory)
}

// removeModelImages removes every image the node tracked, both references
// each holds. An image still in use by a container that is not this node's
// is kept with Docker's reason, never forced.
func (r *uninstallRun) removeModelImages(ctx context.Context) {
	if len(r.inventory.modelImages) == 0 {
		return
	}
	docker, err := r.connectDocker()
	if err != nil {
		r.kept = append(r.kept, fmt.Sprintf("%d model container image(s): Docker is not reachable (%v)", len(r.inventory.modelImages), err))
		return
	}
	_, _ = fmt.Fprintln(r.stdout, "==> Removing the model container images")
	for _, image := range r.inventory.modelImages {
		for _, reference := range modelimages.HeldReferences(image.ImageReference, image.ExpectedDigest) {
			if err := docker.RemoveImage(ctx, reference); err != nil && !isDockerNotFound(err) {
				r.kept = append(r.kept, fmt.Sprintf("the image %s: %v", reference, err))
			}
		}
	}
}

// removeModelWeights removes the weights. Inside the data directory they
// go with it; in a directory the operator chose, only what the node
// tracked goes, and the directory itself only when that leaves it empty.
// Every removal runs inside the cached file set directory (os.Root): a link
// anywhere below it cannot carry the removal outside, and the directory
// itself must not be a link.
func (r *uninstallRun) removeModelWeights() error {
	if r.weightsInsideDataDirectory() {
		return nil
	}
	if r.inventory.modelWeightsRefusal != nil {
		return r.inventory.modelWeightsRefusal
	}
	_, _ = fmt.Fprintf(r.stdout, "==> Removing the model weights this node downloaded to %s\n", r.inventory.cachedFileSetDirectory)
	rootPath := r.install.Path(r.inventory.cachedFileSetDirectory)
	info, err := os.Lstat(rootPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &installer.Failure{Code: "uninstall-path-not-removed", Expected: true, Message: fmt.Sprintf(
			"could not inspect the cached file set directory %s: %v. Fix the reason and run the "+r.commandWord()+" again.",
			r.inventory.cachedFileSetDirectory, err)}
	}
	if !info.IsDir() {
		return unsafeFileFailure(r.inventory.cachedFileSetDirectory, "not a directory")
	}
	weights, err := os.OpenRoot(rootPath)
	if err != nil {
		return &installer.Failure{Code: "uninstall-path-not-removed", Expected: true, Message: fmt.Sprintf(
			"could not open the cached file set directory %s: %v. Fix the reason and run the "+r.commandWord()+" again.",
			r.inventory.cachedFileSetDirectory, err)}
	}
	defer func() { _ = weights.Close() }()
	for _, directory := range r.inventory.weightDirectories {
		if err := refuseEscapingWeightDirectory(rootPath, directory); err != nil {
			return err
		}
		if err := weights.RemoveAll(directory); err != nil {
			return &installer.Failure{Code: "uninstall-path-not-removed", Expected: true, Message: fmt.Sprintf(
				"could not remove the model weights %s: %v. Fix the reason and run the "+r.commandWord()+" again.",
				filepath.Join(r.inventory.cachedFileSetDirectory, directory), err)}
		}
	}
	// The node's own entries beside the tracked directories: the hidden
	// leftovers of each tracked directory's updates, the content store
	// (every blob names a file only the node wrote), the layout note and
	// the write probe. Nothing else in a directory the operator chose is
	// touched.
	for _, name := range modelweights.NodeEntriesOf(r.inventory.weightDirectories, listNames(weights)) {
		if err := weights.RemoveAll(name); err != nil {
			return &installer.Failure{Code: "uninstall-path-not-removed", Expected: true, Message: fmt.Sprintf(
				"could not remove %s: %v. Fix the reason and run the "+r.commandWord()+" again.",
				filepath.Join(r.inventory.cachedFileSetDirectory, name), err)}
		}
	}
	_ = weights.Remove(".onprem-ai-write-probe")
	for _, provider := range modelweights.Providers() {
		_ = weights.Remove(provider) // only when empty
	}
	if err := os.Remove(rootPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		entries, _ := os.ReadDir(rootPath)
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		sort.Strings(names)
		r.kept = append(r.kept, fmt.Sprintf("%s: it holds files this node did not download (%s)", r.inventory.cachedFileSetDirectory, strings.Join(names, ", ")))
	}
	return nil
}

// listNames lists the names in each provider directory and at the top of
// the cached file set directory, relative to it, read through the os.Root so
// nothing outside it is read.
func listNames(weights *os.Root) []string {
	var names []string
	for _, directory := range append([]string{"."}, modelweights.Providers()...) {
		handle, err := weights.Open(directory)
		if err != nil {
			continue
		}
		entries, _ := handle.ReadDir(-1)
		_ = handle.Close()
		for _, entry := range entries {
			names = append(names, filepath.ToSlash(filepath.Join(directory, entry.Name())))
		}
	}
	return names
}

// refuseEscapingWeightDirectory refuses a tracked directory whose path,
// once its links are resolved, is not inside the cached file set directory.
// One that does not exist has nothing to remove.
func refuseEscapingWeightDirectory(rootPath, relative string) error {
	resolvedRoot, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return fmt.Errorf("could not resolve the cached file set directory %s: %w", rootPath, err)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(rootPath, relative))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not resolve the model weights %s: %w", filepath.Join(rootPath, relative), err)
	}
	if resolved == resolvedRoot || !isWithin(resolved, resolvedRoot) {
		return unsafeFileFailure(filepath.Join(rootPath, relative), "a link to "+resolved+", outside the cached file set directory")
	}
	return nil
}

func (r *uninstallRun) printSummary(removals []installer.Removal, leave leaveOutcome) {
	out := r.stdout
	_, _ = fmt.Fprintln(out, "==> This machine no longer runs an inference node.")
	removed := 0
	for _, removal := range removals {
		if removal.Removed {
			removed++
		}
	}
	_, _ = fmt.Fprintf(out, "    removed: %d path(s), the services, and the models this node ran\n", removed)
	for _, kept := range r.kept {
		_, _ = fmt.Fprintf(out, "    kept:    %s\n", kept)
	}
	switch {
	case leave.removed:
		_, _ = fmt.Fprintf(out, "    The control plane at %s removed it (inference node %s).\n", leave.controlPlaneAddress, r.inventory.inferenceNodeID)
	case r.options.keepData:
		_, _ = fmt.Fprintf(out, "    The control plane keeps inference node %s, shown as not connected: a later install comes back as the same inference node.\n", r.inventory.inferenceNodeID)
		_, _ = fmt.Fprintln(out, "    To remove the kept data and the node's record too: sudo onprem-ai-node uninstall --remove-data")
	case r.inventory.inferenceNodeID == "":
		_, _ = fmt.Fprintf(out, "    The control plane was not told: %s.\n", leave.reason)
	default:
		_, _ = fmt.Fprintf(out, "    The control plane could not be told (%s), so it still lists inference node %s as disconnected. Remove it there: Servers, the node's menu, Remove.\n",
			leave.reason, r.inventory.inferenceNodeID)
	}
}

// directorySizeForPlan is the bytes under path, for the confirmation; an
// unreadable entry counts as zero (the size informs, it decides nothing).
func directorySizeForPlan(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an unreadable entry counts as zero in the plan's size; the removal reports its own failure
		}
		if entry.Type().IsRegular() {
			if info, infoErr := entry.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// humanBytes renders a size the way an operator reads it.
func humanBytes(size int64) string {
	const unit = 1000
	if size < unit {
		return fmt.Sprintf("%d bytes", size)
	}
	value := float64(size)
	for _, suffix := range []string{"kB", "MB", "GB", "TB"} {
		value /= unit
		if value < unit || suffix == "TB" {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%d bytes", size)
}
