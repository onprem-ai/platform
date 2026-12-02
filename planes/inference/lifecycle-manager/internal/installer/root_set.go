package installer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// RootSet is the set of things that run as root an install of one release
// puts on an inference node: the programs in root's program directory, and
// the systemd units that start them. The release carries it (the
// root-programs.json file of its build, written from this package by the
// build) and root's record keeps the set it last installed, so a later release
// can rename, add or drop a root program: what the record names and the new
// set does not is removed (RemoveDroppedRootPrograms). Without a set in the
// release, the root updater could only install the names compiled into
// itself, and a renamed program would need a reinstall on every machine.
type RootSet struct {
	Programs []string `json:"programs"`
	Units    []string `json:"units"`
}

// RootSetFileName is the file of a release's build that names its RootSet.
const RootSetFileName = "root-programs.json"

// rootProgramNamePattern is what a root program may be called: a plain file
// name of lowercase letters, digits and dashes. Nothing with a path in it
// reaches a removal or a rename.
var rootProgramNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// rootUnitNamePattern is what a unit of a root service may be called: the
// platform's own prefix, and a service or a path unit.
var rootUnitNamePattern = regexp.MustCompile(`^onprem-ai-[a-z0-9][a-z0-9-]{0,63}\.(service|path)$`)

// ValidateRootSet refuses a set with a name that is not a plain root program
// or a platform unit, or one that names a thing twice. The set is read from a
// build root verified itself, so a refusal here is a broken release, not an
// attacker, and the message says so.
func ValidateRootSet(set RootSet) error {
	if len(set.Programs) == 0 {
		return fmt.Errorf("the release names no program that runs as root; the release is broken, and a newer one fixes it")
	}
	for _, name := range set.Programs {
		if !rootProgramNamePattern.MatchString(name) {
			return fmt.Errorf("the release names %q as a program that runs as root, which is not a plain program name "+
				"(lowercase letters, digits and dashes); the release is broken, and a newer one fixes it", name)
		}
	}
	for _, unit := range set.Units {
		if !rootUnitNamePattern.MatchString(unit) {
			return fmt.Errorf("the release names %q as a unit of a service that runs as root, which is not a unit of this "+
				"platform (onprem-ai-<name>.service or .path); the release is broken, and a newer one fixes it", unit)
		}
	}
	if duplicate := firstDuplicate(set.Programs); duplicate != "" {
		return fmt.Errorf("the release names the program %q twice; the release is broken, and a newer one fixes it", duplicate)
	}
	if duplicate := firstDuplicate(set.Units); duplicate != "" {
		return fmt.Errorf("the release names the unit %q twice; the release is broken, and a newer one fixes it", duplicate)
	}
	return nil
}

func firstDuplicate(names []string) string {
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			return name
		}
		seen[name] = true
	}
	return ""
}

// CurrentRootSet is the set this release installs on Linux: the programs
// RootPrograms names in the updater (passed in, so this package does not
// import it) and the units rootUnits renders. The build writes it into the
// release (cmd/write-root-set), so the set a node reads is the one this code
// renders: one definition, never a second hand-written list.
func (i *Installer) CurrentRootSet(programs []string) RootSet {
	units := make([]string, 0, 5)
	for path := range i.rootUnits() {
		units = append(units, filepath.Base(path))
	}
	slices.Sort(units)
	sorted := slices.Clone(programs)
	slices.Sort(sorted)
	return RootSet{Programs: sorted, Units: units}
}

// RemoveDroppedRootPrograms removes what an earlier install put on this
// machine as root and the current set no longer names: each dropped unit is
// disabled and stopped, its file removed, and the service manager made to read
// its units again; each dropped program is removed from root's program
// directory, with the version kept beside it. Only names in root's own record
// (installed) are removed, only from the unit directory and root's program
// directory, and never the root updater, which runs this, or the inference
// node's own unit. Each removal is skipped when its file is already gone, so a
// run interrupted halfway converges when it runs again. It says what it
// removed.
func (i *Installer) RemoveDroppedRootPrograms(ctx context.Context, installed, current RootSet) error {
	if i.layout.OS != "linux" {
		return nil
	}
	if len(installed.Programs) == 0 && len(installed.Units) == 0 {
		// No record of an earlier install by an update: nothing to remove.
		return nil
	}
	if err := ValidateRootSet(installed); err != nil {
		return fmt.Errorf("root's record of what it installed is not valid, so nothing was removed: %w", err)
	}
	var removed []string
	unitDirectory := filepath.Dir(i.layout.ServiceFile)
	ownUnit := filepath.Base(i.layout.ServiceFile)
	droppedUnits := false
	for _, unit := range installed.Units {
		if slices.Contains(current.Units, unit) || unit == ownUnit {
			continue
		}
		unitFile := filepath.Join(unitDirectory, unit)
		if _, err := os.Lstat(i.path(unitFile)); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := i.systemctlChange(ctx, "disable", "--now", unit); err != nil {
			return err
		}
		if err := removeRootFile(i.path(unitFile)); err != nil {
			return fmt.Errorf("could not remove %s, the unit of a service that runs as root which this release no longer has: %w",
				unitFile, err)
		}
		removed = append(removed, unitFile)
		droppedUnits = true
	}
	if droppedUnits {
		if err := i.systemctlChange(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	for _, program := range installed.Programs {
		if slices.Contains(current.Programs, program) || program == rootUpdaterProgram {
			continue
		}
		for _, path := range []string{i.layout.RootProgram(program), i.layout.PreviousRootProgram(program)} {
			if _, err := os.Lstat(i.path(path)); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err := removeRootFile(i.path(path)); err != nil {
				return fmt.Errorf("could not remove %s, a program that runs as root which this release no longer has: %w", path, err)
			}
			removed = append(removed, path)
		}
	}
	if len(removed) > 0 {
		i.say("Removed what runs as root and this release no longer has: %s", strings.Join(removed, ", "))
	}
	return nil
}

// rootUpdaterProgram is the root updater's own program: never removed by a
// run of it, whatever a set says.
const rootUpdaterProgram = "update-root-programs"

func removeRootFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
