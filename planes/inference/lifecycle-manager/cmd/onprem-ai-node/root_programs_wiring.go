package main

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	directorypreparation "github.com/onprem-ai/platform/planes/inference/directory-preparation"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
)

// rootProgramsUpdate is where the running inference node finds the programs it
// runs as root and the files it asks the machine's root updater through: the
// layout's own paths, so the update reads and writes exactly what the install
// put in place (docs/architecture/inference-node-file-layout.md). An operating
// system with no layout, or one whose software runs nothing as root, asks nothing.
func rootProgramsUpdate() updater.RootProgramsUpdate {
	layout, err := installer.LayoutFor(runtime.GOOS)
	if err != nil {
		// An operating system with no install layout has no program that runs
		// as root to update: the refusal is the answer "none", and the node's
		// software update path names that operating system on its own.
		return updater.RootProgramsUpdate{}
	}
	return rootProgramsUpdateFor(layout)
}

// rootProgramsUpdateFor is rootProgramsUpdate for one layout.
func rootProgramsUpdateFor(layout installer.Layout) updater.RootProgramsUpdate {
	if layout.LibexecDirectory == "" || layout.RootProgramsRequestFile == "" {
		return updater.RootProgramsUpdate{}
	}
	return updater.RootProgramsUpdate{
		ProgramDirectory: layout.LibexecDirectory,
		PathUnitFile:     layout.RootProgramsPathUnitFile,
		RequestFile:      layout.RootProgramsRequestFile,
		ResultFile:       layout.RootProgramsResultFile,
		ServiceName:      strings.TrimSuffix(filepath.Base(layout.RootProgramsUnitFile), ".service"),
	}
}

// rootPreparer is how a change of the model weights directory has the
// machine prepare the new directory as root. The command that runs as root
// (the CLI under sudo) runs directory-preparation's implementation in process;
// the running service, which never is root, asks the program through the
// request file its watcher starts it on. An operating system with no layout,
// or one whose software runs nothing as root, prepares nothing as root.
func rootPreparer() modelweights.RootPreparer {
	layout, err := installer.LayoutFor(runtime.GOOS)
	if err != nil || layout.DirectoryPreparationRequestFile == "" {
		return nil
	}
	if os.Geteuid() == 0 {
		account, err := user.Lookup(layout.ServiceAccount)
		if err != nil {
			return nil
		}
		uid, uidErr := strconv.Atoi(account.Uid)
		gid, gidErr := strconv.Atoi(account.Gid)
		if uidErr != nil || gidErr != nil {
			return nil
		}
		return modelweights.DirectRootPreparation{Owner: directorypreparation.Owner{UID: uid, GID: gid, Name: layout.ServiceAccount}}
	}
	return rootPreparerFor(layout)
}

// rootPreparerFor is the service's preparer for one layout: the layout's own
// paths, so the request and the answer are exactly the files the units name.
func rootPreparerFor(layout installer.Layout) modelweights.RequestedRootPreparation {
	return modelweights.RequestedRootPreparation{
		RequestFile:  layout.DirectoryPreparationRequestFile,
		ResultFile:   layout.DirectoryPreparationResultFile,
		PathUnitFile: layout.DirectoryPreparationPathUnitFile,
		Program:      layout.RootProgram("directory-preparation"),
		ServiceName:  strings.TrimSuffix(filepath.Base(layout.DirectoryPreparationUnitFile), ".service"),
	}
}

// serviceAccountName is the account the layout runs the inference node as,
// for the commands a machine without directory-preparation is given.
func serviceAccountName() string {
	layout, err := installer.LayoutFor(runtime.GOOS)
	if err != nil {
		return ""
	}
	return layout.ServiceAccount
}
