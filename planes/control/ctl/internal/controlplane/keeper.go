package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// KeepRunningLabel is the label a release puts on a service to say what the
// keeper does when the service stays unhealthy. RestartWhenUnhealthy: restart
// it (a stateless service). Any other value, or none: report it and never
// restart it for its health (the database, object storage, the metrics store,
// Redis: a restart during a long checkpoint turns slowness into an outage).
// Every service is started again when it is missing or stopped.
const (
	KeepRunningLabel     = "ai.onprem.keep-running"
	RestartWhenUnhealthy = "restart-when-unhealthy"
)

// Keeper's timing (docs/architecture/keep-running.md).
const (
	// KeeperRound is how often the keeper looks at the stack.
	KeeperRound = 30 * time.Second
	// RepairStreakWindow and RepairStreakLimit: a service repaired this many
	// times within the window gets one error report and a backoff.
	RepairStreakWindow = 15 * time.Minute
	RepairStreakLimit  = 3
	// UnhealthyGrace is how long a service may stay unhealthy before the
	// keeper acts: longer than any health check's own retries in the release.
	UnhealthyGrace = 3 * time.Minute
	// ServiceStartTimeout is how long a repair waits for the service.
	ServiceStartTimeout = 5 * time.Minute
	// ListTimeout is how long the keeper waits for the engine to list the
	// services: a hung engine socket ends a round, never holds the lock.
	ListTimeout = time.Minute
	// KeeperCallTimeout is the longest single engine call of the keeper (a
	// start of the whole stack), with a margin; WatchdogInterval is longer.
	KeeperCallTimeout = HealthTimeout + 2*time.Minute
	// KeeperLockWait is how long the keeper's start waits for the lock (an
	// update holds it for up to its own timeouts).
	KeeperLockWait = 25 * time.Minute
)

// StackService names the whole control plane in the keeper's records, when a
// repair starts every service at once.
const StackService = "control plane"

// backoffSteps are the waits between repairs of a service after a streak:
// 15 minutes, then every hour.
var backoffSteps = []time.Duration{15 * time.Minute, time.Hour}

// OperatorStop is the record that keeps the control plane stopped until
// onprem-ai-ctl start: written by onprem-ai-ctl stop, and by the recovery of an
// update whose database could not be put back (RecoverInterruptedUpdate), so
// the release before it is not started on a database it refuses. Command
// names who stopped it.
type OperatorStop struct {
	StoppedAt time.Time `json:"stopped_at"`
	Command   string    `json:"command"`
}

// ReadOperatorStop answers the stop record, or nil when the control plane is
// not stopped by an operator. A record that cannot be read is an error: the
// keeper never guesses whether a person wanted the plane stopped.
func (m Machine) ReadOperatorStop(layout Layout) (*OperatorStop, error) {
	content, err := m.ReadFile(layout.OperatorStopFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", layout.OperatorStopFile(), err)
	}
	var stop OperatorStop
	if err := json.Unmarshal(content, &stop); err != nil {
		return nil, fmt.Errorf("%s is not readable (%w); remove it with onprem-ai-ctl start, or by hand to keep the control plane running", layout.OperatorStopFile(), err)
	}
	return &stop, nil
}

// Repair is one thing the keeper did, or found it could not do, to one service.
type Repair struct {
	At      time.Time `json:"at"`
	Service string    `json:"service"`
	// Action is started, restarted, reported (a stateful service that stays
	// unhealthy, or a one-shot that failed) or failed (the repair did not work).
	Action string `json:"action"`
	Reason string `json:"reason"`
	// Error is why a repair did not work; empty when it did.
	Error string `json:"error,omitempty"`
	// ErrorReportID names the report written for this service's streak.
	ErrorReportID string `json:"error_report_id,omitempty"`
}

// ServiceTrack is the keeper's memory of one service between rounds.
type ServiceTrack struct {
	// UnhealthySince is when the keeper first saw the service unhealthy.
	UnhealthySince *time.Time `json:"unhealthy_since,omitempty"`
	// Repairs are the times of its recent repairs, for the streak.
	Repairs []time.Time `json:"repairs,omitempty"`
	// NextRepair is the earliest time of its next repair after a streak.
	NextRepair *time.Time `json:"next_repair,omitempty"`
	// BackoffStep counts the waits since the streak began: 1 after the first
	// (15 minutes), 2 and more after the next (every hour).
	BackoffStep int `json:"backoff_step,omitempty"`
	// ReportID is the error report of the current streak, named on each of
	// its repairs; empty while the service is well.
	ReportID string `json:"error_report_id,omitempty"`
	// Reported is true once its stateful health, crash loop or one-shot
	// failure was reported, until it recovers.
	Reported bool `json:"reported,omitempty"`
	// StartingSince is when the keeper first saw it running with its health
	// check still starting, or restarted by the engine (a crash loop).
	StartingSince *time.Time `json:"starting_since,omitempty"`
}

// KeeperState is what the keeper keeps between rounds and across its own
// restarts, and what status and doctor show: state/keeper.json.
type KeeperState struct {
	// LastRound is the end of the keeper's last round.
	LastRound time.Time `json:"last_round"`
	// Release is the release the last round kept.
	Release string `json:"release"`
	// Activity is what the last round did: kept, stopped by an operator, skipped
	// (another command held the lock), or failed (with the reason).
	Activity string `json:"activity"`
	Reason   string `json:"reason,omitempty"`
	// Services are the per-service tracks.
	Services map[string]*ServiceTrack `json:"services"`
	// Recent are the repairs of the last 24 hours, newest last.
	Recent []Repair `json:"recent"`
	// BootID is the start of the machine (Keeper.BootID) in which the keeper
	// last started the control plane. Another one now means that the machine
	// started since.
	BootID string `json:"boot_id,omitempty"`
}

// ReadKeeperState reads the keeper's record; a missing one is empty.
func (m Machine) ReadKeeperState(layout Layout) (KeeperState, error) {
	state := KeeperState{Services: map[string]*ServiceTrack{}}
	content, err := m.ReadFile(layout.KeeperFile())
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, fmt.Errorf("could not read %s: %w", layout.KeeperFile(), err)
	}
	if err := json.Unmarshal(content, &state); err != nil {
		// The record is the keeper's own memory, rebuilt in a few rounds: an
		// unreadable one starts fresh, with the reason in the caller's log.
		return KeeperState{Services: map[string]*ServiceTrack{}}, fmt.Errorf("%s is not readable (%w); the keeper starts with no history", layout.KeeperFile(), err)
	}
	if state.Services == nil {
		state.Services = map[string]*ServiceTrack{}
	}
	return state, nil
}

func (m Machine) writeKeeperState(layout Layout, state KeeperState) error {
	content, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return m.WriteFile(layout.KeeperFile(), append(content, '\n'), 0o644)
}

// Keeper keeps the installed release running: the work of onprem-ai-ctl run,
// one round at a time. It keeps its record in memory for the life of its
// process and writes state/keeper.json only for status and doctor to read, so
// a disk that is full does not reset its count of repairs.
type Keeper struct {
	Layout  Layout
	Machine Machine
	Stack   engine.Stack
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Logger receives one line per decision.
	Logger func(format string, arguments ...any)
	// Report writes one error report for a failure the operator must see and
	// answers its id; the store counts repeats of one cause into one report.
	// nil writes none.
	Report func(failure KeeperFailure) string
	// Alive tells the service manager that the keeper is alive; it is called
	// between engine calls and while the keeper waits for the lock. nil does
	// nothing.
	Alive func()
	// BootID names the current start of the machine: another value after each
	// one, empty where the system names none (macOS). nil reads Linux's.
	BootID func() (string, error)
	// Firewall lets the published ports in where the engine does not; nil
	// leaves the machine's firewall alone.
	Firewall Firewall
	// BeforeRequestedRestart is called once a change from the web UI or MCP is
	// recorded as begun and before the services restart on it, so the person or
	// agent still gets an answer through them. nil does not wait.
	BeforeRequestedRestart func()

	state  *KeeperState
	loaded bool
	// nextNodePortCheck is when the port inference nodes used before a change
	// is looked at again.
	nextNodePortCheck time.Time
	// unreadableRequest is why the last settings request could not be read, so
	// it is said once.
	unreadableRequest string
}

// KeeperFailure is one failure the keeper reports: a service it could not keep
// running, a stateful service that stays unhealthy, or a round that could not
// look at the stack.
type KeeperFailure struct {
	Service string
	Code    string
	Message string
	// Diagnostics is what the services said when a start the keeper made did
	// not become healthy; the failure's error report keeps them as files.
	Diagnostics []engine.DiagnosticFile
}

func (k *Keeper) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

func (k *Keeper) log(format string, arguments ...any) {
	if k.Logger != nil {
		k.Logger(format, arguments...)
	}
}

func (k *Keeper) alive() {
	if k.Alive != nil {
		k.Alive()
	}
}

// Fail logs a failure and writes its error report in one step, and answers
// the report's id: the keeper reports every failure through it, so none is
// logged without a report.
func (k *Keeper) Fail(failure KeeperFailure) string {
	return k.fail(failure)
}

// Log writes one line to the keeper's log.
func (k *Keeper) Log(format string, arguments ...any) {
	k.log(format, arguments...)
}

func (k *Keeper) fail(failure KeeperFailure) string {
	id := ""
	if k.Report != nil {
		id = k.Report(failure)
	}
	if id != "" {
		k.log("%s (error report %s)", failure.Message, id)
	} else {
		k.log("%s", failure.Message)
	}
	return id
}

// call runs one engine call on its own deadline, on a context that the
// keeper's own stop does not cancel: a stop of the unit lets the engine
// finish what it began (a container half re-created would stay so until the
// next boot), and the keeper exits after the call.
func (k *Keeper) call(timeout time.Duration, operation func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := operation(ctx)
	k.alive()
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("the container engine did not answer within %s: %w", words(timeout), err)
	}
	return err
}

// record is the keeper's record, read from state/keeper.json once.
func (k *Keeper) record() *KeeperState {
	if k.loaded {
		return k.state
	}
	k.loaded = true
	state, err := k.Machine.ReadKeeperState(k.Layout)
	if err != nil {
		k.log("%v", err)
	}
	now := k.now()
	for _, track := range state.Services {
		// A clock that jumped back must not freeze a repair for a year.
		if track.NextRepair != nil && track.NextRepair.After(now.Add(time.Hour)) {
			limit := now.Add(time.Hour)
			track.NextRepair = &limit
		}
	}
	state.Recent = slices.DeleteFunc(state.Recent, func(r Repair) bool { return r.At.After(now.Add(time.Minute)) })
	k.state = &state
	return k.state
}

func (k *Keeper) save() {
	if err := k.Machine.writeKeeperState(k.Layout, *k.record()); err != nil {
		k.log("The record that onprem-ai-ctl status shows could not be written (%v); the keeper goes on with its record in memory.", err)
	}
}

// Start brings the stack to the installed release once, under the lock: the
// keeper's first act after the machine starts. It answers nil when the plane
// is stopped by an operator, or kept stopped because an interrupted update's
// database could not be put back (reported), without starting anything.
func (k *Keeper) Start(ctx context.Context) error {
	waitCtx, cancel := context.WithTimeout(ctx, KeeperLockWait)
	defer cancel()
	lock, err := k.Machine.AcquireLock(waitCtx, k.Layout, LockHolder{Command: "onprem-ai-ctl run (start)", Place: PlaceHere(false)},
		func(holder LockHolder) {
			k.alive()
			k.log("Waiting for %s before starting the control plane.", holder.Describe(k.now()))
		})
	if err != nil {
		return fmt.Errorf("the control plane was not started, because %s was still running after %s: %w",
			k.Machine.ReadLockHolder(k.Layout).Describe(k.now()), words(KeeperLockWait), err)
	}
	defer lock.Release()
	bootID := k.bootID()
	if err := k.startLocked(ctx, bootID); err != nil {
		return err
	}
	if bootID != "" {
		k.record().BootID = bootID
		k.save()
	}
	return nil
}

// bootIDFile is where Linux names the current start of the machine.
const bootIDFile = "/proc/sys/kernel/random/boot_id"

func (k *Keeper) bootID() string {
	read := k.BootID
	if read == nil {
		read = func() (string, error) {
			content, err := os.ReadFile(bootIDFile)
			if errors.Is(err, fs.ErrNotExist) { // not Linux
				return "", nil
			}
			return strings.TrimSpace(string(content)), err
		}
	}
	bootID, err := read()
	if err != nil {
		k.log("Could not read whether this machine started since the last check (%v). The config file is applied only when no service runs.", err)
	}
	return bootID
}

// startLocked is Start's work, with the lock held.
func (k *Keeper) startLocked(ctx context.Context, bootID string) error {
	stop, err := k.Machine.ReadOperatorStop(k.Layout)
	if err != nil {
		return err
	}
	if stop != nil {
		k.log("The control plane was stopped by %s at %s; it stays stopped until sudo onprem-ai-ctl start.", stop.Command, clock(stop.StoppedAt))
		return nil
	}
	recovered, err := k.recoverUpdate()
	if err != nil {
		// A database that could not be put back keeps the control plane
		// stopped (RecoverInterruptedUpdate): reported here with its next
		// step, and nothing is started.
		var notPutBack *Failure
		if errors.As(err, &notPutBack) {
			k.fail(KeeperFailure{Service: StackService, Code: notPutBack.Code, Message: notPutBack.Message})
			return nil
		}
		return err
	}
	if err := k.Machine.PrepareInstalledReleaseDirectory(k.Layout); err != nil {
		return err
	}
	if err := k.Machine.PrepareSettingsRequestDirectories(k.Layout); err != nil {
		return err
	}
	// At every start on the machine, so an install, a restart and an update
	// from the web UI (whose job has no systemd of the host) all get it. A
	// failure keeps the control plane running: only a later firewalld reload
	// would cut its networks.
	if err := k.Stack.KeepNetworksAcrossFirewallReloads(ctx); err != nil {
		k.fail(KeeperFailure{Service: StackService, Code: "firewall-reload-unit-not-enabled", Message: fmt.Sprintf(
			"Podman's networks will not be set up again after a firewalld reload, because %s could not be enabled (%v). "+
				"Enable it with sudo systemctl enable --now %s; until then, run sudo podman network reload --all after every sudo firewall-cmd --reload.",
			engine.NetavarkFirewalldReloadUnit, err, engine.NetavarkFirewalldReloadUnit)})
	}
	// The update job cannot write the config file: the keeper of the release it
	// installed does, here.
	k.Machine.writeWaitingAddresses(k.Layout, k.log)
	k.Machine.refreshConfigHelpFile(k.Layout, k.log)
	release := k.releaseWords()
	// A control plane that runs is kept as it is. The keeper's start comes
	// right after an update too (the update replaced this program), and the
	// update just brought the release up and found it healthy. A start would
	// compare each container with the release again, with this machine's
	// compose program; the update job has its own, of another version, and
	// the two do not give the same container the same configuration digest.
	// So a start would recreate services that run, and the control plane
	// would stop serving for a minute after the update said it is healthy.
	// What does not run is brought up below, and by every round after.
	// After an interrupted update was closed, the containers that run are
	// the other release's: the start below brings up the release put back.
	// The first start after the machine started is different: the engine
	// starts some containers itself then, before the keeper runs, so what
	// runs does not tell a start from a repair.
	recordedBootID := k.record().BootID
	machineStarted := bootID != "" && recordedBootID != "" && bootID != recordedBootID
	running := k.running()
	if !recovered.Closed && !machineStarted && running == runsWhole {
		k.log("The control plane %s runs already; nothing was started.", release)
		return nil
	}
	// Every start applies the config file: the first one after the machine
	// started, and one of a control plane of which nothing runs. One that runs
	// in part is repaired otherwise: an edit of the config file waits for
	// onprem-ai-ctl config apply or the next start.
	var generated GeneratedSettings
	var notApplied error
	if machineStarted || running == runsNot {
		if generated, notApplied, err = k.Machine.GenerateForStart(k.Layout, k.log); err != nil {
			return err
		}
	}
	k.log("Starting the control plane %s.", release)
	start := k.settingsStart(ctx)
	notHealthy, err := start.run(context.WithoutCancel(ctx), generated)
	if err != nil {
		return fmt.Errorf("the control plane %s did not become healthy: %w", release, err)
	}
	var portsNotFollowed error
	if notHealthy == nil {
		portsNotFollowed = start.installer.followPorts(context.WithoutCancel(ctx), generated)
	}
	for _, failure := range []error{notApplied, notHealthy, portsNotFollowed} {
		var reason *Failure
		if errors.As(failure, &reason) {
			k.fail(KeeperFailure{Service: StackService, Code: reason.Code, Message: reason.Message, Diagnostics: reason.Diagnostics})
		}
	}
	k.log("The control plane %s is running.", release)
	return nil
}

// settingsStart starts with the settings while ctx, the keeper's own, is not done.
func (k *Keeper) settingsStart(ctx context.Context) settingsStart {
	return settingsStart{
		installer: k.installer(),
		stopped:   func() bool { return ctx.Err() != nil },
		start: func(context.Context) error {
			return k.call(KeeperCallTimeout, func(ctx context.Context) error {
				return k.Stack.StartAndWaitHealthy(ctx, installed, nil, HealthTimeout, nil)
			})
		},
	}
}

func (k *Keeper) installer() Installer {
	return Installer{Layout: k.Layout, Machine: k.Machine, Stack: k.Stack, Firewall: k.Firewall, Say: k.log}
}

// followNodePortChange closes the port inference nodes used before a change once
// every one of them has moved, or an administrator finished the change without
// the others. A control plane that cannot answer now is asked again later.
func (k *Keeper) followNodePortChange(now time.Time) {
	environment, err := k.Machine.ComposeEnvironmentFor(k.Layout, true)
	if err == nil && (environment.PreviousNodeConnectHTTPSPort == 0 || now.Before(k.nextNodePortCheck)) {
		return
	}
	k.nextNodePortCheck = now.Add(NodePortCheckInterval)
	if err == nil {
		err = k.call(ServiceStartTimeout+time.Minute, k.installer().closePreviousNodePort)
	}
	if err != nil {
		k.fail(KeeperFailure{Service: PreviousNodeConnectPortService, Code: "previous-node-port-not-closed", Message: fmt.Sprintf(
			"The port that inference nodes used before the last change stays open for now (%s). It is tried again every %s; nothing is to be done unless this stays.",
			errorreportsCrop(err.Error(), 600), words(NodePortCheckInterval))})
	}
}

// runningState is how much of the installed release runs.
type runningState int

const (
	// runsInPart: some services run and some do not, or it cannot be read.
	runsInPart runningState = iota
	// runsNot: no service runs.
	runsNot
	// runsWhole: the release runs as it is.
	runsWhole
)

// running answers how much of the installed release runs. The whole of it does
// when every service that runs all the time has its container, running and
// healthy (or without a health check), and no one-shot ended with an error. It
// does not compare a container's configuration with the release. When the
// release or the services cannot be read, the start brings the control plane
// up as it was and reports what fails.
func (k *Keeper) running() runningState {
	release, err := k.releaseServices()
	if err != nil || len(release) == 0 {
		return runsInPart
	}
	var listed []engine.ServiceState
	if err := k.call(ListTimeout, func(ctx context.Context) error {
		var listErr error
		listed, listErr = k.Stack.ListServices(ctx)
		return listErr
	}); err != nil {
		return runsInPart
	}
	states := map[string]engine.ServiceState{}
	state := runsNot
	for _, service := range listed {
		states[service.Service] = service
		if service.Running() {
			state = runsInPart
		}
	}
	for name, definition := range release {
		service, exists := states[name]
		view := serviceView{ServiceState: service}
		switch {
		case definition.longRunning && (!exists || !view.healthy()):
			return state
		case !definition.longRunning && exists && !service.Finished() && !service.Running():
			// A one-shot that ended with an error, or was only created.
			return state
		}
	}
	return runsWhole
}

// recoverUpdate closes an update that stopped without finishing (the machine
// or its process stopped): when it had switched, it returns to the previous
// release, and when its migrations may have run, it puts the database back,
// both before anything starts (RecoverInterruptedUpdate). It needs the lock.
// A database that could not be put back stops the control plane until
// onprem-ai-ctl start, and the answer is the failure with the next step.
func (k *Keeper) recoverUpdate() (RecoveredUpdate, error) {
	var recovered RecoveredUpdate
	err := k.call(KeeperCallTimeout, func(ctx context.Context) error {
		var recoverErr error
		recovered, recoverErr = RecoverInterruptedUpdate(ctx, k.Machine, k.Layout, k.Stack, k.now())
		return recoverErr
	})
	if err != nil {
		return recovered, err
	}
	if recovered.Closed {
		k.log("%s", recovered.Message)
	}
	return recovered, nil
}

func (k *Keeper) installedRelease() string {
	if record, err := InstalledRelease(k.Machine, k.Layout); err == nil {
		return record.Release
	}
	return ""
}

// releaseWords is the installed release for a log line.
func (k *Keeper) releaseWords() string {
	if release := k.installedRelease(); release != "" {
		return release
	}
	return "(its release is not recorded)"
}

// Round looks at the stack once and repairs what the rules say, under the
// lock. It answers the state it recorded. A round that could not take the
// lock does nothing and writes nothing: the command that holds it is what
// status shows.
func (k *Keeper) Round(ctx context.Context) (KeeperState, error) {
	state := k.record()
	now := k.now()
	lock, held, err := k.Machine.TryLock(k.Layout, LockHolder{Command: "onprem-ai-ctl run (repair round)", Place: PlaceHere(false)})
	if err != nil {
		return *state, err
	}
	if !held {
		return *state, nil
	}
	defer lock.Release()
	defer k.save()
	state.LastRound, state.Reason = now, ""
	state.Release = k.installedRelease()
	stop, err := k.Machine.ReadOperatorStop(k.Layout)
	if err != nil {
		state.Activity, state.Reason = "failed", err.Error()
		k.fail(KeeperFailure{Service: StackService, Code: "operator-stop-unreadable", Message: fmt.Sprintf(
			"The record of an operator's stop cannot be read (%v), so the control plane is neither started nor repaired. Run sudo onprem-ai-ctl start to keep it running, or sudo onprem-ai-ctl stop to keep it stopped.", err)})
		return *state, err
	}
	if stop != nil {
		state.Activity = "stopped by an operator"
		return *state, nil
	}
	recovered, err := k.recoverUpdate()
	var notPutBack *Failure
	switch {
	case errors.As(err, &notPutBack):
		state.Activity, state.Reason = "failed", err.Error()
		k.fail(KeeperFailure{Service: StackService, Code: notPutBack.Code, Message: notPutBack.Message})
		return *state, err
	case err != nil:
		state.Activity, state.Reason = "failed", err.Error()
		k.fail(KeeperFailure{Service: StackService, Code: "interrupted-update-not-recovered", Message: fmt.Sprintf(
			"An update of the control plane stopped without finishing, and putting the previous release back failed (%v). Run sudo onprem-ai-ctl install to put the installed release back; your data is kept.", err)})
		return *state, err
	case recovered.DatabasePutBack:
		// Only the database runs after the database was put back: the rest of
		// the release starts now, in its order, as at the keeper's start.
		release := k.releaseWords()
		if err := k.call(KeeperCallTimeout, func(ctx context.Context) error {
			return k.Stack.StartAndWaitHealthy(ctx, installed, nil, HealthTimeout, nil)
		}); err != nil {
			state.Activity, state.Reason = "failed", err.Error()
			k.fail(KeeperFailure{Service: StackService, Code: "control-plane-not-started", Message: notHealthyMessage(release, err, k.Stack), Diagnostics: startDiagnostics(err)})
			return *state, err
		}
		k.log("The control plane %s is running.", release)
	}
	var services []engine.ServiceState
	if err := k.call(ListTimeout, func(ctx context.Context) error {
		var listErr error
		services, listErr = k.Stack.ListServices(ctx)
		return listErr
	}); err != nil {
		state.Activity, state.Reason = "failed", fmt.Sprintf("the services cannot be listed: %v", err)
		k.fail(KeeperFailure{Service: StackService, Code: "container-engine-not-answering", Message: fmt.Sprintf(
			"The control plane's services cannot be listed, so a stopped one is not started again (%v). Check that the container engine runs (systemctl status %s); the control plane is checked again every %s.",
			err, engineUnitWords(k.Stack), words(KeeperRound))})
		return *state, err
	}
	state.Activity = "kept"
	k.repair(ctx, state, services, now)
	if slices.ContainsFunc(services, func(service engine.ServiceState) bool {
		return service.Service == "backend" && serviceView{ServiceState: service}.healthy()
	}) {
		k.followNodePortChange(now)
		k.followAdminPortChange()
	}
	state.Recent = recentRepairs(state.Recent, now)
	return *state, nil
}

func engineUnitWords(stack engine.Stack) string {
	if stack.Words() == "Podman" {
		return engineUnit(ContainerEngine{Name: EnginePodman})
	}
	return engineUnit(ContainerEngine{Name: EngineDocker})
}

// serviceView is one service in a round: the engine's state, and what the
// release says of it.
type serviceView struct {
	engine.ServiceState
	longRunning bool
	dependsOn   []string
}

func (v serviceView) healthy() bool {
	return v.Running() && (v.Health == "" || v.Health == "healthy")
}

func (v serviceView) down() bool {
	return v.longRunning && (v.State == "missing" || v.State == "exited" || v.State == "dead" || v.State == "created")
}

func (k *Keeper) repair(ctx context.Context, state *KeeperState, listed []engine.ServiceState, now time.Time) {
	release, err := k.releaseServices()
	if err != nil {
		state.Activity, state.Reason = "failed", err.Error()
		k.fail(KeeperFailure{Service: StackService, Code: "release-unreadable", Message: fmt.Sprintf(
			"The installed release's compose file cannot be read (%v), so the control plane is not repaired. Run sudo onprem-ai-ctl install to put it back; your data is kept.", err)})
		return
	}
	views := map[string]*serviceView{}
	for _, service := range listed {
		views[service.Service] = &serviceView{ServiceState: service}
	}
	for name, definition := range release {
		view := views[name]
		if view == nil {
			// A container removed by hand: compose's ps lists only existing
			// containers.
			if !definition.longRunning {
				continue
			}
			view = &serviceView{ServiceState: engine.ServiceState{Service: name, State: "missing"}}
			views[name] = view
		}
		view.longRunning, view.dependsOn = definition.longRunning, definition.dependsOn
	}
	names := make([]string, 0, len(views))
	for name := range views {
		names = append(names, name)
	}
	sort.Strings(names)

	// Several services down, or one whose dependency is not healthy: the whole
	// stack is started once, in its dependency order, and the repair counts
	// against the control plane, not against each service that waited for
	// another.
	var down []string
	needsWholeStack := false
	for _, name := range names {
		view := views[name]
		if !view.down() {
			continue
		}
		down = append(down, name)
		for _, dependency := range view.dependsOn {
			if other := views[dependency]; other != nil && other.longRunning && !other.healthy() {
				needsWholeStack = true
			}
		}
	}
	if len(down) > 1 || needsWholeStack {
		k.repairStack(state, down, now)
		return
	}
	for _, name := range names {
		view := views[name]
		track := state.Services[name]
		if track == nil {
			track = &ServiceTrack{}
			state.Services[name] = track
		}
		dependencyUnhealthy := false
		for _, dependency := range view.dependsOn {
			if other := views[dependency]; other != nil && other.longRunning && !other.healthy() {
				dependencyUnhealthy = true
			}
		}
		k.repairOne(ctx, state, track, *view, dependencyUnhealthy, now)
	}
}

func (k *Keeper) repairStack(state *KeeperState, down []string, now time.Time) {
	track := state.Services[StackService]
	if track == nil {
		track = &ServiceTrack{}
		state.Services[StackService] = track
	}
	if track.NextRepair != nil && now.Before(*track.NextRepair) {
		return
	}
	reason := "these services had stopped or had been removed: " + strings.Join(down, ", ")
	err := k.call(KeeperCallTimeout, func(ctx context.Context) error {
		return k.Stack.StartAndWaitHealthy(ctx, installed, nil, HealthTimeout, nil)
	})
	k.afterRepair(state, track, StackService, "started", reason, err, now)
}

// definition is what the release says of one service.
type definition struct {
	longRunning bool
	// onlyWith is the compose file's variable without which the service has no
	// container (replicas: "0${NAME:+1}"); empty for a service that always runs.
	onlyWith  string
	dependsOn []string
}

// releaseServices reads the installed release's services that this machine's
// settings switch on: whether each runs all the time (its restart policy is not
// "no") and what it depends on.
func (k *Keeper) releaseServices() (map[string]definition, error) {
	content, err := k.Machine.ReadFile(k.Layout.ComposeFile())
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", k.Layout.ComposeFile(), err)
	}
	environment, err := k.Machine.ReadEnvironment(k.Layout.EnvironmentFile())
	if err != nil {
		return nil, err
	}
	definitions := releaseDefinitions(string(content))
	for name, definition := range definitions {
		if definition.onlyWith != "" && environment[definition.onlyWith] == "" {
			delete(definitions, name)
		}
	}
	return definitions, nil
}

// longRunningServices are the services of a compose file that run all the
// time.
func longRunningServices(compose string) []string {
	var names []string
	definitions := releaseDefinitions(compose)
	for _, name := range serviceOrder(compose) {
		if definitions[name].longRunning {
			names = append(names, name)
		}
	}
	return names
}

// switchedOnPattern is a service that has one container when a variable has a
// value, and none otherwise.
var switchedOnPattern = regexp.MustCompile(`^      replicas: "0\$\{([A-Z_]+):\+1\}"$`)

func serviceOrder(compose string) []string {
	var names []string
	inServices := false
	for line := range strings.Lines(compose) {
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "services:":
			inServices = true
		case inServices && line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#"):
			inServices = false
		case inServices && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":") && !strings.HasPrefix(strings.TrimSpace(line), "#"):
			names = append(names, strings.TrimSuffix(strings.TrimSpace(line), ":"))
		}
	}
	return names
}

// releaseDefinitions reads the release's own layout, the one render-compose.sh
// writes and its test checks: two-space service keys under services:,
// four-space restart:, deploy: and depends_on:, and depends_on as a list (six
// spaces, "- name") or a map (six-space keys).
func releaseDefinitions(compose string) map[string]definition {
	definitions := map[string]definition{}
	inServices, inDepends := false, false
	current := ""
	var item definition
	flush := func() {
		if current != "" {
			definitions[current] = item
		}
		current, item = "", definition{longRunning: true}
	}
	for line := range strings.Lines(compose) {
		line = strings.TrimRight(line, "\n")
		trimmed := strings.TrimSpace(line)
		switch {
		case line == "services:":
			inServices = true
		case inServices && line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#"):
			flush()
			inServices = false
		case !inServices || trimmed == "" || strings.HasPrefix(trimmed, "#"):
		case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":"):
			flush()
			current = strings.TrimSuffix(trimmed, ":")
			inDepends = false
		case strings.HasPrefix(line, "    ") && !strings.HasPrefix(line, "     "):
			inDepends = trimmed == "depends_on:"
			if value, ok := strings.CutPrefix(trimmed, "restart:"); ok {
				item.longRunning = strings.Trim(strings.TrimSpace(value), `"'`) != "no"
			}
		case !inDepends && strings.HasPrefix(line, "      replicas:"):
			if match := switchedOnPattern.FindStringSubmatch(line); match != nil {
				item.onlyWith = match[1]
			}
		case inDepends && strings.HasPrefix(line, "      ") && !strings.HasPrefix(line, "       "):
			name := strings.TrimSuffix(strings.TrimPrefix(trimmed, "- "), ":")
			item.dependsOn = append(item.dependsOn, strings.Trim(name, `"'`))
		}
	}
	flush()
	delete(definitions, "")
	return definitions
}

func (k *Keeper) repairOne(ctx context.Context, state *KeeperState, track *ServiceTrack, service serviceView, dependencyUnhealthy bool, now time.Time) {
	_ = ctx
	if !service.longRunning {
		// A one-time step: finished is fine; a failure is reported once and
		// never run again.
		if service.State == "exited" && service.ExitCode != 0 {
			if !track.Reported {
				track.Reported = true
				k.reportOnly(state, track, service.Service, "control-plane-step-failed",
					fmt.Sprintf("it exited with code %d", service.ExitCode),
					fmt.Sprintf("The control plane's one-time step %s failed (exit code %d), so the services that need it do not start. It is not run again automatically. Read why: %s. Then run sudo onprem-ai-ctl start.",
						service.Service, service.ExitCode, k.Stack.ServiceLogHint(service.Service)), now)
			}
		} else {
			track.Reported = false
		}
		return
	}
	switch {
	case service.healthy():
		k.recovered(track)
		return
	case service.State == "restarting" || (service.Running() && service.Health == "starting"):
		// The engine restarts a crashing process itself (restart:
		// on-failure), and a health check may still be starting: both are
		// left alone, but a service that never gets past them is a crash loop
		// the operator must see.
		if track.StartingSince == nil {
			since := now
			track.StartingSince = &since
		}
		if now.Sub(*track.StartingSince) >= UnhealthyGrace && !track.Reported {
			track.Reported = true
			k.reportOnly(state, track, service.Service, "control-plane-service-keeps-failing",
				fmt.Sprintf("it has been %s since %s", stateWords(service), clock(*track.StartingSince)),
				fmt.Sprintf("The control plane's %s has not become healthy since %s: it %s. Read why: %s.",
					service.Service, clock(*track.StartingSince), crashWords(service), k.Stack.ServiceLogHint(service.Service)), now)
		}
		return
	case slices.Contains([]string{"removing", "stopping", "paused"}, service.State):
		return
	}
	track.StartingSince = nil
	if track.NextRepair != nil && now.Before(*track.NextRepair) {
		return
	}
	var reason, action string
	var act func(ctx context.Context) error
	timeout := ServiceStartTimeout + time.Minute
	if !service.Running() {
		action = "started"
		reason = "it had stopped"
		if service.ExitCode != 0 {
			reason = fmt.Sprintf("it had stopped with exit code %d", service.ExitCode)
		}
		if service.State == "missing" {
			reason = "its container had been removed"
		}
		act = func(ctx context.Context) error {
			return k.Stack.StartService(ctx, installed, service.Service, ServiceStartTimeout)
		}
	} else {
		if track.UnhealthySince == nil {
			since := now
			track.UnhealthySince = &since
		}
		if now.Sub(*track.UnhealthySince) < UnhealthyGrace || dependencyUnhealthy {
			// A service whose dependency is unhealthy is unhealthy because of
			// it: restarting it changes nothing.
			return
		}
		reason = fmt.Sprintf("it has been unhealthy since %s", clock(*track.UnhealthySince))
		if service.Labels[KeepRunningLabel] != RestartWhenUnhealthy {
			if !track.Reported {
				track.Reported = true
				k.reportOnly(state, track, service.Service, "control-plane-service-unhealthy", reason,
					fmt.Sprintf("The control plane's %s has been unhealthy since %s. It keeps the control plane's data, so it is not restarted automatically: a restart in the middle of a write can lose the newest data. It still runs. Read why: %s. When the cause is fixed (often a full disk or too little memory), it becomes healthy by itself within a few minutes. If it does not, run sudo onprem-ai-ctl restart: it stops every service cleanly, the database within its shutdown time, and the control plane is unavailable for a few minutes.",
						service.Service, clock(*track.UnhealthySince), k.Stack.ServiceLogHint(service.Service)), now)
			}
			return
		}
		action = "restarted"
		act = func(ctx context.Context) error {
			return k.Stack.RestartService(ctx, service.Service, ServiceStartTimeout)
		}
	}
	err := k.call(timeout, act)
	k.afterRepair(state, track, service.Service, action, reason, err, now)
}

// StreakReportsWithLogs is how many error reports of one streak of failed
// repairs keep the services' logs.
const StreakReportsWithLogs = 5

// afterRepair records a repair, reports the first failure of a streak, and
// sets the wait before the next repair once the streak reaches its limit:
// then the service is tried once per wait (15 minutes, then every hour) until
// it is healthy again.
func (k *Keeper) afterRepair(state *KeeperState, track *ServiceTrack, service, action, reason string, err error, now time.Time) {
	repair := Repair{At: now, Service: service, Action: action, Reason: reason}
	if err != nil {
		repair.Action, repair.Error = "failed", err.Error()
	} else {
		track.UnhealthySince = nil
	}
	track.Repairs = append(recentTimes(track.Repairs, now), now)
	waiting := track.BackoffStep > 0 || len(track.Repairs) >= RepairStreakLimit
	if err != nil || waiting {
		if track.ReportID == "" || waiting {
			failure := KeeperFailure{Service: service, Code: "control-plane-service-keeps-failing",
				Message: streakMessage(service, action, reason, err, len(track.Repairs), track.BackoffStep, now, k.Stack.ServiceLogHint(service))}
			// A streak's first report comes at its first failure, then one at
			// each wait: the first StreakReportsWithLogs reports keep the
			// services' logs, the later ones repeat what those already hold.
			if track.ReportID == "" || track.BackoffStep < StreakReportsWithLogs-1 {
				failure.Diagnostics = startDiagnostics(err)
			}
			track.ReportID = k.fail(failure)
		}
		repair.ErrorReportID = track.ReportID
	}
	if waiting {
		wait := backoffSteps[min(track.BackoffStep, len(backoffSteps)-1)]
		next := now.Add(wait)
		track.NextRepair = &next
		track.BackoffStep++
	}
	k.note(state, repair)
}

func streakMessage(service, action, reason string, err error, repairs, step int, now time.Time, logHint string) string {
	verb := map[string]string{"started": "started", "restarted": "restarted"}[action]
	if verb == "" {
		verb = "started"
	}
	what := fmt.Sprintf("The control plane's %s was %s automatically at %s, because %s", service, verb, clock(now), reason)
	if service == StackService {
		what = fmt.Sprintf("The control plane was started automatically at %s, because %s", clock(now), reason)
	}
	if err != nil {
		what += fmt.Sprintf(", and it did not become healthy: %s", errorreportsCrop(err.Error(), 300))
	}
	what += "."
	if repairs >= RepairStreakLimit || step > 0 {
		wait := backoffSteps[min(step, len(backoffSteps)-1)]
		what += fmt.Sprintf(" It was started %d times in %s and did not stay healthy each time. The next automatic start is at %s; after that, one start every hour, until it stays healthy. sudo onprem-ai-ctl start starts it at once.",
			repairs, words(RepairStreakWindow), clock(now.Add(wait)))
		if step > 0 {
			what = fmt.Sprintf("The control plane's %s is still not healthy after the automatic start at %s. The next automatic start is at %s.",
				service, clock(now), clock(now.Add(wait)))
		}
	}
	return what + " Read why: " + logHint + "."
}

// clock is a moment as an operator reads it: the machine's local time with
// its zone, never a relative time that is wrong when read later.
func clock(at time.Time) string { return at.Local().Format("2006-01-02 15:04:05 MST") }

func errorreportsCrop(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "… (shortened)"
}

func stateWords(service serviceView) string {
	if service.State == "restarting" {
		return "restarted by the container engine again and again"
	}
	return "starting"
}

func crashWords(service serviceView) string {
	if service.State == "restarting" {
		return "stops right after it starts, and the container engine starts it again and again"
	}
	return "runs, but its health check has not passed"
}

// reportOnly records and reports a failure the keeper does not act on.
func (k *Keeper) reportOnly(state *KeeperState, track *ServiceTrack, service, code, reason, message string, now time.Time) {
	track.ReportID = k.fail(KeeperFailure{Service: service, Code: code, Message: message})
	k.note(state, Repair{At: now, Service: service, Action: "reported", Reason: reason, ErrorReportID: track.ReportID})
}

// recovered resets a service's streak once it is healthy again.
func (k *Keeper) recovered(track *ServiceTrack) {
	track.UnhealthySince, track.StartingSince, track.NextRepair = nil, nil, nil
	track.BackoffStep, track.Repairs, track.Reported, track.ReportID = 0, nil, false, ""
}

func (k *Keeper) note(state *KeeperState, repair Repair) {
	line := fmt.Sprintf("%s: %s, because %s", repair.Service, repair.Action, repair.Reason)
	if repair.Error != "" {
		line += ": " + errorreportsCrop(repair.Error, 300)
	}
	if repair.ErrorReportID != "" {
		line += " (error report " + repair.ErrorReportID + ")"
	}
	k.log("%s", line)
	state.Recent = append(state.Recent, repair)
}

// words is a duration as an operator reads it: "15 minutes", "1 hour 5
// minutes", "40 seconds".
func words(d time.Duration) string {
	unit := func(n int64, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	hours, minutes, seconds := int64(d/time.Hour), int64(d%time.Hour/time.Minute), int64(d%time.Minute/time.Second)
	switch {
	case hours > 0 && minutes > 0:
		return unit(hours, "hour") + " " + unit(minutes, "minute")
	case hours > 0:
		return unit(hours, "hour")
	case minutes > 0 && seconds > 0 && minutes < 5:
		return unit(minutes, "minute") + " " + unit(seconds, "second")
	case minutes > 0:
		return unit(minutes, "minute")
	default:
		return unit(seconds, "second")
	}
}

func recentTimes(times []time.Time, now time.Time) []time.Time {
	kept := times[:0]
	for _, at := range times {
		if now.Sub(at) < RepairStreakWindow {
			kept = append(kept, at)
		}
	}
	return kept
}

func recentRepairs(repairs []Repair, now time.Time) []Repair {
	kept := repairs[:0]
	for _, repair := range repairs {
		if now.Sub(repair.At) < 24*time.Hour {
			kept = append(kept, repair)
		}
	}
	return kept
}

// WriteOperatorStop records that an operator stopped the control plane.
func (m Machine) WriteOperatorStop(layout Layout, stop OperatorStop) error {
	content, err := json.MarshalIndent(stop, "", "  ")
	if err != nil {
		return err
	}
	return m.WriteFile(layout.OperatorStopFile(), append(content, '\n'), 0o644)
}

// RemoveOperatorStop removes the stop record.
func (m Machine) RemoveOperatorStop(layout Layout) error {
	if err := os.Remove(m.path(layout.OperatorStopFile())); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("could not remove %s: %w", layout.OperatorStopFile(), err)
	}
	return nil
}
