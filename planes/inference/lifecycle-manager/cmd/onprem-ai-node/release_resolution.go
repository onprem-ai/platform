// The release steps of `onprem-ai-node install`: which release
// to lay down, and the switch that is judged by the node's own health
// endpoint and rolled back when the new version never becomes healthy. One
// copy, so the two commands cannot drift into two rollback rules.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// programRelease is the release this program is: the stable release it
// becomes when it is promoted, and the release candidate it was built as
// (empty in a build that is not a candidate, such as a development build).
// A promotion builds nothing, so one program is both, and only the release
// server says which one is published as its build.
type programRelease struct {
	stable    string
	candidate string
}

// ownProgramRelease is this build's release.
func ownProgramRelease() programRelease {
	return programRelease{stable: version.StableReleaseVersion, candidate: version.ReleaseCandidateVersion}
}

// names says which releases this program can be, in a refusal.
func (p programRelease) names() string {
	if p.candidate == "" {
		return "release " + p.stable
	}
	return fmt.Sprintf("its release candidate %s or its stable release %s", p.candidate, p.stable)
}

// is says whether a release is one of this program's two names.
func (p programRelease) is(release version.ReleaseVersion) bool {
	return release.Exact() == p.stable || (p.candidate != "" && release.Exact() == p.candidate)
}

// resolveRelease is the release to lay down: always this program's own. The
// one-line installer names it with --release, which must be one of the
// program's two names; any other release is refused, because that release's
// own program installs it. Run by hand without --release, it is the stable
// release when the release server publishes it as this program's build,
// otherwise the candidate. The manifest digest is the caller's, or the one
// published beside the manifest, so the manifest is always verified against a
// digest read from a different object than the manifest itself.
func resolveRelease(ctx context.Context, executor *updater.Executor, program programRelease, releaseFlag, manifestSHA string, stdout io.Writer) (version.ReleaseVersion, updater.Pin, error) {
	release, err := releaseOfThisProgram(ctx, executor, program, releaseFlag, stdout)
	if err != nil {
		return version.ReleaseVersion{}, updater.Pin{}, err
	}
	if manifestSHA == "" {
		_, _ = fmt.Fprintf(stdout, "==> Fetching the published digest of the release manifest for %s\n", release.Exact())
		if manifestSHA, err = executor.ManifestDigestOf(ctx, release); err != nil {
			return version.ReleaseVersion{}, updater.Pin{}, err
		}
	}
	return release, updater.Pin{Version: release, ManifestSHA256: manifestSHA}, nil
}

func releaseOfThisProgram(ctx context.Context, executor *updater.Executor, program programRelease, releaseFlag string, stdout io.Writer) (version.ReleaseVersion, error) {
	if releaseFlag != "" {
		release, err := version.ParseReleaseVersion(releaseFlag)
		if err != nil {
			return version.ReleaseVersion{}, &installer.Failure{Code: "release-version-invalid", Expected: true, Message: fmt.Sprintf(
				"the --release value %s is not a release version: the vocabulary is X.Y.Z (a stable release, for example 3.1.0) or X.Y.Z-rc.N (a release candidate, for example 3.1.0-rc.2); anything else is refused.", releaseFlag)}
		}
		if !program.is(release) {
			return version.ReleaseVersion{}, &installer.Failure{Code: "release-of-another-program", Expected: true, Message: fmt.Sprintf(
				"This program does not install release %s.\nCause: this onprem-ai-node installs only %s. Nothing was changed.\nFix: run the one-line installer of release %s, it downloads that release's own program: curl -fsSL https://get.onprem.ai/node/v%s | sh",
				release.Exact(), program.names(), release.Exact(), release.Exact())}
		}
		return release, nil
	}
	stable, err := version.ParseReleaseVersion(program.stable)
	if err != nil {
		return version.ReleaseVersion{}, fmt.Errorf("this program's stable release %q is not a release version: %w", program.stable, err)
	}
	if program.candidate == "" {
		return stable, nil
	}
	candidate, err := version.ParseReleaseVersion(program.candidate)
	if err != nil {
		return version.ReleaseVersion{}, fmt.Errorf("this program's release candidate %q is not a release version: %w", program.candidate, err)
	}
	_, _ = fmt.Fprintf(stdout, "==> Checking whether release %s is this program's build (release candidate %s)\n", stable.Exact(), candidate.Exact())
	candidateManifest, err := executor.FetchPublishedManifest(ctx, candidate)
	if err != nil {
		return version.ReleaseVersion{}, err
	}
	stableManifest, err := executor.FetchPublishedManifest(ctx, stable)
	var failure *updater.Failure
	if errors.As(err, &failure) && failure.Code == "download-not-available" {
		return candidate, nil
	}
	if err != nil {
		return version.ReleaseVersion{}, err
	}
	if stableManifest.IsBuildOf(candidateManifest) {
		return stable, nil
	}
	return candidate, nil
}

// releaseSwitch is one switch to an installed release: the installer that
// drives the service, the executor that owns the symlink and the marker,
// the release and the one it replaces, and how the service is brought up
// (a first install loads and starts it, an update restarts it).
type releaseSwitch struct {
	install  *installer.Installer
	releases releaseSteps
	layout   installer.Layout
	release  version.ReleaseVersion
	previous version.ReleaseVersion
	start    func(context.Context) error
	// action names the operation in the rollback line ("installation",
	// "update").
	action string
	stdout io.Writer
	stderr io.Writer
}

// switchAndVerify flips the active version, brings the service up, and
// judges it through the node's own health endpoint. A version that never
// becomes healthy is rolled back to the kept previous version and the
// service restarted; with no previous version the bytes stay and the
// operator is told where the configuration lives. It returns whether the
// new version is healthy, and otherwise the exit code and any defect for
// the error-report wrapper. The pending-switch marker Switch records is the
// running node's to clear: its startup sees a marker naming its own version
// and clears it once healthy.
func switchAndVerify(ctx context.Context, step releaseSwitch) (bool, int, error) {
	_, _ = fmt.Fprintf(step.stdout, "==> Switching to version %s (previous: %s)\n", step.release.Exact(), orNoneForCLI(step.previous))
	if err := step.releases.switchRelease(ctx, step.release); err != nil {
		code, reportable := installFailureExit(step.stderr, err)
		return false, code, reportable
	}
	if err := step.start(ctx); err != nil {
		code, reportable := installFailureExit(step.stderr, err)
		return false, code, reportable
	}
	// Re-resolved after this run's own configuration was written: the gate
	// judges the process this run brought up.
	endpoint := step.install.ConfiguredHealthEndpoint()
	_, _ = fmt.Fprintln(step.stdout, "==> Waiting for the inference node to answer its health endpoint")
	if step.install.WaitHealthy(ctx, endpoint, 30) {
		return true, 0, nil
	}
	excerpt := step.install.ServiceLogExcerpt(ctx)
	if !step.previous.IsZero() {
		_, _ = fmt.Fprintf(step.stderr, "Error: the new version %s did not become healthy in time, so the previous version %s was restored.\nThe service log has the complete reason:\n%s", step.release.Exact(), step.previous.Exact(), excerpt)
		if _, err := step.releases.rollback(ctx); err != nil {
			return false, 1, fmt.Errorf("the rollback to %s failed as well: %w", step.previous.Exact(), err)
		}
		if err := step.install.RestartService(ctx); err != nil {
			code, reportable := installFailureExit(step.stderr, err)
			return false, code, reportable
		}
		_, _ = fmt.Fprintf(step.stderr, "Error: %s of %s aborted; the node is back on %s. Resolve what the log shows and retry.\n", step.action, step.release.Exact(), step.previous.Exact())
		return false, 1, nil
	}
	_, _ = fmt.Fprintf(step.stderr, "Error: the inference node did not become healthy in time. The service log has the complete reason:\n%s", excerpt)
	_, _ = fmt.Fprintf(step.stderr, "Error: the software is installed at %s but not healthy; check the log, correct the config file %s, and run %s\n", step.layout.VersionDir(step.release), step.layout.EnvFile, operatormessage.ConfigApplyCommand)
	return false, 1, nil
}

// releaseSteps drives the executor's writes as the service account: a
// command that runs as root never writes the install root or the update
// cache itself (docs/architecture/inference-node-file-layout.md, L2). The
// executor names the directories and the distribution; each step runs it
// in the service account's process.
type releaseSteps struct {
	install  *installer.Installer
	executor *updater.Executor
	stdout   io.Writer
	stderr   io.Writer
}

func (r releaseSteps) input(release version.ReleaseVersion, manifestSHA256 string) releaseStepInput {
	input := releaseStepInput{
		SoftwareReleaseURL: r.executor.SoftwareReleaseURL,
		InstallRoot:        r.executor.InstallRoot,
		CacheDirectory:     r.executor.CacheDirectory,
		Target:             r.executor.Target,
		ManifestSHA256:     manifestSHA256,
		OutboundProxy:      proxyStepInputOf(r.executor.OutboundProxy),
	}
	if !release.IsZero() {
		input.Release = release.Exact()
	}
	return input
}

// installRelease downloads and unpacks the pinned release as the service account.
func (r releaseSteps) installRelease(ctx context.Context, pin updater.Pin) error {
	return runServiceAccountStep(ctx, r.install, stepInstallRelease, r.input(pin.Version, pin.ManifestSHA256), nil, r.stdout, r.stderr)
}

// switchRelease flips the active version as the service account.
func (r releaseSteps) switchRelease(ctx context.Context, release version.ReleaseVersion) error {
	return runServiceAccountStep(ctx, r.install, stepSwitchRelease, r.input(release, ""), nil, r.stdout, r.stderr)
}

// rollback flips the active version back as the service account.
func (r releaseSteps) rollback(ctx context.Context) (version.ReleaseVersion, error) {
	var result rollbackStepResult
	if err := runServiceAccountStep(ctx, r.install, stepRollbackRelease, r.input(version.ReleaseVersion{}, ""), &result, r.stdout, r.stderr); err != nil {
		return version.ReleaseVersion{}, err
	}
	return version.ParseReleaseVersion(result.Previous)
}

// orNoneForCLI renders the previous version for the operator, "none" on a
// first install.
func orNoneForCLI(active version.ReleaseVersion) string {
	if active.IsZero() {
		return "none"
	}
	return active.Exact()
}
