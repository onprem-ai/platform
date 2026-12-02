package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// DataMove is what moveDataFor did: the entries of InstallFolderEntries it
// moved, by name, in the order they moved, and the lock it holds.
type DataMove struct {
	Moved []string
	// installFolderLock is the lock in the install directory's state folder,
	// held: the one lock the programs of a release before the data folder
	// take. Nil when the install directory has none.
	installFolderLock *Lock
}

// theReleaseBefore is the layout the programs of a release before the data
// folder have: the data, and with it the lock, in the install directory.
func (l Layout) theReleaseBefore() Layout {
	return Layout{Directory: l.Directory, ConfigDirectory: l.ConfigDirectory, Data: l.Directory, DataFolder: l.DataFolder}
}

// moveDataFor moves the machine's data out of the install directory into its
// data folder (Layout.Home) when it is still in the install directory
// (this program's release keeps it in the data folder, and it installs only
// its own release), under the control plane's lock. It answers
// the installer as it is after the move: its layout and its stack name the
// data folder.
//
// The lock it took stays held, in the move it answers, until the caller ends
// (releaseInstallFolderLock). The keeper on the machine is the release
// before's until the new program is in place, and it knows only the install
// directory: it takes the lock in state/ there, and with the lock free it
// would start the release before, from a folder without its data, while the
// update starts the new one. The same holds for an install or update that
// finds the data moved and that lock file left (an update that was ended):
// it takes that lock too.
func (i Installer) moveDataFor(ctx context.Context, release, command string) (Installer, DataMove, error) {
	target := Layout{Directory: i.Layout.Directory, ConfigDirectory: i.Layout.ConfigDirectory, Data: i.Layout.Home(), DataFolder: i.Layout.Home()}
	if i.Layout.DataDirectory() == target.DataDirectory() {
		before := i
		before.Layout = i.Layout.theReleaseBefore()
		if before.Layout.DataDirectory() == i.Layout.DataDirectory() || !i.Machine.Exists(before.Layout.LockFile()) {
			return i, DataMove{}, nil
		}
		lock, err := before.lock(ctx, command)
		return i, DataMove{installFolderLock: lock}, err
	}
	lock, err := i.lock(ctx, command)
	if err != nil {
		return i, DataMove{}, err
	}
	move, err := i.Machine.MoveDataOutOfInstallDirectory(target)
	if err != nil {
		lock.Release()
		return i, DataMove{}, Unexpected("data-not-moved", fmt.Sprintf(
			"The control plane's data could not be moved from %s to %s (%v). Nothing was changed. Report this message.",
			i.Layout.Directory, target.DataDirectory(), err))
	}
	// The compose file's variables, written whole for the new place: a path
	// in the file (the machine trust store's) may have named the old one.
	if _, err := i.Machine.WriteComposeEnvironment(target, !i.InJob); err != nil {
		err = errors.Join(Unexpected("data-not-moved", fmt.Sprintf(
			"The control plane's data was moved to %s, but %s could not be written for it (%v). Report this message.",
			target.DataDirectory(), target.EnvironmentFile(), err)), i.Machine.MoveDataBack(target, move))
		lock.Release()
		return i, DataMove{}, err
	}
	move.installFolderLock = lock
	i.say("Moved %s from %s to %s", strings.Join(move.Moved, ", "), i.Layout.Directory, target.DataDirectory())
	i.Layout = target
	if i.StackForLayout != nil {
		i.Stack = i.StackForLayout(target)
	}
	// Every container names the install directory in its mounts: the starts
	// from here on recreate them all (engine.Stack.Recreating).
	i.Stack = i.Stack.Recreating()
	return i, move, nil
}

// releaseInstallFolderLock gives back the lock moveDataFor kept. remove says
// that this release runs and its program is in place: no program on the
// machine looks for the lock in the install directory any more, so the file
// goes, and its folder when it holds nothing else. It answers what it left.
// The move holds the lock only with the data in the data folder, so the
// folder is never the one the data is in.
func (i Installer) releaseInstallFolderLock(move DataMove, remove bool) (left string) {
	if move.installFolderLock == nil {
		return ""
	}
	defer move.installFolderLock.Release()
	if !remove {
		return ""
	}
	before := i.Layout.theReleaseBefore()
	if err := removeIfPresent(i.Machine.path(before.LockFile())); err != nil {
		return before.LockFile()
	}
	if err := os.Remove(i.Machine.path(before.StateDirectory())); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return before.StateDirectory()
	}
	return ""
}

// installFolderStack is the stack of a release that keeps its data in the
// install directory, whose compose project's directory is that folder: the
// release an update goes back to after moving the data back.
func (i Installer) installFolderStack() engine.Stack {
	if i.StackForLayout == nil {
		return i.Stack
	}
	return i.StackForLayout(i.Layout.theReleaseBefore())
}
