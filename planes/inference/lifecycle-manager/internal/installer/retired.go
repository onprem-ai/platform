package installer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// An inference node installed by a release from 4.5.0 to 4.x runs the
// container admission control under the name it had then,
// docker-admission-control: its own unit, program, socket and configuration
// setting. Release 5.0 renames it, and the install or update to 5.0 removes
// what the earlier name left. Left in place, the earlier service would keep
// holding the machine's Docker socket beside the container admission control,
// with the earlier program's checks, and its configuration line would name a
// socket that is gone.
//
// A 4.x root updater installs only the programs whose names it knows, so the
// 5.0 build also carries the new program under the earlier file name, and
// this removes that copy too once the new one runs. Release 5.1 drops the
// copy and this cleanup with it (an update to 5.1 comes from 5.0, which
// already removed the earlier name).
const (
	retiredAdmissionControlUnit    = "onprem-ai-docker-admission-control.service"
	retiredAdmissionControlProgram = "docker-admission-control"
	retiredAdmissionControlSocket  = "docker-admission-control.sock"
	retiredAdmissionControlSetting = "DOCKER_ADMISSION_CONTROL_SOCKET_PATH"
)

// RemoveRetiredAdmissionControl stops and removes what a 4.x release left of
// the container admission control under its earlier name: the
// service is disabled and stopped, its unit file, its program and its socket
// are removed, and its configuration line becomes the container admission
// control's. Each is removed only when it is there, so a machine installed by
// this release, or one this already cleaned, is left as it is, and an
// interrupted install can be run again. It says what it removed. Linux only:
// no other system ever had it.
func (i *Installer) RemoveRetiredAdmissionControl(ctx context.Context) error {
	if i.layout.OS != "linux" {
		return nil
	}
	var removed []string
	if i.linuxUnitInstalled(retiredAdmissionControlUnit) {
		if err := i.systemctlChange(ctx, "disable", "--now", retiredAdmissionControlUnit); err != nil {
			return err
		}
		unitFile := filepath.Join(filepath.Dir(i.layout.ServiceFile), retiredAdmissionControlUnit)
		if err := i.removeRetiredFile(unitFile); err != nil {
			return err
		}
		removed = append(removed, unitFile)
		// The service manager forgets the unit only when it reads its
		// definitions again; until then it still lists it as not found.
		if err := i.systemctlChange(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	for _, path := range []string{
		i.layout.RootProgram(retiredAdmissionControlProgram),
		filepath.Join(i.layout.RuntimeDirectory, retiredAdmissionControlSocket),
	} {
		if _, err := os.Lstat(i.path(path)); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := i.removeRetiredFile(path); err != nil {
			return err
		}
		removed = append(removed, path)
	}
	settingRemoved, err := i.removeRetiredSetting()
	if err != nil {
		return err
	}
	if settingRemoved {
		removed = append(removed, fmt.Sprintf("%s in %s (now %s)", retiredAdmissionControlSetting, i.layout.EnvFile, admissionControlSetting))
	}
	if len(removed) > 0 {
		i.say("Removed the container admission control's earlier service (docker-admission-control), which this release replaces: %s",
			strings.Join(removed, ", "))
	}
	return nil
}

func (i *Installer) removeRetiredFile(path string) error {
	if err := os.Remove(i.path(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("could not remove %s, which the container admission control's earlier service (docker-admission-control) left on this "+
			"inference node: %w", path, err)
	}
	return nil
}

// removeRetiredSetting replaces the earlier service's socket line in the
// configuration file with the container admission control's: the line is one the
// installer wrote, not one an operator chose, and it names a socket that no
// longer exists. A file that already has the new line (the install writes it
// first) only loses the earlier one; a file without it gets it in the earlier
// line's place, since without it the node would look for Docker on a socket
// it may not use. Every
// other line stays exactly as it was. It reports whether the file had the line.
func (i *Installer) removeRetiredSetting() (bool, error) {
	if err := i.adoptLegacyConfiguration(); err != nil {
		return false, err
	}
	path := i.path(i.layout.EnvFile)
	content, err := os.ReadFile(path) //nolint:gosec // the node's own configuration file, named by the layout
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not read the configuration file %s: %w", i.layout.EnvFile, err)
	}
	lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
	hasCurrent := false
	for _, line := range lines {
		if settingKey(line) == admissionControlSetting {
			hasCurrent = true
		}
	}
	kept := make([]string, 0, len(lines))
	found := false
	for _, line := range lines {
		if settingKey(line) != retiredAdmissionControlSetting {
			kept = append(kept, line)
			continue
		}
		found = true
		if !hasCurrent {
			kept = append(kept, admissionControlSetting+"="+i.layout.AdmissionControlSocket())
			hasCurrent = true
		}
	}
	if !found {
		return false, nil
	}
	if err := writeConfigurationFile(path, strings.Join(kept, "\n")+"\n"); err != nil {
		return false, fmt.Errorf("could not replace %s with %s in the configuration file %s: %w",
			retiredAdmissionControlSetting, admissionControlSetting, i.layout.EnvFile, err)
	}
	return true, nil
}

// settingKey is the key a configuration line sets, or "" for a comment or a
// line that sets nothing.
func settingKey(line string) string {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "#") {
		return ""
	}
	key, _, found := strings.Cut(trimmed, "=")
	if !found {
		return ""
	}
	return strings.TrimSpace(key)
}
