package rootprograms

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

const (
	// selfUpdateProgram is this program's own name in a release's build. It is
	// the one program a run of this code is executing while it installs, which
	// is why it gets the sequence of its own below.
	selfUpdateProgram = "update-root-programs"
	// selfCheckFlag is the argument this program answers with "the
	// configuration reads, and this version can start": the one question the
	// installed version asks of the staged one before replacing itself with it.
	// It is the flag cmd/update-root-programs registers.
	selfCheckFlag = "--self-check"
	// writeUnitsFlag is the argument this program answers by writing the service
	// units of the services that run as root, from the installer code it was built
	// with, and nothing else. The installed version asks it of the version it has
	// just put in place, so a release that changes those units reaches the machine
	// in the same update that carries it. It is the flag cmd/update-root-programs
	// registers.
	writeUnitsFlag = "--write-units"
	// rootProgramMode is the mode of a program that runs as root: executable by
	// whoever may run a service, writable by no one but root. It is the mode the
	// installer gives these same files at install time.
	rootProgramMode = 0o755
)

// stagedProgram is one program of a release written under a temporary name beside
// the name it will take. The two steps that make it the installed program are the
// rename, and, for this program's own binary, the keeping of the version it
// replaces.
type stagedProgram struct {
	name string
	// stagedPath and destination are paths under the filesystem root this run
	// writes to. The messages an operator reads name the layout paths instead,
	// because those are the ones they find on the machine.
	stagedPath  string
	destination string
	// keptAs is where the version in destination is moved first, and is empty for
	// every program but this one's own binary: that version is the one a later run
	// falls back to, so it is kept beside the new one instead of going with it.
	keptAs string
}

// installRootPrograms puts one release's programs that run as root into root's own
// directory, from bytes this run fetched and verified itself:
//
//  1. every program is staged under a temporary name beside the name it will have
//     (L5: staged in the tree it ends up in, never carried in from another one);
//  2. the staged new version of this program is started once with --self-check,
//     because a version that cannot start would install nothing after itself;
//  3. the programs no service is running yet are renamed into place, in name
//     order, and this program's own binary last: the current one moves aside to
//     update-root-programs.previous and the staged one takes its name. A rename
//     replaces the destination atomically, and the running process keeps the file
//     it was started from;
//  4. the SELinux labels of the directory are restored (L4), which is the
//     installer's rule: a file root wrote carries the label of the process that
//     wrote it, and nothing systemd starts may carry another.
//
// A run that stops before step 3 renamed nothing leaves the machine as it was: the
// staged files go, the programs already installed stay, and the kept previous
// version is untouched.
//
// The steps the design numbers 5 and 6, writing the service units of the services that
// run as root and restarting them onto the programs installed here, are not here: this
// function puts bytes where root owns them, and writeUnitsAndRestartServices runs the
// services onto those bytes once the release they came from is recorded.
//
// The names of the programs now in place come back for the answer to carry, in the
// order they were installed, which is the order an operator reads them in.
func installRootPrograms(ctx context.Context, deps Dependencies, asked version.ReleaseVersion) ([]string, installer.RootSet, error) {
	programs, set, err := releaseRootPrograms(ctx, deps, asked)
	if err != nil {
		return nil, installer.RootSet{}, err
	}
	libexec := deps.path(deps.Layout.LibexecDirectory)
	if err := os.MkdirAll(libexec, 0o755); err != nil { //nolint:gosec // root's program directory is world-traversable so systemd can start what is in it
		return nil, installer.RootSet{}, fmt.Errorf("could not create %s, the directory this inference node's programs that run as root live in: %w",
			deps.Layout.LibexecDirectory, err)
	}
	staged := make([]stagedProgram, 0, len(programs))
	// Whatever is staged is removed on the way out, and a program that was renamed
	// into place is simply no longer under its temporary name to be removed: a run
	// that fails leaves nothing stray in root's directory, and a run that succeeds
	// keeps what it put in place.
	defer func() {
		for _, program := range staged {
			_ = os.Remove(program.stagedPath)
		}
	}()
	for _, program := range programs {
		where, err := deps.stageProgram(libexec, program)
		if err != nil {
			return nil, installer.RootSet{}, err
		}
		staged = append(staged, where)
	}
	own, updatesItself := stagedByName(staged, selfUpdateProgram)

	// The staged file is started before its directory has been relabelled, which is
	// how the installer already works: it writes a root-run program, starts nothing
	// from it, and restores the labels afterwards. On a machine with SELinux
	// enforcing, a staged file whose label the policy will not let this process
	// execute fails the check, and the honest answer is a failed install that kept
	// the running version. Relabelling first would mean relabelling a file that is
	// not yet the installed one, and relabelling the directory again after the
	// rename besides.
	if updatesItself {
		if output, err := deps.Runner.Run(ctx, own.stagedPath, selfCheckFlag); err != nil {
			return nil, installer.RootSet{}, fmt.Errorf("the version of %s that release %s carries would not start when the version already installed "+
				"asked it to check itself, so nothing was installed and this inference node kept the programs it has: %s",
				selfUpdateProgram, asked.Exact(), commandFailure(output, err))
		}
	}
	for _, program := range staged {
		if program.name == selfUpdateProgram {
			continue
		}
		if err := os.Rename(program.stagedPath, program.destination); err != nil {
			return nil, installer.RootSet{}, fmt.Errorf("could not put %s from release %s in place at %s: %w",
				program.name, asked.Exact(), deps.Layout.RootProgram(program.name), err)
		}
	}
	if updatesItself {
		if err := own.replace(deps, asked); err != nil {
			return nil, installer.RootSet{}, err
		}
	}
	if err := deps.restoreRootProgramLabels(ctx); err != nil {
		return nil, installer.RootSet{}, fmt.Errorf("the programs that run as root on this inference node were put in place from release %s, but their "+
			"SELinux labels could not be restored, so the services that use them may not start: %w", asked.Exact(), err)
	}
	names := make([]string, 0, len(staged))
	for _, program := range staged {
		names = append(names, program.name)
	}
	return names, set, nil
}

// stageProgram writes one program under a temporary name in root's own program
// directory, executable at the name it will be started under, ready for the rename
// that installs it.
//
// The installer stages the same way in InstallRootProgram, and this does not call
// it: that renames into place inside the call, and this program's own binary has to
// exist at a name of its own, and be started, before the name it will take is
// touched at all.
func (d Dependencies) stageProgram(libexec string, program rootProgram) (stagedProgram, error) {
	staged, err := os.CreateTemp(libexec, "."+program.name+".incoming*")
	if err != nil {
		return stagedProgram{}, fmt.Errorf("could not start writing %s into %s under a temporary name: %w",
			program.name, d.Layout.LibexecDirectory, err)
	}
	name := staged.Name()
	// The staged file is this function's to clean up only until the caller holds it,
	// which is the moment the return happens: from there the run that staged it owns
	// it, and removes it when it is renamed or when the install gives up.
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(name)
		}
	}()
	if _, err := staged.Write(program.body); err != nil {
		_ = staged.Close()
		return stagedProgram{}, fmt.Errorf("could not write the staged %s at %s: %w", program.name, name, err)
	}
	if err := staged.Chmod(rootProgramMode); err != nil {
		_ = staged.Close()
		return stagedProgram{}, fmt.Errorf("could not set the mode of the staged %s at %s to make it executable: %w",
			program.name, name, err)
	}
	if err := staged.Close(); err != nil {
		return stagedProgram{}, fmt.Errorf("could not finish writing the staged %s at %s: %w", program.name, name, err)
	}
	keep = true
	return stagedProgram{
		name:        program.name,
		stagedPath:  name,
		destination: filepath.Join(libexec, program.name),
		keptAs:      keptProgramPath(d, program.name),
	}, nil
}

// replace puts this staged program in place, keeping the version it replaces first.
// The keeping comes before the rename, so the old version is somewhere it can be
// started from the moment the new one is reachable by name: a fallback has to exist
// before the version that would need it can fail.
func (p stagedProgram) replace(deps Dependencies, asked version.ReleaseVersion) error {
	if _, err := os.Lstat(p.destination); err == nil {
		if err := os.Rename(p.destination, p.keptAs); err != nil {
			return fmt.Errorf("could not keep the version of %s this inference node is running as %s before replacing it with the "+
				"one from release %s: %w", p.name, deps.Layout.PreviousRootProgram(p.name), asked.Exact(), err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("could not read the version of %s this inference node is running at %s: %w",
			p.name, deps.Layout.RootProgram(p.name), err)
	}
	if err := os.Rename(p.stagedPath, p.destination); err != nil {
		return fmt.Errorf("could not put %s from release %s in place at %s: %w",
			p.name, asked.Exact(), deps.Layout.RootProgram(p.name), err)
	}
	return nil
}

// keptProgramPath is where the version one program replaces is kept: beside it,
// under its own name plus ".previous", which is the layout's own name for that file
// rooted where this run writes. No other program keeps one: the version that has to
// survive as a fallback is the one that installs the next release, and it is the only
// program this run is itself running while it replaces.
func keptProgramPath(deps Dependencies, name string) string {
	if name != selfUpdateProgram {
		return ""
	}
	return deps.path(deps.Layout.PreviousRootProgram(name))
}

// stagedByName finds one staged program by the name it will take. A release that
// carries fewer programs than updater.RootPrograms names already failed the fetch,
// so a program not found here is one that was never in that list, and there is no
// version of it to check or to keep.
func stagedByName(staged []stagedProgram, name string) (stagedProgram, bool) {
	for _, program := range staged {
		if program.name == name {
			return program, true
		}
	}
	return stagedProgram{}, false
}

// restoreRootProgramLabels gives the programs this run just put in place their
// SELinux labels. The rule is the installer's: it installed these same programs at
// install time, it is where the question "does this machine have SELinux at all" is
// answered, and answering that question twice is how one of the two answers drifts.
// The installer is constructed for the call because that is where the rule lives;
// nothing else about an install is asked of it here.
func (d Dependencies) restoreRootProgramLabels(ctx context.Context) error {
	install, err := installer.New(d.Layout, installer.Dependencies{
		Runner:         d.Runner,
		FSRoot:         d.FSRoot,
		SELinuxEnabled: d.SELinuxEnabled,
	})
	if err != nil {
		return err
	}
	return install.RestoreRootProgramLabels(ctx)
}

// commandFailure is what a command left behind: its own words where it had any, and
// the failure behind it in every case. A program that refused has its reason in what
// it printed, and reducing that to an exit code is how an operator ends up with a
// failure they cannot act on.
func commandFailure(output string, err error) string {
	words := strings.TrimSpace(output)
	switch {
	case words != "" && err != nil:
		return fmt.Sprintf("%s (%v)", words, err)
	case words != "":
		return words
	case err != nil:
		return err.Error()
	default:
		return "no reason given"
	}
}
