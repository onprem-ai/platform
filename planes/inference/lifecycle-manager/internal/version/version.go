// Package version reports component identity for the lifecycle manager.
package version

const (
	// ComponentName is this component's own name for itself in logs,
	// records, and the audit vocabulary: the lifecycle manager, the
	// canonical table's name for the service process on an inference
	// node. It is an engineering name — the naming rules map it for
	// operator-facing text, where the node's own service process is what
	// an operator reads.
	ComponentName = "lifecycle manager"

	// StableReleaseVersion is the stable release this build becomes when
	// it is promoted: the lifecycle manager artifact's compiled-in copy of
	// the repository's declared release (VERSION.toml at the repository
	// root), a copy for artifact identity, not a second declaration. The
	// release script (release/release.sh) bumps the declaration and this
	// copy together in one commit; nothing derives a version from git
	// history at build time. A built artifact compiles the copy in and
	// reports it, so an installed inference node names the release it was
	// built from without git and without an environment variable. The
	// APP_VERSION override exists for development trees only, stamped by
	// dev/build-version.sh.
	//
	// It does not say that this build is the stable release: a promotion
	// builds nothing, so the same program is a release candidate first and
	// the stable release later, and only the release server knows which
	// candidate was promoted (docs/architecture/updates.md).
	StableReleaseVersion = "5.10.11"
)

// ReleaseCandidateVersion is the release candidate this program was built
// as, for example "5.9.0-rc.2": the exact build, which never changes. The
// release build writes it (planes/inference/deploy/build.sh, from the
// candidate's tag). It is empty in a build that is not a release candidate,
// such as a development build.
var ReleaseCandidateVersion = ""
