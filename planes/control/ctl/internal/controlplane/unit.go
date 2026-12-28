package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// KeeperUnitName is the systemd unit that keeps the control plane running
// (onprem-ai-ctl run).
const KeeperUnitName = "onprem-ai-control-plane.service"

// KeeperUnit writes, enables, starts and removes the keeper's systemd unit.
// Its methods are no-ops where the machine has no systemd (macOS, where the
// container engine's own start keeps the stack running); IsInstalled answers
// false there. The tests set a fake.
type KeeperUnit interface {
	// Install writes the unit for the engine the machine records and enables
	// it, so it starts at every boot; it does not start it.
	Install(ctx context.Context, layout Layout, engine ContainerEngine) error
	// Start starts the unit now (it brings the stack up).
	Start(ctx context.Context) error
	// Stop stops the unit, which leaves the stack as it is.
	Stop(ctx context.Context) error
	// Remove stops and disables the unit and removes its file.
	Remove(ctx context.Context) error
	// State answers whether the unit file is installed, enabled and active.
	State(ctx context.Context) (KeeperUnitState, error)
}

// KeeperUnitState is the unit as systemd reports it.
type KeeperUnitState struct {
	// Available is false on a machine without systemd.
	Available bool
	Installed bool
	Enabled   bool
	Active    bool
	// Starting is true while systemd starts the units, which lasts until the
	// control plane is healthy.
	Starting bool
}

// SystemdKeeperUnit is the real unit, written under /etc/systemd/system.
type SystemdKeeperUnit struct {
	// Root prefixes every path, for tests; empty is /.
	Root string
	// Systemctl runs systemctl; nil runs it for real.
	Systemctl func(ctx context.Context, arguments ...string) (string, error)
}

// UnitFile is where the unit file is written.
func (u SystemdKeeperUnit) UnitFile() string {
	return filepath.Join(u.Root, "/etc/systemd/system", KeeperUnitName)
}

func (u SystemdKeeperUnit) available() bool {
	if u.Systemctl != nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(u.Root, "/run/systemd/system")); err != nil {
		return false
	}
	_, err := exec.LookPath("systemctl")
	return err == nil
}

func (u SystemdKeeperUnit) systemctl(ctx context.Context, arguments ...string) (string, error) {
	if u.Systemctl != nil {
		return u.Systemctl(ctx, arguments...)
	}
	output, err := exec.CommandContext(ctx, "systemctl", arguments...).CombinedOutput() //nolint:gosec // systemctl with the unit's own fixed arguments
	text := strings.TrimSpace(string(output))
	if err != nil {
		return text, fmt.Errorf("systemctl %s: %w: %s", strings.Join(arguments, " "), err, text)
	}
	return text, nil
}

// ShutdownUnitName is the unit that stops the control plane's services in
// their order when the machine shuts down: the database gets its full
// shutdown time before the container engine stops. It does nothing when it is
// stopped while the machine keeps running (an uninstall, a manual stop).
const ShutdownUnitName = "onprem-ai-control-plane-shutdown.service"

// engineUnit is the unit of the engine the machine records: Docker's daemon,
// or Podman's socket.
func engineUnit(engine ContainerEngine) string {
	if engine.Recorded() == EnginePodman {
		return "podman.socket"
	}
	return "docker.service"
}

// UnitContent is the keeper's unit file for the engine the machine records.
//
//   - Wants= and After= the engine's unit, never Requires=: Requires= would
//     stop the keeper whenever a package update restarts the engine, and
//     Restart= does not start a unit stopped that way. The keeper copes with
//     an engine that does not answer.
//   - After= the shutdown unit and podman-restart.service: systemd stops units
//     in the reverse order, so at shutdown the keeper stops first and starts
//     nothing while the services are stopped. An After= on a unit that does
//     not exist changes nothing.
//   - Type=notify with a watchdog: ready once the stack is healthy; the keeper
//     tells systemd it is alive between engine calls, each of which has its
//     own deadline shorter than the watchdog.
//   - It writes only the install directory, the data folder and the folder of
//     the config file.
func UnitContent(layout Layout, engine ContainerEngine) string {
	return fmt.Sprintf(`# Written by onprem-ai-ctl; onprem-ai-ctl uninstall removes it.
[Unit]
Description=onprem.ai control plane: keeps the installed release running
Documentation=man:onprem-ai-ctl(1)
Wants=network-online.target %[1]s %[4]s
After=network-online.target time-sync.target %[1]s %[4]s podman-restart.service

[Service]
Type=notify
NotifyAccess=main
ExecStart=%[2]s run
TimeoutStartSec=30min
WatchdogSec=%[5]d
Restart=always
RestartSec=10
ProtectSystem=strict
ReadWritePaths=%[3]s %[6]s -%[7]s
PrivateTmp=yes
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
`, engineUnit(engine), layout.Program(), layout.Directory, ShutdownUnitName, int(WatchdogInterval.Seconds()), layout.DataDirectory(),
		layout.AdministratorConfigDirectory())
}

// ShutdownUnitContent is the unit that stops the stack in order at shutdown:
// a one-time unit that stays active after boot (RemainAfterExit), ordered
// after the engine's unit and podman-restart.service, so at shutdown its stop
// runs before either of them stops containers on its own.
func ShutdownUnitContent(layout Layout, engine ContainerEngine) string {
	return fmt.Sprintf(`# Written by onprem-ai-ctl; onprem-ai-ctl uninstall removes it.
[Unit]
Description=onprem.ai control plane: stops its services in order at shutdown
Documentation=man:onprem-ai-ctl(1)
Wants=%[1]s
After=%[1]s podman-restart.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/true
ExecStop=%[2]s shutdown-stop
TimeoutStopSec=%[3]d

[Install]
WantedBy=multi-user.target
`, engineUnit(engine), layout.Program(), int(ShutdownStopTimeout.Seconds()))
}

// ShutdownStopTimeout is how long the stop at shutdown may take: every
// service in order, the database within its 60 seconds.
const ShutdownStopTimeout = 4 * time.Minute

// WatchdogInterval is the keeper's watchdog: longer than its longest engine
// call between two notifications (KeeperCallTimeout).
const WatchdogInterval = 30 * time.Minute

// An inference node on this machine asks its root updater for new root programs by
// writing this file, and a systemd path unit starts the service.
const (
	rootProgramsRequestFile = "/var/lib/onprem-ai/inference-node/root-programs/request.json"
	rootProgramsUnitName    = "onprem-ai-root-programs.service"
)

// Install writes and enables both units.
//
// systemd reloads its units for it and does not see a file that changes meanwhile. An
// inference node up to 5.10.8 writes its request only once and is often updated right
// after the control plane, so a request that came meanwhile starts its service here. When
// that fails, the node's update stops with the reason, and the keeper is not affected.
func (u SystemdKeeperUnit) Install(ctx context.Context, layout Layout, engine ContainerEngine) error {
	if !u.available() {
		return nil
	}
	// The unit may write the config file's folder only when it exists.
	if folder := filepath.Join(u.Root, layout.AdministratorConfigDirectory()); layout.AdministratorConfigDirectory() != "" {
		if err := os.MkdirAll(folder, 0o755); err != nil { //nolint:gosec // the folder is world-readable by design; the file in it is not
			return fmt.Errorf("could not create %s: %w", folder, err)
		}
	}
	request := filepath.Join(u.Root, rootProgramsRequestFile)
	before, _ := os.Lstat(request)
	changed := false
	for _, unit := range []struct{ path, content string }{
		{u.UnitFile(), UnitContent(layout, engine)},
		{u.ShutdownUnitFile(), ShutdownUnitContent(layout, engine)},
	} {
		written, err := writeUnitFile(unit.path, unit.content)
		if err != nil {
			return err
		}
		changed = changed || written
	}
	if changed {
		if _, err := u.systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	_, err := u.systemctl(ctx, "enable", KeeperUnitName, ShutdownUnitName)
	if after, missing := os.Lstat(request); missing == nil && !os.SameFile(before, after) {
		_, _ = u.systemctl(ctx, "start", "--no-block", rootProgramsUnitName)
	}
	return err
}

// KeeperUnitRefreshName is the transient unit that writes the keeper's units
// when the keeper runs under the unit of a release before.
const KeeperUnitRefreshName = "onprem-ai-control-plane-unit-refresh"

// KeeperUnitRefreshArguments are systemd-run's arguments that run program's
// keeper-unit outside the calling unit's sandbox, as a transient unit, and
// wait for it.
func KeeperUnitRefreshArguments(program string) []string {
	return []string{"--quiet", "--wait", "--collect", "--unit", KeeperUnitRefreshName, program, "keeper-unit"}
}

// ShutdownUnitFile is where the shutdown unit is written.
func (u SystemdKeeperUnit) ShutdownUnitFile() string {
	return filepath.Join(u.Root, "/etc/systemd/system", ShutdownUnitName)
}

// writeUnitFile writes content to path when it differs, and answers whether
// it wrote.
func writeUnitFile(path, content string) (bool, error) {
	if current, err := os.ReadFile(path); err == nil && string(current) == content {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("could not create %s: %w", filepath.Dir(path), err)
	}
	staged := path + ".tmp"
	if err := os.WriteFile(staged, []byte(content), 0o644); err != nil { //nolint:gosec // a unit file is world-readable by design
		return false, fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := os.Rename(staged, path); err != nil {
		return false, errors.Join(fmt.Errorf("could not write %s: %w", path, err), os.Remove(staged))
	}
	return true, nil
}

// Start starts both units and waits for the keeper to be ready (systemd
// waits for Type=notify).
func (u SystemdKeeperUnit) Start(ctx context.Context) error {
	if !u.available() {
		return nil
	}
	_, err := u.systemctl(ctx, "start", ShutdownUnitName, KeeperUnitName)
	return err
}

// Stop stops the unit.
func (u SystemdKeeperUnit) Stop(ctx context.Context) error {
	if !u.available() {
		return nil
	}
	_, err := u.systemctl(ctx, "stop", KeeperUnitName)
	return err
}

// Remove stops, disables and removes both units. The shutdown unit's stop
// does nothing then, because the machine does not shut down.
func (u SystemdKeeperUnit) Remove(ctx context.Context) error {
	if !u.available() {
		return nil
	}
	removed := false
	for _, unit := range []struct{ name, path string }{{KeeperUnitName, u.UnitFile()}, {ShutdownUnitName, u.ShutdownUnitFile()}} {
		if _, err := os.Stat(unit.path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if _, err := u.systemctl(ctx, "disable", "--now", unit.name); err != nil {
			return err
		}
		if err := os.Remove(unit.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("could not remove %s: %w", unit.path, err)
		}
		removed = true
	}
	if !removed {
		return nil
	}
	_, err := u.systemctl(ctx, "daemon-reload")
	return err
}

// State reads the units' state from systemd. Only systemctl's own negative
// answers count as "not enabled" or "not running"; any other failure (systemd
// does not answer) is an error, so status never names a wrong next step.
func (u SystemdKeeperUnit) State(ctx context.Context) (KeeperUnitState, error) {
	if !u.available() {
		return KeeperUnitState{}, nil
	}
	state := KeeperUnitState{Available: true}
	_, keeperErr := os.Stat(u.UnitFile())
	_, shutdownErr := os.Stat(u.ShutdownUnitFile())
	state.Installed = keeperErr == nil && shutdownErr == nil
	var problems []error
	startingOrActive := true
	for _, query := range []struct {
		verb, want string
		into       *bool
	}{
		{"is-enabled", "enabled", &state.Enabled},
		{"is-active", "active", &state.Active},
	} {
		all := true
		for _, unit := range []string{KeeperUnitName, ShutdownUnitName} {
			answer, err := u.systemctl(ctx, query.verb, unit)
			answer = strings.TrimSpace(answer)
			if answer == query.want {
				continue
			}
			all = false
			if query.verb == "is-active" && answer != "activating" {
				startingOrActive = false
			}
			if err != nil && !knownNegativeAnswer(answer) {
				problems = append(problems, err)
			}
		}
		*query.into = all
	}
	state.Starting = !state.Active && startingOrActive
	return state, errors.Join(problems...)
}

// knownNegativeAnswer is a word systemctl is-enabled or is-active answers
// for a unit that is installed but not enabled or not running.
func knownNegativeAnswer(answer string) bool {
	switch answer {
	case "disabled", "static", "masked", "masked-runtime", "linked", "linked-runtime", "indirect", "generated",
		"transient", "not-found", "inactive", "failed", "activating", "deactivating", "reloading", "unknown":
		return true
	}
	return false
}
