package installer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ProgramName is the inference node's program, the one executable of a
// release version directory the service runs and the operator types.
const ProgramName = "onprem-ai-node"

// PathLink is the command-line link the installer places so an operator can
// type `onprem-ai-node` in any shell: a symlink to the active version's binary
// through the current symlink, so it follows every update without being
// rewritten.
const PathLink = "/usr/local/bin/onprem-ai-node"

// SudoPathLink is the same link in /usr/bin, on Linux only: sudo on Red Hat
// family systems (RHEL, Rocky, Alma, Fedora) runs commands with a secure_path
// that leaves out /usr/local/bin, so `sudo onprem-ai ...`, the spelling every
// command and message the product prints uses, is "command not found" there
// without it. macOS's sudo keeps /usr/local/bin, and its /usr/bin is
// read-only.
const SudoPathLink = "/usr/bin/onprem-ai-node"

// pathLinks are the links this layout places.
func (i *Installer) pathLinks() []string {
	if i.layout.OS == "linux" {
		return []string{PathLink, SudoPathLink}
	}
	return []string{PathLink}
}

// PlacePathLink points every command link (PathLink, and SudoPathLink on
// Linux) at the active version's binary. An existing link that already
// points into this layout's install root is replaced; a file or a link
// pointing anywhere else belongs to someone else and is left alone with a
// note, never overwritten.
func (i *Installer) PlacePathLink() error {
	target := filepath.Join(i.layout.CurrentLink(), ProgramName)
	for _, name := range i.pathLinks() {
		if err := i.placeLink(name, target); err != nil {
			return err
		}
	}
	return nil
}

func (i *Installer) placeLink(name, target string) error {
	link := i.path(name)
	if existing, err := os.Lstat(link); err == nil {
		if existing.Mode()&os.ModeSymlink == 0 || !i.linkIsOurs(link) {
			i.say("Leaving %s as it is: it is not this installation's link. Run the inference node commands as %s", name, target)
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil { //nolint:gosec // /usr/local/bin and /usr/bin are world-readable by convention
		return fmt.Errorf("could not create %s: %w", filepath.Dir(name), err)
	}
	incoming := link + ".incoming"
	_ = os.Remove(incoming)
	if err := os.Symlink(target, incoming); err != nil {
		return fmt.Errorf("could not place the command link %s: %w", name, err)
	}
	if err := os.Rename(incoming, link); err != nil {
		_ = os.Remove(incoming)
		return fmt.Errorf("could not place the command link %s: %w", name, err)
	}
	return nil
}

// linkIsOurs says whether a symlink points into this layout's install root.
func (i *Installer) linkIsOurs(link string) bool {
	target, err := os.Readlink(link)
	if err != nil {
		return false
	}
	return strings.HasPrefix(target, i.layout.InstallRoot+string(filepath.Separator))
}

// Removal is one path an uninstall removes, with whether it was there.
type Removal struct {
	Path    string
	Removed bool
}

// UninstallPaths are every path this installation created on the machine,
// from the layout install writes from, in removal order. The data
// directory is the configured one (an operator may have moved it) and is
// left out when the caller keeps it. Shared parent directories are not
// listed; RemovePaths prunes them only when empty.
func (i *Installer) UninstallPaths(dataDirectory string, keepData bool) []string {
	paths := []string{}
	if i.layout.OS == "linux" {
		// The root updater's three units are this installation's as much as the
		// node's, the proxy's and the identity service's are: they name paths
		// under the directories this install created, and a watcher left behind
		// would outlive the request file it waits on.
		paths = append(paths, i.layout.ServiceFile, i.layout.AdmissionControlUnitFile, i.layout.IdentityUnitFile,
			i.layout.RootProgramsPathUnitFile, i.layout.RootProgramsUnitFile, i.layout.RootProgramsPreviousUnitFile,
			i.layout.DirectoryPreparationPathUnitFile, i.layout.DirectoryPreparationUnitFile,
			i.layout.ContainerDirectoriesUnitFile, i.layout.CrashKernelLogUnitFile,
			i.layout.TmpfilesFile,
			i.layout.IdentityHelper, i.layout.LibexecDirectory)
		if i.layout.RootProgramsCacheDirectory != "" {
			// What root downloaded to install its own programs, and root's tree
			// alone: the uninstall runs as root, so this is the one cache the
			// uninstall of the service account's node can sweep as well. Like
			// the other cache it holds nothing that is kept, so it goes even
			// when the data is kept, and it must be named: it sits beside the
			// service's cache, in a directory shared and pruned only when
			// empty, so nothing else would ever remove it.
			paths = append(paths, i.layout.RootProgramsCacheDirectory)
		}
		if i.layout.JournaldDropInFile != "" {
			// Our journald drop-in, and only it: the journal directory
			// /var/log/journal holds the whole machine's logs and is journald's,
			// so it stays, and journald keeps using it until its next start.
			paths = append(paths, i.layout.JournaldDropInFile)
		}
		if i.layout.RootProgramsRecordFile != "" {
			// Root's own record of which release its programs were installed
			// from is not inside any directory the uninstall sweeps: it sits
			// directly in the state directory, which is shared and pruned only
			// when empty. Left behind, it would tell a later install that root
			// already runs a release it has no programs from.
			paths = append(paths, i.layout.RootProgramsRecordFile)
		}
	} else {
		paths = append(paths, i.layout.ServiceFile)
	}
	paths = append(paths, i.layout.EnvFile, i.layout.InstallRoot)
	if i.layout.LegacyEnvFile != "" {
		// The older config file goes too: left behind, it would give a later
		// install values the operator removed with the node.
		paths = append(paths, i.layout.LegacyEnvFile)
	}
	if i.layout.CacheDirectory != "" {
		// The cache holds nothing that is kept: it goes even when the data is kept.
		paths = append(paths, i.layout.CacheDirectory)
	}
	if !keepData {
		paths = append(paths, dataDirectory)
		if dataDirectory != i.layout.DataDirectory {
			// The layout's own directory too: a node whose data directory
			// was moved by hand may still have the installer's.
			paths = append(paths, i.layout.DataDirectory)
		}
	}
	if i.layout.MacOSLogDir != "" {
		paths = append(paths, i.layout.MacOSLogDir)
	}
	if i.layout.RuntimeDirectory != "" {
		// Transient (it is recreated at boot only while the tmpfiles.d rule
		// exists), removed now so nothing of the node outlives the uninstall.
		paths = append(paths, i.layout.RuntimeDirectory)
	}
	return paths
}

// KeptPaths are the paths of the layout the uninstall never removes, not
// even when empty: the trusted certificate authorities folder is the
// operator's, and a control plane on the same machine reads it too.
func (i *Installer) KeptPaths() []string {
	if i.layout.TrustedCertificateAuthoritiesDirectory == "" {
		return nil
	}
	return []string{i.layout.TrustedCertificateAuthoritiesDirectory}
}

// SharedParents are the directories this installation shares with others
// (the control plane installs into /opt/onprem-ai too): removed only when
// empty, never recursively.
func (i *Installer) SharedParents() []string {
	parents := []string{filepath.Dir(i.layout.EnvFile), filepath.Dir(i.layout.InstallRoot), i.layout.StateRoot}
	if i.layout.LegacyEnvFile != "" {
		// The folder of the older file, after the settings folder inside it.
		parents = append(parents, filepath.Dir(i.layout.LegacyEnvFile))
	}
	if i.layout.CacheDirectory != "" {
		parents = append(parents, filepath.Dir(i.layout.CacheDirectory))
	}
	if i.layout.OS == "darwin" {
		parents = append(parents, filepath.Dir(i.layout.StateRoot))
	}
	return parents
}

// RemovePaths removes every path, then the command link when it is ours,
// then the shared parents that are empty. A path that is already gone
// counts as removed: a partial uninstall runs again to completion. The
// first path that cannot be removed stops the removal with its reason, so
// the operator fixes it and runs the command again. A kept path (KeptPaths)
// is never removed, whoever lists it.
func (i *Installer) RemovePaths(paths []string) ([]Removal, error) {
	var removals []Removal
	kept := i.KeptPaths()
	for _, path := range paths {
		if slices.Contains(kept, path) {
			continue
		}
		full := i.path(path)
		_, statErr := os.Lstat(full)
		present := statErr == nil
		if err := os.RemoveAll(full); err != nil {
			return removals, expected("uninstall-path-not-removed",
				"could not remove %s: %v. Nothing after it was removed; fix the reason and run the uninstall again.", path, err)
		}
		removals = append(removals, Removal{Path: path, Removed: present})
	}
	for _, name := range i.pathLinks() {
		link := i.path(name)
		if !i.linkIsOurs(link) {
			continue
		}
		if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removals, expected("uninstall-path-not-removed",
				"could not remove the command link %s: %v. Remove it by hand.", name, err)
		}
		removals = append(removals, Removal{Path: name, Removed: true})
	}
	for _, parent := range i.SharedParents() {
		if err := os.Remove(i.path(parent)); err == nil {
			removals = append(removals, Removal{Path: parent, Removed: true})
		}
		// A parent that is not empty (it holds the control plane, or
		// files someone else put there) or is already gone stays as it
		// is: that is the rule for a shared directory, not a failure.
	}
	return removals, nil
}

// RemoveServiceAccount deletes the service account. One that does not
// exist is the state this step wants. The deletion is checked by the
// account no longer resolving, the read-back the account creation uses.
func (i *Installer) RemoveServiceAccount(ctx context.Context) error {
	account := i.layout.ServiceAccount
	if !i.accountResolves(ctx, account) {
		return nil
	}
	switch i.layout.OS {
	case "linux":
		if output, err := i.run(ctx, "userdel", account); err != nil {
			return defect("service-account-delete-failed", "deleting the %s service account failed: %s", account, commandReason(output, err))
		}
		// The group goes too, unless another account still has it as its
		// primary group: groupdel refuses that case with its own words,
		// which is the right answer to keep.
		if _, err := i.run(ctx, "getent", "group", i.layout.ServiceGroup); err == nil {
			if output, err := i.run(ctx, "groupdel", i.layout.ServiceGroup); err != nil {
				i.say("Kept the %s group: %s", i.layout.ServiceGroup, commandReason(output, err))
			}
		}
		// The reader group has no members and serves only this product's
		// containers, which are gone with it.
		if i.layout.ReaderGroup != "" {
			if _, err := i.run(ctx, "getent", "group", i.layout.ReaderGroup); err == nil {
				if output, err := i.run(ctx, "groupdel", i.layout.ReaderGroup); err != nil {
					i.say("Kept the %s group: %s", i.layout.ReaderGroup, commandReason(output, err))
				}
			}
		}
	case "darwin":
		if output, err := i.run(ctx, "dscl", ".", "-delete", macOSRecord); err != nil {
			return defect("service-account-delete-failed", "deleting the %s service account failed: %s", account, commandReason(output, err))
		}
	default:
		return defect("unsupported-operating-system", "no service-account recipe exists for %s", i.layout.OS)
	}
	if i.accountResolves(ctx, account) {
		return defect("service-account-still-resolves",
			"the %s service account was deleted, but it still resolves as a user; the account database and the name service disagree.", account)
	}
	return nil
}

// accountResolves is a predicate probe: id's non-zero exit is the answer
// that no such user exists, and no operator action depends on its reason.
func (i *Installer) accountResolves(ctx context.Context, account string) bool {
	_, err := i.run(ctx, "id", "-u", account)
	return err == nil
}

// ReloadServiceManager makes the service manager forget the removed
// definitions. On macOS the bootout already did.
func (i *Installer) ReloadServiceManager(ctx context.Context) error {
	if i.layout.OS != "linux" {
		return nil
	}
	if err := i.systemctlChange(ctx, "daemon-reload"); err != nil {
		return err
	}
	// reset-failed forgets a unit that ended failed; nothing to forget is
	// systemctl's own success.
	return i.systemctlChange(ctx, "reset-failed")
}

// Layout is the installer's layout.
func (i *Installer) Layout() Layout { return i.layout }

// FSRoot is the filesystem root this installer writes under ("" for "/").
func (i *Installer) FSRoot() string { return i.deps.FSRoot }

// Runner runs the commands this installer runs.
func (i *Installer) Runner() Runner { return i.deps.Runner }

// Path is a layout path under the filesystem root the installer writes to.
func (i *Installer) Path(path string) string { return i.path(path) }
