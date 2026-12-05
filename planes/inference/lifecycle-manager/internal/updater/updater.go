// Package updater resolves a lifecycle-manager release pin into an installed
// and switched-to version: it downloads by digest, caches by digest, installs
// versions side by side, and flips the `current` symlink. It is the one
// executor behind both paths, per the operator-surface rule — the CLI command
// (`onprem-ai-node install`) and the desired-state consumer call the same
// functions. The switch is restart-by-exit: the caller writes the
// pending-switch marker, flips the symlink, and exits; the service manager
// starts the node again from the new version, and a version that never
// becomes healthy is rolled back to the kept previous version the same way.
// No step needs privilege: the version directories, the marker and the
// symlink live in the install root, and the update cache in the cache
// directory, and the service account owns both. A command that runs as root
// drives these steps as the service account, never as root
// (docs/architecture/inference-node-file-layout.md, L2).
package updater

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/directoryaccess"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// Pin is the exact release the node should run: the clean version and the
// SHA-256 of that release's manifest. Never "latest" — the control plane
// fills both, and the manifest digest is verified before anything inside the
// manifest is trusted.
// Pin is one exact release request: the release identity in the two-shape
// vocabulary (already parsed through version.ParseReleaseVersion at the
// boundary where it entered — a CLI flag or a desired-state field — never a
// raw string here) and the manifest's SHA-256.
type Pin struct {
	Version        version.ReleaseVersion
	ManifestSHA256 string
	// EnterMaintenanceBeforeSwitch: the release changes files the node's
	// running models, jobs and downloads hold open, so the node enters
	// maintenance before it switches (LifecycleManagerReleaseSpec).
	EnterMaintenanceBeforeSwitch bool
	// SoftwareUpdateRequestID is the id of the control plane's update request
	// this pin belongs to, repeated in every software update notice of the
	// attempt. Empty when the node knows none (a pin from a control plane that
	// states none, a switch started from the local command line): never
	// invented.
	SoftwareUpdateRequestID string
}

// imageRef is one control-plane image in the release manifest's binding
// record; the updater does not pull these (the control plane deploys its own
// images), but the manifest carries them so one record binds the whole
// release.
type imageRef struct {
	Component string `json:"component"`
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
}

// manifestFile is one downloadable artifact of the release: which component
// it belongs to (inference-node or vmagent), which build target it is, its
// file name under components/<component>/v<version>/, its SHA-256, and its
// byte size.
type manifestFile struct {
	Component string `json:"component"`
	Target    string `json:"target"`
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
}

// manifest is the release's binding record as published at
// releases/v<version>/manifest.json: the identity facts and every file with
// its digest. Release is the exact release identity the record publishes
// (the same two-shape vocabulary a pin speaks, parsed through
// version.ParseReleaseVersion); Version is the clean number underneath it,
// carried for the record and never compared against a pin — the version
// field is the clean base, the release field is the ticket, and only the
// ticket answers "is this the release you asked for".
type manifest struct {
	Release        version.ReleaseVersion `json:"release"`
	Version        string                 `json:"version"`
	Tag            string                 `json:"tag"`
	Revision       string                 `json:"revision"`
	VmagentVersion string                 `json:"vmagent_version"`
	BuiltAt        string                 `json:"built_at"`
	Files          []manifestFile         `json:"files"`
	Images         []imageRef             `json:"images"`
}

// markerFile is the pending-switch marker beside the `current` symlink: it
// names the version that was switched to and the version to roll back to.
// The restarted process clears it once healthy, or acts on it to roll back.
const markerFile = ".pending-switch"

// rolledBackFile names the release this node rolled back from. A pin for it
// is not taken again while the file says so: the control plane sends the pin
// again on the reconnect that follows the rollback, before it hears of the
// rollback, and the node would update, stop its models and roll back again.
// A desired state without that pin (the control plane withdrew it, or the
// operator chose another release) clears the file, so a new request goes
// ahead.
const rolledBackFile = ".rolled-back-from"

// ReleaseManifest names the manifest shape for a caller that passes the
// value FetchManifest returned on to another of this package's functions.
type ReleaseManifest = manifest

// switchMarker is the marker's content.
type switchMarker struct {
	Target   version.ReleaseVersion
	Previous version.ReleaseVersion
	At       time.Time
	// SoftwareUpdateRequestID is the request that started the switch, so the
	// notice after the restart (healthy, rolled-back) names it. A marker
	// written without the field (a switch started from the local command line,
	// or by an earlier release) reads as the empty id.
	SoftwareUpdateRequestID string
}

// Failure is a classified updater failure: Code is stable vocabulary,
// Message is operator wording (what the updater was doing, why it stopped,
// and the next step), and Retryable marks the expected class — a retry or a
// setting resolves it. A digest mismatch on the distribution service is
// never retryable: it is a defect or tampering, and the caller reports it.
type Failure struct {
	Code      string
	Message   string
	Retryable bool
}

func (f *Failure) Error() string { return f.Message }

func expectedFailure(code, format string, args ...any) *Failure {
	return &Failure{Code: code, Message: fmt.Sprintf(format, args...), Retryable: true}
}

func unexpectedFailure(code, format string, args ...any) *Failure {
	return &Failure{Code: code, Message: fmt.Sprintf(format, args...), Retryable: false}
}

// progress reports one stage of an update in operator terms: downloading,
// verifying, installing, switching, rolled back.
type progress func(stage, detail string)

// Executor performs updates against one install root and one cache.
type Executor struct {
	// DistributionBaseURL is the download service's base (for example
	// https://get.onprem.ai); every artifact path is built from it.
	DistributionBaseURL string
	// InstallRoot holds the version directories, the `current` symlink, the
	// vmagent binary, and the marker.
	InstallRoot string
	// CacheDirectory is the node's cache directory; the digest-keyed update
	// cache is its distribution-cache subdirectory
	// (<cache directory>/distribution-cache/<sha256>).
	CacheDirectory string
	// Target is this machine's build target (linux-amd64 and friends).
	Target string
	// Client is the HTTP client used for downloads; nil builds one over
	// OutboundProxy.
	Client *http.Client
	// OutboundProxy is the node's forward proxy the downloads take when
	// Client is nil (nil for none).
	OutboundProxy *outboundproxy.Proxy
	// Progress, when set, receives the stage lines.
	Progress progress
}

// RuntimeTarget is this process's build target in the distribution
// vocabulary: GOOS-GOARCH.
func RuntimeTarget() string {
	return runtime.GOOS + "-" + runtime.GOARCH
}

// DefaultInstallRoot derives the install root from the running executable:
// the service runs <root>/<version>/onprem-ai through the `current` symlink,
// so the resolved executable's grandparent directory is the root. Empty
// string means the caller must supply the root explicitly (a build tree
// gives a meaningless answer, which is fine: only installed binaries and
// tests use the updater).
func DefaultInstallRoot() string {
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return ""
	}
	return filepath.Dir(filepath.Dir(resolved))
}

// CurrentVersion is the release the `current` symlink names — the active
// install, the node's truthful identity — parsed through the release
// vocabulary, or the zero value when no symlink exists (a fresh or
// hand-managed installation, a development tree).
func (e *Executor) CurrentVersion() (version.ReleaseVersion, error) {
	link := filepath.Join(e.InstallRoot, "current")
	resolved, err := filepath.EvalSymlinks(link)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return version.ReleaseVersion{}, nil
		}
		return version.ReleaseVersion{}, fmt.Errorf("could not read the active version symlink at %s: %w", link, err)
	}
	active, err := version.ParseReleaseVersion(filepath.Base(resolved))
	if err != nil {
		return version.ReleaseVersion{}, fmt.Errorf(
			"the active version symlink at %s names %q, which is not a release version; point it at a release directory (for example 3.1.0-rc.3) and restart the service: %w",
			link, filepath.Base(resolved), err)
	}
	return active, nil
}

func (e *Executor) report(stage, detail string) {
	if e.Progress != nil {
		e.Progress(stage, detail)
	}
}

func (e *Executor) progressf(stage string, format string, args ...any) {
	e.report(stage, fmt.Sprintf(format, args...))
}

// distributionPaths is the download service's direct-route addresses for one
// distribution base: the one definition of every URL shape the updater
// requests, so a shape cannot drift between call sites -- the fake
// distribution server in the tests serves exactly these paths, which pins
// them (the same one-construction-point rule the installer and the publish
// workflow's downloads_url function follow, each in its own language).
type distributionPaths struct {
	// root is the route root, without any object segments; every key below
	// starts with its own platform/ segment.
	root string
}

// newDistributionPaths normalizes the base once: a trailing slash never
// becomes a doubled slash in a request.
func newDistributionPaths(baseURL string) distributionPaths {
	return distributionPaths{root: strings.TrimSuffix(baseURL, "/") + "/v1/downloads"}
}

// manifestURL is the release manifest's address:
// platform/releases/v<version>/manifest.json.
func (p distributionPaths) manifestURL(version string) string {
	return fmt.Sprintf("%s/platform/releases/v%s/manifest.json", p.root, version)
}

// componentURL is one component file's address:
// platform/components/<component>/v<version>/<file>.
func (p distributionPaths) componentURL(version, component, file string) string {
	return fmt.Sprintf("%s/platform/components/%s/v%s/%s", p.root, component, version, file)
}

// paths is this executor's address set, derived from its configured base.
func (e *Executor) paths() distributionPaths {
	return newDistributionPaths(e.DistributionBaseURL)
}

// FetchManifest downloads the release manifest and verifies it against the
// pin before anything inside it is trusted. A manifest whose version
// disagrees with the pin is refused the same way: the pin is exact.
func (e *Executor) FetchManifest(ctx context.Context, pin Pin) (*manifest, error) { //nolint:revive // the manifest shape is this package's own; callers receive it by inference from FetchManifest and hand it back to Install, never naming it
	return e.fetchManifestVerifying(ctx, pin.Version, pin.ManifestSHA256,
		"the digest the control plane provided", "the update pin")
}

// FetchPublishedManifest downloads one exact release's manifest and verifies
// it against the digest published beside it as manifest.json.sha256, which is
// the anchor a process has when nothing handed it a pin. A program that
// installs as root is that process: the release it was asked for comes from a
// request it does not trust, so the value it verifies against is read from the
// address root itself configured, over HTTP, before the manifest it checks.
func (e *Executor) FetchPublishedManifest(ctx context.Context, release version.ReleaseVersion) (*manifest, error) { //nolint:revive // the manifest shape is this package's own; see FetchManifest
	digest, err := e.ManifestDigestOf(ctx, release)
	if err != nil {
		return nil, err
	}
	return e.fetchManifestVerifying(ctx, release, digest,
		"the digest published beside it as manifest.json.sha256", "the release its address names")
}

// fetchManifestVerifying is both fetches: download one release's manifest and
// refuse it unless its bytes hash to the digest this process was given and it
// publishes the release its address names. The two sources are named to the
// operator because a mismatch's whole value is saying which promise broke: the
// control plane's pin for an update the control plane asked for, the digest
// published beside the manifest for a release this machine asked for itself.
func (e *Executor) fetchManifestVerifying(ctx context.Context, release version.ReleaseVersion, digest, digestSource, releaseSource string) (*manifest, error) {
	body, err := e.download(ctx, e.paths().manifestURL(release.Exact()),
		"the release manifest for "+release.Exact(), documentDownloadLimit)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	actual := hex.EncodeToString(sum[:])
	if actual != strings.ToLower(digest) {
		return nil, unexpectedFailure("release-manifest-digest-mismatch",
			"the release manifest for %s served by %s does not match %s, so nothing was installed (expected %s, got %s). This is either a defect on the distribution service or tampering; an error report has the detail; contact support with the error report id.",
			release.Exact(), e.DistributionBaseURL, digestSource, digest, actual)
	}
	var manifest manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, unexpectedFailure("release-manifest-unreadable",
			"the release manifest for %s served by %s is not valid JSON, so nothing was installed (%v). This is a defect on the distribution service; an error report has the detail; contact support with the error report id.",
			release.Exact(), e.DistributionBaseURL, err)
	}
	if manifest.Release != release {
		return nil, unexpectedFailure("release-manifest-release-mismatch",
			"the release manifest at %s publishes release %s while %s says %s, so nothing was installed. The manifest's release field is the exact release identity under that key, so a disagreement means the distribution service published a different release than its address names; an error report has the detail; contact support with the error report id.",
			e.paths().manifestURL(release.Exact()), manifest.Release.Exact(), releaseSource, release.Exact())
	}
	return &manifest, nil
}

// FetchVerifiedBuild returns the local path of one component's build for this
// machine's build target, downloading it into this process's update cache and
// verifying its digest against the manifest first. A cache already holding
// those bytes is reused, and verified again rather than trusted for being
// there.
//
// VerifiedFileFromRelease reads a file out of a build the caller already put
// in its cache, which is what an inference node's update has by the time it
// installs: it downloaded the release for itself a step earlier. A process
// with a cache of its own that starts empty (the program that installs the
// programs running as root owns a root-readable cache, never the service's)
// has to fetch the build first, and that fetch is what this adds.
func (e *Executor) FetchVerifiedBuild(ctx context.Context, manifest *manifest, component string) (string, error) { //nolint:revive // the manifest shape is this package's own, received from FetchManifest
	file, published := buildOfTarget(manifest, component, e.Target)
	if !published {
		return "", unexpectedFailure("release-build-unavailable",
			"release %s publishes no %s build for %s, which is the build target of this machine, so nothing was installed. This release carries no build this machine could run; an error report has the detail; contact support with the error report id.",
			manifest.Release.Exact(), component, e.Target)
	}
	return e.ensureFile(ctx, manifest.Release.Exact(), file)
}

// buildOfTarget is the release's published build of one component for one
// build target, and whether it published one at all.
func buildOfTarget(manifest *manifest, component, target string) (manifestFile, bool) {
	for _, file := range manifest.Files {
		if file.Component == component && file.Target == target {
			return file, true
		}
	}
	return manifestFile{}, false
}

// ensureFile returns a local path holding the manifest file's exact bytes,
// downloading into the digest-keyed cache only when the digest is not
// already cached. The cache asks "do I already have bytes with this
// digest", never "does this path exist", so the optimization survives any
// layout and a changed file under an unchanged name can never be served.
func (e *Executor) ensureFile(ctx context.Context, version string, file manifestFile) (string, error) {
	cacheDir := e.cachePath()
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		return "", directoryFailure(cacheDir, "update cache", err,
			fmt.Errorf("could not create the update cache at %s: %w", cacheDir, err))
	}
	cached := filepath.Join(cacheDir, file.SHA256)
	if digest, err := fileDigest(cached); err == nil && digest == strings.ToLower(file.SHA256) {
		e.progressf("downloading", "%s is already in the update cache", file.File)
		return cached, nil
	}
	// The artifact's bound is its own manifest entry (with a floor: a
	// manifest that understates the size must not make every artifact read
	// as unbounded).
	artifactLimit := int64(file.Size)
	if artifactLimit < minimumArtifactBytes {
		artifactLimit = minimumArtifactBytes
	}
	body, err := e.download(ctx, e.paths().componentURL(version, file.Component, file.File),
		fmt.Sprintf("the %s build of %s", file.Target, version), artifactLimit)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	actual := hex.EncodeToString(sum[:])
	if actual != strings.ToLower(file.SHA256) {
		return "", unexpectedFailure("release-file-digest-mismatch",
			"the file %s served by %s does not match the release manifest, so nothing was installed (expected %s, got %s). This is either a defect on the distribution service or tampering; an error report has the detail; contact support with the error report id.",
			file.File, e.DistributionBaseURL, file.SHA256, actual)
	}
	if err := atomicWrite(cached, body, 0o644); err != nil {
		return "", directoryFailure(cacheDir, "update cache", err,
			fmt.Errorf("could not store %s in the update cache at %s: %w", file.File, cacheDir, err))
	}
	return cached, nil
}

// cachePath is the update cache inside the cache directory.
func (e *Executor) cachePath() string {
	return filepath.Join(e.CacheDirectory, "distribution-cache")
}

// directoryFailure classifies a write that failed in a directory the node
// owns: a cause the operator fixes on the directory (its owner or mode, a
// read-only filesystem, a full disk, a security policy) is an expected
// failure naming the path and the fix
// (docs/architecture/inference-node-file-layout.md, L7); anything else
// keeps the original error and its own classification.
func directoryFailure(directory, purpose string, cause, original error) error {
	finding := directoryaccess.AsFinding(directory, purpose, cause)
	if finding == nil {
		return original
	}
	return &Failure{Code: directoryaccess.Code, Message: finding.Message + " (" + original.Error() + ")", Retryable: true}
}

// Install downloads and verifies every artifact of the release for this
// target and installs it side by side: the lifecycle manager binary and
// the vmagent binary both into <root>/<version>/. The version is unpacked
// into a temporary directory inside the install root and renamed into
// place there, never moved across trees (L5), so a half-unpacked version
// never carries a release's name. Nothing is switched and nothing the
// running version shares is touched; Switch places the version's vmagent
// at <root>/vmagent and flips the symlink, so a failed or abandoned install
// leaves the running version -- its binary AND its vmagent -- untouched
// (the old manager once ran a new release's vmagent indefinitely after an
// install that never switched).
func (e *Executor) Install(ctx context.Context, manifest *manifest) error {
	if e.Target == "" {
		return fmt.Errorf("the update executor has no build target configured")
	}
	if err := os.MkdirAll(e.InstallRoot, 0o755); err != nil { //nolint:gosec // the install root is traversed by the operator and the service manager
		return directoryFailure(e.InstallRoot, "software directory", err,
			fmt.Errorf("could not create the software directory %s: %w", e.InstallRoot, err))
	}
	staging, err := os.MkdirTemp(e.InstallRoot, ".incoming-"+manifest.Release.Exact()+"-")
	if err != nil {
		return directoryFailure(e.InstallRoot, "software directory", err,
			fmt.Errorf("could not create a staging directory in %s: %w", e.InstallRoot, err))
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := os.Chmod(staging, 0o750); err != nil { //nolint:gosec // a version directory: the operator and the service manager traverse it, the same mode every version directory has
		return fmt.Errorf("could not set the mode of the staging directory %s: %w", staging, err)
	}
	if err := e.unpackInto(ctx, manifest, staging); err != nil {
		return err
	}
	versionDir := filepath.Join(e.InstallRoot, manifest.Release.Exact())
	if err := replaceDirectory(staging, versionDir); err != nil {
		return directoryFailure(e.InstallRoot, "software directory", err, err)
	}
	e.report("installing", fmt.Sprintf("%s installed beside the running version", manifest.Version))
	return nil
}

// replaceDirectory renames staging to target within one directory. A target
// that already exists (the same release installed again) is renamed aside
// first and removed after, so target never stops existing for long and is
// never half-written.
func replaceDirectory(staging, target string) error {
	if _, err := os.Lstat(target); err == nil {
		aside := staging + ".replaced"
		if err := os.Rename(target, aside); err != nil {
			return fmt.Errorf("could not move the existing version directory %s aside: %w", target, err)
		}
		if err := os.Rename(staging, target); err != nil {
			_ = os.Rename(aside, target)
			return fmt.Errorf("could not put the version directory %s in place: %w", target, err)
		}
		if err := os.RemoveAll(aside); err != nil {
			return fmt.Errorf("installed %s, but could not remove the replaced copy %s: %w", target, aside, err)
		}
		return nil
	}
	if err := os.Rename(staging, target); err != nil {
		return fmt.Errorf("could not put the version directory %s in place: %w", target, err)
	}
	return nil
}

// unpackInto downloads (or finds in the cache) every artifact of the
// release for this target and unpacks it into versionDir.
func (e *Executor) unpackInto(ctx context.Context, manifest *manifest, versionDir string) error {
	for _, file := range manifest.Files {
		// The control plane's command line and the software bills of materials
		// ship in the same release for the same targets; neither is part of an
		// inference node.
		if file.Target != e.Target || file.Component == controlPlaneCLIComponent || file.Component == sbomComponent {
			continue
		}
		e.report("downloading", file.File)
		path, err := e.ensureFile(ctx, manifest.Release.Exact(), file)
		if err != nil {
			return err
		}
		e.report("verifying", file.File)
		switch file.Component {
		case "inference-node":
			if err := extractTarGz(path, versionDir, RootPrograms); err != nil {
				return directoryFailure(e.InstallRoot, "software directory", err,
					fmt.Errorf("could not unpack the inference node software build %s into %s: %w", file.File, versionDir, err))
			}
		case "vmagent":
			binary, err := singleFileFromTarGz(path)
			if err != nil {
				return fmt.Errorf("the vmagent build %s is not a usable archive: %w", file.File, err)
			}
			staged := filepath.Join(versionDir, "vmagent")
			if err := atomicWrite(staged, binary, 0o755); err != nil {
				return directoryFailure(e.InstallRoot, "software directory", err,
					fmt.Errorf("could not stage the vmagent binary into the version directory at %s: %w", staged, err))
			}
		default:
			return unexpectedFailure("release-manifest-unknown-component",
				"the release manifest for %s lists a component %q the updater does not know, so nothing was installed. This is a defect in the release; an error report has the detail; contact support with the error report id.",
				manifest.Release.Exact(), file.Component)
		}
	}
	return nil
}

// Switch flips the `current` symlink to the target version after recording
// the pending-switch marker (the target and the version to roll back to).
// The caller then exits; the service manager restarts the node from the new
// version, and the marker is cleared once that version is healthy.
func (e *Executor) Switch(target version.ReleaseVersion) error {
	return e.SwitchForRequest(target, "")
}

// SwitchForRequest is Switch for an update the control plane requested: the
// marker records the request's id (empty when the node knows none), so the
// notice after the restart names the request.
func (e *Executor) SwitchForRequest(target version.ReleaseVersion, softwareUpdateRequestID string) error {
	previous, err := e.CurrentVersion()
	if err != nil {
		return err
	}
	marker := switchMarker{Target: target, Previous: previous, At: time.Now().UTC(), SoftwareUpdateRequestID: softwareUpdateRequestID}
	markerBytes, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("could not record the version switch: %w", err)
	}
	if err := atomicWrite(filepath.Join(e.InstallRoot, markerFile), markerBytes, 0o644); err != nil {
		return directoryFailure(e.InstallRoot, "software directory", err,
			fmt.Errorf("could not record the version switch marker at %s: %w", filepath.Join(e.InstallRoot, markerFile), err))
	}
	if err := e.placeVmagent(target); err != nil {
		return err
	}
	e.report("switching", fmt.Sprintf("switching to %s (previous: %s)", target.Exact(), orNone(previous)))
	return e.flipSymlink(target.Exact())
}

// placeVmagent puts the vmagent staged in one version's directory in place
// at the shared <root>/vmagent. A switch and a rollback both call it, not
// Install: the shared vmagent is part of what the active version means, and
// a failed or abandoned install once left the old manager running a new
// release's vmagent indefinitely -- exactly the skew the manifest's
// vmagent_version field exists to bind. It is read from the version
// directory, not remembered by Install, so a switch run by another process
// than the install (a root command drives both as separate steps) places
// the same binary.
func (e *Executor) placeVmagent(release version.ReleaseVersion) error {
	if release.IsZero() {
		// No version to take a vmagent from (a first install's marker
		// names none); flipSymlink refuses the switch itself.
		return nil
	}
	staged := filepath.Join(e.InstallRoot, release.Exact(), "vmagent")
	binary, err := os.ReadFile(staged) //nolint:gosec // the staged copy Install verified and wrote into the version directory
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// A release without a vmagent build for this target: nothing to place.
		return nil
	case err != nil:
		return fmt.Errorf("could not read the staged vmagent binary at %s: %w", staged, err)
	}
	shared := filepath.Join(e.InstallRoot, "vmagent")
	if err := atomicWrite(shared, binary, 0o755); err != nil {
		return directoryFailure(e.InstallRoot, "software directory", err,
			fmt.Errorf("could not install the vmagent binary at %s: %w", shared, err))
	}
	return nil
}

// rollbackTarget is the version Rollback goes back to, without changing
// anything. While a switch is pending, that is the marker's previous
// version. Once the switch proved healthy the marker is gone, and the
// version to go back to is the one the install root keeps beside the
// running one: a healthy switch removes every other version (prune), so the
// version directories on disk are the fact, and no second record of it
// exists to drift. pending says which of the two it is.
func (e *Executor) rollbackTarget() (target version.ReleaseVersion, pending bool, err error) {
	marker, err := e.readMarker()
	if err != nil {
		return version.ReleaseVersion{}, false, err
	}
	if marker != nil {
		return marker.Previous, true, nil
	}
	kept, err := e.keptVersion()
	return kept, false, err
}

// Rollback flips `current` back to rollbackTarget and puts that version's
// own vmagent back in place with it. A pending switch's marker is cleared.
// A rollback writes no marker: the version it goes back to already ran
// healthy here, and a marker would make the next start treat it as a
// failed switch.
func (e *Executor) Rollback() (version.ReleaseVersion, error) {
	target, pending, err := e.rollbackTarget()
	if err != nil {
		return version.ReleaseVersion{}, err
	}
	if err := e.placeVmagent(target); err != nil {
		return version.ReleaseVersion{}, err
	}
	if err := e.flipSymlink(target.Exact()); err != nil {
		return version.ReleaseVersion{}, err
	}
	if pending {
		if err := os.Remove(filepath.Join(e.InstallRoot, markerFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return target, fmt.Errorf("rolled back to %s but could not clear the switch marker at %s: %w", target.Exact(), filepath.Join(e.InstallRoot, markerFile), err)
		}
	}
	e.report("rolled back", fmt.Sprintf("rolled back to %s", target.Exact()))
	return target, nil
}

// keptVersion is the one software version the install root keeps beside the
// running one. No such version, or more than one (an update was installed
// but never switched to after the last healthy switch), is an expected
// refusal: the inference node is then reinstalled.
func (e *Executor) keptVersion() (version.ReleaseVersion, error) {
	current, err := e.CurrentVersion()
	if err != nil {
		return version.ReleaseVersion{}, err
	}
	entries, err := os.ReadDir(e.InstallRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return version.ReleaseVersion{}, directoryFailure(e.InstallRoot, "software directory", err,
			fmt.Errorf("could not list the software versions in %s: %w", e.InstallRoot, err))
	}
	var kept []string
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		release, err := version.ParseReleaseVersion(entry.Name())
		if err != nil || release == current {
			continue
		}
		kept = append(kept, release.Exact())
	}
	switch len(kept) {
	case 0:
		return version.ReleaseVersion{}, expectedFailure("no-earlier-version-kept",
			"this inference node keeps no other software version to go back to: only %s is installed in %s. "+
				"Nothing was changed. To run another release, reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall.",
			orNone(current), e.InstallRoot)
	case 1:
		return version.ParseReleaseVersion(kept[0])
	default:
		return version.ReleaseVersion{}, expectedFailure("several-versions-kept",
			"this inference node keeps more than one other software version (%s) beside the running %s, "+
				"so it cannot tell which one to go back to. Nothing was changed. "+
				"To run another release, reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall.",
			strings.Join(kept, ", "), orNone(current))
	}
}

// readMarker is the pending-switch marker, or nil when none exists.
func (e *Executor) readMarker() (*switchMarker, error) {
	raw, err := os.ReadFile(filepath.Join(e.InstallRoot, markerFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("could not read the pending version switch marker at %s: %w", filepath.Join(e.InstallRoot, markerFile), err)
	}
	var marker switchMarker
	if err := json.Unmarshal(raw, &marker); err != nil {
		return nil, fmt.Errorf("the pending version switch marker at %s is not readable (%w); delete it and roll back by hand: point the current symlink at the previous version directory and restart the service",
			filepath.Join(e.InstallRoot, markerFile), err)
	}
	return &marker, nil
}

// pruneResult is what one prune removed and what it could not.
type pruneResult struct {
	// Removed are the version directories deleted, in name order.
	Removed []string
	// NotRemoved maps a version directory that could not be deleted to the
	// complete reason.
	NotRemoved map[string]string
	// FreedBytes counts the bytes of the removed version directories and
	// the emptied update cache.
	FreedBytes int64
}

// prune removes every software version no rollback can reach any more:
// every directory in the install root whose name is a release version,
// except the running one and the one kept for rollback. Nothing else in
// the root is touched (current, the shared vmagent, the marker, a staging
// directory). The update cache is emptied too: a kept version is already
// unpacked, and reinstalling a pruned one downloads it again by digest. A
// directory that cannot be removed is reported with its reason and left;
// it never fails the update, which has already succeeded.
func (e *Executor) prune(running, kept version.ReleaseVersion) pruneResult {
	result := pruneResult{NotRemoved: map[string]string{}}
	entries, err := os.ReadDir(e.InstallRoot)
	if err != nil {
		result.NotRemoved[e.InstallRoot] = err.Error()
		return result
	}
	var candidates []version.ReleaseVersion
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		release, err := version.ParseReleaseVersion(entry.Name())
		if err != nil || release == running || release == kept {
			continue
		}
		candidates = append(candidates, release)
	}
	// os.ReadDir returns names sorted, so the report lists the versions in
	// a stable order; the order decides nothing.
	for _, release := range candidates {
		directory := filepath.Join(e.InstallRoot, release.Exact())
		size := directorySize(directory)
		if err := os.RemoveAll(directory); err != nil {
			result.NotRemoved[release.Exact()] = err.Error()
			continue
		}
		result.Removed = append(result.Removed, release.Exact())
		result.FreedBytes += size
	}
	if e.CacheDirectory != "" {
		cache := e.cachePath()
		cached, err := os.ReadDir(cache)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			result.NotRemoved[cache] = err.Error()
		}
		for _, entry := range cached {
			path := filepath.Join(cache, entry.Name())
			size := directorySize(path)
			if err := os.RemoveAll(path); err != nil {
				result.NotRemoved[path] = err.Error()
				continue
			}
			result.FreedBytes += size
		}
	}
	return result
}

// directorySize is the total size of the regular files under path; an
// entry that cannot be read counts as zero (the size is a report, not a
// decision).
func directorySize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an unreadable entry counts as zero bytes in the report; the removal itself reports its own failure
		}
		if entry.Type().IsRegular() {
			if info, infoErr := entry.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// clearMarker removes the marker (the switched-to version proved healthy).
// rememberRolledBack records the release this node rolled back from.
func (e *Executor) rememberRolledBack(target version.ReleaseVersion) error {
	return atomicWrite(filepath.Join(e.InstallRoot, rolledBackFile), []byte(target.Exact()), 0o644)
}

// rolledBackFrom answers the release this node rolled back from; the zero
// version when none is recorded.
func (e *Executor) rolledBackFrom() (version.ReleaseVersion, error) {
	raw, err := os.ReadFile(filepath.Join(e.InstallRoot, rolledBackFile))
	if errors.Is(err, os.ErrNotExist) {
		return version.ReleaseVersion{}, nil
	}
	if err != nil {
		return version.ReleaseVersion{}, fmt.Errorf("could not read %s: %w", filepath.Join(e.InstallRoot, rolledBackFile), err)
	}
	return version.ParseReleaseVersion(strings.TrimSpace(string(raw)))
}

// forgetRolledBack clears the record of a rolled-back release.
func (e *Executor) forgetRolledBack() error {
	if err := os.Remove(filepath.Join(e.InstallRoot, rolledBackFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not clear %s: %w", filepath.Join(e.InstallRoot, rolledBackFile), err)
	}
	return nil
}

func (e *Executor) clearMarker() error {
	if err := os.Remove(filepath.Join(e.InstallRoot, markerFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not clear the pending version switch marker at %s: %w", filepath.Join(e.InstallRoot, markerFile), err)
	}
	return nil
}

func (e *Executor) flipSymlink(target string) error {
	if target == "" {
		return fmt.Errorf("cannot switch: no version to switch to")
	}
	link := filepath.Join(e.InstallRoot, "current")
	temp := link + ".switching"
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not prepare the version switch at %s: %w", temp, err)
	}
	if err := os.Symlink(filepath.Join(e.InstallRoot, target), temp); err != nil {
		return fmt.Errorf("could not prepare the version switch at %s: %w", temp, err)
	}
	if err := os.Rename(temp, link); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("could not switch the active version symlink to %s: %w", target, err)
	}
	return nil
}

// The download bounds: the pointer, manifests, and digest sidecars are
// small JSON documents, and the artifacts are bounded by their own
// manifest entries with the floor below (a manifest that understates a
// size must not make every artifact read as unbounded).
const (
	documentDownloadLimit = 1 << 20 // 1 MiB: the pointer and manifests are kilobytes
	minimumArtifactBytes  = 1 << 30 // 1 GiB floor over the manifest's own size entry
)

// download fetches one URL into memory with a bounded retry on transient
// failures. maxBytes bounds what this process will hold from one response:
// the caller knows what it asked for (the manifest's own file sizes, or a
// small fixed bound for the JSON documents), and a broken distribution
// service that answers a request with an unbounded stream must not take
// the service account's memory with it. The artifacts are tens of
// megabytes, so memory-bounded is fine once the bound is stated.
//
// httpClient is the injected client, or one over the node's forward proxy.
func (e *Executor) httpClient() *http.Client {
	if e.Client != nil {
		return e.Client
	}
	return e.OutboundProxy.HTTPClient(0)
}

func (e *Executor) download(ctx context.Context, url, what string, maxBytes int64) ([]byte, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("could not request %s: %w", what, err)
		}
		response, err := e.httpClient().Do(request)
		if err != nil {
			lastErr = err
			if attempt < 3 {
				e.progressf("downloading", "downloading %s failed (%v); retrying", what, err)
				sleepBounded(ctx, time.Duration(attempt)*2*time.Second)
				continue
			}
			break
		}
		// The retryable failures read their bounded detail before the body
		// closes: an error answer that explains itself must not be reduced
		// to its status code, the exact reduction the transparency rule
		// forbids. The sentinel byte detects a response that ran past the
		// bound.
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
		_ = response.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if attempt < 3 {
				e.progressf("downloading", "downloading %s failed (%v); retrying", what, readErr)
				sleepBounded(ctx, time.Duration(attempt)*2*time.Second)
				continue
			}
			break
		}
		if int64(len(body)) > maxBytes {
			return nil, unexpectedFailure("download-unbounded",
				"could not download %s from %s: the response is larger than the %d bytes this node accepts for it. "+
					"This is a defect in the distribution service, not a network problem; an error report has the detail; "+
					"contact support with the error report id",
				what, url, maxBytes)
		}
		if response.StatusCode >= 500 || response.StatusCode == 429 {
			detail := boundedBodyDetail(body)
			lastErr = fmt.Errorf("HTTP %d: %s", response.StatusCode, detail)
			if attempt < 3 {
				e.progressf("downloading", "the download of %s answered HTTP %d (%s); retrying", what, response.StatusCode, detail)
				sleepBounded(ctx, time.Duration(attempt)*2*time.Second)
				continue
			}
			break
		}
		if response.StatusCode != http.StatusOK {
			return nil, expectedFailure("download-not-available",
				"could not download %s from %s (HTTP %d). If the version is right, the release may not be published yet or the network is down; check the address and retry; if a mirror is in use, its base URL is the DISTRIBUTION_BASE_URL setting.",
				what, url, response.StatusCode)
		}
		return body, nil
	}
	return nil, expectedFailure("download-failed",
		"could not download %s from %s after three attempts (%v). Check the network and retry; if it keeps failing, the distribution service is down; its status page is the place to look.",
		what, url, lastErr)
}

// boundedBodyDetail is the response body's own explanation, bounded to a
// line: an HTTP error that says why must not be reduced to its status
// code, and a multi-kilobyte body must not ride along whole.
func boundedBodyDetail(body []byte) string {
	detail := strings.TrimSpace(string(body))
	if index := strings.IndexAny(detail, "\r\n"); index >= 0 {
		detail = detail[:index]
	}
	const detailLimit = 256
	if len(detail) > detailLimit {
		detail = detail[:detailLimit] + "..."
	}
	if detail == "" {
		return "no detail in the response body"
	}
	return detail
}

func sleepBounded(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // the path is the updater's own digest-keyed cache entry, never operator input
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// atomicWrite writes bytes to path through a same-directory temporary file,
// so no reader ever sees a half-written file (the vmagent binary is replaced
// this way, never truncated in place).
func atomicWrite(path string, body []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := temp.Write(body); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// controlPlaneCLIComponent is the release manifest's component of the control
// plane's command line, onprem-ai-ctl: listed beside the inference node's
// builds for the same targets, and never installed by an inference node.
const controlPlaneCLIComponent = "control-plane-cli"

// sbomComponent is the release manifest's component of the software bills of
// materials (CycloneDX documents, one per program archive and per image):
// published with the release for customers, never installed.
const sbomComponent = "sbom"

// RootPrograms are the files of the inference node build that run as root:
// the container-admission-control, and update-root-programs, the program that installs
// them (docs/architecture/inference-node-root-program-updates.md). The unpack
// leaves them out of the version directory: a tree the service account owns
// never holds a program root runs
// (docs/architecture/inference-node-file-layout.md, L1). A command that runs
// as root installs them from the verified archive into the root-owned program
// directory (VerifiedFileFromRelease). An update driven by the control plane
// runs as the service account and so never replaces them from the service's
// own copy: the root updater is what carries a release's root programs to a
// node on its own, and it is a root program like the ones it installs, so it
// ships in the same tarball and is installed by the same step.
var RootPrograms = map[string]bool{"container-admission-control": true, "directory-preparation": true, "update-root-programs": true}

// extractTarGz unpacks a digest-verified tar.gz into dir, leaving out the
// entries named in skip. Entries that would escape dir are skipped too (the
// archive is ours and verified, but the check costs nothing and the rule is
// the rule).
func extractTarGz(archivePath, dir string, skip map[string]bool) error {
	file, err := os.Open(archivePath) //nolint:gosec // the archive is a digest-verified cache entry this package wrote
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer func() { _ = gzipReader.Close() }()
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		cleaned := filepath.Clean(header.Name)
		if strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) || skip[cleaned] {
			continue
		}
		target := filepath.Join(dir, cleaned)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(header.Mode&0o777)); err != nil { //nolint:gosec // tar modes are 9 permission bits from our own digest-verified archive
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return err
			}
			body, err := io.ReadAll(tarReader)
			if err != nil {
				return err
			}
			mode := os.FileMode(header.Mode & 0o777) //nolint:gosec // tar modes are 9 permission bits from our own digest-verified archive
			if mode == 0 {
				mode = 0o755
			}
			if err := atomicWrite(target, body, mode); err != nil {
				return err
			}
		default:
			continue
		}
	}
}

// VerifiedFileFromRelease reads one file out of the release's build for
// this target, from the archive in the update cache, after checking the
// archive against the manifest's digest in this process. A command that
// runs as root reads the program it installs for root (the container-admission-control)
// this way: the update cache and the version directories belong to the
// service account, so root trusts their bytes only after verifying them
// itself. found is false when the build carries no such file (a macOS
// build has no container-admission-control).
func (e *Executor) VerifiedFileFromRelease(manifest *manifest, component, name string) (body []byte, found bool, err error) { //nolint:revive // the manifest shape is this package's own, received from FetchManifest
	file, published := buildOfTarget(manifest, component, e.Target)
	if !published {
		return nil, false, nil
	}
	cached := filepath.Join(e.cachePath(), file.SHA256)
	digest, err := fileDigest(cached)
	if err != nil {
		return nil, false, fmt.Errorf("could not read %s from the update cache at %s: %w", file.File, cached, err)
	}
	if digest != strings.ToLower(file.SHA256) {
		return nil, false, unexpectedFailure("release-file-digest-mismatch",
			"the copy of %s in the update cache at %s does not match the release manifest (expected %s, got %s), so it was not used. The file changed after it was downloaded; an error report has the detail; contact support with the error report id.",
			file.File, cached, file.SHA256, digest)
	}
	return fileFromTarGz(cached, name)
}

// fileFromTarGz reads one named regular file out of an archive, bounded by
// its declared size.
func fileFromTarGz(archivePath, name string) ([]byte, bool, error) {
	file, err := os.Open(archivePath) //nolint:gosec // a digest-verified cache entry
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = gzipReader.Close() }()
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if filepath.Clean(header.Name) != name || header.Typeflag != tar.TypeReg {
			continue
		}
		if header.Size < 0 || header.Size > minimumArtifactBytes {
			return nil, false, fmt.Errorf("the archive entry %s declares %d bytes, more than the %d this node accepts", name, header.Size, int64(minimumArtifactBytes))
		}
		body, err := io.ReadAll(io.LimitReader(tarReader, header.Size))
		if err != nil {
			return nil, false, err
		}
		return body, true, nil
	}
}

// singleFileFromTarGz reads a one-file archive (the vmagent build) and
// returns the file's bytes.
func singleFileFromTarGz(archivePath string) ([]byte, error) {
	file, err := os.Open(archivePath) //nolint:gosec // the archive is a digest-verified cache entry this package wrote
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = gzipReader.Close() }()
	tarReader := tar.NewReader(gzipReader)
	header, err := tarReader.Next()
	if err != nil {
		return nil, err
	}
	if header.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("the archive's first entry is not a regular file")
	}
	// The entry's own declared size bounds the read: the archive is a
	// digest-verified cache entry this package wrote, and a corrupted
	// header declaring a huge file must not be pulled into memory whole.
	if header.Size < 0 || header.Size > minimumArtifactBytes {
		return nil, fmt.Errorf(
			"the vmagent archive's first entry declares %d bytes, more than the %d this node accepts; "+
				"the cache entry is corrupt: an error report has the detail; contact support with the error report id",
			header.Size, int64(minimumArtifactBytes))
	}
	body := make([]byte, 0, header.Size)
	chunk := make([]byte, 64*1024)
	for {
		read, readErr := tarReader.Read(chunk)
		if read > 0 {
			body = append(body, chunk[:read]...)
			if int64(len(body)) > header.Size {
				return nil, fmt.Errorf("the vmagent archive's first entry ran past its declared %d bytes; the cache entry is corrupt", header.Size)
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, readErr
		}
	}
	return body, nil
}

func orNone(active version.ReleaseVersion) string {
	if active.IsZero() {
		return "none"
	}
	return active.Exact()
}

// PendingSwitch reads the pending-switch marker for one install root: the
// target and the rollback-previous of a switch whose switched-to release
// has not yet proven healthy. The survivor's startup reads it before
// opening the state store -- a marker whose target is not the release this
// process runs from, together with a pre-migration snapshot, is the
// restore-on-failure case the audit-and-reporting proposal defines.
func PendingSwitch(installRoot string) (target, previous version.ReleaseVersion, exists bool, err error) {
	executor := &Executor{InstallRoot: installRoot}
	marker, err := executor.readMarker()
	if err != nil || marker == nil {
		return version.ReleaseVersion{}, version.ReleaseVersion{}, false, err
	}
	return marker.Target, marker.Previous, true, nil
}

// CurrentVersionOf reads the release the current symlink names for one
// install root -- the active install, the node's identity -- without
// constructing an executor.
func CurrentVersionOf(installRoot string) (version.ReleaseVersion, error) {
	executor := &Executor{InstallRoot: installRoot}
	return executor.CurrentVersion()
}

// latestPointer is the stable pointer at platform/latest.json: the stable
// version and, per target, the inference-node file and its digest. Its
// manifest_sha256 field, when present, lets a first install verify the
// manifest against a digest read from a different object.
type latestPointer struct {
	Version        version.ReleaseVersion `json:"version"`
	ManifestSHA256 string                 `json:"manifest_sha256"`
}

// LatestStable reads the stable pointer and returns the release it names
// with the digest the manifest must match.
func (e *Executor) LatestStable(ctx context.Context) (version.ReleaseVersion, string, error) {
	body, err := e.download(ctx, e.paths().root+"/platform/latest.json",
		"the latest-release pointer", documentDownloadLimit)
	if err != nil {
		return version.ReleaseVersion{}, "", err
	}
	var pointer latestPointer
	if err := json.Unmarshal(body, &pointer); err != nil || pointer.Version.IsZero() {
		return version.ReleaseVersion{}, "", unexpectedFailure("latest-pointer-unreadable",
			"the latest-release pointer at %s/platform/latest.json is not readable by this installer (%v): the pointer file is published in a format the installer does not understand. This is a defect on the distribution service; an error report has the detail; contact support with the error report id.",
			e.paths().root, err)
	}
	digest := pointer.ManifestSHA256
	if digest == "" {
		digest, err = e.ManifestDigestOf(ctx, pointer.Version)
		if err != nil {
			return version.ReleaseVersion{}, "", err
		}
	}
	return pointer.Version, digest, nil
}

// ManifestDigestOf reads the published manifest digest beside the manifest
// (manifest.json.sha256, the shasum -c line the publish workflow writes)
// so a first install without a caller-supplied digest still verifies the
// manifest against a separately published value.
func (e *Executor) ManifestDigestOf(ctx context.Context, release version.ReleaseVersion) (string, error) {
	body, err := e.download(ctx, e.paths().manifestURL(release.Exact())+".sha256",
		"the release manifest digest for "+release.Exact(), documentDownloadLimit)
	if err != nil {
		return "", err
	}
	digest, _, _ := strings.Cut(strings.TrimSpace(string(body)), " ")
	if len(digest) != 64 || !isHex(digest) {
		return "", unexpectedFailure("release-manifest-digest-unreadable",
			"the published digest for the release manifest of %s is not a SHA-256 (%q). This is a defect on the distribution service; an error report has the detail; contact support with the error report id.",
			release.Exact(), strings.TrimSpace(string(body)))
	}
	return strings.ToLower(digest), nil
}

func isHex(value string) bool {
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}
