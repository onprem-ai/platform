package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/version"
)

// updateHandedOverVariable marks the onprem-ai-ctl an update was handed over
// to, so it carries the update out itself and never hands it over again.
const updateHandedOverVariable = "ONPREM_AI_CTL_UPDATE_HANDED_OVER"

// execProgram replaces this process with another program; tests replace it.
var execProgram = syscall.Exec

// handOverUpdate runs the update with the target release's own onprem-ai-ctl,
// so the update code of the release being installed carries out its update
// (issue #331), as the update job does when the update starts from the
// control plane's pages. The program is downloaded from the release, checked
// against the release manifest's digest, kept in the update's folder and run
// in place of this process. It answers only when nothing was handed over: the
// program is the target release's already, or this is the handed-over one.
func handOverUpdate(ctx context.Context, installer controlplane.Installer, release, manifestSHA256, softwareReleaseURL string) error {
	// The mark is this process's own environment, set by the program that
	// handed the update over.
	if os.Getenv(updateHandedOverVariable) == "1" || release == version.StableReleaseVersion {
		return nil
	}
	target, err := installer.Distribution.FetchRelease(ctx, release, manifestSHA256)
	if err != nil {
		return err
	}
	program, err := installer.Distribution.Program(ctx, target, installer.ProgramTarget())
	if err != nil {
		return err
	}
	directory := installer.Machine.Path(installer.Layout.UpdatesDirectory())
	if err := os.MkdirAll(directory, 0o755); err != nil { //nolint:gosec // the update's folder, which the update-sidecar reads
		return fmt.Errorf("could not create %s for the program of %s: %w", directory, target.Name, err)
	}
	path := filepath.Join(directory, controlplane.ProgramName+"-"+target.Name)
	if err := os.WriteFile(path, program, 0o700); err != nil { //nolint:gosec // root's program, run next
		return fmt.Errorf("could not write the program of %s to %s: %w", target.Name, path, err)
	}
	// The handed-over program is given no release: it asks the release server
	// itself, as every update does, and gets the same answer. So no command line
	// names a release, also not this one (docs/architecture/updates.md, "The principle").
	arguments := []string{controlplane.ProgramName, "update", "--software-release-url", softwareReleaseURL}
	environment := append(os.Environ(), updateHandedOverVariable+"=1")
	if err := execProgram(path, arguments, environment); err != nil {
		return fmt.Errorf("could not start the program of %s (%s): %w", target.Name, path, err)
	}
	return nil
}
