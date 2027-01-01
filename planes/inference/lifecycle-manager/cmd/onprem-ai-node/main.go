// Command onprem-ai-node is the inference node's program, the lifecycle
// manager executable: the inference node service (`run`), the commands for
// this machine's inference node (`install`, `doctor`, `error-reports`, ...),
// the version report, and the hidden collector child for error-report
// packages. The control plane's program is onprem-ai-ctl
// (planes/control/ctl); the two share no commands.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/mem"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/bootrecord"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/consolelogfollow"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containerinspect"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containerstats"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/controlplanemachine"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diskuse"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/enginemetrics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/machineroots"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/maintenance"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelstorage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeexclusivity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/publicaddress"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/replicajobs"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/replicaoutput"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// consoleLogDirectoryOf is where the deployment console logs are written,
// one file per deployment run: the replica reconciler writes them and the
// file transfer client uploads a finished one as its console log archive.
// One definition, so the two can never look in different places.
func consoleLogDirectoryOf(inferenceNodeDataDirectory string) string {
	return filepath.Join(inferenceNodeDataDirectory, "console-logs")
}

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version", "--version":
		os.Exit(runCLICommand("onprem-ai-node version", func() (int, error) {
			settings, err := loadCLISettings()
			if err != nil {
				return 1, err
			}
			fmt.Printf("onprem-ai-node, the inference node's program, version %s\n",
				settings.Version)
			return 0, nil
		}))
	case "help", "--help", "-h":
		usage(os.Stdout)
		return
	}
	// The hidden collector-child entry, recognized before any of the
	// node's normal startup: the collector is a re-exec of this binary
	// under `error-reports collect <error_report_id>`, the child
	// loads its own config from the inherited environment, and it is
	// deliberately absent from the usage text — internal machinery the
	// seed starts, not an operator capability.
	if len(os.Args) >= 4 && os.Args[1] == "error-reports" && os.Args[2] == "collect" {
		os.Exit(errorreports.RunCollectorChild(os.Args[3:], collectorChildDependencies()))
	}
	// The hidden service-account step entry: a command that runs as
	// root re-executes this binary under the service account for every
	// write into a tree that account owns (service_account_steps.go).
	// Internal machinery, absent from the usage text.
	if os.Args[1] == installer.InternalStepCommand {
		os.Exit(runInternalStep(os.Args[2:]))
	}
	// A command this program no longer has is refused with the one that
	// replaced it, never run under its old name.
	if refusal := removedCommandRefusal(os.Args[1:]); refusal != "" {
		fmt.Fprintln(os.Stderr, refusal)
		os.Exit(2)
	}
	if os.Args[1] == "error-reports" {
		settings, err := loadCLISettings()
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		// Run with sudo, it reads the database as the account that owns
		// the data directory (see audit-log below).
		if err := dropToDataDirectoryOwner(settings.InferenceNodeDataDirectory); err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		os.Exit(runErrorReportsCommand(settings, os.Args[2:]))
	}
	if os.Args[1] == "audit-log" {
		settings, err := loadCLISettings()
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		// Run with sudo, it reads the database as the account that owns
		// the data directory: opening it writes SQLite's journal files,
		// and nothing in that tree may become root's.
		if err := dropToDataDirectoryOwner(settings.InferenceNodeDataDirectory); err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		os.Exit(runAuditLogCommand(settings, os.Args[2:]))
	}
	if os.Args[1] == "doctor" {
		settings, err := loadCLISettings()
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		// Run with sudo, it opens (and may create) the node's database
		// as the account that owns the data directory.
		if err := dropToDataDirectoryOwner(settings.InferenceNodeDataDirectory); err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		os.Exit(runDoctorCommand(settings, os.Args[2:]))
	}
	if os.Args[1] == "uninstall" {
		settings, err := loadCLISettings()
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		os.Exit(runUninstallCommand(settings, os.Args[2:]))
	}
	// Both answer for the configuration file themselves, so neither needs its
	// settings to load first.
	if os.Args[1] == "config" {
		os.Exit(runConfigCommand(os.Args[2:]))
	}
	if os.Args[1] == "start" {
		os.Exit(runStartCommand(os.Args[2:]))
	}
	if os.Args[1] == "connect" || os.Args[1] == "disconnect" || os.Args[1] == "remove-data" ||
		os.Args[1] == "stop" {
		settings, err := loadCLISettings()
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		switch os.Args[1] {
		case "connect":
			os.Exit(runConnectCommand(settings, os.Args[2:]))
		case "disconnect":
			os.Exit(runDisconnectCommand(settings, os.Args[2:]))
		case "stop":
			os.Exit(runStopCommand(settings, os.Args[2:]))
		default:
			os.Exit(runRemoveDataCommand(settings, os.Args[2:]))
		}
	}
	if os.Args[1] == "maintenance" {
		settings, err := loadCLISettings()
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		// The command only talks to the running service through its
		// socket; run with sudo, it reaches the socket as root.
		os.Exit(runMaintenanceCommand(settings, os.Args[2:]))
	}
	if os.Args[1] == "cached-file-set-dir" {
		settings, err := loadCLISettings()
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		// Run with sudo, it changes the node's database and creates the new
		// directory as the account that owns the data directory, the
		// account the control plane's path of the same change runs as.
		if err := dropToDataDirectoryOwner(settings.InferenceNodeDataDirectory); err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		os.Exit(runCachedFileSetDirCommand(settings, os.Args[2:]))
	}
	if os.Args[1] == "install" {
		// The first install runs before any configuration file exists,
		// so the settings are the defaults plus whatever the environment
		// carries; a reinstall also reads the existing file (a mirror
		// set there is kept). The data directory default is never used
		// here because the layout names the real one.
		settings, err := loadCLISettings()
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
			os.Exit(1)
		}
		os.Exit(runInstallCommand(settings, os.Args[2:]))
	}
	if os.Args[1] != "run" {
		usage(os.Stderr)
		os.Exit(2)
	}
	if refuseRemovedFlags("run", os.Args[2:], runRemovedFlags, os.Stderr) {
		os.Exit(2)
	}
	if err := runNode(os.Args[2:]); errors.Is(err, flag.ErrHelp) {
		return
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
		os.Exit(1)
	}
}

func usage(output *os.File) {
	// Best-effort output: the process is exiting with a usage status
	// regardless, and a write to an already-failing stream has nowhere
	// left to report.
	_, _ = fmt.Fprint(output, `Usage:
  onprem-ai-node install --control-plane-addresses HOST[:PORT][,HOST[:PORT]...] --control-plane-root-certificate-sha256 HEX --join-token TOKEN
                         [--join-token-file PATH] [--release X.Y.Z[-rc.N] [--release-manifest-sha256 DIGEST]] [--software-release-url URL]
                         [--if-installed restart|reinstall|reset] [-y|--yes]
  onprem-ai-node run [--replace-running] [--join-token-file PATH]
  onprem-ai-node connect --control-plane-addresses HOST[:PORT][,HOST[:PORT]...] [--dry-run]
  onprem-ai-node connect --control-plane-root-certificate-sha256 HEX --join-token TOKEN | --join-token-file PATH
                         [--control-plane-addresses HOST[:PORT][,HOST[:PORT]...]] [--remove-data [--reset-identity]] [--dry-run] [-y|--yes]
  onprem-ai-node disconnect [--remove-data [--reset-identity]] [--dry-run] [-y|--yes]
  onprem-ai-node remove-data [--reset-identity] [--keep-model-weights] [--keep-model-images] [--dry-run] [-y|--yes]
  onprem-ai-node config apply
  onprem-ai-node config check [--json]
  onprem-ai-node config show [--json]
  onprem-ai-node stop
  onprem-ai-node start
  onprem-ai-node uninstall [--remove-data] [--dry-run] [-y|--yes] [--json]
  onprem-ai-node doctor [--verify-containers] [--json]
  onprem-ai-node error-reports list [--limit N]
  onprem-ai-node error-reports export ERROR_REPORT_ID [DESTINATION]
  onprem-ai-node audit-log list [--filter-action ACTION] [--revision N] [--since TIME] [--limit N]
  onprem-ai-node cached-file-set-dir get
  onprem-ai-node cached-file-set-dir set PATH
  onprem-ai-node maintenance start [--note TEXT] [--grace-period 3m]
  onprem-ai-node maintenance end
  onprem-ai-node maintenance status
  onprem-ai-node version | --version

'install' is the first install of this machine as an inference node, run as
root by the one-line installer after it has placed a digest-verified copy of
this program. Before it downloads anything it joins the control plane with the
join token and the root certificate fingerprint from the control plane's
Servers, Add Inference Node dialog. --control-plane-addresses names one
control-plane machine or several, comma-separated; before the join, every
address is checked against that root certificate, and an address of a
different control plane stops the install before anything is installed. The
join goes through the first address that passes, and sends the token only to
a control plane that presents that root certificate. It then installs the release,
creates the service account, writes the configuration file and the service
definition, starts the service, and checks the node's health, going back to a
kept previous version when the new one never becomes healthy. A run over a
node that already joined needs no token. Over an installed node it asks what
to do: restart, reinstall or reset; --if-installed answers without asking.
It never updates the node: its control plane does, from the Updates page.

'run' starts the inference node service: the local health and status
endpoints (on the Unix socket diagnostics.sock in the node's data directory,
which only root and the node's service account can open) and the node's
outbound connection to the control plane. One machine runs one inference
node: a start refuses while another inference node process runs and names it;
--replace-running stops that process first. With --join-token-file, a node
that holds no certificate yet joins the control plane at
CONTROL_PLANE_ADDRESSES first (the development launcher uses this).

'connect' joins this installed inference node to a control plane again, as
root, with a new join token from Servers, Add Inference Node: after the
control plane removed it (it comes back as the same inference node, with its
history), or to move it to the control plane at
--control-plane-addresses (one address or several, comma-separated, each
checked against the root certificate first, as 'install' does). It stops the
service, joins, writes the addresses into the configuration file, starts the
service, and waits up to a minute for the connection. With --remove-data it
first tells the current control plane the node is leaving and removes what
'remove-data' removes. When only the control plane's address changed,
--control-plane-addresses alone is enough: no join token, and the node keeps
everything it holds.

'disconnect' removes this inference node from its control plane, as root, and
stops the service. The node's data stays, so a later 'connect' brings it back
as the same inference node; --remove-data also removes what 'remove-data'
removes.

'remove-data' removes everything this inference node holds, as root: its
models, their containers, container images and model weights, and its
database (desired state, audit log, history), error reports, console logs and
caches. The installed software stays, the service stays stopped, and the
control plane keeps listing the node until it is removed there. The node's
identity (its key and certificate) stays unless --reset-identity is set:
started again, the node connects as the same inference node. With
--reset-identity the machine is a freshly installed inference node that has
never joined a control plane. --keep-model-weights is refused when the model
weights are inside the data directory.

'stop' stops everything this inference node runs, as root: the service and the
services beside it, the model containers, the engines started as processes
and the GPU health monitoring container, so the GPUs are free. The node stays
stopped, also after a restart of this machine, until 'start'. 'start' starts
it again.

'config' is for the settings of this inference node, in its config file
/etc/onprem-ai/inference-node/config.env (macOS: /Library/Application
Support/onprem.ai/inference-node.env), as root. 'config apply' checks the file
and restarts the inference node service with it; 'config check' shows what that
would change; 'config show' shows every setting in effect, where it comes from,
and the edits that are not applied yet. 'check' and 'show' change nothing.

'uninstall' removes the inference node's software from this machine, as root:
it stops the services and every model the node runs, and removes the
installed software and its configuration. It keeps the node's data (with its
identity), its model weights and its model container images, and the control
plane keeps the node, shown as not connected: a later install comes back as
the same inference node. --remove-data also removes the data, the model
weights, the model images and the service account, and removes the node from
the control plane; when the control plane cannot be reached, the machine is
still cleaned and the summary names the step to take there. --dry-run shows
what would be removed. To repair instead, run the install command with
--if-installed reinstall.

'doctor' checks this inference node's hardware, Docker, configuration and
connection, and says whether it works as configured; it works when the node
cannot reach the control plane at all. --verify-containers also starts one
throwaway container with the GPUs and checks that they are visible inside it;
it pulls the small pinned verification image when Docker does not hold it.

'error-reports' lists and exports the error reports this inference node wrote;
they also reach the control plane automatically, and their packages stay here
until an operator retrieves one.

'audit-log' reads this inference node's audit log: every change and decision
the node made, which desired-state revision caused it, and its outcome, newest
first. The records stay on this inference node: the control plane does not
show them.

'cached-file-set-dir' gets or changes where this inference node keeps its
cached file sets: model weights and benchmark files. 'set' never moves or
deletes them: it refuses while the current directory holds any or a download
is queued or running, and runs only while the inference node service is
stopped. With the node running, change it
in the control plane: Servers, the node, Config.

'maintenance' stops this inference node taking work and ends that again.
'start' pauses its model downloads now, starts no new model or job, and lets
running models serve and running jobs finish until the grace period ends
(--grace-period, default 3m); then it stops them. The models stay deployed,
and 'end' starts them again and continues the downloads; a job stopped by
maintenance is not run again. Maintenance stays across restarts. The control
plane shows the same maintenance under Servers and can end it too.

Commands that act on a control plane through its admin API (signing in,
pushing and pulling catalogs) are in the control plane's program, onprem-ai-ctl.
`)
}

// runRemovedFlags are the flags run no longer takes.
var runRemovedFlags = removedFlags{
	"host":                     replacedByDiagnosticsSocket,
	"port":                     replacedByDiagnosticsSocket,
	"node-diagnostics-address": replacedByDiagnosticsSocket,
	"takeover":                 "use --replace-running",
}

// runNode starts the inference node service and returns when it stops.
func runNode(args []string) error {
	// First of all, before anything that can fail: a release an update switched
	// to that keeps crashing goes back to the previous one.
	if err := rollBackCrashingRelease(updater.DefaultInstallRoot()); err != nil {
		return err
	}
	settings, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	// The boot record: the evidence a dying startup leaves behind. It
	// begins the moment the settings exist, stamped with this process's
	// declared version, and every later startup milestone appends its
	// result -- so the pending-switch watch of a surviving version can
	// read, from the previous record, why a rolled-back release failed,
	// including the finding that it never wrote a record at all. A record
	// that cannot be written never blocks a startup.
	// The data directory is checked before anything is written there: a
	// node that cannot write it cannot run, and the reason names the path,
	// its owner and mode, and the fix.
	if err := checkDataDirectory(settings); err != nil {
		return err
	}
	boot := bootrecord.Begin(settings.InferenceNodeDataDirectory, settings.Version)
	boot.StepOK("configuration-loaded")
	flags := flag.NewFlagSet("onprem-ai-node run", flag.ContinueOnError)
	replaceRunningFlag := flags.Bool("replace-running", false,
		"stop another inference node process running on this machine (gracefully, then forcibly), "+
			"then start this one. A node installed as a service under another user is not stopped: "+
			"the error names the stop command")
	// A node that has not joined a control plane yet joins before it runs,
	// with the same join token file `onprem-ai-node install` takes: the launcher of a
	// node that has no installer (a development checkout) hands it over.
	joinTokenFileFlag := flags.String("join-token-file", "",
		"join the control plane at CONTROL_PLANE_ADDRESSES first when this node holds no certificate yet; "+
			"a node that already joined leaves the file in place. Otherwise: "+joinTokenFileUsage)
	if err := flags.Parse(args); err != nil {
		return err
	}
	diagnosticsSocket := diagnostics.SocketPath(settings.InferenceNodeDataDirectory)
	if err := joinBeforeRunning(settings, *joinTokenFileFlag); err != nil {
		return err
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	// The three rings live for the life of the process, and the log ring is
	// installed over the node's own stderr sink before anything else runs:
	// every line this node logs from here on is in the ring an error report
	// package copies.
	processStartedAt := time.Now()
	rings, logger, sink := installErrorReportRings()

	// The error-report composition root — the writer over the durable rows
	// and the event outbox, the collector launcher bound as its one
	// collector start, the file-transfer client, the compute-device process
	// command handler, and the teardown that unbinds them. Built in stages,
	// and its teardown is deferred here so a start that fails partway still
	// uninstalls the ring and clears the writer.
	wiring := newErrorReportWiring(settings, logger, sink, rings)
	defer wiring.shutdown()

	// One machine runs one inference node. The check runs before anything
	// this node owns exists and names another node process completely —
	// pid, user, start time, and the systemd unit when one owns it.
	// --replace-running stops a detected node process first, refusing with
	// the exact stop command for a process it may not stop. A health and
	// status socket file a crashed node left is removed; a socket or the
	// metrics relay's port held by a process it did not identify is
	// refused and never killed.
	if err := nodeexclusivity.Ensure(ctx, nodeexclusivity.Options{
		Takeover:          *replaceRunningFlag,
		DiagnosticsSocket: diagnosticsSocket,
		Endpoints: []nodeexclusivity.LoopbackEndpoint{
			{Host: telemetry.MetricsRelayListenHost, Port: telemetry.MetricsRelayListenPort},
		},
		Logger: logger,
	}); err != nil {
		return err
	}

	started := []any{
		"version", settings.Version,
		"data_directory", settings.InferenceNodeDataDirectory,
		"database_path", settings.InferenceNodeDatabasePath,
	}
	// The exact build: the release candidate this program was built as. A
	// build that is not a release candidate has none, and the line names none.
	if version.ReleaseCandidateVersion != "" {
		started = append(started, "release_candidate_version", version.ReleaseCandidateVersion)
	}
	logger.Info("starting the inference node service", started...)
	for _, conflict := range config.EarlierNameConflicts(os.Getenv) {
		logger.Warn("a setting has two values, under its earlier and its current name", "conflict", conflict,
			"fix", "correct the config file, then run "+operatormessage.ConfigApplyCommand)
	}
	// Every outbound TLS connection trusts the folder as this process read
	// it: a refused file is named once here, with its reason.
	machineroots.Machine().Log(logger)

	// The survivor's restore-on-failure: this process took over from a
	// release that failed (its watch rolled back, it kept crashing, or the
	// symlink was set back by hand). A database that release migrated is
	// restored to the state before the migration, before anything opens it:
	// this release does not know the newer schema.
	restoredFromFailedRelease := ""
	restoreFailure := ""
	if installRoot := updater.DefaultInstallRoot(); installRoot != "" && !settings.DevelopmentCheckout {
		failed, restored, restoreErr := restoreAfterFailedRelease(ctx, installRoot, settings.InferenceNodeDatabasePath)
		if restored {
			boot.StepOK("database-restore")
			restoredFromFailedRelease = failed
		}
		if restoreErr != nil {
			boot.StepError("database-restore", restoreErr)
			restoreFailure = "the pre-migration database restore failed: " + restoreErr.Error()
		}
	}

	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		boot.StepError("state-store-open", err)
		return err
	}
	boot.StepOK("state-store-open")
	// Each migration step reports to the boot record as it runs, so a
	// startup that dies mid-migration leaves its evidence on disk.
	store.ObserveMigrations(func(step string, err error) {
		if err != nil {
			boot.StepError("migration-"+step, err)
			return
		}
		boot.StepOK("migration-" + step)
	})
	defer func() {
		if closeError := store.Close(); closeError != nil {
			logger.Error("could not close the inference-node database cleanly", "error", closeError.Error())
		}
	}()

	inferenceNodeID, err := store.Initialize(
		ctx, settings.ConfiguredInferenceNodeID, settings.ControlPlaneAddresses)
	if err != nil {
		return err
	}
	logger.Info("initialized the inference node identity", "inference_node_id", inferenceNodeID)

	// A failed restoration is an unexpected failure and reports with its
	// complete reason; a successful one records its ledger row once the
	// recorder exists (the composition below).
	if restoreFailure != "" {
		errorreports.RecordUnexpectedException(ctx, errors.New(restoreFailure), errorreports.Site{
			Domain:    errorreports.DomainInferenceNodes,
			Operation: "software update rollback",
		})
	}

	// The persisted desired state is in force before the first connection, so
	// the node reports the revision it remembers and a restarted control plane
	// knows what this node last accepted. The replay also re-applies the
	// workloads it describes: metrics forwarding, model weights, model
	// images, and replicas resume without the control plane.
	var initialDesiredStateRevision uint64
	persistedDesiredState, err := store.LoadDesiredState(ctx)
	if err != nil {
		return err
	}
	if persistedDesiredState != nil {
		initialDesiredStateRevision = persistedDesiredState.GetDesiredStateRevision()
		logger.Info("replaying the persisted desired state",
			"desired_state_revision", initialDesiredStateRevision,
		)
	}

	outbox := nodeevents.New(store, inferenceNodeID, logger)

	// The node's audit ledger recorder (docs/architecture/audit-log.md, "The inference node's audit log"): one
	// recorder over the same state store every state change writes through,
	// so each wiring site's ledger row joins that change's own transaction.
	// Created early so every wiring that records -- the software update's
	// consumer included -- receives the one recorder.
	auditRecorder := audit.NewRecorder(store)

	// A restoration this startup performed records itself in the ledger:
	// the failed release and the snapshot directory it restored from. A
	// row that cannot be written is logged with its complete reason, never
	// swallowed -- the restoration is never silent either way.
	if restoredFromFailedRelease != "" {
		if err := auditRecorder.RecordSoftwareUpdateRestored(
			ctx, restoredFromFailedRelease, "state-backups"); err != nil {
			logger.Error("could not record the state restoration in the audit log",
				"failed_release", restoredFromFailedRelease, "error", err.Error())
		}
	}

	// The software update's control-plane path (the plan's task 5): the same
	// executor the CLI command drives, resolving the desired-state pin. The
	// restart is a SIGTERM to this process — the signal context above runs
	// the same graceful shutdown a manual stop runs, and the service manager
	// (Restart=always) starts the node again from the new version through
	// the current symlink. A development checkout -- told so explicitly by
	// the development launcher, never inferred -- has no update path:
	// nothing starts it again after the switch, so it refuses every pin
	// with its reason. Without an install root there is no update path
	// either, and the pin is then ignored with a log line.
	updateInstallRoot := settings.LifecycleManagerInstallRoot
	if updateInstallRoot == "" && !settings.DevelopmentCheckout {
		updateInstallRoot = updater.DefaultInstallRoot()
	}
	if settings.DevelopmentCheckout {
		updateInstallRoot = ""
	}
	// The node's identity is what it runs from -- resolved once, early,
	// because both the update consumer and the hello's capabilities report
	// it: an installed node names its release directory, a development
	// tree keeps its stamped identity and reports the development
	// installation state.
	// One software update notice onto the node's durable event stream: the
	// update's progress, and a development checkout's refusal.
	emitSoftwareUpdateNotice := func(ctx context.Context, revision uint64, phase, message string) error {
		occurredAt := time.Now().UTC()
		nodeEvent := &platformv1.NodeEvent{
			EventId:               uuid.NewString(),
			ObservedStateRevision: revision,
			OccurredAt:            timestamppb.New(occurredAt),
			Payload: &platformv1.NodeEvent_SoftwareUpdate{
				SoftwareUpdate: &platformv1.SoftwareUpdateNotice{Phase: phase, Message: message},
			},
		}
		if _, err := outbox.Append(ctx, nodeEvent, nodeevents.PayloadKindSoftwareUpdate, occurredAt); err != nil {
			logger.WarnContext(ctx, "could not record a software update notice",
				"phase", phase, "error", err.Error())
			return err
		}
		return nil
	}
	activeRelease := version.ReleaseVersion{}
	var updateConsumer *updater.Consumer
	switch {
	case updateInstallRoot != "":
		updateExecutor := &updater.Executor{
			OutboundProxy:      settings.OutboundProxy,
			SoftwareReleaseURL: settings.SoftwareReleaseURL,
			InstallRoot:        updateInstallRoot,
			CacheDirectory:     settings.InferenceNodeCacheDirectory,
			Target:             updater.RuntimeTarget(),
		}
		// The node's identity is what it runs from: the release directory
		// the current symlink names. An installed binary reports its exact
		// release (3.1.0-rc.3), never only the number baked in at build
		// time — two candidates of one release are different releases to
		// every comparison that matters (the pin's satisfaction, the hello
		// the control plane reconciles, the pending-switch watch). A
		// development tree has no install, so it keeps the compiled or
		// stamped identity.
		if active, err := updateExecutor.CurrentVersion(); err == nil && !active.IsZero() {
			activeRelease = active
			settings.Version = active.Exact()
		} else if err != nil {
			logger.Warn("could not resolve the active installed release; the node reports its compiled identity",
				"error", err.Error())
		}
		updateConsumer = &updater.Consumer{
			Executor:      updateExecutor,
			DataDirectory: settings.InferenceNodeDataDirectory,
			Recorder:      auditRecorder,
			// Ledger rows that cannot be written are reported here, never
			// swallowed: an update lifecycle absent from the audit ledger
			// is a defect this node's operator must be able to see.
			Logger:         logger,
			RunningVersion: activeRelease,
			// The surviving reader's report seam: after a rollback, the
			// watch reads the failed release's boot record and the finding
			// becomes an error report through the process-wide writer.
			ReportUnexpected: func(err error) {
				errorreports.RecordUnexpectedException(context.Background(), err, errorreports.Site{
					Domain:    errorreports.DomainInferenceNodes,
					Operation: "software update rollback",
				})
			},
			// The control plane acknowledges a notice when it stored it: no
			// software update notice waiting means it holds the rollback.
			SoftwareUpdateNoticesStored: func(ctx context.Context) (bool, error) {
				states, err := outbox.DeliveryState(ctx)
				if err != nil {
					return false, err
				}
				for _, deliveryState := range states {
					if deliveryState.PayloadKind == nodeevents.PayloadKindSoftwareUpdate {
						return deliveryState.Undelivered == 0, nil
					}
				}
				return true, nil
			},
			// A failure no operator action fixes is reported here, so the
			// update's notice names the report.
			ReportUpdateFailure: func(err error) string {
				logger.Error("the software update failed unexpectedly",
					"error_code", "software-update-failed", "error", err.Error())
				return errorreports.RecordUnexpectedException(ctx, err, errorreports.Site{
					Domain:    errorreports.DomainInferenceNodes,
					Operation: "software update",
				})
			},
			// The programs that run as root are asked of the machine's root
			// updater before a switch; a layout with none (macOS) asks nothing.
			RootPrograms: rootProgramsUpdate(),
			EmitNotice:   emitSoftwareUpdateNotice,
			Restart: func(reason string) {
				logger.Info("restarting for a software update", "reason", reason)
				terminateSelfForRestart(logger)
				exitWhenTheStopHangs(logger, restartStopLimit, os.Exit)
			},
		}
		// The pending-switch watch starts once the node's maintenance is
		// applied (below, after Resume): it ends a software update's
		// maintenance when it settles.
	case settings.DevelopmentCheckout:
		logger.Info("this inference node runs as a development checkout (INFERENCE_NODE_DEVELOPMENT_CHECKOUT=1): " +
			"it refuses software updates and restarts from the control plane, because nothing would start it again")
	default:
		logger.Warn("no install root for the software update path; desired-state release pins are ignored",
			"hint", "run from an installed binary or set LIFECYCLE_MANAGER_INSTALL_ROOT")
	}

	// The error-report composition over the identity, the durable state and
	// the outbox: the writer installed process-wide, the transfer client,
	// and the compute-device command handler. The desired state in force is
	// seeded from the persisted state — the settings source reads it, never
	// the database — and then the startup bookkeeping runs, guarded and in
	// order: sweep what a previous run left staged, mark the reports it
	// left half-written PARTIAL, report its unclean shutdown, write this
	// run's marker.
	// The one deployment plan store: plan files are fetched into it, and
	// the plans it holds are reported in every snapshot.
	deploymentPlans := deploymentplans.NewStore(settings.InferenceNodeDataDirectory)
	wiring.bindState(store, outbox, inferenceNodeID, auditRecorder, deploymentPlans)
	wiring.setDesiredState(persistedDesiredState)
	wiring.startBookkeeping(ctx)
	// The other directories this node writes, checked once the error report
	// writer exists: every finding is an expected-class report, and the
	// reason a software update cannot run (sent in the hello below).
	directories := checkNodeDirectories(settings, updateInstallRoot)
	directories.report(ctx, logger)

	// Hardware detection and discovery run before the first connection, so
	// the very first snapshot already carries an accurate inventory and the
	// first NodeHello already carries the full provider detections; the
	// registry is handed to the collector so hardware is never probed twice.
	// The platform gate inside hardwareProviders instantiates only the
	// providers this node's platform can host. The NVIDIA provider is
	// constructed once beside the registry because the replica loop's
	// per-PID GPU seam samples through the same instance the registry
	// probes — one probe, one NVML session, both callers.
	nvidiaProvider, hardwareProviders := hardwareProviders(settings)
	registry := hardware.NewRegistry(store.ResolveComputeDeviceIdentities, logger,
		hardwareProviders...)
	devices, discoveryError := registry.Initialize(ctx)
	if discoveryError != nil {
		// A node that refuses to start over a hardware-discovery fault cannot
		// be diagnosed from the control plane at all; start with no devices
		// and let the snapshot say so.
		logger.Error("Hardware discovery failed before the first connection; starting with no compute devices",
			"error", discoveryError.Error())
	} else {
		logger.Info("discovered compute devices", "count", len(devices))
	}

	var hardwareDisplayName *string
	if settings.HardwareDisplayName != "" {
		hardwareDisplayName = &settings.HardwareDisplayName
	}
	nodeInventory := hardware.CollectNodeHardwareInventory(devices, hardwareDisplayName, settings.MachineIdentityFilePath)
	inventoryJSON, err := hardware.MarshalInventoryJSON(nodeInventory)
	if err != nil {
		return err
	}
	if err := store.StoreHardwareInventory(ctx, nodeInventory.SchemaVersion, inventoryJSON, nodeInventory.ObservedAt); err != nil {
		logger.Error("could not persist the hardware inventory; the node continues without it",
			"error", err.Error())
	}

	collector := telemetry.NewCollector(registry)
	metrics := telemetry.NewMetrics(inferenceNodeID)
	metrics.SetProcessStartedAt(processStartedAt)
	metrics.SetLogRecords(rings.Log.RecordsByLevel)
	metrics.SetEventStreamStates(func() ([]telemetry.EventStreamState, error) {
		return eventStreamStates(context.Background(), outbox)
	})
	metrics.SetRenderFailureReporter(func(err error) {
		logger.Warn("left a family out of this inference node's metrics", "error", err.Error())
	})

	// vmagent forwards this node's metrics to VictoriaMetrics when the desired
	// state says so, to the control-plane machine the management stream is
	// connected to: it writes to the metrics relay on loopback, which carries
	// each write over the inference node transport with the node's
	// certificate. The pinned binary comes from the packaged location.
	metricsRelay := telemetry.NewMetricsRelay(nodeidentity.In(settings.InferenceNodeDataDirectory), logger)
	go func() {
		if err := telemetry.RunMetricsRelay(ctx, metricsRelay); err != nil {
			logger.Error("the metrics relay stopped; this inference node's metrics are not forwarded", "error", err.Error())
		}
	}()
	vmagent, vmagentError := telemetry.NewVmagentReconciler(
		settings.InferenceNodeDataDirectory, diagnosticsSocket, metricsRelay,
		func() string { return settings.VmagentExecutablePath }, nil, nil)
	if vmagentError != nil {
		return vmagentError
	}
	vmagent.SetOutboundProxy(settings.OutboundProxy)
	defer func() { _ = vmagent.Close(context.Background()) }()

	// The model-storage request channel: one channel shared by the download
	// engine (which asks for file listings and signed URLs) and the
	// management client (which carries those requests on the node's
	// connection to the control plane). The channel is created here and
	// attached to the client below, after the client exists. Its timeout is
	// the REQUEST timeout — 30s per model-storage round trip
	// (ModelStorageRequestTimeoutSeconds) — not the 60s HTTP timeout that
	// bounds the direct signed-URL reads, which the download stack builds
	// its own client for (the two-value policy).
	modelStorageChannel := modelstorage.NewChannel(nil, time.Duration(settings.ModelStorageRequestTimeoutSeconds*float64(time.Second)))

	// The model-weight reconciler: turns DesiredState.model_weights into
	// directories under the model-weights root through the durable download
	// queue. Its Initialize runs before the management client replays the
	// persisted desired state, so downloads resume without the control plane.
	// The cached file set directory: the operator's persisted choice, or the
	// default under the data directory. One Location is shared by every
	// component that builds a path under it, so a change reaches them all.
	// A node updated from a release before 5.6.0 keeps its files in
	// <data directory>/model-weights: the default directory is renamed once,
	// before anything reads it. An operator's own choice is not touched.
	adoption, err := modelweights.AdoptEarlierDefaultDirectory(settings.InferenceNodeDataDirectory)
	if err != nil {
		return err
	}
	switch adoption {
	case modelweights.EarlierDefaultRenamed:
		logger.Info("renamed the model weights directory to the cached file set directory",
			"from", modelweights.EarlierDefaultDirectory(settings.InferenceNodeDataDirectory),
			"to", modelweights.DefaultDirectory(settings.InferenceNodeDataDirectory))
	case modelweights.EarlierDefaultMountPoint:
		// A disk mounted at the earlier default stays where it is: it becomes
		// the operator's chosen directory, unless one is chosen already.
		chosen, err := store.CachedFileSetDirectory(ctx)
		if err != nil {
			return err
		}
		if chosen == "" {
			earlier := modelweights.EarlierDefaultDirectory(settings.InferenceNodeDataDirectory)
			if err := store.SetCachedFileSetDirectory(ctx, earlier, nil); err != nil {
				return err
			}
			logger.Info("kept the mounted model weights directory as the cached file set directory", "directory", earlier)
		}
	case modelweights.EarlierDefaultNotFound:
	}
	cachedFileSetDirectory, err := resolveCachedFileSetDirectory(ctx, store, settings)
	if err != nil {
		return err
	}
	logger.Info("resolved the cached file set directory", "cached_file_set_directory", cachedFileSetDirectory)
	modelWeightsLocation := modelweights.NewLocation(cachedFileSetDirectory)
	modelWeightReconciler := modelweights.NewReconciler(modelWeightsLocation, store, logger)
	if err := modelWeightReconciler.Initialize(ctx); err != nil {
		logger.Error("could not initialize the cached file set directory; downloads wait for the next reconcile",
			"error", err.Error())
	}
	// The deployment console logs' directory: one file per deployment run,
	// named by the replica and the stream id — the console log archive's
	// source on the node and the local CLI's copy. A directory that cannot
	// be created is logged and disables the streams (each producer's own
	// open would fail anyway); the deployments themselves are untouched,
	// exactly as the design promises a missing stream never does.
	consoleLogsDirectory := consoleLogDirectoryOf(settings.InferenceNodeDataDirectory)
	if err := os.MkdirAll(consoleLogsDirectory, 0o750); err != nil {
		logger.Error("could not create the console log directory; deployments run without console log streams",
			"directory", consoleLogsDirectory, "error", err.Error())
		consoleLogsDirectory = ""
	}
	// The download queue opens lazily: on the first desired state whose
	// model storage signing policy is
	// complete, and reopened when a later revision changes it. The factory
	// binds the durable queue, the manager, and the provider client over
	// the channel above; the workers start with the queue.
	installModelWeightsDownloadQueue(modelWeightReconciler,
		modelStorageChannel, settings, logger, downloadStackOptions{}, auditRecorder)

	// The Docker runtime probe: decides whether this node can run containers.
	// A failed probe is not fatal by itself — under the default
	// EXECUTION_CLASS=auto the node starts in the direct-process class and
	// reports exactly why (a pinned container class is refused just below).
	// The probe dials the socket its own discovery resolved, with the probe
	// timeout.
	dockerProbeTimeout := time.Duration(settings.DockerProbeTimeoutSeconds * float64(time.Second))
	dockerProbe := containers.Probe(
		func(socketPath string) (containers.DockerClient, error) {
			return containers.Dial(socketPath, dockerProbeTimeout)
		},
		devices,
		containers.ProbeSettings{
			Getenv:                  os.Getenv,
			DockerAPIMinimumVersion: settings.DockerAPIMinimumVersion,
		},
	)
	// EXECUTION_CLASS combines with the probe's verdict in exactly one place
	// (containers.DeclaredExecutionClass): "auto" defers to the probe, a
	// direct-process pin is always legal (every host can run a supervised
	// process), and a container pin the probe did not reach refuses startup
	// with the probe's own reason — the node never silently runs a pinned
	// class in another class.
	if err := containers.ContainerClassPinRefusal(dockerProbe, settings.ExecutionClassOverride); err != nil {
		return err
	}
	declaredExecutionClass := containers.DeclaredExecutionClass(&dockerProbe, settings.ExecutionClassOverride)
	if declaredExecutionClass == containers.ExecutionClassContainer {
		logger.Info("the Docker runtime probe passed; this node runs container replicas",
			"docker_api_version", dockerProbe.DockerAPIVersion,
			"docker_server_version", dockerProbe.DockerServerVersion,
			"execution_class_override", settings.ExecutionClassOverride)
	} else {
		logger.Info("this node runs direct-process replicas",
			"probe_reason", dockerProbe.ReasonCode, "probe_message", dockerProbe.Message,
			"execution_class_override", settings.ExecutionClassOverride)
	}
	// The DCGM health monitoring container, started conditionally on the
	// detection chain's own verdicts — the NVIDIA driver gate and the
	// container gate both passed — which is the proposal's rule, not the
	// declared execution class: an operator who pinned direct-process on a
	// Docker-capable host still gets hardware health monitoring. It dials
	// its own Docker client over the same socket resolution every other
	// Docker consumer here uses, and it is stopped before that client
	// closes (the deferred calls run last-registered-first). It writes the
	// exporter's counters file — the image's default counter set plus the
	// NVLink error counters — into the node's data directory and points the
	// exporter container at it. A start failure is logged with the
	// manager's complete operator-facing reason and the node continues:
	// health monitoring is the non-blocking capability, never a reason a
	// node refuses to serve.
	var dcgmHealthManager *dcgm.Manager
	// gpuHealthMonitoringStatus is the state every snapshot reports to the
	// control plane: running, not applicable, or failed with the complete
	// reason and the error report the failure wrote. Its absence on a node
	// that should run it reads exactly like a node that does not collect
	// GPU health metrics by design, so the state is a fact of its own:
	// the Servers page shows it and the GpuHealthMonitoringDown
	// alert fires on the failed one.
	gpuHealthMonitoringStatus := &platformv1.GpuHealthMonitoringStatus{
		State: platformv1.GpuHealthMonitoringStatus_NOT_APPLICABLE,
	}
	// dcgmHealthRunning says the exporter container's Start succeeded. Only
	// a running exporter may feed the metrics exposition's DCGM families:
	// their presence in the exposition is the "collected on this node"
	// signal, so a start that failed leaves them absent rather than present
	// and never answering.
	var dcgmHealthRunning bool
	if nvidiaDetection, probed := registry.DetectionOf("nvidia"); probed && dcgm.ShouldRun(nvidiaDetection) {
		recordStartFailure := func(reason string) {
			gpuHealthMonitoringStatus.State = platformv1.GpuHealthMonitoringStatus_FAILED
			gpuHealthMonitoringStatus.FailureReason = reason
			reportID := errorreports.RecordGpuHealthMonitoringFailure(ctx, errorreports.GpuHealthMonitoringFailure{
				Message: reason,
				Context: map[string]string{
					"exporter_image": dcgm.ExporterImageOrDefault(settings.DcgmExporterImage),
				},
			})
			gpuHealthMonitoringStatus.ErrorReportId = reportID
			logger.Error("the DCGM health monitoring container could not start",
				"error", reason, "error_report_id", reportID)
		}
		dcgmClient, dialError := containers.Dial(containers.ResolveSocket(os.Getenv), containers.DockerCallTimeout)
		if dialError != nil {
			recordStartFailure(fmt.Sprintf(
				"the Docker client could not be opened, so the GPU health monitoring container could not "+
					"start: %v; hardware health monitoring stays off on this node and inference is "+
					"unaffected: check that Docker is installed and reachable on this host and restart "+
					"this node to retry", dialError))
		} else {
			defer dcgmClient.Close()
			dcgmHealthManager = dcgm.NewManager(dcgm.ManagerDependencies{
				Client:         dcgmClient,
				Devices:        devices,
				ImageReference: dcgm.ExporterImageOrDefault(settings.DcgmExporterImage),
				ScrapeInterval: time.Duration(settings.DcgmScrapeIntervalSeconds * float64(time.Second)),
				ScrapeTimeout:  time.Duration(settings.DcgmScrapeTimeoutSeconds * float64(time.Second)),
				Recorder:       auditRecorder,
				DataDirectory:  settings.InferenceNodeDataDirectory,
			}, logger)
			defer func() {
				if err := dcgmHealthManager.Stop(context.Background()); err != nil {
					logger.Error("stopping the DCGM health monitoring container failed",
						"error", err.Error())
				}
			}()
			if err := dcgmHealthManager.Start(ctx); err != nil {
				recordStartFailure(err.Error())
			} else {
				dcgmHealthRunning = true
				gpuHealthMonitoringStatus.State = platformv1.GpuHealthMonitoringStatus_RUNNING
			}
		}
	}

	// The capabilities this node registers in every NodeHello:
	// BuildNodeCapabilities is the arbiter — the class
	// declaredExecutionClass just decided, "docker" with the
	// daemon's own server version when container, the probe's honest error
	// only when it genuinely failed, and nothing fabricated for a deliberate
	// direct-process pin — plus this node's full provider detections (the
	// ProviderDetection messages of docs/architecture/hardware-detection.md), built
	// once here from the registry's own detection pass and injected into the
	// management client below, so the registration can never disagree with
	// the hardware wiring this same detection gated, plus the engine
	// presence detections — one check per direct-process engine this node
	// can start, through the adapters' own Discover (the same probe a
	// replica launch runs), so the panel's engine report and a launch read
	// one answer.
	engineDetections := engines.DetectEngines(ctx)
	for _, detection := range engineDetections {
		switch detection.Status {
		case engines.EngineDetectionStatusNotDetected:
			logger.Info("Inference engine is not installed",
				"engine", detection.EngineName, "detail", detection.Reason)
		case engines.EngineDetectionStatusUnspecified:
			logger.Warn("The inference-engine presence check did not complete",
				"engine", detection.EngineName, "detail", detection.Reason)
		}
	}
	nodeCapabilities := managementstream.BuildNodeCapabilities(
		settings.InferenceNodeDisplayName, &dockerProbe, settings.ExecutionClassOverride,
		registry.Detections(), engineDetections)
	// The installation state the panel badges: the development launcher's
	// explicit setting, the same one that refuses updates and restarts --
	// never inferred, so an installed node never reads as a development
	// checkout.
	if settings.DevelopmentCheckout {
		nodeCapabilities.Installation = "development"
	} else {
		nodeCapabilities.Installation = "installed"
	}
	nodeCapabilities.SoftwareUpdateUnavailableReason = directories.softwareUpdateUnavailableReason()

	// The real Docker Engine API client: the model-image reconciler and the
	// container executor share one client over the same resolved socket.
	// The executor exists only on a container inference node — the declared
	// execution class (probe plus pin) decides — while the IMAGE LOOP is
	// built on every node: on a container node it pulls through the real
	// client as background tasks with live progress, and on a direct-process
	// node it makes no Docker call at all and reports every desired image as
	// model-images-unsupported-on-direct-process-node.
	var engineClient *containers.EngineClient
	var modelImageReconciler *modelimages.Reconciler
	if declaredExecutionClass == containers.ExecutionClassContainer {
		client, dialError := containers.Dial(containers.ResolveSocket(os.Getenv), containers.DockerCallTimeout)
		if dialError != nil {
			logger.Error("could not open the Docker Engine API client; this node falls back to direct-process replicas",
				"error", dialError.Error())
			modelImageReconciler = modelimages.NewDirectProcessReconciler(
				modelimages.NewStoreAdapter(store), logger)
		} else {
			engineClient = client
			defer engineClient.Close()
			modelImageReconciler = modelimages.NewReconciler(
				modelimages.NewEngineClientAdapter(client), modelimages.NewStoreAdapter(store), logger)
			// The reconciler's pulls are background tasks: they are stopped
			// before the Docker client they stream through is closed.
			defer modelImageReconciler.Close()
			logger.Info("the Docker Engine API client is attached", "socket_path", client.SocketPath())
		}
	} else {
		modelImageReconciler = modelimages.NewDirectProcessReconciler(
			modelimages.NewStoreAdapter(store), logger)
	}

	// The inference-service-replica reconciler: turns desired replicas into
	// running engines (direct-process or container). Everything it depends
	// on is constructed here, once, as one literal — the reconciler has no
	// setters, so a seam that exists is a seam that is wired, in this one
	// place, before anything serves. Its Initialize adopts replicas that
	// survived a lifecycle-manager restart; the audit recorder rides in the
	// construction (which precedes Initialize by definition), because the
	// adoption sweep writes its node.adopted ledger rows as it adopts. When
	// the declared execution class is container, container replicas run
	// through the real executor, which reads the image reconciler's pinned
	// references at every launch; a direct-process node attaches no
	// executor and refuses container specs with the direct-process node
	// reason.
	//
	// The management client is assigned further below; the event-sink and
	// transition-recorder closures capture it here and read it lazily, nil
	// until it exists — the guards they already carry.
	var client *managementstream.Client
	var containerExecutor reconciliation.ContainerRuntimeExecutor
	// The reader group's id, read once: every replica and job container gets
	// it, so it reads the files the node mounts whatever user its image runs as.
	readerGroupID, err := containerReaderGroupID(logger)
	if err != nil {
		return err
	}
	if engineClient != nil {
		virtualMemory, memoryError := mem.VirtualMemory()
		if memoryError != nil {
			return fmt.Errorf("could not read this inference node's total memory for container planning: %w", memoryError)
		}
		containerExecutor = reconciliation.NewContainerExecutorAdapter(
			containers.NewExecutor(engineClient),
			devices,
			inferenceNodeID,
			modelWeightsLocation.Root,
			int64(virtualMemory.Total), //nolint:gosec // the host's total physical memory in bytes from the node's own telemetry; no host approaches int64 bytes
			readerGroupID,
			modelImageReconciler.PinnedReferences,
			logger,
		)
	}
	// The readiness source caches the model-weights and model-images
	// observations for one progress interval.
	readinessSource := &artifactReadinessSource{
		modelWeights: modelWeightReconciler,
		modelImages:  modelImageReconciler,
		interval:     time.Duration(settings.TransferProgressIntervalSeconds * float64(time.Second)),
		logger:       logger,
	}
	// The replica events go into the durable outbox, stamped with the
	// applied desired-state revision the node currently reports.
	replicaEventSink := &replicaEventSink{
		outbox: outbox,
		appliedRevision: func() uint64 {
			if client == nil {
				return 0
			}
			return client.Status().DesiredStateRevision
		},
		logger: logger,
	}
	// The audit-ledger dual-write seam: one replica phase transition, one
	// outbox event, one ledger row, one transaction.
	transitionRecorder := &phaseTransitionRecorder{
		outbox:        outbox,
		auditRecorder: auditRecorder,
		appliedRevision: func() uint64 {
			if client == nil {
				return 0
			}
			return client.Status().DesiredStateRevision
		},
		logger: logger,
	}
	replicaReconciler := reconciliation.NewReplicaReconciler(reconciliation.ReplicaReconcilerDependencies{
		ModelWeightsRoot: modelWeightsLocation.Root,
		// A model weight update replaces a directory only while no replica
		// start holds the directories.
		HoldModelWeightDirectories: modelWeightsLocation.HoldDirectories,
		Logger:                     logger,
		Store:                      store, // state.Store implements ReplicaStateStore directly
		ContainerExecutor:          containerExecutor,
		AuditRecorder:              auditRecorder,
		HealthProbe:                reconciliation.NewHostHealthProbe(),
		HardwareSample:             hardwareSampleAdapter(registry),
		GPUProcessSampler:          gpuProcessSamplerAdapter(nvidiaProvider, registry),
		ArtifactReadiness:          readinessSource.readiness,
		DeploymentPlans:            deploymentPlans,
		RecordEventSink:            replicaEventSink.record,
		PhaseTransitionRecorder:    transitionRecorder.record,
		RecordLastUsed:             recordLastUsedIn(store),
		// A replica ending FAILED writes one error report naming it — the
		// reconciler's own ErrorDetail carried whole, the id returned onto
		// the FAILED event — and only the terminal failure, never a retry
		// along the way.
		ErrorReportRecorder: wiring.replicaErrorReportRecorder(),
		// A repeat in a restart streak counts on its cause's report.
		ErrorReportOccurrenceRecorder: errorreports.CountErrorReportOccurrence,
		// The deployment console log seams: the management client is
		// constructed below this reconciler, so the seam reads the variable
		// when a deployment first offers a chunk — the same late binding the
		// closures above use — and a client that never came up answers
		// false, which the producer's send window is built for.
		ConsoleLogSend: func(chunk *platformv1.ConsoleLogChunk) bool {
			return client != nil && client.SendConsoleLogChunk(chunk)
		},
		ConsoleLogDirectory:           consoleLogsDirectory,
		InferenceNodeID:               inferenceNodeID,
		TransitionPollIntervalSeconds: settings.TransferProgressIntervalSeconds,
		// The replicas the start does not start again after repeated
		// machine restarts, decided before the persisted desired state is
		// replayed.
		MachineRestartStops: wiring.startMachineRestartStops(),
	})
	// The model weight update's cleanup removes a replaced directory once
	// no running replica resolved it before the swap: the replica
	// reconciler is the one that knows.
	modelWeightsLocation.SetDirectoryUsers(func() []modelweights.DirectoryUse {
		return modelWeightDirectoryUses(replicaReconciler.ModelWeightDirectoryUses())
	})
	// A failed model weight download or model image pull names the replicas
	// that wait for it, and the inference service when only one waits.
	wiring.setWaitingReplicaSource(replicaReconciler)
	if err := replicaReconciler.Initialize(ctx); err != nil {
		// An adoption failure is this node's own defect, not an operator
		// error: the error report gives the operator the package to hand
		// over, and the node still starts — the next reconcile re-drives
		// whatever the sweep could not classify.
		wiring.reportAdoptionFailure(ctx, err)
		logger.Error("could not adopt replicas from the previous lifecycle manager; an error report has been generated",
			"error", err.Error())
	}
	// The metrics exposition's per-replica GPU attribution seam: the
	// renderer reads the reconciler's snapshot getter — the same
	// attribution join the replica statuses carry — once per /metrics
	// scrape, so vmagent's existing pipeline lands the per-replica series
	// in VictoriaMetrics with no pipeline change.
	metrics.SetReplicaGPUAttribution(replicaReconciler.GetReplicaGPUAttribution)
	metrics.SetHealthCheckDurations(replicaReconciler.HealthCheckDurations)
	engineMetricsReader := enginemetrics.NewReader(replicaReconciler.EngineAddresses, logger)
	metrics.SetEngineMetrics(engineMetricsReader.Readings, engineMetricsReader.ReadFailures)
	metrics.SetContainerProcesses(replicaReconciler.ContainerProcesses, containerstats.Read)
	// The DCGM health families' seam, the same one-shot shape: the renderer
	// reads the manager's snapshot getter once per /metrics scrape, so the
	// exporter's values ride vmagent's existing scrape into VictoriaMetrics
	// beside the events they already derived. Only a manager that was
	// constructed and actually started is wired — on every other node the
	// families stay absent, which is the "not collected here by design"
	// signal their help text states.
	if dcgmHealthManager != nil && dcgmHealthRunning {
		metrics.SetDCGMHealthSnapshot(dcgmHealthManager.HealthSnapshot)
		collector.SetDCGMHealthSnapshot(dcgmHealthManager.HealthSnapshot)
	}

	// The inference API tunnel: routes ready replicas to the API gateway.
	// It receives its endpoint through the desired state and advertises
	// locally ready replicas on its own connection. The observation it
	// polls carries each replica's port allocations — the direct-process
	// engine's loopback port and the container path's Docker-published
	// host ports alike, both gateway-exposure TCP on a loopback address —
	// because that is where a container replica's routable port lives (the
	// observation's bare Port field is the direct-process path's own).
	// The control-plane machine every connection uses: the management stream
	// decides it as it connects, and the inference API tunnel and the
	// metrics writes follow it.
	controlPlaneMachine := controlplanemachine.New()
	tunnelClient := inferenceapitunnel.NewTunnelClient(inferenceNodeID, settings.Version,
		func() []inferenceapitunnel.ReplicaForRoutes {
			var result []inferenceapitunnel.ReplicaForRoutes
			for _, status := range replicaReconciler.Observe() {
				var portAllocations []inferenceapitunnel.ReplicaPortAllocation
				for _, allocation := range status.PortAllocations {
					portAllocations = append(portAllocations, inferenceapitunnel.ReplicaPortAllocation{
						ContainerPort: allocation.ContainerPort,
						HostPort:      allocation.HostPort,
						HostAddress:   allocation.HostAddress,
						Protocol:      allocation.Protocol,
						Exposure:      allocation.Exposure,
						ContainerName: allocation.ContainerName,
					})
				}
				var gatewayPathPrefixes []inferenceapitunnel.GatewayPathPrefix
				for _, prefix := range status.GatewayPathPrefixes {
					gatewayPathPrefixes = append(gatewayPathPrefixes, inferenceapitunnel.GatewayPathPrefix{
						PathPrefix:         prefix.PathPrefix,
						UpstreamPathPrefix: prefix.UpstreamPathPrefix,
						GatewayUpstream: inferenceapitunnel.GatewayUpstream{
							Container: prefix.GatewayUpstream.Container, Port: prefix.GatewayUpstream.Port,
						},
					})
				}
				var apiFamilyUpstreams []inferenceapitunnel.APIFamilyUpstream
				for _, family := range status.APIFamilyUpstreams {
					apiFamilyUpstreams = append(apiFamilyUpstreams, inferenceapitunnel.APIFamilyUpstream{
						APIProtocol: family.APIProtocol,
						GatewayUpstream: inferenceapitunnel.GatewayUpstream{
							Container: family.GatewayUpstream.Container, Port: family.GatewayUpstream.Port,
						},
					})
				}
				result = append(result, inferenceapitunnel.ReplicaForRoutes{
					InferenceServiceID:        status.InferenceServiceID,
					InferenceServiceReplicaID: status.InferenceServiceReplicaID,
					RoutingModelID:            status.RoutingModelID,
					GatewayPathPrefixes:       gatewayPathPrefixes,
					APIFamilyUpstreams:        apiFamilyUpstreams,
					Phase:                     status.Phase,
					PreviousRuntimeServing:    status.PreviousRuntimeServing,
					PortAllocations:           portAllocations,
				})
			}
			return result
		}, logger,
		// Mutual TLS with the node's certificate, read at every dial the
		// way the management stream reads it, so a renewal reaches the
		// tunnel's next connection too.
		grpctransport.FromDirectory(nodeidentity.In(settings.InferenceNodeDataDirectory), settings.OutboundProxy))
	tunnelClient.SetOutboundProxy(settings.OutboundProxy)
	tunnelClient.SetFailureRecorder(func(ctx context.Context, err error, operation string) string {
		return errorreports.RecordUnexpectedException(ctx, err, errorreports.Site{
			Domain:    errorreports.DomainInferenceNodes,
			Operation: operation,
		})
	})
	metrics.SetInferenceAPITunnelSessionEnds(tunnelClient.ConnectionEnds)
	// Every removal leaves the API gateway's routes, and lets its running
	// requests finish, before the replica stops.
	replicaReconciler.SetReplicaRequestDrain(tunnelRequestDrain{tunnel: tunnelClient})

	nodeData := &nodeDataAdapter{
		collector:     collector,
		registry:      registry,
		store:         store,
		devices:       devices,
		hardwareName:  hardwareDisplayName,
		vmagent:       vmagent,
		tunnel:        tunnelClient,
		fileTransfers: wiring.transferClient,
		dataDirectory: settings.InferenceNodeDataDirectory,
		modelWeights:  modelWeightsLocation,

		machineIdentityFile: settings.MachineIdentityFilePath,

		containerProcesses: replicaReconciler.ContainerProcesses,
		replicaGPUUsage:    replicaReconciler.ReplicaGPUUsage,
	}

	runtimeState := newRuntimeState(inferenceNodeID, settings.InferenceNodeDisplayName, nodeData)
	// The admin address the persisted desired state names, before the first
	// connection: onprem-ai-ctl's login reads it from /version.
	runtimeState.setControlPlaneAPIURL(persistedDesiredState)
	// The node finished starting: its identity, durable state, and every
	// reconciler are loaded. Readiness requires the term.
	runtimeState.markInitialized()
	metricsAnswerWatch := newMetricsAnswerWatch(logger)
	diagnosticsServer := diagnostics.New(runtimeState.snapshot, func() ([]byte, bool) {
		return metricsAnswerWatch.Answer(metrics.Render), true
	}, settings.Version, logger)
	if err := diagnosticsServer.Listen(diagnosticsSocket); err != nil {
		return err
	}

	var waitGroup sync.WaitGroup
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		if serveError := diagnosticsServer.Serve(ctx); serveError != nil {
			logger.Error("the inference node diagnostics endpoints ended with an error", "error", serveError.Error())
		}
	}()
	logger.Info("serving the inference node's health and status endpoints",
		"socket", diagnosticsSocket,
		"health", "curl --unix-socket "+diagnosticsSocket+" "+diagnostics.URL("/healthz"),
	)

	client = managementstream.New(managementstream.Settings{
		InferenceNodeID:                 inferenceNodeID,
		DisplayName:                     settings.InferenceNodeDisplayName,
		BootID:                          settings.BootID,
		Version:                         settings.Version,
		InitialDesiredStateRevision:     initialDesiredStateRevision,
		TelemetryIntervalSeconds:        settings.TelemetryIntervalSeconds,
		TransferProgressIntervalSeconds: settings.TransferProgressIntervalSeconds,
		ReconnectInitialSeconds:         settings.ReconnectInitialSeconds,
		ReconnectMaxSeconds:             settings.ReconnectMaxSeconds,
		SameEndpointRetryCount:          settings.SameEndpointRetryCount,
		// The operator's INFERENCE_NODE_ID, when it was set at install time,
		// outranks the fingerprint: an adopted identity never overrides a
		// deliberate configuration.
		IdentityWasConfigured: settings.ConfiguredInferenceNodeID != "",
		// The membership material the join stored: every connection
		// presents its certificate, and a renewal replaces it.
		NodeIdentity: nodeidentity.In(settings.InferenceNodeDataDirectory),
		// Where the stream records the machine it connected through.
		ControlPlaneMachine: controlPlaneMachine,
		// The forward proxy every connection dials through when the
		// configuration names one.
		OutboundProxy: settings.OutboundProxy,
	}, store, outbox, logger)
	client.SetNodeData(nodeData)
	// The registration's capabilities: what the Docker runtime probe and the
	// operator's EXECUTION_CLASS pin decided above, received by the client —
	// never invented inside it.
	client.SetNodeCapabilities(nodeCapabilities)
	client.SetModelStorageChannel(modelStorageChannel)
	// The observed public address: the license server says which source
	// address it saw, and every snapshot reports the latest answer. An
	// air-gapped node never gets one and the Servers page says so.
	publicAddressObserver := publicaddress.New(settings.SoftwareReleaseURL,
		settings.OutboundProxy.HTTPClient(publicaddress.RequestTimeout), logger)
	client.SetObservedPublicAddressSource(publicAddressObserver.ObservedPublicAddress)
	// The GPU health monitoring state this boot left: every snapshot reports
	// it, so the control plane and the Servers page never read a node whose
	// monitor failed as one without a monitor.
	client.SetGpuHealthMonitoringStatusSource(func() *platformv1.GpuHealthMonitoringStatus {
		return gpuHealthMonitoringStatus
	})
	// The switch to a recovery-list address and the switch back: one row in
	// the node's audit ledger each, never one per retry.
	client.SetControlPlaneAddressSwitchRecorder(
		func(ctx context.Context, change managementstream.ControlPlaneAddressSwitch) error {
			return auditRecorder.RecordControlPlaneAddressSwitched(ctx, change.ToRecovery, change.Address,
				change.UnreachableAnnounced, change.UnreachableSince)
		})
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		publicAddressObserver.Run(ctx)
	}()
	// The error-report composition on the node's connection: the transfer
	// client and the compute-device command handler (their per-connection
	// attach and their ordered drain at shutdown happen inside the
	// client), the rings' connection feed, and the telemetry ring.
	wiring.attachToClient(client, metrics)
	// The replica reconciler's outbox event sink, its audit-ledger
	// dual-write recorder, and its error-report recorder were all handed
	// over in the one construction literal above, before Initialize: the
	// sinks close over this client lazily (nil until now, the guards they
	// carry), so nothing waits on the client existing to wire them.
	// The weights and images loops' failure recorders: a terminal download
	// or pull failure writes one report naming the resource — the seams the
	// operator-messages audit added, with the errorreports package's
	// domains.
	wiring.bindModelWeightErrorReports(modelWeightReconciler)
	// The audit-ledger seam on the model-weight reconciler: directory
	// additions and removals carry their ledger row in the same
	// transaction, and the reconciler's own download job transitions are
	// recorded at the moment the queue transitioned.
	modelWeightReconciler.SetAuditRecorder(auditRecorder)
	// The cached file set directory change the control plane can ask for: the
	// same implementation `onprem-ai-node cached-file-set-dir set` runs.
	// The machine prepares a new directory as root first: under a parent root
	// owns, with its owner and its SELinux label rule (directory-preparation).
	if preparer := rootPreparer(); preparer != nil {
		modelWeightReconciler.SetRootPreparer(preparer, serviceAccountName())
	}
	client.SetCachedFileSetDirectoryChanger(func(ctx context.Context, requested string) *platformv1.ChangeCachedFileSetDirectoryResult {
		result, changeErr := modelWeightReconciler.ChangeDirectory(ctx, store, requested)
		return changeCachedFileSetDirectoryResult(modelWeightsLocation.Root(), result, changeErr)
	})
	// The removal of untracked directories the control plane's prune asks for.
	client.SetUntrackedCachedFilesetDirectoryRemover(func(ctx context.Context, provider, directoryName string) *platformv1.ErrorDetail {
		removeErr := modelWeightReconciler.RemoveUntrackedDirectory(ctx, provider, directoryName)
		if removeErr == nil {
			return nil
		}
		var refusal *modelweights.RemoveUntrackedError
		if errors.As(removeErr, &refusal) {
			return &platformv1.ErrorDetail{Code: refusal.Code, Message: refusal.Message}
		}
		return &platformv1.ErrorDetail{Code: modelweights.RemoveUntrackedFailed, Message: removeErr.Error()}
	})
	// The restart the control plane can ask for: the software update's own
	// restart-by-exit, without a version switch. A development checkout --
	// the development launcher's explicit setting, never inferred -- has
	// nothing that starts it again, so there the request is refused; every
	// other node has its service manager (Restart=always).
	if !settings.DevelopmentCheckout {
		client.SetLifecycleManagerRestarter(func(reason string) {
			logger.Info("restarting at the control plane's request", "reason", reason)
			terminateSelfForRestart(logger)
		})
	}
	// The console log follows the control plane asks for: a replica's live
	// output, read through the same Docker client the containers run on (or
	// the engine process's capture), streamed as console log chunks over
	// the client's non-blocking chunk send. The client's Stop ends the
	// follows while the connection is still up.
	followDependencies := consolelogfollow.Dependencies{
		InferenceNodeID:      inferenceNodeID,
		Send:                 client.SendConsoleLogChunk,
		ReplicaOutputSources: replicaReconciler.ReplicaOutputSources,
		Logger:               logger,
	}
	if engineClient != nil {
		// Assigned only when present: a nil *EngineClient in the interface
		// would read as a follower that exists.
		followDependencies.Containers = engineClient
	}
	client.SetConsoleLogFollowHandler(consolelogfollow.NewHandler(followDependencies))
	// The container inspections the control plane asks for: a replica's
	// container read through the same Docker client it runs on, its mounts
	// measured from this machine's own mount table. A node without a
	// container runtime attaches none and answers with the refusal.
	if engineClient != nil {
		client.SetContainerInspector(containerinspect.New(containerinspect.Dependencies{
			ReplicaOutputSources: replicaReconciler.ReplicaOutputSources,
			Containers:           engineClient,
		}))
	}
	// The logs of this machine the control plane reads on request: the
	// node's own service (the unit the installer writes), the kernel, and
	// the out-of-memory daemon, read from the system journal as this
	// process's account. An operating system without an install layout
	// leaves the unit empty, and the reader answers its own refusal there.
	hostLogDependencies := hostlog.Dependencies{}
	if layout, layoutErr := installer.LayoutFor(runtime.GOOS); layoutErr == nil {
		hostLogDependencies.ServiceUnit = layout.ServiceLabel
	}
	// What a running replica printed, read once through the same Docker
	// client a follow uses.
	replicaOutputDependencies := replicaoutput.Dependencies{
		ReplicaOutputSources: replicaReconciler.ReplicaOutputSources,
	}
	if engineClient != nil {
		replicaOutputDependencies.Containers = engineClient
	}
	hostLogDependencies.ReplicaOutput = replicaoutput.New(replicaOutputDependencies)
	client.SetHostLogReader(hostlog.New(hostLogDependencies))
	// The one-off jobs the control plane runs next to a replica: a
	// deployment plan whose one service runs once on the replica's own
	// network, fetched into the same plan store and run through the same
	// Docker client and node rules as the replica's containers. The jobs
	// live in this process's memory only and end with it; the runner's
	// context is the node's own, never one stream's, so a job survives a
	// reconnect of the management stream.
	// The node's maintenance (docs/architecture/inference-node-maintenance.md):
	// the one controller the control plane, the operator's command on the
	// machine and the node's own shutdown go through. The jobs it waits
	// for and stops are attached below, on a node that runs them.
	maintenanceDependencies := maintenance.Dependencies{
		InferenceNodeID: inferenceNodeID,
		Store:           store,
		Audit:           auditRecorder,
		Replicas:        replicaReconciler,
		Downloads:       nodeDownloads{weights: modelWeightReconciler, images: modelImageReconciler},
		JobCancellation: replicajobs.MaintenanceCancellation,
		Logger:          logger,
		// The control plane's card follows a change at once, not at the next
		// progress interval.
		Changed: client.ReportProgressNow,
	}
	var maintenanceController *maintenance.Controller
	takesWork := func() string {
		current, err := maintenanceController.Current(context.Background())
		if err != nil {
			return "The inference node could not read its maintenance: " + err.Error()
		}
		if current.GetPhase() == platformv1.MaintenancePhase_MAINTENANCE_PHASE_ACCEPTING_WORK {
			return ""
		}
		return "The inference node is in maintenance and starts no new job until the maintenance ends."
	}
	if engineClient != nil {
		replicaJobs := replicajobs.New(replicajobs.Dependencies{
			InferenceNodeID:      inferenceNodeID,
			ReplicaOutputSources: replicaReconciler.ReplicaOutputSources,
			Engine:               engineClient,
			DeploymentPlans:      deploymentPlans,
			Logger:               logger,
			TakesWork:            takesWork,
			// A job reads cached file sets the way a replica does: the same
			// readiness, the same directories in the same cache.
			CachedFileSets:     readinessSource.readiness,
			CachedFileSetsRoot: modelWeightReconciler.Location().Root,
			ReaderGroupID:      readerGroupID,
		})
		// When the process stops, its running jobs stop first: a job runs on
		// its own context (it outlives a reconnect), so the stop would
		// otherwise wait for it, and an update with it. Jobs are kept in this
		// process only, so the job ends with it; the control plane then finds
		// none (the node restarted since). Deferred functions run
		// last-registered first, so StopAll runs before Wait; it is bounded,
		// within the service's stop timeout.
		defer func() {
			// Bounded like the stop: a container runtime that hangs must not
			// hold the node's exit past its service's stop timeout.
			waited := make(chan struct{})
			go func() {
				replicaJobs.Wait()
				close(waited)
			}()
			select {
			case <-waited:
			case <-time.After(jobStopOnExitLimit):
				logger.Error("the running jobs did not end before the inference node stopped; their containers are left to the container runtime")
				errorreports.RecordUnexpectedException(context.Background(),
					fmt.Errorf("the running jobs did not end within %s before the inference node stopped; their containers are left to the container runtime", jobStopOnExitLimit),
					errorreports.Site{Domain: errorreports.DomainInferenceNodes, Operation: "replica jobs"})
			}
		}()
		defer func() {
			stopContext, cancel := context.WithTimeout(context.Background(), jobStopOnExitLimit)
			defer cancel()
			if err := replicaJobs.StopAll(stopContext, replicajobs.RestartCancellation()); err != nil {
				logger.Error("could not stop the running jobs before the inference node stopped", "error", err.Error())
				errorreports.RecordUnexpectedException(context.Background(),
					fmt.Errorf("could not stop the running jobs before the inference node stopped: %w", err),
					errorreports.Site{Domain: errorreports.DomainInferenceNodes, Operation: "replica jobs"})
			}
		}()
		replicaReconciler.SetBeforeReplicaRelease(replicaJobs.EndForReplica)
		client.SetReplicaJobHandler(func(request *platformv1.InferenceServiceReplicaJobRequest) *platformv1.InferenceServiceReplicaJobResult {
			return replicaJobs.Handle(ctx, request)
		})
		maintenanceDependencies.Jobs = replicaJobs
	}
	// A software update that waits for the node's maintenance switches as
	// soon as the node is in it, and starts its own maintenance when an
	// operator ends the one it waited in: the waiting pin is handled again.
	handleWaitingUpdate := func() {
		if updateConsumer == nil {
			return
		}
		if _, err := updateConsumer.HandleWaitingPin(ctx); err != nil {
			logger.Error("the software update failed unexpectedly while it waited for the node's maintenance",
				"error_code", "software-update-failed", "error", err.Error())
			errorreports.RecordUnexpectedException(ctx, err, errorreports.Site{
				Domain:    errorreports.DomainInferenceNodes,
				Operation: "software update",
			})
		}
	}
	maintenanceDependencies.Entered = handleWaitingUpdate
	maintenanceDependencies.Ended = handleWaitingUpdate
	maintenanceDependencies.Report = func(ctx context.Context, err error) {
		errorreports.RecordUnexpectedException(ctx, err,
			errorreports.Site{Domain: errorreports.DomainInferenceNodes, Operation: "maintenance"})
	}
	maintenanceController = maintenance.New(maintenanceDependencies)
	if updateConsumer != nil {
		updateConsumer.Maintenance = maintenanceController
		// The update's maintenance ends when its switch settled: the new
		// release is healthy, or no switch was pending. A rollback restarts
		// into the previous release, whose own watch ends it.
		updateConsumer.SwitchSettled = func(restarting bool) {
			if restarting {
				return
			}
			if err := maintenanceController.EndForUpdate(ctx); err != nil {
				logger.Error("could not end the software update's maintenance; the inference node ends it at its next start",
					"error", err.Error())
				errorreports.RecordUnexpectedException(ctx,
					fmt.Errorf("the inference node could not end the maintenance of its software update: %w", err),
					errorreports.Site{Domain: errorreports.DomainInferenceNodes, Operation: "software update"})
			}
		}
	}
	defer maintenanceController.Close()
	client.SetMaintenanceHandler(func(request *platformv1.MaintenanceRequest) *platformv1.MaintenanceResult {
		return maintenanceController.Handle(ctx, request)
	})
	diagnosticsServer.SetMaintenance(diagnostics.MaintenanceEndpoints{
		Start: func(ctx context.Context, user, note string, gracePeriod *time.Duration) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail) {
			return maintenanceController.Start(ctx, maintenance.Requester{
				Kind: state.MaintenanceRequesterNodeCommandUser, Value: user}, note, gracePeriod)
		},
		End: func(ctx context.Context, user string) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail) {
			return maintenanceController.End(ctx, maintenance.Requester{
				Kind: state.MaintenanceRequesterNodeCommandUser, Value: user})
		},
		Current: maintenanceController.Current,
	})
	if modelImageReconciler != nil {
		wiring.bindModelImageErrorReports(modelImageReconciler)
	}
	// The workload observations: one poll of every reconciler, reported as
	// transfer events, replica status events, fresh snapshots, and the
	// desired-state results. The observer also carries the vmagent
	// reconciler's last apply failure onto the connection resource — the
	// startup replay and the live desired-state reconcile below record it.
	// What the container engine, the console logs and the data directory hold on disk, measured
	// every 10 minutes for the snapshot. A nil client stays a nil engine: a
	// direct-process node measures its console logs only.
	var diskUseEngine diskuse.Engine
	if engineClient != nil {
		diskUseEngine = engineClient
	}
	diskUseSampler := diskuse.New(diskuse.Dependencies{
		Engine:                 diskUseEngine,
		ConsoleLogDirectory:    consoleLogsDirectory,
		DataDirectory:          settings.InferenceNodeDataDirectory,
		CachedFileSetDirectory: modelWeightsLocation.Root,
		DeviceOf:               containerinspect.DeviceOf,
		Logger:                 logger,
	})
	observer := &workloadObserver{
		modelWeightsLocation: modelWeightsLocation,
		deviceOf:             containerinspect.DeviceOf,
		diskUse:              diskUseSampler,
		maintenance:          maintenanceController,
		modelWeights:         modelWeightReconciler,
		modelImages:          modelImageReconciler,
		replicas:             replicaReconciler,
		tunnel:               tunnelClient,
		vmagent:              vmagent,
		deploymentPlans:      deploymentPlans,
		logger:               logger,
	}
	client.SetWorkloadObserver(observer)
	// The inference API tunnel and the metrics writes follow the
	// control-plane machine the management stream connected through; the
	// desired state only switches them on and off.
	followers := &machineFollowers{
		machine:            controlPlaneMachine,
		tunnel:             tunnelClient,
		vmagent:            vmagent,
		recordVmagentError: observer.setVmagentReconciliationError,
		logger:             logger,
	}
	// The reconcilers follow every accepted desired state; the node replays
	// the persisted state at startup and reconciles on every message. A
	// reconciler's failure rides the RECONCILING result with its complete
	// reason; the last failure wins.
	refusals := &refusedPins{}
	client.SetDesiredStateObserver(func(ctx context.Context, desiredState *platformv1.DesiredState) *managementstream.ApplyError {
		// The software update pin resolves first, and a switch ends this
		// observer's work for the revision: the new version re-applies the
		// same revision after the restart (desired state is persisted before
		// the observer runs and is safely re-appliable), so reconciling the
		// resources here would only duplicate the new version's work. The
		// pin never gates the revision's reconciliation result — a failed
		// update falls through and the node reconciles normally.
		if pin := desiredState.GetLifecycleManagerRelease(); pin != nil && settings.DevelopmentCheckout &&
			refusals.refuseOnce(pin.GetVersion()) {
			// Told once per pinned release -- the pin rides every later
			// revision -- and the node reconciles the revision normally.
			logger.WarnContext(ctx, "refused a software update: this inference node runs as a development checkout",
				"error_code", "software-update-development-checkout", "pinned_version", pin.GetVersion())
			_ = emitSoftwareUpdateNotice(ctx, desiredState.GetDesiredStateRevision(), "failed",
				fmt.Sprintf("This inference node runs from a development checkout, not an installed release, so it "+
					"did not update to %s: nothing would start it again afterwards. It keeps running its current "+
					"version; restart its development session to run newer code.", pin.GetVersion()))
		}
		if pin := desiredState.GetLifecycleManagerRelease(); pin != nil && updateConsumer == nil &&
			!settings.DevelopmentCheckout && refusals.refuseOnce(pin.GetVersion()) {
			_ = emitSoftwareUpdateNotice(ctx, desiredState.GetDesiredStateRevision(), "failed",
				fmt.Sprintf("This inference node did not update to %s: it does not run from an installed release, so it "+
					"cannot replace its own software. Reinstall it: on its machine, run the install command from "+
					"Servers, Add Inference Node with --if-installed reinstall.", pin.GetVersion()))
		}
		if desiredState.GetLifecycleManagerRelease() == nil && updateConsumer != nil {
			// No update is wanted any more: one that waited for the node's
			// maintenance is withdrawn, and its maintenance ends.
			if _, err := updateConsumer.HandlePin(ctx, desiredState.GetDesiredStateRevision(), updater.Pin{}); err != nil {
				logger.Error("could not withdraw the software update that waited for maintenance", "error", err.Error())
			}
		}
		if pin := desiredState.GetLifecycleManagerRelease(); pin != nil && updateConsumer != nil {
			// The pin's version enters this process here: parsed through the
			// two-shape vocabulary, so a malformed pin from the control
			// plane is a reported defect, never a string comparison.
			pinnedRelease, parseErr := version.ParseReleaseVersion(pin.GetVersion())
			if parseErr != nil {
				logger.Error("the software update pin carried a malformed version",
					"error_code", "software-update-pin-malformed", "error", parseErr.Error())
				reportID := errorreports.RecordUnexpectedException(ctx, parseErr, errorreports.Site{
					Domain:    errorreports.DomainInferenceNodes,
					Operation: "software update",
				})
				if refusals.refuseOnce(pin.GetVersion()) {
					_ = emitSoftwareUpdateNotice(ctx, desiredState.GetDesiredStateRevision(), "failed",
						fmt.Sprintf("The control plane asked for the release %q, which is not a release version, so nothing "+
							"was changed. This is a defect; contact support with the error report id %s", pin.GetVersion(), reportID))
				}
			} else {
				handled := updater.Pin{
					Version: pinnedRelease, ManifestSHA256: pin.GetManifestSha256(),
					EnterMaintenanceBeforeSwitch: pin.GetEnterMaintenanceBeforeSwitch(),
				}
				switching, unexpectedErr := updateConsumer.HandlePin(ctx, desiredState.GetDesiredStateRevision(), handled)
				if unexpectedErr != nil {
					// A digest mismatch on the distribution service: the
					// node keeps running and reconciling; the failure is the
					// service's, so it is reported.
					logger.Error("the software update failed unexpectedly",
						"error_code", "software-update-failed", "error", unexpectedErr.Error())
					errorreports.RecordUnexpectedException(ctx, unexpectedErr, errorreports.Site{
						Domain:    errorreports.DomainInferenceNodes,
						Operation: "software update",
					})
				}
				if switching {
					return nil
				}
			}
		}
		// The desired state in force moves with every accepted revision: the
		// error-report settings — where packages go, how many bytes this
		// node may keep — follow it, so a package written after a move lands
		// where the moved state says.
		wiring.setDesiredState(desiredState)
		runtimeState.setControlPlaneAPIURL(desiredState)
		// The vmagent reconciliation error resets with every accepted
		// revision before anything applies it: the connection resource
		// reports the revision being reconciled now, never a previous
		// revision's failure.
		observer.setVmagentReconciliationError(nil)
		var applyErr *managementstream.ApplyError
		recordFailure := func(code string, err error) {
			if err == nil {
				return
			}
			logger.Error("could not reconcile from the desired state",
				"error_code", code, "error", err.Error())
			applyErr = &managementstream.ApplyError{Code: code, Message: err.Error(), Retryable: true}
		}
		// The inference API tunnel's switch comes first — before the
		// metrics forwarding and the workload reconcilers — so a freshly
		// enabled gateway connection is already coming up while the
		// revision's workloads launch.
		followers.reconcileInferenceAPITunnel(desiredState)
		if _, err := vmagent.Reconcile(ctx, desiredState); err != nil {
			// One redacted detail, both carriers: the same object rides the
			// RECONCILING result and the metrics-forwarding connection
			// resource, so the control plane reads one reason for one
			// failure. The reason is redacted because a remote-write
			// endpoint's URL can echo credentials an operator configured.
			vmagentError := observer.setVmagentReconciliationError(err)
			logger.Error("a persisted desired state revision's metrics reconciliation failed",
				"desired_state_revision", desiredState.GetDesiredStateRevision(),
				"error", vmagentError.Message)
			applyErr = &managementstream.ApplyError{
				Code:      vmagentError.Code,
				Message:   vmagentError.Message,
				Retryable: vmagentError.Retryable,
			}
		}
		// The model weights: download and verify the directories the
		// revision lists. First, because a replica's engine reads its
		// weights at launch.
		recordFailure("model-weights-reconciliation-failed", modelWeightReconciler.Reconcile(ctx, desiredState))
		// The inference-service replicas BEFORE the model images: a
		// revision that drops an image and its replica together once
		// applied the image removal first and answered it with a spurious
		// conflict — Docker still saw the running replica using the image.
		// Replicas-first stops the user before the image it used is
		// removed, and a replica whose image is newly listed pulls it
		// through IMAGE_PULLING, so the order is safe in both directions.
		recordFailure("inference-service-replicas-reconciliation-failed", replicaReconciler.Reconcile(ctx, desiredState))
		// The model images: pull and verify (container nodes only).
		if modelImageReconciler != nil {
			recordFailure("model-images-reconciliation-failed",
				modelImageReconciler.Reconcile(ctx, int64(desiredState.GetDesiredStateRevision()), //nolint:gosec // a monotonic desired-state revision; fits int64
					modelImageSpecsOf(desiredState)))
		}
		return applyErr
	})
	runtimeState.attachClient(client)

	// Replay the persisted desired state through every reconciler before the
	// first connection, so metrics forwarding, model downloads, and replicas
	// resume without the control plane. The inference API tunnel reconnects
	// from the persisted endpoint too: a restarted node serves its replicas
	// through the API gateway again before the control plane sends
	// anything. Every failure of the replay is logged in full — redacted,
	// with the per-reconciler wording the client's replay reporting spells
	// — and recorded as one unexpected-exception error report naming the
	// revision it was replaying: an operator can hand the package to the
	// developers, and the control plane's error-report list names the
	// revision that would not come back.
	// The node's maintenance applies before any replica or download starts:
	// a node that stopped in maintenance starts in it, and one that stopped
	// for a shutdown takes work again.
	if err := maintenanceController.Resume(ctx); err != nil {
		logger.Error("could not apply the node's maintenance at its start; the node takes work",
			"error", err.Error())
	}
	// The pending-switch watch completes the marker lifecycle: the
	// switched-to version clears its marker once healthy, and a version
	// that never becomes healthy rolls back and restarts again. Settled, it
	// ends a software update's maintenance.
	if updateConsumer != nil {
		go updateConsumer.WatchPendingSwitch(ctx,
			diagnostics.Client(diagnosticsSocket, 2*time.Second), diagnostics.URL("/healthz"),
			120*time.Second)
	}
	if persistedDesiredState != nil {
		persistedRevision := persistedDesiredState.GetDesiredStateRevision()
		followers.reconcileInferenceAPITunnel(persistedDesiredState)
		_, metricsForwardingErr := vmagent.Reconcile(ctx, persistedDesiredState)
		// The vmagent replay failure also rides the connection resource —
		// the observer's vmagent reconciliation error field, which the
		// connection resource result carries — so the control plane sees
		// the metrics-forwarding connection FAILED with the reason it
		// could not be restored, not only the error report.
		observer.setVmagentReconciliationError(metricsForwardingErr)
		client.ReportReplayFailure(ctx, managementstream.ReplayMetricsForwarding,
			persistedRevision, metricsForwardingErr)
		client.ReportReplayFailure(ctx, managementstream.ReplayModelWeights, persistedRevision,
			modelWeightReconciler.Reconcile(ctx, persistedDesiredState))
		if modelImageReconciler != nil {
			client.ReportReplayFailure(ctx, managementstream.ReplayModelImages, persistedRevision,
				modelImageReconciler.Reconcile(ctx, int64(persistedRevision), //nolint:gosec // a monotonic desired-state revision; fits int64
					modelImageSpecsOf(persistedDesiredState)))
		}
		client.ReportReplayFailure(ctx, managementstream.ReplayInferenceServiceReplicas, persistedRevision,
			replicaReconciler.Reconcile(ctx, persistedDesiredState))
		// The replayed revision is the one in force: its resource results
		// are reported on the next connection, so the replay's failures —
		// the connection resource's error above — reach the control plane
		// without waiting for a new desired state, and a fully restored
		// revision reports APPLIED exactly once.
		client.BeginReconciling(persistedRevision)
	}

	// The followers move the tunnel and the metrics writes with every change
	// of the machine and reload the metrics writes' certificate on every
	// renewal, for the life of the process.
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		followers.run(ctx, client.CredentialsChanged())
	}()

	// The node checks its models on its own, also while it has no connection
	// to the control plane: a model that stopped after it was ready is
	// started again, with waits when it keeps failing.
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		replicaReconciler.WatchReplicas(ctx)
	}()
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		engineMetricsReader.Run(ctx)
	}()
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		diskUseSampler.Run(ctx)
	}()

	clientDone := make(chan error, 1)
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		clientDone <- client.Run(ctx)
	}()

	// The inference API tunnel's run loop runs beside the node's connection
	// to the control plane: it owns its own reconnecting gRPC connection to
	// the API gateway and receives its endpoint only through the desired
	// state, never through this process's other channels.
	// A tunnel the API gateway refused because this node was removed ends
	// with ErrInferenceNodeRemoved; the tunnel logged that once, in the
	// operator's words, so the shutdown paths below do not log it again.
	tunnelDone := make(chan error, 1)
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		tunnelDone <- tunnelClient.Run(ctx)
	}()

	select {
	case <-ctx.Done():
		logger.Info("stopping the inference node service")
		// A machine shutdown: the replicas and jobs stop now, before the
		// machine pulls them away, and the node reports why its models
		// stopped. Its own stop (an update, a restart) leaves them running
		// for the next start to adopt.
		if machineShuttingDown(context.Background(), systemctlRunState) {
			logger.Info("the machine shuts down; the inference node enters maintenance and stops its models and jobs")
			shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), machineShutdownStopLimit)
			if err := maintenanceController.StartForShutdown(shutdownContext); err != nil {
				// The report is what support sees after the reboot: the models
				// were taken away by the shutdown rather than stopped by the node.
				logger.Error("could not stop the models and jobs before the machine shut down", "error", err.Error())
				errorreports.RecordUnexpectedException(context.Background(),
					fmt.Errorf("the inference node did not stop all its models and jobs before the machine shut down (limit %s): %w",
						machineShutdownStopLimit, err),
					errorreports.Site{Domain: errorreports.DomainInferenceNodes, Operation: "machine shutdown"})
			}
			cancelShutdown()
		}
		// The shutdown order: the management client's ordered stop completes
		// first — client.Run runs it when the context ends — then the
		// inference API tunnel stops, and only then do the run loops wind
		// down together.
		if runError := <-clientDone; runError != nil {
			logger.Error("the node's connection loop to the control plane ended with an error",
				"error", runError.Error())
		}
		tunnelClient.Stop()
		if tunnelError := <-tunnelDone; tunnelError != nil &&
			!errors.Is(tunnelError, inferenceapitunnel.ErrInferenceNodeRemoved) {
			logger.Error("the inference API tunnel's run loop ended with an error",
				"error", tunnelError.Error())
		}
	case runError := <-clientDone:
		if errors.Is(runError, managementstream.ErrIdentityAdopted) {
			// The node adopted a previous registration's identity: it was
			// persisted before the connection loop ended, and every part of
			// this process still holds the superseded id in memory, so the
			// node stops cleanly and the service manager starts it again —
			// the software-update switch's own shape. The reconnecting hello
			// naming the adopted id is the control plane's completion signal.
			logger.Info(
				"this inference node adopted a previous identity; stopping so the service " +
					"manager starts it again with the adopted identity")
			// Cancel the application context: every run loop below (the
			// diagnostics server, the reconcilers' goroutines) waits on it,
			// and the waitGroup below this select would otherwise wait
			// forever on a loop that was never told to stop. The live
			// rehearsal caught exactly that hang.
			stopSignals()
			tunnelClient.Stop()
			if tunnelError := <-tunnelDone; tunnelError != nil &&
				!errors.Is(tunnelError, inferenceapitunnel.ErrInferenceNodeRemoved) {
				logger.Error("the inference API tunnel's run loop ended with an error",
					"error", tunnelError.Error())
			}
			break
		}
		// The node keeps serving diagnostics when its connection loop ends
		// with an error, so an operator can still reach the node: the
		// failure is logged in full, the node stays up — the inference API
		// tunnel with it — until it is stopped. A membership stop (removed,
		// or never joined) was already logged once by the client, in the
		// operator's words, and readiness carries it.
		if runError != nil && !errors.Is(runError, managementstream.ErrMembershipStopped) {
			logger.Error("the node's connection loop to the control plane ended with an error",
				"error", runError.Error())
		}
	}

	waitGroup.Wait()

	// The shutdown order for the workload machinery: the workload
	// reconcilers close before the metrics forwarding does. Closing the
	// model-weight reconciler stops its download workers and closes the
	// durable queue; in-flight downloads resume on the next start. (The
	// image and replica reconcilers have no Go close paths yet; the
	// vmagent close below is the deferred one.)
	modelWeightReconciler.Close()
	return nil
}

// runtimeState feeds the diagnostics endpoints. It is read on every request
// and written rarely, so a mutex is enough.
type runtimeState struct {
	mu              sync.Mutex
	inferenceNodeID string
	displayName     string
	// initialized is the startup term readiness requires: the node has
	// loaded its identity, its durable state, and every reconciler.
	initialized bool
	client      *managementstream.Client
	nodeData    *nodeDataAdapter
	// controlPlaneAPIURL follows the desired state in force: the control
	// plane's admin address onprem-ai-ctl's login defaults to.
	controlPlaneAPIURL string
}

// setControlPlaneAPIURL records the admin address of the desired state in
// force; an empty one (no address named) reads as none.
func (r *runtimeState) setControlPlaneAPIURL(desiredState *platformv1.DesiredState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.controlPlaneAPIURL = desiredState.GetConnections().GetControlPlaneApiUrl()
}

func newRuntimeState(inferenceNodeID, displayName string, nodeData *nodeDataAdapter) *runtimeState {
	return &runtimeState{inferenceNodeID: inferenceNodeID, displayName: displayName, nodeData: nodeData}
}

// markInitialized flips the startup term once; it never flips back.
func (r *runtimeState) markInitialized() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initialized = true
}

func (r *runtimeState) attachClient(client *managementstream.Client) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.client = client
}

func (r *runtimeState) snapshot() diagnostics.Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot := diagnostics.Snapshot{
		InferenceNodeID:      r.inferenceNodeID,
		DisplayName:          r.displayName,
		Initialized:          r.initialized,
		DesiredStateRevision: 0,
	}
	if r.controlPlaneAPIURL != "" {
		controlPlaneAPIURL := r.controlPlaneAPIURL
		snapshot.ControlPlaneAPIURL = &controlPlaneAPIURL
	}
	if r.client != nil {
		clientStatus := r.client.Status()
		snapshot.ManagementConnected = clientStatus.Connected
		snapshot.DesiredStateRevision = clientStatus.DesiredStateRevision
		// The address survives a disconnect in the client's status, so
		// diagnostics keep naming the last control plane until the next
		// connection replaces it.
		if clientStatus.ControlPlaneAddress != "" {
			controlPlaneAddress := clientStatus.ControlPlaneAddress
			snapshot.ControlPlaneAddress = &controlPlaneAddress
		}
		if membership := clientStatus.Membership; membership != nil {
			snapshot.Membership = &diagnostics.Membership{Code: membership.Code, Message: membership.Message}
		}
		if clientStatus.LastRefusal != "" {
			refusal := clientStatus.LastRefusal
			snapshot.ConnectionRefusal = &refusal
		}
		if throughRecovery, unreachable, since := r.client.RecoveryFallback(); throughRecovery && clientStatus.Connected {
			fallback := &diagnostics.RecoveryFallback{UnreachableAnnouncedAddresses: unreachable}
			if !since.IsZero() {
				fallback.UnreachableSince = since.UTC().Format(time.RFC3339)
			}
			snapshot.RecoveryFallback = fallback
		}
	}
	if r.nodeData != nil {
		snapshot.MetricsForwarding, snapshot.MetricsForwardingError = r.nodeData.MetricsForwarding()
	}
	return snapshot
}

// nodeDataAdapter adapts the collector, the inventory, the vmagent
// reconciler, and the inference API tunnel to the management client's view
// of this node's own data.
type nodeDataAdapter struct {
	collector    *telemetry.Collector
	registry     *hardware.Registry
	store        *state.Store
	devices      []domain.ComputeDevice
	hardwareName *string
	vmagent      *telemetry.VmagentReconciler
	tunnel       *inferenceapitunnel.TunnelClient
	// fileTransfers reports the connections file transfers open, so a
	// node whose open management stream works while every new connection
	// fails says so.
	fileTransfers interface {
		ConnectionStatus() *platformv1.ConnectionStatus
	}
	dataDirectory string
	modelWeights  *modelweights.Location
	// machineIdentityFile is the machine identity helper's output the
	// hardware inventory falls back to for the privileged facts.
	machineIdentityFile string
	// The running replicas' containers, measured in the same sample.
	containerProcesses func() []reconciliation.ReplicaContainerProcess
	// The replicas' GPU allocations, measured in the same sample.
	replicaGPUUsage func() []*platformv1.ReplicaGpuUsage
}

func (a *nodeDataAdapter) CollectTelemetry(ctx context.Context) (*platformv1.NodeTelemetry, error) {
	host, gpus, err := a.collector.Collect(ctx)
	if err != nil {
		return nil, err
	}
	sample := &platformv1.NodeTelemetry{Host: host, GpuDevices: gpus}
	if a.containerProcesses != nil {
		sample.Containers = telemetry.ContainerTelemetry(a.containerProcesses(), containerstats.Read)
	}
	if a.replicaGPUUsage != nil {
		sample.ReplicaGpuUsage = a.replicaGPUUsage()
	}
	return sample, nil
}

// HardwareInventory collects this node's inventory once per connection and
// persists it: hardware identity does not change during a connection.
func (a *nodeDataAdapter) HardwareInventory(ctx context.Context) (*platformv1.NodeHardwareInventory, error) {
	inventory := hardware.CollectNodeHardwareInventory(a.registry.Devices(), a.hardwareName, a.machineIdentityFile)
	blob, err := hardware.MarshalInventoryJSON(inventory)
	if err != nil {
		return nil, err
	}
	if err := a.store.StoreHardwareInventory(ctx, inventory.SchemaVersion, blob, inventory.ObservedAt); err != nil {
		return nil, err
	}
	return inventory.ToProtobuf(), nil
}

// ConnectionStatuses are the statuses the snapshot reports: the metrics
// forwarding, the inference API tunnel, then the file transfers.
func (a *nodeDataAdapter) ConnectionStatuses() []*platformv1.ConnectionStatus {
	statuses := []*platformv1.ConnectionStatus{a.vmagent.ConnectionStatus()}
	if a.tunnel != nil {
		statuses = append(statuses, a.tunnel.ConnectionStatus())
	}
	if a.fileTransfers != nil {
		statuses = append(statuses, a.fileTransfers.ConnectionStatus())
	}
	return statuses
}

func (a *nodeDataAdapter) DataDirectory() string { return a.dataDirectory }

func (a *nodeDataAdapter) CachedFileSetDirectory() string { return a.modelWeights.Root() }

// MetricsForwarding reports the vmagent phase and detail for the readiness
// endpoint.
func (a *nodeDataAdapter) MetricsForwarding() (*string, *string) {
	vmagentState := a.vmagent.State()
	phase := string(vmagentState.Phase)
	if phase == "disabled" {
		return nil, nil
	}
	var detail *string
	if vmagentState.Detail != "" {
		detail = &vmagentState.Detail
	}
	return &phase, detail
}

// modelImageSpecsOf extracts the model-image specs one desired state carries.
func modelImageSpecsOf(desiredState *platformv1.DesiredState) []modelimages.ImageSpecProto {
	var specs []modelimages.ImageSpecProto
	for _, spec := range desiredState.GetModelImages() {
		specs = append(specs, modelimages.ImageSpecProto{
			ModelImageID:   spec.GetModelImageId(),
			ImageReference: spec.GetImageReference(),
			ExpectedDigest: spec.GetExpectedDigest(),
			Retention:      spec.GetRetention().String(),
			Paused:         spec.GetPaused(),
		})
	}
	return specs
}

// eventStreamStates reads the outbox's per-stream delivery state for the
// metrics.
func eventStreamStates(ctx context.Context, outbox *nodeevents.Outbox) ([]telemetry.EventStreamState, error) {
	states, err := outbox.DeliveryState(ctx)
	if err != nil {
		return nil, err
	}
	rendered := make([]telemetry.EventStreamState, 0, len(states))
	for _, state := range states {
		rendered = append(rendered, telemetry.EventStreamState{
			PayloadKind:          state.PayloadKind,
			Undelivered:          state.Undelivered,
			OldestUndeliveredAge: state.OldestUndeliveredAge,
			SetAside:             state.SetAside,
			DeliveryFailing:      state.DeliveryFailing,
		})
	}
	return rendered, nil
}

// refusedPins remembers the last release pin this node refused,
// so the refusal is told once per pinned release rather than once per
// desired state revision that carries the same pin.
type refusedPins struct {
	mu   sync.Mutex
	last string
}

// refuseOnce reports whether this pinned version is newly refused.
func (r *refusedPins) refuseOnce(pinnedVersion string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last == pinnedVersion {
		return false
	}
	r.last = pinnedVersion
	return true
}

// nodeDownloads are every download the node's maintenance pauses: model
// weights and model images. images is nil on a node without a container
// runtime.
type nodeDownloads struct {
	weights *modelweights.Reconciler
	images  *modelimages.Reconciler
}

func (d nodeDownloads) PauseDownloads() {
	d.weights.PauseDownloads()
	if d.images != nil {
		d.images.PauseDownloads()
	}
}

func (d nodeDownloads) ResumeDownloads() {
	d.weights.ResumeDownloads()
	if d.images != nil {
		d.images.ResumeDownloads()
	}
}

// jobStopOnExitLimit bounds the stop of the running replica jobs when the
// process stops: a job's container stop is 10 seconds, and the jobs stop side
// by side, inside the service's stop timeout.
const jobStopOnExitLimit = 30 * time.Second
