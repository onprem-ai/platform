package installer

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
)

// SettingsReport compares the settings the inference node service runs with
// and the ones its configuration file gives. It changes nothing.
func (i *Installer) SettingsReport(ctx context.Context) (config.SettingsReport, error) {
	file, err := config.LoadConfigurationFile(i.readableConfigurationPath())
	if err != nil {
		return config.SettingsReport{}, fmt.Errorf("could not read the config file %s: %w", i.layout.EnvFile, err)
	}
	var older config.ConfigurationFile
	if legacy := i.legacyConfigurationPath(); legacy != "" && legacy != file.Path {
		if older, err = config.LoadConfigurationFile(legacy); err != nil {
			return config.SettingsReport{}, fmt.Errorf("could not read the older config file %s: %w", i.layout.LegacyEnvFile, err)
		}
	}
	// The path as the operator knows it, not below the installer's root.
	if file.Path == i.legacyConfigurationPath() {
		file.Path = i.layout.LegacyEnvFile
	} else {
		file.Path = i.layout.EnvFile
	}
	running, err := i.serviceVariables(ctx)
	if err != nil {
		return config.SettingsReport{}, err
	}
	return config.NewSettingsReport(file, older, running, i.installedFor(running)), nil
}

// The container engine in the unit of the container admission control, which holds
// it also while the inference node is stopped. An older unit names only its socket.
var (
	unitContainerEngine = regexp.MustCompile(`(?m)^ExecStart=.* -container-engine (\S+)`)
	unitEngineSocket    = regexp.MustCompile(`(?m)^ExecStart=.* -docker-socket (\S+)`)
)

// installedFor is the container engine this inference node was installed for,
// empty when nothing on the machine says it.
func (i *Installer) installedFor(running map[string]string) config.ContainerEngine {
	if running != nil {
		engine, err := config.ResolveContainerEngine(func(name string) string { return running[name] })
		if err != nil {
			return ""
		}
		return engine
	}
	unit, err := os.ReadFile(i.path(i.layout.AdmissionControlUnitFile))
	if i.layout.AdmissionControlUnitFile == "" || err != nil {
		return ""
	}
	if engine := unitContainerEngine.FindSubmatch(unit); engine != nil {
		return config.ContainerEngine(engine[1])
	}
	socket := unitEngineSocket.FindSubmatch(unit)
	switch {
	case socket == nil:
		return ""
	case string(socket[1]) == config.EnginePodman.Socket():
		return config.EnginePodman
	default:
		return config.EngineDocker
	}
}

// serviceVariables are the variables the service's process was started with,
// nil while no process runs. They are the settings in effect: the process reads
// them once, at its start.
func (i *Installer) serviceVariables(ctx context.Context) (map[string]string, error) {
	if i.layout.OS == "darwin" {
		if !i.launchdLists(ctx, "system/"+i.layout.ServiceLabel) {
			return nil, nil
		}
		return i.launchdVariables()
	}
	output, err := i.run(ctx, "systemctl", "show", "--property=MainPID", "--value", i.layout.ServiceLabel)
	if err != nil {
		return nil, defect("service-state-unreadable", "asking systemd for the inference node service's process failed: %s", commandReason(output, err))
	}
	process := strings.TrimSpace(output)
	if process == "" || process == "0" {
		return nil, nil
	}
	content, err := os.ReadFile(i.path(filepath.Join("/proc", process, "environ")))
	if errors.Is(err, fs.ErrNotExist) {
		// The process ended after systemd named it.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the settings the inference node service runs with (process %s): %w", process, err)
	}
	variables := map[string]string{}
	for entry := range strings.SplitSeq(string(content), "\x00") {
		if name, value, found := strings.Cut(entry, "="); found {
			variables[name] = value
		}
	}
	return variables, nil
}

// launchdVariable is one variable's line of the service definition
// macOSServiceDefinition writes.
var launchdVariable = regexp.MustCompile(`(?m)^    <key>([^<]*)</key><string>([^<]*)</string>$`)

// launchdVariables are the variables of the loaded service definition: launchd
// starts the service with them, never with the configuration file.
func (i *Installer) launchdVariables() (map[string]string, error) {
	content, err := os.ReadFile(i.path(i.layout.ServiceFile))
	if err != nil {
		return nil, fmt.Errorf("could not read the service definition %s: %w", i.layout.ServiceFile, err)
	}
	variables := map[string]string{}
	for _, match := range launchdVariable.FindAllStringSubmatch(string(content), -1) {
		variables[match[1]] = html.UnescapeString(match[2])
	}
	return variables, nil
}

// ServiceStopped says whether an operator stopped the inference node
// (StopService): its service does not start again by itself. A service that
// keeps failing at its start is not stopped.
func (i *Installer) ServiceStopped(ctx context.Context) bool {
	if i.layout.OS == "darwin" {
		return !i.launchdLists(ctx, "system/"+i.layout.ServiceLabel)
	}
	// A predicate: is-enabled's nonzero status is the answer.
	_, err := i.run(ctx, "systemctl", "is-enabled", "--quiet", i.layout.ServiceLabel)
	return err != nil
}

// RefreshServiceDefinition makes the next start take the configuration file as
// it is now. systemd reads the file at every start; launchd takes the variables
// of the service definition, which is written again from the file.
func (i *Installer) RefreshServiceDefinition() error {
	if i.layout.OS != "darwin" {
		return nil
	}
	return i.WriteServiceDefinitions()
}

// RestartWithConfiguration restarts the service with the configuration file as
// it is now.
func (i *Installer) RestartWithConfiguration(ctx context.Context) error {
	if err := i.RefreshServiceDefinition(); err != nil {
		return err
	}
	if i.layout.OS == "darwin" {
		// launchd keeps the definition it loaded: the service is loaded again.
		return i.StartService(ctx)
	}
	return i.RestartService(ctx)
}
