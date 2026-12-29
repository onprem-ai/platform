// Package version is the release identity built into onprem-ai-ctl.
package version

// StableReleaseVersion is the stable release this build becomes when it is
// promoted: onprem-ai-ctl's compiled-in copy of the repository's declared
// release (VERSION.toml at the repository root), a copy for artifact
// identity, not a second declaration. The release script
// (release/release.sh) bumps the declaration and every copy together in one
// commit, and version_test.go refuses a copy that disagrees with the
// declaration.
//
// It does not say that this build is the stable release: a promotion builds
// nothing, so the same program is a release candidate first and the stable
// release later, and only the release server knows which candidate was
// promoted (docs/architecture/updates.md).
const StableReleaseVersion = "5.10.10"

// ReleaseCandidateVersion is the release candidate this program was built
// as, for example "5.9.0-rc.2": the exact build, which never changes. The
// release build writes it (planes/inference/deploy/build.sh, from the
// candidate's tag). It is empty in a build that is not a release candidate,
// such as a development build.
var ReleaseCandidateVersion = ""
