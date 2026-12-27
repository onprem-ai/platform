package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

const startUsage = `Usage: onprem-ai-ctl start

  Start the control plane installed on this machine, as root, and keep it
  running: after a reboot, and when one of its services stops or is removed,
  the systemd unit onprem-ai-control-plane.service starts it again. start
  applies the config file /etc/onprem-ai/control-plane/config.env, enables
  that unit, starts every service of the installed release, and waits until
  each is healthy; it names the one that is not, with the command that shows
  its log. On a running control plane it starts again only the services whose
  settings changed.

  A config file with a mistake does not keep the control plane from running:
  it starts with the settings it had before, and the command names the line
  and the fix. The same holds when it does not become healthy with changed
  settings.

  It downloads nothing and changes no secret or data: it runs the release that
  is installed. A release whose images are missing on this machine is refused
  with the reason; run sudo onprem-ai-ctl install to download them. After
  onprem-ai-ctl stop, start is the way back.

  Exit status: 0 it runs with the settings of the config file; 1 it does not
  run, or it runs with the settings it had before. The message says which.
`

const stopUsage = `Usage: onprem-ai-ctl stop

  Stop the control plane on this machine, as root, and keep it stopped, also
  after a reboot, until onprem-ai-ctl start. It waits until every service has
  stopped. Each stops cleanly within its shutdown time (the database within 60
  seconds, which is enough to finish writing; only then is it ended, and it
  recovers at its next start as after a power cut). No container, setting,
  secret or data is removed. It acts on this machine only, and asks no question:
  run onprem-ai-ctl status first to see what runs.

  While it is stopped, nobody can sign in, and API clients get no answer from
  the API gateway. Inference nodes keep their models loaded and show as not
  connected; they reconnect by themselves after start.
`

const restartUsage = `Usage: onprem-ai-ctl restart

  onprem-ai-ctl stop, then onprem-ai-ctl start, as root: every service of the
  control plane stops cleanly and starts again with the settings of the config
  file /etc/onprem-ai/control-plane/config.env. A file with a mistake stops
  nothing: the command names the line and the fix. Nothing is downloaded or
  removed. To apply an edit of the config file, use onprem-ai-ctl config apply
  instead: it restarts only what needs it.
`

const statusUsage = `Usage: onprem-ai-ctl status [--json]

  Show the control plane on this machine, as root (only root reaches its
  container engine): the installed release, whether it is kept running or
  stopped by an operator (onprem-ai-ctl stop), whether it runs with the
  settings of the config file, the inference nodes that have not moved after a
  change of their port, every service's state and health, the automatic repairs
  of the last 24 hours, an update or other onprem-ai-ctl command that is running
  now, and when a service's next automatic repair waits after repeated failures.
  Changes nothing.

  Exits 0 when every service is healthy. Exits 1 when one is not, when the
  control plane is stopped by an operator, or when the status cannot be read;
  the report or the error line says which. --json writes the report also then.

  --json   the same as one JSON object, for scripts
`

const runUsage = `Usage: onprem-ai-ctl run

  Keeps the control plane on this machine running. It is run only by the systemd
  unit onprem-ai-control-plane.service, which onprem-ai-ctl start and install
  enable; it refuses to run from a terminal.

  At boot it applies the config file and starts the installed release, each
  service after the ones it needs.
  Then, every 30 seconds:
  - a service that stopped, or whose container was removed, is started again;
    when several are down, the whole control plane is started once, in order;
  - a service that stays unhealthy for 3 minutes is restarted if it keeps no
    data; the database, object storage, the metrics store and Redis are
    reported instead, and a service whose dependency is unhealthy is left alone;
  - a service that crashes again and again is reported;
  - after a change of the port inference nodes connect to, the port before is
    closed once every inference node has moved (checked every 2 minutes);
  - after a change of the web UI's port in the web UI or through MCP, the port
    before is closed once somebody has signed in on the new one.
  Every second it looks for a change of this machine's addresses and ports made
  in the web UI or through MCP: it writes it into the config file and applies the
  file. A change the control plane does not become healthy with is taken back.

  The first failed start of a service writes an error report (sudo onprem-ai-ctl
  error-reports list). After 3 starts in 15 minutes, it is started again only
  after 15 minutes, then once every hour, until it stays healthy.

  It downloads nothing, and a repair applies no edit of the config file. It does
  nothing while an update, install, start or stop runs, or while the control
  plane is stopped by an operator. Every action is in the journal (journalctl -u
  onprem-ai-control-plane) and in sudo onprem-ai-ctl status.
`

func newOperator(environment controlPlaneEnvironmentValues, stdout io.Writer) controlplane.Operator {
	return controlplane.Operator{
		Layout: environment.machine.layout, Machine: environment.machine.machine,
		Stack: environment.machine.stackOn(false), Keeper: environment.machine.keeper(),
		Engine: environment.machine.engine, Firewall: controlplane.FirewallCommand{},
		Say:    func(format string, arguments ...any) { _, _ = fmt.Fprintf(stdout, "==> "+format+"\n", arguments...) },
		Output: stdout,
	}
}

func runStartCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl start", flag.ContinueOnError)
	if code, proceed := parseFlags(flags, args, startUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "start", stderr) {
		return 1
	}
	if code := machineResult(newOperator(environment, stdout).Start(ctx), "onprem-ai-ctl start", environment, stderr); code != 0 {
		return code
	}
	_, _ = fmt.Fprintln(stdout, "==> The control plane runs, and is kept running also after a reboot.")
	return 0
}

func runStopCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl stop", flag.ContinueOnError)
	if code, proceed := parseFlags(flags, args, stopUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "stop", stderr) {
		return 1
	}
	if code := machineResult(newOperator(environment, stdout).Stop(ctx), "onprem-ai-ctl stop", environment, stderr); code != 0 {
		return code
	}
	_, _ = fmt.Fprintln(stdout, "==> The control plane is stopped, and stays stopped after a reboot until sudo onprem-ai-ctl start.")
	return 0
}

func runRestartCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl restart", flag.ContinueOnError)
	if code, proceed := parseFlags(flags, args, restartUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "restart", stderr) {
		return 1
	}
	operator := newOperator(environment, stdout)
	// The config file first: a file with a mistake stops nothing.
	if code := machineResult(operator.CheckConfigFile(), "onprem-ai-ctl restart", environment, stderr); code != 0 {
		return code
	}
	if code := machineResult(operator.Stop(ctx), "onprem-ai-ctl restart", environment, stderr); code != 0 {
		return code
	}
	if code := machineResult(operator.Start(ctx), "onprem-ai-ctl restart", environment, stderr); code != 0 {
		return code
	}
	_, _ = fmt.Fprintln(stdout, "==> The control plane runs again, and is kept running also after a reboot.")
	return 0
}

func runStatusCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl status", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "")
	if code, proceed := parseFlags(flags, args, statusUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "status", stderr) {
		return 1
	}
	status, err := newOperator(environment, stdout).ReadStatus(ctx)
	if err != nil {
		return machineResult(err, "onprem-ai-ctl status", environment, stderr)
	}
	healthy := status.ServicesError == "" && len(status.Services) > 0 && status.StoppedBy == nil
	for _, service := range status.Services {
		if !status.Done(service) && (!service.Running() || (service.Health != "" && service.Health != "healthy")) {
			healthy = false
		}
	}
	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(status); err != nil {
			return machineResult(err, "onprem-ai-ctl status", environment, stderr)
		}
	} else {
		printStatus(stdout, status)
	}
	if !healthy {
		return 1
	}
	return 0
}

func printStatus(stdout io.Writer, status controlplane.Status) {
	release := status.Release
	if release == "" {
		release = "not recorded"
	}
	at := func(moment time.Time) string { return moment.Local().Format("2006-01-02 15:04:05 MST") }
	_, _ = fmt.Fprintf(stdout, "Release:      %s, on %s\n", release, status.Engine)
	switch {
	case status.StoppedBy != nil:
		_, _ = fmt.Fprintf(stdout, "Kept running: no, stopped by %s at %s; it stays stopped, also after a reboot, until sudo onprem-ai-ctl start\n",
			status.StoppedBy.Command, at(status.StoppedBy.StoppedAt))
	case !status.Keeper.Available:
		_, _ = fmt.Fprintln(stdout, "Kept running: no, this machine has no systemd; run sudo onprem-ai-ctl start after each restart of the machine or of Docker Desktop")
	case status.Keeper.Enabled && status.Keeper.Active:
		_, _ = fmt.Fprintf(stdout, "Kept running: yes, by %s: it starts the control plane after a reboot, and starts a stopped service again\n", controlplane.KeeperUnitName)
	case status.Keeper.Enabled && status.Keeper.Starting:
		_, _ = fmt.Fprintf(stdout, "Kept running: yes, by %s: it is starting the control plane now\n", controlplane.KeeperUnitName)
	default:
		_, _ = fmt.Fprintf(stdout, "Kept running: NO, %s is %s; run sudo onprem-ai-ctl start\n", controlplane.KeeperUnitName, unitWords(status.Keeper))
	}
	_, _ = fmt.Fprintf(stdout, "Config file:  %s\n", configFileWords(status.ConfigFile))
	if status.NodePortChange != nil {
		_, _ = fmt.Fprintf(stdout, "Node port:    %s\n", strings.Join(status.NodePortChange.Lines(len(status.NodePortChange.NotMoved)), "\n              "))
	}
	if status.LockHeldBy != nil {
		_, _ = fmt.Fprintf(stdout, "Running now:  %s; do not stop it\n", status.LockHeldBy.Describe(time.Now()))
	}
	if status.KeeperState != nil && !status.KeeperState.LastRound.IsZero() {
		line := fmt.Sprintf("Last check:   %s, %s", at(status.KeeperState.LastRound), activityWords(status.KeeperState.Activity))
		if status.KeeperState.Reason != "" {
			line += " (" + status.KeeperState.Reason + ")"
		}
		_, _ = fmt.Fprintln(stdout, line)
	}
	_, _ = fmt.Fprintln(stdout)
	if status.ServicesError != "" {
		_, _ = fmt.Fprintf(stdout, "The services cannot be listed: %s\n", status.ServicesError)
	} else {
		table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(table, "SERVICE\tSTATE\tHEALTH CHECK")
		for _, service := range status.Services {
			health := service.Health
			if health == "" {
				health = "no health check"
			}
			state := service.State
			switch {
			case status.Done(service):
				state, health = "done (a one-time step)", "-"
			case service.State == "exited":
				state = fmt.Sprintf("stopped (exit code %d)", service.ExitCode)
			}
			_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", service.Service, state, health)
		}
		_ = table.Flush()
	}
	if status.KeeperState != nil {
		var waiting []string
		for name, track := range status.KeeperState.Services {
			if track != nil && track.NextRepair != nil && track.NextRepair.After(time.Now()) {
				waiting = append(waiting, fmt.Sprintf("  %s: it did not stay healthy after repeated starts; next start at %s", name, at(*track.NextRepair)))
			}
		}
		if len(waiting) > 0 {
			sort.Strings(waiting)
			_, _ = fmt.Fprintln(stdout, "\nWaiting before the next automatic start:")
			for _, line := range waiting {
				_, _ = fmt.Fprintln(stdout, line)
			}
		}
	}
	if status.KeeperState != nil && len(status.KeeperState.Recent) > 0 {
		_, _ = fmt.Fprintln(stdout, "\nAutomatic actions in the last 24 hours:")
		for _, repair := range status.KeeperState.Recent {
			line := fmt.Sprintf("  %s  %s: %s, because %s", at(repair.At), repair.Service, actionWords(repair), repair.Reason)
			if repair.Error != "" {
				line += "; it did not become healthy: " + errorreports.Crop(strings.Join(strings.Fields(repair.Error), " "), 300)
			}
			if repair.ErrorReportID != "" {
				line += " (error report " + repair.ErrorReportID + ")"
			}
			_, _ = fmt.Fprintln(stdout, line)
		}
	}
	for _, problem := range status.ReadingProblem {
		_, _ = fmt.Fprintf(stdout, "\nCould not read: %s\n", problem)
	}
}

// activityWords is what the last check did, in words.
func activityWords(activity string) string {
	switch activity {
	case "kept":
		return "every service checked"
	case "stopped by an operator":
		return "nothing checked, because an operator stopped the control plane"
	case "failed":
		return "the check failed"
	}
	return activity
}

// actionWords is one automatic action, in words that say whether it worked.
func actionWords(repair controlplane.Repair) string {
	switch repair.Action {
	case "started":
		return "started again"
	case "restarted":
		return "restarted"
	case "failed":
		return "started again"
	case "reported":
		return "reported, not restarted"
	}
	return repair.Action
}

// configFileWords says whether the control plane runs with the settings of the
// config file, and what to do when it does not.
func configFileWords(file controlplane.ConfigFileStatus) string {
	switch {
	case file.Path == "":
		return "not read, see below"
	case !file.Exists:
		return fmt.Sprintf("%s does not exist; the control plane runs with the settings it has", file.Path)
	case len(file.Mistakes) > 0:
		return fmt.Sprintf("NOT APPLIED, %s has a mistake; the control plane runs with the settings it had before\n                - %s\n              Correct it, then run sudo onprem-ai-ctl config apply",
			file.Path, strings.Join(file.Mistakes, "\n                - "))
	case len(file.EditsNotApplied) > 0:
		return fmt.Sprintf("edits not applied yet: %s; run sudo onprem-ai-ctl config apply", strings.Join(file.EditsNotApplied, ", "))
	default:
		return fmt.Sprintf("applied, %s", file.Path)
	}
}

func unitWords(state controlplane.KeeperUnitState) string {
	switch {
	case !state.Installed:
		return "not installed"
	case !state.Enabled:
		return "not enabled"
	default:
		return "not running"
	}
}

func runKeeperCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl run", flag.ContinueOnError)
	if code, proceed := parseFlags(flags, args, runUsage, stdout, stderr); !proceed {
		return code
	}
	if os.Getenv("INVOCATION_ID") == "" && os.Getenv("NOTIFY_SOCKET") == "" {
		_, _ = fmt.Fprintf(stderr, "Error: onprem-ai-ctl run is run only by the systemd unit %s; it is not for a terminal. "+
			"To start the control plane and keep it running, run sudo onprem-ai-ctl start. Nothing was changed.\n", controlplane.KeeperUnitName)
		return 2
	}
	if !requireMachine(environment, "run", stderr) {
		return 1
	}
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	program, _ := os.Executable()
	logLine := func(format string, arguments ...any) { _, _ = fmt.Fprintf(stdout, format+"\n", arguments...) }
	if refreshKeeperUnit(ctx, environment.machine.layout, program, folderWritable, runSystemdRun, logLine) {
		// systemd starts the keeper again (Restart=always), under the unit
		// just written.
		return 0
	}
	started := programFingerprint(program)
	ticker := time.NewTicker(controlplane.KeeperRound)
	defer ticker.Stop()
	requests := time.NewTicker(controlplane.SettingsRequestInterval)
	defer requests.Stop()
	loop := keeperLoop{
		keeper: &controlplane.Keeper{
			Layout: environment.machine.layout, Machine: environment.machine.machine, Stack: environment.machine.stackOn(false),
			Firewall: controlplane.FirewallCommand{},
			Logger:   func(format string, arguments ...any) { _, _ = fmt.Fprintf(stdout, format+"\n", arguments...) },
			Report:   func(failure controlplane.KeeperFailure) string { return keeperReport(environment, failure, stderr) },
			Alive:    func() { notify("WATCHDOG=1") },
			// The control plane looks for the record twice a second.
			BeforeRequestedRestart: func() { time.Sleep(3 * time.Second) },
		},
		rounds:         ticker.C,
		requests:       requests.C,
		notify:         notify,
		programChanged: func() bool { return programFingerprint(program) != started },
	}
	if loop.run(ctx) == loopProgramChanged {
		return reexec(stderr)
	}
	return 0
}

// refreshKeeperUnit writes this release's keeper unit when the keeper runs
// under the unit of a release before, and answers true then: the keeper
// exits, and systemd starts it again under the new unit. An update through
// the update job places the new program but cannot reach systemd, so the
// keeper's process (the same pid, reexec) keeps the old unit's sandbox, which
// lets it write only the paths that release named (ProtectSystem=strict,
// ReadWritePaths): with the data in the data folder it could take no lock and
// record nothing, and without the config file's folder it could not move the
// addresses there that an update hands over. The sandbox makes the unit file read-only too, so the unit
// is written by this program outside it, as a transient unit of systemd
// (systemd-run onprem-ai-ctl keeper-unit). The test is the write itself: once
// the unit allows it, nothing is done, so the keeper never loops.
func refreshKeeperUnit(ctx context.Context, layout controlplane.Layout, program string,
	writable func(directory string) (bool, error), systemdRun func(ctx context.Context, arguments ...string) (string, error),
	log func(format string, arguments ...any)) bool {
	if layout.DataDirectory() == layout.Directory || program == "" {
		return false
	}
	folder := layout.DataDirectory()
	canWrite, err := writable(layout.StateDirectory())
	if err == nil && canWrite {
		folder = layout.AdministratorConfigDirectory()
		canWrite, err = writable(folder)
		if errors.Is(err, fs.ErrNotExist) {
			// The new unit's own command makes the folder.
			canWrite, err = false, nil
		}
	}
	if err != nil || canWrite {
		return false
	}
	log("The keeper runs under the unit of a release before, which may not write %s; onprem-ai-ctl writes the unit of this release, and systemd starts the keeper again under it.", folder)
	output, err := systemdRun(ctx, controlplane.KeeperUnitRefreshArguments(program)...)
	if err != nil {
		log("The keeper's unit could not be written (%v: %s); the keeper goes on without writing %s. Run sudo onprem-ai-ctl start on this machine to write it.",
			err, strings.TrimSpace(output), folder)
		return false
	}
	return true
}

// folderWritable answers whether a file can be created in directory, and
// an error when the answer is not "read-only": only a read-only file system
// says the unit forbids the write.
func folderWritable(directory string) (bool, error) {
	file, err := os.CreateTemp(directory, ".keeper-write-check-*")
	if err == nil {
		name := file.Name()
		_ = file.Close()
		_ = os.Remove(name)
		return true, nil
	}
	if errors.Is(err, syscall.EROFS) {
		return false, nil
	}
	return false, err
}

// runSystemdRun runs systemd-run with arguments and answers its output.
func runSystemdRun(ctx context.Context, arguments ...string) (string, error) {
	output, err := exec.CommandContext(ctx, "systemd-run", arguments...).CombinedOutput() //nolint:gosec // fixed program; the arguments are this program's own path and name
	return string(output), err
}

// runKeeperUnitCommand writes and enables the keeper's units of this release:
// run by the keeper through systemd-run (refreshKeeperUnit); absent from the
// usage.
func runKeeperUnitCommand(ctx context.Context, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	if !requireMachine(environment, "keeper-unit", stderr) {
		return 1
	}
	if err := environment.machine.keeper().Install(ctx, environment.machine.layout, environment.machine.engine); err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: the keeper's unit could not be written: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Wrote the units of %s for %s.\n", controlplane.KeeperUnitName, environment.machine.layout.DataDirectory())
	return 0
}

// loopEnd is why the keeper's loop ended.
type loopEnd int

const (
	loopStopped loopEnd = iota
	loopProgramChanged
)

// keeperLoop is onprem-ai-ctl run's loop, with what it waits on and whom it
// tells passed in, so a test drives it round by round.
type keeperLoop struct {
	keeper *controlplane.Keeper
	// rounds delivers one value per round.
	rounds <-chan time.Time
	// requests delivers one value each time the keeper looks for a change of
	// the settings from the web UI or MCP.
	requests <-chan time.Time
	// notify sends a line of systemd's notify protocol.
	notify func(state string)
	// programChanged answers whether the program file was replaced (an
	// update placed its release's program): the keeper then starts the new
	// program, which follows that release's rules.
	programChanged func() bool
}

func (l keeperLoop) run(ctx context.Context) loopEnd {
	if err := l.keeper.Start(ctx); err != nil && ctx.Err() != nil {
		l.keeper.Log("The start was not finished, because %s is being stopped: %v", controlplane.KeeperUnitName, err)
	} else if err != nil {
		// The keeper keeps going: a stack that did not come up is what its
		// rounds repair. The report names the reason.
		l.keeper.Fail(controlplane.KeeperFailure{Service: controlplane.StackService, Code: "control-plane-not-started",
			Message: fmt.Sprintf("The control plane did not start when %s started (%v). It is checked again every %s; sudo onprem-ai-ctl status shows its services.",
				controlplane.KeeperUnitName, err, "30 seconds")})
	}
	l.keeper.AnswerSettings()
	l.notify("READY=1")
	for {
		requested := false
		select {
		case <-ctx.Done():
			l.notify("STOPPING=1")
			return loopStopped
		case <-l.requests:
			requested = true
		case <-l.rounds:
		}
		if l.programChanged() {
			l.keeper.Log("onprem-ai-ctl was replaced by an update; %s starts the new program.", controlplane.KeeperUnitName)
			return loopProgramChanged
		}
		if requested {
			l.keeper.TakeSettingsRequest(ctx)
			continue
		}
		// Round reports its own failures; the error is only for the tests.
		_, _ = l.keeper.Round(ctx)
		l.keeper.AnswerSettings()
		l.notify("WATCHDOG=1")
	}
}

// programFingerprint identifies the program file's content cheaply: its
// size and modification time (an update writes a new file and renames it).
func programFingerprint(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d %d", info.Size(), info.ModTime().UnixNano())
}

// reexec replaces this process with the install directory's program, which an
// update just replaced. systemd keeps the unit's process: the same pid runs
// the new program.
func reexec(stderr io.Writer) int {
	program, err := os.Executable()
	if err == nil {
		err = syscall.Exec(program, os.Args, os.Environ()) //nolint:gosec // this program's own file, which only root writes
	}
	_, _ = fmt.Fprintf(stderr, "could not start the new program (%v); systemd starts it again\n", err)
	return 1
}

// notify sends one line of systemd's notify protocol to $NOTIFY_SOCKET; it
// does nothing outside a Type=notify unit.
func notify(state string) {
	socket := os.Getenv("NOTIFY_SOCKET")
	if socket == "" {
		return
	}
	if strings.HasPrefix(socket, "@") {
		socket = "\x00" + socket[1:]
	}
	connection, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		return
	}
	defer func() { _ = connection.Close() }()
	_, _ = connection.Write([]byte(state))
}

// keeperReport writes one error report for a failure the keeper met and
// answers its id; repeats within the store's window are counted into it.
func keeperReport(environment controlPlaneEnvironmentValues, failure controlplane.KeeperFailure, stderr io.Writer) string {
	store := keeperErrorReports(environment)
	report, err := store.Record(errorreports.Failure{
		Domain:             "control-plane",
		Operation:          "keep the control plane running: " + failure.Service,
		Message:            failure.Message,
		ExceptionClassName: failure.Code,
		StackTrace:         fmt.Sprintf("%s: %s at %s", failure.Code, failure.Message, time.Now().UTC().Format(time.RFC3339)),
		Files:              reportFiles(failure.Diagnostics),
	}, time.Now())
	var cleanup *errorreports.CleanupError
	if errors.As(err, &cleanup) {
		_, _ = fmt.Fprintf(stderr, "error report %s in %s: %v\n", report.ErrorReportID, store.Directory, err)
		return report.ErrorReportID
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "could not write an error report in %s: %v\n", store.Directory, err)
		return ""
	}
	return report.ErrorReportID
}

// keeperErrorReports is where the keeper keeps its reports: the install
// directory's state, the one place its unit may write.
func keeperErrorReports(environment controlPlaneEnvironmentValues) errorreports.Store {
	return errorreports.Store{Directory: environment.machine.machine.Path(environment.machine.layout.KeeperErrorReportsDirectory())}
}

// runShutdownStop stops the control plane's services in their order, without
// recording an operator's stop: the stop of onprem-ai-control-plane-shutdown.service.
// It acts only while the machine shuts down; stopped otherwise (an
// uninstall, systemctl stop), it changes nothing.
func runShutdownStop(ctx context.Context, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	if !shuttingDown() {
		_, _ = fmt.Fprintln(stdout, "The machine is not shutting down; the control plane is left as it is.")
		return 0
	}
	if environment.machine.engine.Recorded() == controlplane.EnginePodman {
		// Podman's API service is gone at shutdown (it exits when idle), and
		// systemd stops each container itself with the service's own
		// shutdown time and stop signal: the database's 60 seconds included.
		_, _ = fmt.Fprintln(stdout, "On Podman the system stops each part of the control plane with its own shutdown time; nothing to do.")
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, controlplane.ShutdownStopTimeout-15*time.Second)
	defer cancel()
	operator := newOperator(environment, stdout)
	if err := operator.StopForShutdown(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "The control plane's services were not all stopped before the shutdown: %v\n", err)
		return 1
	}
	return 0
}

// shuttingDown answers whether systemd stops the machine now.
func shuttingDown() bool {
	output, _ := exec.Command("systemctl", "is-system-running").Output() //nolint:gosec // a fixed systemctl query
	state := strings.TrimSpace(string(output))
	return state == "stopping"
}
