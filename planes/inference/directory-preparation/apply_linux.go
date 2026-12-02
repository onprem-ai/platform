//go:build linux

package directorypreparation

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// atCurrentDirectory is AT_FDCWD: a path for the *at calls is read from the
// working directory, and every path here is absolute.
const atCurrentDirectory = -100

// Change is what Apply did, or found already right, for one entry.
type Change struct {
	Path string
	// Created is true when the directory did not exist.
	Created bool
	// Changed names each attribute Apply changed (owner, mode, label); empty
	// when the directory already had them.
	Changed []string
}

// Area is where Apply may act: every entry's path must be inside Root, and
// Root itself is never changed. On the control plane's machine Root is the
// mount the release gives the one-shot container; on an inference node it is
// the area its policy allows.
type Area struct {
	Root string
}

// Contains reports whether path is strictly inside the area. Both are clean
// absolute paths; the check is on path components, so /prepared-other is not
// inside /prepared.
func (a Area) Contains(path string) bool {
	root := filepath.Clean(a.Root)
	return path != root && strings.HasPrefix(path, root+string(filepath.Separator))
}

// SELinux is what Apply needs to know about the machine's SELinux. It is an
// interface so the tests run on any machine.
type SELinux interface {
	// Enabled reports whether SELinux is enabled at all (enforcing or
	// permissive): only then does a label mean anything.
	Enabled() bool
	// Type answers the label type of path, or "" when it has none.
	Type(path string) (string, error)
	// SetType gives path the type, keeping the rest of its context.
	SetType(path string, labelType string) error
}

// Apply makes every entry's directory exist with its owner, mode and label.
// It checks the whole list against the area first, and changes nothing when
// one entry is outside it. It never follows a symbolic link: a path whose
// final component or any parent inside the area is a link is refused, so a
// link swapped in cannot make root change a directory elsewhere. It acts on
// the directory alone, never on what is inside it, unless the entry asks for
// its contents' owner (OwnContents) or their group read (GroupReadableContents).
func Apply(entries []Entry, area Area, selinux SELinux) ([]Change, error) {
	return walk(entries, area, selinux, false)
}

// Check compares every entry's directory with the list and changes nothing.
// It answers the entries that are missing or differ, each with what Apply
// would create or set; the same comparison Apply makes, so the two cannot
// disagree.
func Check(entries []Entry, area Area, selinux SELinux) ([]Change, error) {
	changes, err := walk(entries, area, selinux, true)
	if err != nil {
		return nil, err
	}
	var differences []Change
	for _, change := range changes {
		if change.Created || len(change.Changed) > 0 {
			differences = append(differences, change)
		}
	}
	return differences, nil
}

func walk(entries []Entry, area Area, selinux SELinux, dryRun bool) ([]Change, error) {
	if !filepath.IsAbs(area.Root) {
		return nil, fmt.Errorf("the area %q is not an absolute path", area.Root)
	}
	var outside []string
	for _, entry := range entries {
		if !area.Contains(entry.Path) {
			outside = append(outside, entry.Path)
		}
	}
	if len(outside) > 0 {
		return nil, fmt.Errorf("refused, and nothing was changed: %s %s outside %s, the only area this program may prepare",
			strings.Join(outside, ", "), pluralIs(len(outside)), area.Root)
	}
	changes := make([]Change, 0, len(entries))
	for _, entry := range entries {
		change, err := prepare(entry, area, selinux, dryRun)
		if err != nil {
			return changes, err
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func pluralIs(count int) string {
	if count == 1 {
		return "is"
	}
	return "are"
}

// prepare brings one directory to its entry, or with dryRun only answers what
// it would change.
func prepare(entry Entry, area Area, selinux SELinux, dryRun bool) (Change, error) {
	change := Change{Path: entry.Path}
	if err := refuseLinks(entry.Path, area); err != nil {
		return change, err
	}
	info, err := os.Lstat(entry.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		change.Created = true
		change.Changed = describe(entry, selinux)
		if dryRun {
			return change, nil
		}
		// Parents inside the area are created as root's, 0755: only the
		// listed directories belong to a service.
		if err := os.MkdirAll(filepath.Dir(entry.Path), 0o755); err != nil {
			return change, fmt.Errorf("could not create the parents of %s: %w", entry.Path, err)
		}
		if err := refuseLinks(entry.Path, area); err != nil {
			return change, err
		}
		if err := syscall.Mkdir(entry.Path, unixMode(entry.Mode)); err != nil && !errors.Is(err, syscall.EEXIST) {
			return change, fmt.Errorf("could not create %s: %w", entry.Path, err)
		}
		info, err = os.Lstat(entry.Path)
		if err != nil {
			return change, fmt.Errorf("could not read %s after creating it: %w", entry.Path, err)
		}
		// The owner, the exact mode (Mkdir's is filtered by the umask) and the
		// label are set below; the report names all three.
		change.Changed = nil
	case err != nil:
		return change, fmt.Errorf("could not read %s: %w", entry.Path, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return change, fmt.Errorf("refused: %s is a symbolic link; this program never follows one", entry.Path)
	}
	if !info.IsDir() {
		return change, fmt.Errorf("refused: %s exists and is not a directory (%s); move it away, then start again", entry.Path, info.Mode().Type())
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return change, fmt.Errorf("could not read the owner of %s", entry.Path)
	}
	if int(stat.Uid) != entry.Owner || int(stat.Gid) != entry.Group {
		change.Changed = append(change.Changed, fmt.Sprintf("owner %d:%d", entry.Owner, entry.Group))
		// Lchown never follows a link, and the path was checked to be a
		// directory just above.
		if !dryRun {
			if err := os.Lchown(entry.Path, entry.Owner, entry.Group); err != nil {
				return change, fmt.Errorf("could not give %s to %d:%d: %w", entry.Path, entry.Owner, entry.Group, err)
			}
		}
	}
	// The mode is exactly the entry's: setuid, setgid and sticky are cleared
	// unless the entry names them.
	if info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != entry.Mode {
		change.Changed = append(change.Changed, fmt.Sprintf("mode %04o", unixMode(entry.Mode)))
		if !dryRun {
			if err := syscall.Fchmodat(atCurrentDirectory, entry.Path, unixMode(entry.Mode), 0); err != nil {
				return change, fmt.Errorf("could not set the mode of %s to %04o: %w", entry.Path, unixMode(entry.Mode), err)
			}
		}
	}
	if entry.SELinuxType != "" && selinux != nil && selinux.Enabled() {
		current, err := selinux.Type(entry.Path)
		if err != nil {
			return change, fmt.Errorf("could not read the SELinux label of %s: %w", entry.Path, err)
		}
		if current != entry.SELinuxType {
			change.Changed = append(change.Changed, "SELinux type "+entry.SELinuxType)
			if !dryRun {
				if err := selinux.SetType(entry.Path, entry.SELinuxType); err != nil {
					return change, fmt.Errorf("could not give %s the SELinux type %s: %w", entry.Path, entry.SELinuxType, err)
				}
			}
		}
	}
	if entry.OwnContents {
		count, err := ownContents(entry, int(stat.Dev), dryRun)
		if err != nil {
			return change, err
		}
		if count > 0 {
			change.Changed = append(change.Changed, fmt.Sprintf("owner %d:%d of %d path(s) inside", entry.Owner, entry.Group, count))
		}
	}
	if entry.GroupReadableContents {
		count, err := groupReadableContents(entry, uint64(stat.Dev), dryRun) //nolint:unconvert // Dev is uint64 on amd64 and arm64 alike; the conversion keeps other architectures building
		if err != nil {
			return change, err
		}
		if count > 0 {
			change.Changed = append(change.Changed, fmt.Sprintf("group %d readable for %d path(s) inside", entry.Group, count))
		}
	}
	if change.Created {
		change.Changed = describe(entry, selinux)
	}
	return change, nil
}

// ownContents gives everything inside the directory the entry's owner and
// group, and answers how many paths needed it. It never follows a link (a
// link's own owner is set with Lchown, never its target's) and never leaves
// the directory's file system, so a mount inside cannot be reached through it.
// Modes and labels inside are left as they are.
func ownContents(entry Entry, device int, dryRun bool) (int, error) {
	count := 0
	err := filepath.WalkDir(entry.Path, func(path string, item fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("could not read %s: %w", path, walkErr)
		}
		if path == entry.Path {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("could not read %s: %w", path, err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("could not read the owner of %s", path)
		}
		if int(stat.Dev) != device {
			if item.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if int(stat.Uid) == entry.Owner && int(stat.Gid) == entry.Group {
			return nil
		}
		count++
		if dryRun {
			return nil
		}
		if err := os.Lchown(path, entry.Owner, entry.Group); err != nil {
			return fmt.Errorf("could not give %s to %d:%d: %w", path, entry.Owner, entry.Group, err)
		}
		return nil
	})
	return count, err
}

// groupReadableContents shares what is inside the entry's directory with its
// group (shareContents), through a descriptor of the directory opened without
// following a link.
func groupReadableContents(entry Entry, device uint64, dryRun bool) (int, error) {
	directory, err := syscall.Open(entry.Path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("could not open %s: %w", entry.Path, err)
	}
	defer func() { _ = syscall.Close(directory) }()
	return shareContents(directory, entry.Path, contentsSharing{Owner: entry.Owner, Group: entry.Group, Device: device}, dryRun)
}

// unixMode is a directory mode as the system calls take it: the permission
// bits, and setuid, setgid and sticky at their own octal places.
func unixMode(mode fs.FileMode) uint32 {
	bits := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		bits |= syscall.S_ISUID
	}
	if mode&fs.ModeSetgid != 0 {
		bits |= syscall.S_ISGID
	}
	if mode&fs.ModeSticky != 0 {
		bits |= syscall.S_ISVTX
	}
	return bits
}

// describe is what a new directory gets: its owner and mode, and its label
// type only where SELinux labels the area.
func describe(entry Entry, selinux SELinux) []string {
	parts := []string{fmt.Sprintf("owner %d:%d", entry.Owner, entry.Group), fmt.Sprintf("mode %04o", unixMode(entry.Mode))}
	if entry.SELinuxType != "" && selinux != nil && selinux.Enabled() {
		parts = append(parts, "SELinux type "+entry.SELinuxType)
	}
	return parts
}

// refuseLinks refuses a path when any of its components inside the area is a
// symbolic link. Components that do not exist yet are fine: MkdirAll creates
// them as directories.
func refuseLinks(path string, area Area) error {
	root := filepath.Clean(area.Root)
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return fmt.Errorf("could not place %s inside %s: %w", path, root, err)
	}
	current := root
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("could not read %s: %w", current, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refused: %s is a symbolic link; this program never follows one", current)
		}
	}
	return nil
}
