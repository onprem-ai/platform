package rootprograms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// writeUnitsAndRestartServices is what the design numbers steps 5 and 6: the
// release's service units of the services that run as root are written — the docker
// api proxy, the machine identity collection, and this program's own path unit and
// the two services that run it — the service manager is made to read them, and the
// two services that use the programs just installed are restarted onto them. A
// release that changes a unit, one more hardening option or one more argument,
// reaches the machine this way with nobody on it
// (docs/architecture/inference-node-root-program-updates.md).
//
// The units come from the installer's rendering and not from a copy of the text:
// this program was built from the same code the release carries, and unit text
// written down twice is unit text that eventually describes some other machine.
//
// The inference node's own service is absent from both halves of this. Its unit is
// not written here, and it is not restarted here: which version of the inference
// node runs is the account it runs as, and its models stop when that account says
// they stop, not when a program running as root decides it.
//
// The units are the release's, not this run's: the version of this program that
// runs an update is the one installed before it, and the release's version is the
// one this run just put in place. That version is asked to write
// them (--write-units), so a release that changes a unit reaches the machine in the
// same update that carries it. A version that has no such flag (one from before it
// existed) or that cannot write them leaves the writing to this run, from the text
// it carries, which it says in its log: the units are then the release's at the
// next update, which the new version runs.
func writeUnitsAndRestartServices(ctx context.Context, d Dependencies, asked version.ReleaseVersion) error {
	install, err := rootInstaller(d)
	if err != nil {
		return err
	}
	updater := d.path(d.Layout.RootProgram(selfUpdateProgram))
	if output, err := d.Runner.Run(ctx, updater, writeUnitsFlag); err != nil {
		d.say("the version of %s that release %s carries did not write the service units (%s), so this run wrote them "+
			"from the version it is; they are the release's own at the next update", selfUpdateProgram, asked.Exact(),
			commandFailure(output, err))
		if err := writeUnits(install, asked); err != nil {
			return err
		}
	}
	if err := install.ReloadAndRestartRootServices(ctx); err != nil {
		return fmt.Errorf("the programs that run as root came from release %s and their service units are in place, but the services "+
			"that use them were not restarted, so they are still running the versions they started with: %w. "+
			"Restart them with 'sudo systemctl restart %s', or reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall",
			asked.Exact(), err, strings.Join(restartedRootServices(d.Layout), " "))
	}
	return nil
}

// finishUpdate is the end of an update, after the release's programs are in
// place: the release's units are written and its services restarted, then what
// the earlier install put on the machine as root and this release no longer
// names is removed, so a release can rename, add or drop a program that runs as
// root with nobody on the machine. The removal comes after the restart: the
// service under its new name runs before the one under its old name stops, and
// a run interrupted in between leaves both, which the next run converges.
func finishUpdate(ctx context.Context, d Dependencies, asked version.ReleaseVersion, previous, current installer.RootSet) error {
	if err := writeUnitsAndRestartServices(ctx, d, asked); err != nil {
		return err
	}
	install, err := rootInstaller(d)
	if err != nil {
		return err
	}
	if err := install.RemoveDroppedRootPrograms(ctx, previous, current); err != nil {
		return fmt.Errorf("the programs that run as root came from release %s and run, but what this release no longer has could "+
			"not all be removed: %w. To finish it, reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall", asked.Exact(), err)
	}
	return nil
}

// WriteUnits is what --write-units does: write the service units of the services
// that run as root, rendered by the installer code this program was built with, and
// nothing else. The version that ran the update asks it of the version it has just
// installed, then reloads the service manager and restarts the services itself.
//
// A 4.x version runs this as the whole of its unit step, and knows nothing of
// the programs a release renames: it installed only the names compiled into it.
// So this version also brings the machine to its own set here, from root's
// record: it installs from its own directory a program of its set that the
// earlier version could not name (copyBridgedPrograms), and once its units are
// written and their services started, removes what the record names and this
// release no longer has. The removal is idempotent, so the version that ran
// the update reloading and restarting afterwards changes nothing it did.
func WriteUnits(deps Dependencies) error {
	deps = deps.withDefaults()
	install, err := rootInstaller(deps)
	if err != nil {
		return err
	}
	if err := copyBridgedPrograms(deps); err != nil {
		return err
	}
	if err := install.WriteRootServiceUnits(); err != nil {
		return fmt.Errorf("the service units of the services that run as root could not be written on this inference node: %w", err)
	}
	// The root updater that asked for this step may be a release's before this
	// one, which restarts only the services it knew: the watchers this release
	// brings start here, from this release's own code.
	if err := install.StartRootRequestWatchers(context.Background()); err != nil {
		return fmt.Errorf("the service units of the services that run as root are written, but the watchers this release brings "+
			"did not start: %w. Start them with 'sudo systemctl enable --now onprem-ai-directory-preparation.path'", err)
	}
	recorded, err := readRecord(deps)
	if err != nil {
		return err
	}
	current := install.CurrentRootSet(currentRootPrograms())
	if !recorded.Release.IsZero() && recorded.Installed == nil {
		// A record a 4.x version wrote: this version's services start under
		// their new names before the earlier ones are removed.
		ctx := context.Background()
		if err := install.ReloadAndRestartRootServices(ctx); err != nil {
			return fmt.Errorf("the service units of release %s are written, but its services did not start: %w", recorded.Release.Exact(), err)
		}
		if err := install.RemoveDroppedRootPrograms(ctx, recorded.installedSet(), current); err != nil {
			return fmt.Errorf("the services that run as root run from release %s, but what it no longer has could not all be "+
				"removed: %w. To finish it, reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall", recorded.Release.Exact(), err)
		}
		if err := writeRecord(deps, recorded.Release, current); err != nil {
			return err
		}
	}
	return nil
}

// currentRootPrograms are the programs this release runs as root, in a stable
// order.
func currentRootPrograms() []string {
	return slices.Sorted(maps.Keys(updater.RootPrograms))
}

// bridgedPrograms maps a program this release runs as root to the earlier file
// name its build also carries it under, so a 4.x version, which installs only
// the names compiled into it, still puts the new program on the machine. Release
// 5.1 updates only from 5.0, which installs by the release's own set, and drops
// these.
var bridgedPrograms = map[string]string{"container-admission-control": "docker-admission-control"}

// copyBridgedPrograms installs each bridged program from the copy a 4.x version
// installed under the earlier name, when the program is not in place under its
// own: the bytes are the same file of the same verified build, so nothing is
// trusted that was not already installed as root.
func copyBridgedPrograms(deps Dependencies) error {
	for program, earlierName := range bridgedPrograms {
		destination := deps.path(deps.Layout.RootProgram(program))
		if _, err := os.Lstat(destination); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("could not read %s: %w", deps.Layout.RootProgram(program), err)
		}
		source := deps.path(deps.Layout.RootProgram(earlierName))
		body, err := os.ReadFile(source) //nolint:gosec // root's own program directory, named by the layout
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("could not read %s, the program a release before 5.0 installed under its earlier name: %w",
				deps.Layout.RootProgram(earlierName), err)
		}
		staged, err := deps.stageProgram(deps.path(deps.Layout.LibexecDirectory), rootProgram{name: program, body: body})
		if err != nil {
			return err
		}
		if err := os.Rename(staged.stagedPath, staged.destination); err != nil {
			_ = os.Remove(staged.stagedPath)
			return fmt.Errorf("could not put %s in place at %s: %w", program, deps.Layout.RootProgram(program), err)
		}
	}
	return nil
}

// rootInstaller is the installer, constructed for the rules of the units it renders
// and of the services it restarts, because that is where they live, the same way
// restoring the SELinux labels of the programs goes through it; nothing else about
// an install is asked of it here, and no install is performed.
func rootInstaller(d Dependencies) (*installer.Installer, error) {
	return installer.New(d.Layout, installer.Dependencies{
		Runner:         d.Runner,
		FSRoot:         d.FSRoot,
		SELinuxEnabled: d.SELinuxEnabled,
	})
}

func writeUnits(install *installer.Installer, asked version.ReleaseVersion) error {
	if err := install.WriteRootServiceUnits(); err != nil {
		return fmt.Errorf("the service units of release %s could not be written on this inference node: %w",
			asked.Exact(), err)
	}
	return nil
}

// restartedRootServices are the units of the services this run restarts, by the names
// an operator types at a service manager. They are the same two layout paths
// 'ReloadAndRestartRootServices' works through, read the same way it reads them, so
// neither the command suggested above nor the answer naming what was restarted can
// name a service this run left alone.
func restartedRootServices(layout installer.Layout) []string {
	return []string{filepath.Base(layout.AdmissionControlUnitFile), filepath.Base(layout.IdentityUnitFile)}
}

// PrintRootSet is the set of programs and units this version runs as root on
// one operating system, as the JSON the build writes into the release
// (installer.RootSetFileName): rendered from the installer's own units and the
// updater's program list, so the set a node reads has one definition.
func PrintRootSet(operatingSystem string) ([]byte, error) {
	layout, err := installer.LayoutFor(operatingSystem)
	if err != nil {
		return nil, err
	}
	// Rendering units runs nothing; the runner is only there because an
	// installer always has one.
	install, err := installer.New(layout, installer.Dependencies{Runner: installer.OSRunner{}})
	if err != nil {
		return nil, err
	}
	// A system with no program directory for root (macOS) runs nothing as
	// root: its set is empty.
	if layout.LibexecDirectory == "" {
		return json.MarshalIndent(installer.RootSet{Programs: []string{}, Units: []string{}}, "", "  ")
	}
	set := install.CurrentRootSet(currentRootPrograms())
	if err := installer.ValidateRootSet(set); err != nil {
		return nil, err
	}
	return json.MarshalIndent(set, "", "  ")
}

// ReleaseSet is the set of programs and units a release runs as root, read
// from its build already verified by the caller (the install and the local
// update, which fetched and checked it themselves).
func ReleaseSet(deps Dependencies, service *updater.Executor, manifest *updater.ReleaseManifest, release version.ReleaseVersion) (installer.RootSet, error) {
	return releaseRootSet(deps.withDefaults(), service, manifest, release)
}

// FinishLocalInstall is what a command run as root on the machine (install,
// update) does after it put a release's programs that run as root in place and
// wrote and started their units: it removes what root's record names and the
// release no longer has, and records the release with its set, as the root
// updater does at the end of an update from the control plane. The record is
// written with both sets first, so an interrupted run still knows what to remove.
func FinishLocalInstall(ctx context.Context, deps Dependencies, release version.ReleaseVersion, current installer.RootSet) error {
	deps = deps.withDefaults()
	recorded, err := readRecord(deps)
	if err != nil {
		return err
	}
	if err := writeRecord(deps, release, unionRootSets(recorded.installedSet(), current)); err != nil {
		return err
	}
	install, err := rootInstaller(deps)
	if err != nil {
		return err
	}
	if err := install.RemoveDroppedRootPrograms(ctx, recorded.installedSet(), current); err != nil {
		return fmt.Errorf("the programs that run as root from release %s are installed and run, but what this release no "+
			"longer has could not all be removed: %w; run the same command again to finish it", release.Exact(), err)
	}
	return writeRecord(deps, release, current)
}
