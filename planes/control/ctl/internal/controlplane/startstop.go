package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// Operator is what start, stop and status work with: the installed control
// plane, its engine, and the unit that keeps it running.
type Operator struct {
	Layout  Layout
	Machine Machine
	Stack   engine.Stack
	Keeper  KeeperUnit
	Engine  ContainerEngine
	// Firewall lets the published ports in where the engine does not; nil
	// leaves the machine's firewall alone.
	Firewall Firewall
	Say      func(format string, arguments ...any)
	Output   io.Writer
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

func (o Operator) say(format string, arguments ...any) {
	if o.Say != nil {
		o.Say(format, arguments...)
	}
}

func (o Operator) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o Operator) requireInstalled() error {
	if !o.Machine.Exists(o.Layout.ComposeFile()) {
		return Expected("not-installed", fmt.Sprintf(
			"No control plane is installed in %s. Install it with sudo onprem-ai-ctl install.", o.Layout.Directory))
	}
	return nil
}

func (o Operator) lock(ctx context.Context, command string) (*Lock, error) {
	installer := Installer{Layout: o.Layout, Machine: o.Machine, Say: o.Say}
	return installer.lock(ctx, command)
}

// Start starts the installed release with the settings of the config file and
// keeps it running: it removes an operator's stop, starts every service and
// waits until each is healthy, and installs, enables and starts the keeper's
// unit. It downloads nothing but an image the machine lacks, and writes the
// machine's certificate authorities into the engine's certs.d before
// (registry_certificates.go). A config file that cannot be applied does not
// keep the control plane from running: it runs with the settings it had
// before, and the answer is the failure that says so.
func (o Operator) Start(ctx context.Context) error {
	if err := o.requireInstalled(); err != nil {
		return err
	}
	if err := CheckEngine(ctx, o.Stack); err != nil {
		return err
	}
	notApplied, err := o.startUnderLock(ctx)
	if err != nil {
		return err
	}
	// The unit's own start runs after the lock is free: it takes the lock
	// itself, finds the stack healthy, and from then on keeps it running.
	if o.Keeper != nil {
		if err := o.Keeper.Install(ctx, o.Layout, o.Engine); err != nil {
			return Expected("keeper-not-installed", fmt.Sprintf(
				"The control plane runs, but the unit that keeps it running (%s) could not be installed (%v). Run sudo onprem-ai-ctl start again.", KeeperUnitName, err))
		}
		if err := o.Keeper.Start(ctx); err != nil {
			return Expected("keeper-not-started", fmt.Sprintf(
				"The control plane runs, but the unit that keeps it running (%s) did not start (%v). Read why with journalctl -u %s, then run sudo onprem-ai-ctl start again.",
				KeeperUnitName, err, KeeperUnitName))
		}
	}
	return notApplied
}

func (o Operator) startUnderLock(ctx context.Context) (notApplied, err error) {
	lock, err := o.lock(ctx, "onprem-ai-ctl start")
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	if err := o.Machine.RemoveOperatorStop(o.Layout); err != nil {
		return nil, err
	}
	release := "the installed release"
	if record, err := InstalledRelease(o.Machine, o.Layout); err == nil && record.Release != "" {
		release = record.Release
	}
	// An update that stopped without its outcome is closed first: the release
	// before it is put back, with its database, before anything starts.
	if recovered, err := RecoverInterruptedUpdate(ctx, o.Machine, o.Layout, o.Stack, o.now()); err != nil {
		return nil, err
	} else if recovered.Closed {
		o.say("%s", recovered.Message)
		if record, err := InstalledRelease(o.Machine, o.Layout); err == nil && record.Release != "" {
			release = record.Release
		}
	}
	o.say("Starting the control plane %s (this waits until every service is healthy)", release)
	// A machine updated to this release by the program of the release before
	// gets its generated files here, as at an install or an update.
	if _, err := o.Machine.AdoptLegacyFiles(o.Layout); err != nil {
		return nil, err
	}
	if err := o.Machine.PrepareInstalledReleaseDirectory(o.Layout); err != nil {
		return nil, err
	}
	if err := o.Machine.PrepareSettingsRequestDirectories(o.Layout); err != nil {
		return nil, err
	}
	// A start pulls an image the machine lacks, and a change to the
	// machine's trusted-certificate-authorities folder applies from here on:
	// the engine's certs.d files are written again first. The keeper's own
	// starts (at boot, a repair) do not write them: its unit may write only
	// the install directory.
	// The folder the compose file mounts exists first, as after an install.
	if err := (Installer{Layout: o.Layout, Machine: o.Machine, Say: o.Say}).ensureTrustedCertificateAuthoritiesDirectory(); err != nil {
		return nil, err
	}
	// The config file is applied, and config.generated.env is written whole
	// for this machine as it is now (the machine's trust store after a system
	// upgrade moved it, the folders of this release).
	o.Machine.refreshConfigHelpFile(o.Layout, o.say)
	generated, mistake, err := o.Machine.GenerateForStart(o.Layout, o.say)
	if err != nil {
		return nil, err
	}
	certificates := registryCertificates{Machine: o.Machine, Layout: o.Layout, Stack: o.Stack, Engine: o.Engine, Run: "start", Say: o.say}
	if err := certificates.Sync(ctx, installed); err != nil {
		return nil, err
	}
	start := o.settingsStart()
	if notApplied, err = start.run(ctx, generated); err != nil {
		return nil, err
	}
	if notApplied == nil {
		notApplied = start.installer.followPorts(ctx, generated)
	}
	return errors.Join(mistake, notApplied), o.recordKeeperActivity("kept", "started by onprem-ai-ctl start")
}

// notHealthyMessage says which services did not become healthy and how to
// read why, one log command per service; the services that are healthy keep
// running. An image missing on the machine has its own next step.
func notHealthyMessage(release string, err error, stack engine.Stack) string {
	var notHealthy *engine.NotHealthyError
	if errors.As(err, &notHealthy) {
		var hints []string
		for _, name := range notHealthy.Names() {
			hints = append(hints, stack.ServiceLogHint(name))
		}
		names := strings.Join(notHealthy.Names(), ", ")
		if reason := engineReason(err); reason != "" {
			names += " (" + errorreportsCrop(reason, 300) + ")"
		}
		return errorreportsCrop(fmt.Sprintf(
			"The control plane %s did not become healthy, because these services did not: %s. The other services keep running, and nothing was removed. Read why: %s. Fix the cause, then run sudo onprem-ai-ctl start again.",
			release, names, strings.Join(hints, " ; ")), 1000)
	}
	text := err.Error()
	if strings.Contains(text, "No such image") || strings.Contains(text, "image not known") || strings.Contains(text, "pull access denied") ||
		strings.Contains(text, "not found") && strings.Contains(text, "image") {
		return errorreportsCrop(fmt.Sprintf(
			"The control plane %s did not start, because an image of it is missing on this machine (%s). Run sudo onprem-ai-ctl install to download it again; the data is kept.",
			release, text), 1000)
	}
	return errorreportsCrop(fmt.Sprintf(
		"The control plane %s did not start (%s). The services that started keep running, and nothing was removed. Run sudo onprem-ai-ctl status to see each service, then sudo onprem-ai-ctl start again.",
		release, text), 1000)
}

// recordKeeperActivity writes what start or stop did into the keeper's record,
// so status says it at once, not after the keeper's next round.
func (o Operator) recordKeeperActivity(activity, reason string) error {
	state, err := o.Machine.ReadKeeperState(o.Layout)
	if err != nil {
		o.say("%v", err)
	}
	state.LastRound, state.Activity, state.Reason = o.now(), activity, reason
	if record, err := InstalledRelease(o.Machine, o.Layout); err == nil {
		state.Release = record.Release
	}
	return o.Machine.writeKeeperState(o.Layout, state)
}

// Stop stops the control plane and keeps it stopped, also after a reboot,
// until Start: it writes the operator's stop record first, so neither the
// keeper nor the next boot starts it again, then stops every service. Nothing
// is removed.
func (o Operator) Stop(ctx context.Context) error {
	if err := o.requireInstalled(); err != nil {
		return err
	}
	if err := CheckEngine(ctx, o.Stack); err != nil {
		return err
	}
	lock, err := o.lock(ctx, "onprem-ai-ctl stop")
	if err != nil {
		return err
	}
	defer lock.Release()
	if err := o.Machine.WriteOperatorStop(o.Layout, OperatorStop{StoppedAt: o.now().UTC(), Command: "onprem-ai-ctl stop"}); err != nil {
		return Unexpected("operator-stop-not-recorded", fmt.Sprintf(
			"The control plane was not stopped: recording the stop failed (%v), and without the record it would start again at the next boot. Report this message.", err))
	}
	o.say("Stopping the control plane (each service within its shutdown time)")
	if err := o.Stack.StopStack(ctx); err != nil {
		return Expected("control-plane-not-stopped", fmt.Sprintf(
			"The control plane is recorded as stopped, but not every service stopped (%v). Run sudo onprem-ai-ctl stop again.", err))
	}
	return o.recordKeeperActivity("stopped by an operator", "")
}

// StopForShutdown stops every service in its order, as Stop does, but
// records no operator's stop: at the next boot the control plane starts
// again. It is the stop at shutdown, so the database gets its full shutdown
// time before the container engine stops.
func (o Operator) StopForShutdown(ctx context.Context) error {
	if err := o.requireInstalled(); err != nil {
		return err
	}
	lock, err := o.Machine.AcquireLock(ctx, o.Layout, LockHolder{Command: "onprem-ai-ctl shutdown-stop", Place: PlaceHere(false)}, nil)
	if err != nil {
		return fmt.Errorf("another onprem-ai-ctl command held the control plane (%s): %w", o.Machine.ReadLockHolder(o.Layout).Describe(o.now()), err)
	}
	defer lock.Release()
	return o.Stack.StopStack(ctx)
}

// Status is everything onprem-ai-ctl status shows. Every field is read; none
// is changed.
type Status struct {
	Release     string                `json:"release"`
	Engine      string                `json:"container_engine"`
	StoppedBy   *OperatorStop         `json:"stopped_by_operator"`
	Keeper      KeeperUnitState       `json:"keeper_unit"`
	KeeperState *KeeperState          `json:"keeper"`
	Services    []engine.ServiceState `json:"services"`
	// OneTimeSteps are the release's services that run once and end (their
	// restart policy is "no"); every other service runs all the time, so one
	// that exited is stopped, not done.
	OneTimeSteps  []string         `json:"one_time_steps"`
	ServicesError string           `json:"services_error,omitempty"`
	LockHeldBy    *LockHolder      `json:"running_command"`
	ConfigFile    ConfigFileStatus `json:"config_file"`
	// NodePortChange is a change of the port inference nodes connect to that is
	// not finished; nil when there is none.
	NodePortChange *NodePortChange `json:"node_connect_port_change"`
	ReadingProblem []string        `json:"reading_problems,omitempty"`
}

// ConfigFileStatus says whether the control plane runs with the settings of
// the config file.
type ConfigFileStatus struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	// Mistakes are why the file cannot be applied; the control plane runs
	// with the settings it had before.
	Mistakes []string `json:"mistakes"`
	// EditsNotApplied are the settings with another value in the file than
	// the one in effect.
	EditsNotApplied []string `json:"edits_not_applied"`
}

// Done answers whether a service is a one-time step that ended well: a
// service that runs all the time and exited with 0 is stopped, not done.
func (s Status) Done(service engine.ServiceState) bool {
	return service.Finished() && slices.Contains(s.OneTimeSteps, service.Service)
}

// ReadStatus reads the control plane's status without changing anything.
func (o Operator) ReadStatus(ctx context.Context) (Status, error) {
	if err := o.requireInstalled(); err != nil {
		return Status{}, err
	}
	status := Status{Engine: o.Stack.Words()}
	if record, err := InstalledRelease(o.Machine, o.Layout); err == nil {
		status.Release = record.Release
	} else {
		status.ReadingProblem = append(status.ReadingProblem, err.Error())
	}
	stop, err := o.Machine.ReadOperatorStop(o.Layout)
	if err != nil {
		status.ReadingProblem = append(status.ReadingProblem, err.Error())
	}
	status.StoppedBy = stop
	if o.Keeper != nil {
		unit, err := o.Keeper.State(ctx)
		if err != nil {
			status.ReadingProblem = append(status.ReadingProblem, err.Error())
		}
		status.Keeper = unit
	}
	if keeper, err := o.Machine.ReadKeeperState(o.Layout); err == nil {
		status.KeeperState = &keeper
	} else {
		status.ReadingProblem = append(status.ReadingProblem, err.Error())
	}
	if report, err := o.Machine.ReadSettingsReport(o.Layout, true); err == nil {
		status.ConfigFile = ConfigFileStatus{Path: report.ConfigFile, Exists: report.ConfigFileExists,
			Mistakes: report.Mistakes, EditsNotApplied: report.NotAppliedNames()}
	} else {
		status.ReadingProblem = append(status.ReadingProblem, err.Error())
	}
	if held, err := o.Machine.LockHeld(o.Layout); err == nil && held {
		holder := o.Machine.ReadLockHolder(o.Layout)
		status.LockHeldBy = &holder
	}
	services, err := o.Stack.ListServices(ctx)
	if err != nil {
		status.ServicesError = err.Error()
	}
	status.Services = services
	if environment, err := o.Machine.ComposeEnvironmentFor(o.Layout, true); err != nil {
		status.ReadingProblem = append(status.ReadingProblem, err.Error())
	} else if stop == nil {
		status.NodePortChange = readNodePortChange(ctx, o.Stack, environment)
	}
	if content, err := o.Machine.ReadFile(o.Layout.ComposeFile()); err == nil {
		for name, definition := range releaseDefinitions(string(content)) {
			if !definition.longRunning {
				status.OneTimeSteps = append(status.OneTimeSteps, name)
			}
		}
		slices.Sort(status.OneTimeSteps)
	} else {
		status.ReadingProblem = append(status.ReadingProblem, err.Error())
	}
	return status, nil
}
