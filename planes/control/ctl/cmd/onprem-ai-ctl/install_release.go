package main

import (
	"context"
	"fmt"
	"slices"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
)

// oneLineInstaller is the command that chooses a release: it downloads that
// release's own program and runs it.
const oneLineInstaller = "curl -fsSL https://get.onprem.ai/control-plane | sh"

// releaseToInstall is the release this run installs. Nobody names it: a
// program installs itself, and only itself (docs/architecture/installation.md).
// This program can be only two releases: the release candidate it was built as
// and the stable release that candidate becomes when it is promoted. A
// development build has no candidate version and knows only its stable release
// name.
//
// On a machine with a record of a release, it is that release, installed
// again over itself, when it is one of the program's two names. Any other
// record is refused: an install never changes the release, and a release
// candidate of the same version number is another build.
//
// On a new machine it is one of the two names, as the release server's
// published manifests say.
func releaseToInstall(ctx context.Context, distribution controlplane.Distribution, installed controlplane.ReleaseRecord, manifestSHA256 string) (string, error) {
	switch {
	case installed.Release == "" && manifestSHA256 != "":
		return newMachineReleaseOfManifest(ctx, distribution, manifestSHA256)
	case installed.Release == "":
		return newMachineReleasePublished(ctx, distribution)
	case installed.Release == programVersion, programCandidateVersion != "" && installed.Release == programCandidateVersion:
		return installed.Release, nil
	case versionNumberOf(installed.Release) != programVersion:
		return "", controlplane.ExpectedLayout("release-of-another-version", controlplane.OperatorMessage{
			What: "This program does not install over the control plane on this machine.",
			Cause: []string{
				fmt.Sprintf("The control plane data on this machine was written by release %s; this onprem-ai-ctl is the program of version %s.",
					installed.Release, programVersion),
				"An install never changes the release.",
				"Nothing was changed.",
			},
			Fix: []string{
				"To go to a later release, update: sudo onprem-ai-ctl update, or the Updates page",
				fmt.Sprintf("To put release %s back, run the one-line installer: %s", installed.Release, oneLineInstaller),
				"To start again with no data: sudo onprem-ai-ctl uninstall --remove-data, then the one-line installer. " +
					"This deletes all of the control plane's data",
			},
		})
	}
	return "", controlplane.ExpectedLayout("release-of-another-build", controlplane.OperatorMessage{
		What: "This program is not the program of the release on this machine.",
		Cause: []string{
			fmt.Sprintf("The control plane data on this machine was written by release %s; this onprem-ai-ctl installs only %s.",
				installed.Release, programReleaseNames()),
			"Nothing was changed.",
		},
		Fix: []string{fmt.Sprintf("Run the one-line installer, it downloads the program of release %s: %s", installed.Release, oneLineInstaller)},
	})
}

// programReleaseNames names the releases this program can be, in a refusal.
func programReleaseNames() string {
	if programCandidateVersion == "" {
		return "release " + programVersion
	}
	return fmt.Sprintf("its release candidate %s or its stable release %s", programCandidateVersion, programVersion)
}

// newMachineReleaseOfManifest is the release of a new machine when the
// one-line installer passed the digest of the release manifest it verified
// this program against: the one of the program's two names whose published
// manifest has that digest. The manifests themselves are read and compared,
// so a mirror that carries no digest files beside them works. The stable
// release is this program's build only when it was promoted from this
// program's candidate (promotedFrom), as far as the release server still
// publishes the candidate's manifest.
func newMachineReleaseOfManifest(ctx context.Context, distribution controlplane.Distribution, manifestSHA256 string) (string, error) {
	candidate, stable := programCandidateVersion, programVersion
	var candidateRelease controlplane.Release
	candidatePublished := false
	if candidate != "" {
		var err error
		if candidateRelease, candidatePublished, err = distribution.PublishedManifest(ctx, candidate); err != nil {
			return "", err
		}
		if candidatePublished && candidateRelease.ManifestSHA256 == manifestSHA256 {
			return candidate, nil
		}
	}
	stableRelease, stablePublished, err := distribution.PublishedManifest(ctx, stable)
	if err != nil {
		return "", err
	}
	if !stablePublished || stableRelease.ManifestSHA256 != manifestSHA256 {
		return "", controlplane.ExpectedLayout("release-manifest-of-another-release", controlplane.OperatorMessage{
			What: "This program does not install the release whose manifest it was given.",
			Cause: []string{
				fmt.Sprintf("This onprem-ai-ctl installs only %s.", programReleaseNames()),
				fmt.Sprintf("The release manifest digest %s is not the digest of a manifest %s publishes for one of them.", manifestSHA256, distribution.BaseURL),
				"Nothing was changed.",
			},
			Fix: []string{"Run the one-line installer again, it downloads the release's own program: " + oneLineInstaller},
		})
	}
	if candidatePublished && !promotedFrom(candidateRelease, stableRelease) {
		return "", stableReleaseOfAnotherBuild(distribution)
	}
	return stable, nil
}

// newMachineReleasePublished is the release of a new machine when nobody
// passed a manifest digest (the program was run by hand): the stable release
// when the release server publishes it and shows that it is this program's
// build, otherwise the candidate. Each manifest is checked against the digest
// published beside it. A program with a candidate version takes the stable
// release only when the candidate's manifest is still published and shows the
// promotion (promotedFrom): without it, nothing says that the stable release
// is this build, and the install stops.
func newMachineReleasePublished(ctx context.Context, distribution controlplane.Distribution) (string, error) {
	candidate, stable := programCandidateVersion, programVersion
	_, stablePublished, err := distribution.PublishedManifestDigest(ctx, stable)
	if err != nil {
		return "", err
	}
	candidatePublished := false
	if candidate != "" {
		if _, candidatePublished, err = distribution.PublishedManifestDigest(ctx, candidate); err != nil {
			return "", err
		}
	}
	switch {
	case stablePublished && candidate == "":
		return stable, nil
	case stablePublished && !candidatePublished:
		return "", controlplane.ExpectedLayout("stable-release-not-shown-as-this-build", controlplane.OperatorMessage{
			What: fmt.Sprintf("This program cannot show that release %s is its own build.", stable),
			Cause: []string{
				fmt.Sprintf("This onprem-ai-ctl was built as release candidate %s, and %s no longer publishes that candidate's manifest.",
					candidate, distribution.BaseURL),
				fmt.Sprintf("%s answered 404 Not Found.", distribution.PublishedDigestURL(candidate)),
				fmt.Sprintf("Without it, nothing says that release %s was promoted from this candidate.", stable),
				"Nothing was changed.",
			},
			Fix: []string{"Run the one-line installer, it downloads the release's own program and gives it the release's manifest digest: " + oneLineInstaller},
		})
	case stablePublished:
		candidateRelease, err := distribution.FetchRelease(ctx, candidate, "")
		if err != nil {
			return "", err
		}
		stableRelease, err := distribution.FetchRelease(ctx, stable, "")
		if err != nil {
			return "", err
		}
		if promotedFrom(candidateRelease, stableRelease) {
			return stable, nil
		}
		return candidate, nil
	case candidatePublished:
		return candidate, nil
	}
	cause := []string{
		fmt.Sprintf("This onprem-ai-ctl installs only %s.", programReleaseNames()),
		fmt.Sprintf("%s publishes no release manifest for it:", distribution.BaseURL),
		fmt.Sprintf("%s answered 404 Not Found.", distribution.PublishedDigestURL(stable)),
	}
	if candidate != "" {
		cause = append(cause, fmt.Sprintf("%s answered 404 Not Found.", distribution.PublishedDigestURL(candidate)))
	}
	return "", controlplane.ExpectedLayout("release-not-published", controlplane.OperatorMessage{
		What:  "The release of this program is not published.",
		Cause: append(cause, "Nothing was changed."),
		Fix: []string{
			"Check the setting SOFTWARE_RELEASE_URL when this machine downloads from a mirror",
			"Run the one-line installer again, it downloads the program of a published release: " + oneLineInstaller,
		},
	})
}

// stableReleaseOfAnotherBuild is the refusal of a stable release that was
// promoted from another candidate than this program's.
func stableReleaseOfAnotherBuild(distribution controlplane.Distribution) error {
	return controlplane.ExpectedLayout("stable-release-of-another-build", controlplane.OperatorMessage{
		What: fmt.Sprintf("This program is not the program of release %s.", programVersion),
		Cause: []string{
			fmt.Sprintf("Release %s on %s was not promoted from this program's release candidate %s: their files differ.",
				programVersion, distribution.BaseURL, programCandidateVersion),
			"Nothing was changed.",
		},
		Fix: []string{"Run the one-line installer again, it downloads the release's own program: " + oneLineInstaller},
	})
}

// promotedFrom says whether the stable release on the release server was
// promoted from this candidate. The release server is the single source of
// truth for which candidate was promoted (docs/architecture/updates.md), and
// it shows it in the two manifests: a promotion copies the candidate's
// manifest and changes only the release's names and the images' tags
// (.github/workflows/publish.yml, "The stable manifest"). So the files of
// both manifests, each with its digest, are equal exactly when the stable
// release is this candidate's build. When they differ, another candidate was
// promoted, and this program is not the stable release's program.
func promotedFrom(candidate, stable controlplane.Release) bool {
	return slices.Equal(candidate.Manifest.Files, stable.Manifest.Files)
}
