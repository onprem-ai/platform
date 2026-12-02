//go:build linux

package directorypreparation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/readergroup"
)

// openPath is O_PATH, which the syscall package does not name: a descriptor
// that names one file without opening its content, never through a link (with
// O_NOFOLLOW it names the link itself). Its value is the same on every
// architecture Go builds for Linux.
const openPath = 0x200000

// EnsureReaderGroup creates the reader group when the machine has none, as a
// system group nobody is a member of, and answers its id and whether this run
// created it. It runs at the install and before every start of the inference
// node, so a machine updated from a release before the group has it at the
// first start of the new release.
func EnsureReaderGroup(ctx context.Context) (int, bool, error) {
	id, exists, err := readergroup.ID()
	if err != nil {
		return 0, false, err
	}
	if exists {
		return id, false, nil
	}
	if output, err := run(ctx, "groupadd", "--system", readergroup.Name); err != nil {
		// Another run may have created it at the same moment.
		if id, exists, lookupErr := readergroup.ID(); lookupErr == nil && exists {
			return id, false, nil
		}
		return 0, false, fmt.Errorf("could not create the group %s: %s", readergroup.Name, commandReason(output, err))
	}
	id, exists, err = readergroup.ID()
	if err != nil {
		return 0, false, err
	}
	if !exists {
		return 0, false, fmt.Errorf("the group %s was created, but it does not resolve as a group: the group database and the name service disagree", readergroup.Name)
	}
	return id, true, nil
}

// contentsSharing is whose files sharing gives to the reader group: only the
// service account's (Owner), on the directory's own file system (Device).
type contentsSharing struct {
	Owner  int
	Group  int
	Device uint64
}

// shareContents gives what is inside the directory open at directory the
// reader group: every directory gets the group, group read and traverse and
// setgid; every regular file the group and group read (and group execute
// where its owner may execute it). The group may never write. It never
// changes the owner's or others' bits, and it answers how many paths it
// changed (with dryRun, how many it would change).
//
// It acts on the service account's own files only, so a file another account
// owns that was linked into the tree is never handed to the group: what it
// shares, the account could already share itself. It never follows a link,
// never leaves the directory's file system, never touches a socket, a pipe or
// a device, and never enters EnvFilesDirectoryName. Each path is opened
// relative to its parent's descriptor and changed through that descriptor, so
// a link put on the path while it runs cannot point it elsewhere.
func shareContents(directory int, path string, sharing contentsSharing, dryRun bool) (int, error) {
	listing, err := syscall.Openat(directory, ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("could not list %s: %w", path, err)
	}
	listed := os.NewFile(uintptr(listing), path)
	names, err := listed.Readdirnames(-1)
	_ = listed.Close()
	if err != nil {
		return 0, fmt.Errorf("could not list %s: %w", path, err)
	}
	slices.Sort(names)
	count := 0
	for _, name := range names {
		changed, err := shareOne(directory, filepath.Join(path, name), name, sharing, dryRun)
		count += changed
		if err != nil {
			return count, err
		}
	}
	return count, nil
}

// shareOne shares one path inside the directory open at parent, and what is
// inside it when it is a directory.
func shareOne(parent int, path, name string, sharing contentsSharing, dryRun bool) (int, error) {
	descriptor, err := syscall.Openat(parent, name, openPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		// Removed since the listing: nothing left to share.
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("could not open %s: %w", path, err)
	}
	defer func() { _ = syscall.Close(descriptor) }()
	var status syscall.Stat_t
	if err := syscall.Fstat(descriptor, &status); err != nil {
		return 0, fmt.Errorf("could not read %s: %w", path, err)
	}
	kind := status.Mode & syscall.S_IFMT
	isDirectory := kind == syscall.S_IFDIR
	switch {
	case !isDirectory && kind != syscall.S_IFREG:
		return 0, nil
	case uint64(status.Dev) != sharing.Device: //nolint:unconvert // Dev is uint64 on amd64 and arm64 alike; the conversion keeps other architectures building
		return 0, nil
	case int(status.Uid) != sharing.Owner:
		return 0, nil
	case isDirectory && name == EnvFilesDirectoryName:
		return 0, nil
	}
	count := 0
	want := sharedMode(status.Mode, isDirectory)
	if int(status.Gid) != sharing.Group || status.Mode&0o7777 != want {
		count = 1
		if !dryRun {
			// The descriptor names the file itself; its /proc name reaches
			// exactly that file, which a chown or chmod by path would not.
			self := "/proc/self/fd/" + strconv.Itoa(descriptor)
			if int(status.Gid) != sharing.Group {
				if err := syscall.Chown(self, -1, sharing.Group); err != nil {
					return 0, fmt.Errorf("could not give %s the group %d: %w", path, sharing.Group, err)
				}
			}
			// After the group: a change of group clears setgid on a file.
			if err := syscall.Chmod(self, want); err != nil {
				return 0, fmt.Errorf("could not set the mode of %s to %04o: %w", path, want, err)
			}
		}
	}
	if isDirectory {
		inside, err := shareContents(descriptor, path, sharing, dryRun)
		count += inside
		if err != nil {
			return count, err
		}
	}
	return count, nil
}

// sharedMode is mode with the group's bits set for the reader group: read and
// traverse plus setgid for a directory; read, and execute where the owner may
// execute, for a file, whose setuid and setgid bits are cleared (a file that
// ran as the reader group would read every model weight). The owner's and
// others' bits stay as they are.
func sharedMode(mode uint32, isDirectory bool) uint32 {
	current := mode & 0o7777
	if isDirectory {
		return current&^0o070 | 0o050 | syscall.S_ISGID
	}
	group := uint32(0o040)
	if current&0o100 != 0 {
		group = 0o050
	}
	return current&0o0707 | group
}
