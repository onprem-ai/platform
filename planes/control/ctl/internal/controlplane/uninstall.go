package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

// UninstallPlan is what an uninstall removes and keeps, decided before anything
// is removed, so the person confirms exactly what happens.
type UninstallPlan struct {
	// Removed and Kept name the parts, in operator words.
	Removed []string
	Kept    []string
	// RemoveData is whether the data goes too.
	RemoveData bool
}

// Uninstaller removes the control plane from this machine.
type Uninstaller struct {
	Layout  Layout
	Machine Machine
	Stack   engine.Stack
	Engine  ContainerEngine
	// Keeper is the systemd unit that keeps the control plane running; nil
	// leaves units alone (the tests).
	Keeper KeeperUnit
	Say    func(format string, arguments ...any)
	// Firewall closes the ports the install opened; nil leaves them.
	Firewall Firewall
	// Labels removes the SELinux label rules of the data folder with it; nil
	// leaves them.
	Labels ContainerLabels
}

func (u Uninstaller) say(format string, arguments ...any) {
	if u.Say != nil {
		u.Say(format, arguments...)
	}
}

// Plan is what Uninstall would do, or the reason there is nothing to do: an
// uninstall that kept the data can still remove it.
func (u Uninstaller) Plan(removeData bool) (UninstallPlan, error) {
	if !u.Machine.Exists(u.Layout.Directory) || (!removeData && !u.Machine.Exists(u.Layout.ComposeFile())) {
		return UninstallPlan{}, Expected("not-installed", fmt.Sprintf(
			"No control plane is installed on this machine (%s holds none), so there is nothing to remove; a kept control plane's data is removed with --remove-data.", u.Layout.Directory))
	}
	plan := UninstallPlan{RemoveData: removeData, Removed: []string{
		"the control plane's containers and network (it stops serving)",
		"the release files: compose.yaml and the previous release's",
	}}
	if u.Machine.operatingSystem() == "linux" {
		plan.Removed = append(plan.Removed, fmt.Sprintf("the files %s written for image downloads in %s and %s (every other file there stays)",
			trustedauthorities.RegistryFileName, trustedauthorities.DockerCertificatesDirectory, trustedauthorities.PodmanCertificatesDirectory))
	}
	if folder := u.Layout.TrustedCertificateAuthoritiesDirectory(); folder != "" {
		plan.Kept = append(plan.Kept, "your own certificate authorities in "+folder)
	}
	data := []string{
		"the database (accounts, API keys, inference nodes, deployments, settings, the audit log, the root certificate), " +
			"the object storage (model catalogs, deployment plans, console log archives, error report packages) " +
			"and the metrics (the container engine's volumes of the compose project " + engine.ProjectName + ")",
		"the secrets, the settings and the certificate files in " + u.Layout.DataDirectory() + ", and the certificates the control plane made for its two ports",
		"the control plane's container images",
	}
	if removeData {
		plan.Removed = append(plan.Removed, data...)
		plan.Removed = append(plan.Removed, "the program onprem-ai-ctl with its command links, the install directory "+u.Layout.Directory+" and the data folder "+u.Layout.DataDirectory())
	} else {
		plan.Kept = append(plan.Kept, data...)
		plan.Kept = append(plan.Kept, "the program onprem-ai-ctl in "+u.Layout.Directory+", which installs the control plane again or removes the data, and the update logs in "+u.Layout.DataDirectory())
	}
	return plan, nil
}

// Uninstall removes the control plane. Every step treats "already gone" as done,
// so a run that stopped part way is finished by running it again.
func (u Uninstaller) Uninstall(ctx context.Context, plan UninstallPlan) error {
	firewallInstaller := Installer{Layout: u.Layout, Machine: u.Machine, Stack: u.Stack, Engine: u.Engine, Say: u.Say}
	lock, err := firewallInstaller.lock(ctx, "onprem-ai-ctl uninstall")
	if err != nil {
		return err
	}
	defer lock.Release()
	// The keeper stops first, so it does not start what this removes.
	if u.Keeper != nil {
		if err := u.Keeper.Remove(ctx); err != nil {
			return Expected("keeper-not-removed", fmt.Sprintf(
				"The unit that keeps the control plane running (%s) could not be stopped and removed (%v). Nothing else was removed. Remove it with systemctl disable --now %s and run the uninstall again.",
				KeeperUnitName, err, KeeperUnitName))
		}
	}
	// The ports the install opened in firewalld close before anything else
	// goes: their record lives in the install directory.
	if err := firewallInstaller.ClosePublishedPorts(ctx, u.Firewall); err != nil {
		return err
	}
	if u.Machine.Exists(u.Layout.ComposeFile()) {
		u.say("Stopping and removing the control plane's containers")
		if err := u.Stack.Remove(ctx, plan.RemoveData); err != nil {
			return Expected("control-plane-not-stopped", fmt.Sprintf(
				"Could not stop the control plane (%v). Nothing else was removed; check that Docker runs and run the uninstall again.", err))
		}
	}
	// The platform's own certs.d files go, in both engines' folders; the
	// operator's files there and the trusted-certificate-authorities folder
	// stay.
	RemoveRegistryCertificates(u.Machine, u.say)
	if plan.RemoveData {
		for _, link := range PathLinks[runtime.GOOS] {
			if err := u.Machine.RemoveLink(link, u.Layout.Directory); err != nil {
				u.say("    %v", err)
			}
		}
		u.say("Removing %s and %s", u.Layout.Directory, u.Layout.DataDirectory())
		// Everything but the lock file goes while the lock is held: a command
		// that waits for the lock must wait on this same file, never take a
		// new one beside a removal in progress. The lock file, and the
		// directories that hold it, go last, once the lock is released.
		if err := u.removeAllButLock(); err != nil {
			return Unexpected("install-directory-not-removed", fmt.Sprintf(
				"The control plane is stopped and its data volumes are removed, but %s could not be removed (%v). Remove it by hand.", u.Layout.Directory, err))
		}
		lock.Release()
		for _, path := range []string{u.Layout.LockFile(), u.Layout.UpdateRunningFile(), u.Layout.StateDirectory(), u.Layout.DataDirectory(), u.Layout.Directory} {
			if err := removeIfPresent(u.Machine.path(path)); err != nil {
				return Unexpected("install-directory-not-removed", fmt.Sprintf(
					"The control plane is stopped and its data volumes are removed, but %s could not be removed (%v). Remove it by hand.", path, err))
			}
		}
		u.removeEmptyParent()
		return u.removeContainerLabelRules(ctx)
	}
	u.say("Removing the release files (the data and the secrets stay)")
	// The installed release's record stays with the data: it names the release that
	// wrote the data, the only one an install takes the data up again with. Any other
	// release reaches it only by an update, which the release server names
	// (docs/architecture/updates.md, "The principle").
	for _, path := range []string{u.Layout.ComposeFile(), u.Layout.PreviousComposeFile(), u.Layout.NextComposeFile(),
		u.Layout.UpdateStatusFile()} {
		if err := os.RemoveAll(u.Machine.path(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Unexpected("release-files-not-removed", fmt.Sprintf(
				"The control plane is stopped, but %s could not be removed (%v). Remove it by hand.", path, err))
		}
	}
	return nil
}

// removeAllButLock removes the install directory's and the data folder's
// contents, keeping the state directory with the lock files only.
func (u Uninstaller) removeAllButLock() error {
	keep := map[string]bool{u.Machine.path(u.Layout.LockFile()): true, u.Machine.path(u.Layout.UpdateRunningFile()): true}
	for _, directory := range []string{u.Layout.Directory, u.Layout.DataDirectory(), u.Layout.StateDirectory()} {
		entries, err := os.ReadDir(u.Machine.path(directory))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			full := filepath.Join(u.Machine.path(directory), entry.Name())
			if keep[full] || full == u.Machine.path(u.Layout.StateDirectory()) || full == u.Machine.path(u.Layout.DataDirectory()) {
				continue
			}
			if err := os.RemoveAll(full); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeEmptyParent removes the install directory's parent when it is empty:
// it is shared with this machine's inference node (/opt/onprem-ai).
func (u Uninstaller) removeEmptyParent() {
	for _, parent := range []string{filepath.Dir(u.Layout.Directory), filepath.Dir(u.Layout.DataDirectory())} {
		entries, err := os.ReadDir(u.Machine.path(parent))
		if err == nil && len(entries) == 0 {
			_ = os.Remove(u.Machine.path(parent))
		}
	}
}

// RemoveLink removes a command link that points into owned, and leaves
// anything else alone with the reason.
func (m Machine) RemoveLink(link, owned string) error {
	full := m.path(link)
	target, err := os.Readlink(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		if _, statErr := os.Lstat(full); statErr == nil {
			return fmt.Errorf("left %s alone: it is a file, not this installation's link", link)
		}
		return nil
	}
	if !strings.HasPrefix(target, owned+"/") {
		return fmt.Errorf("left %s alone: it points to %s, which is not this installation's", link, target)
	}
	if err := os.Remove(full); err != nil {
		return fmt.Errorf("could not remove %s: %w", link, err)
	}
	return nil
}
