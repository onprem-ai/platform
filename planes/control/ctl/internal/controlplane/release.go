package controlplane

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
	"net/http"
	"regexp"
	"strings"
)

// The release vocabulary: X.Y.Z, or X.Y.Z-suffix.N for a candidate.
var releasePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[a-z]+\.[0-9]+)?$`)

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// onDemandDigestPattern is an image digest, whole.
var onDemandDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// The release manifest's components and targets this package reads.
const (
	componentControlPlane    = "control-plane"
	componentControlPlaneCLI = "control-plane-cli"
	targetCompose            = "compose"
)

// documentLimit bounds a manifest or a compose file; programLimit bounds the
// program's archive.
const (
	documentLimit = 4 << 20
	programLimit  = 256 << 20
)

// ManifestFile is one file the release publishes.
type ManifestFile struct {
	Component string `json:"component"`
	Target    string `json:"target"`
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
}

// ManifestImage is one image the release publishes, by digest.
type ManifestImage struct {
	Component string `json:"component"`
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
	// OnDemand is an image no compose service runs: the release publishes
	// it, and something starts it only when it is needed (the load
	// generator, when a replica is benchmarked).
	OnDemand bool `json:"on_demand,omitempty"`
}

// Manifest is the release manifest: the files and the images it publishes,
// each by digest.
type Manifest struct {
	Release string          `json:"release"`
	Files   []ManifestFile  `json:"files"`
	Images  []ManifestImage `json:"images"`
}

// OnDemandImages are the release's on-demand images, as the installed
// release's record carries them.
func (m Manifest) OnDemandImages() []OnDemandImage {
	var images []OnDemandImage
	for _, image := range m.Images {
		if image.OnDemand && onDemandDigestPattern.MatchString(image.Digest) {
			images = append(images, OnDemandImage{Component: image.Component, Reference: image.Reference, Digest: image.Digest})
		}
	}
	return images
}

// DefaultSoftwareReleaseURL is where releases are published: the download
// address a machine stores when it was not installed from a mirror.
const DefaultSoftwareReleaseURL = "https://get.onprem.ai"

// RetiredSoftwareReleaseURL is the download address releases before 5.0
// stored by default. It serves the same files, but a machine moves to
// DefaultSoftwareReleaseURL at its next install or update.
const RetiredSoftwareReleaseURL = "https://license.api.onprem.ai"

// CurrentSoftwareReleaseURL is the download address a stored one becomes:
// the retired default moves to the current one, written exactly as stored or
// with a trailing slash; any other address is a mirror and stays as it is.
func CurrentSoftwareReleaseURL(stored string) string {
	if strings.TrimRight(strings.TrimSpace(stored), "/") == RetiredSoftwareReleaseURL {
		return DefaultSoftwareReleaseURL
	}
	return stored
}

// Distribution is where releases are published.
type Distribution struct {
	// BaseURL is the distribution service, https://get.onprem.ai by default.
	BaseURL string
	Client  *http.Client
}

func (d Distribution) url(key string) string {
	return strings.TrimRight(d.BaseURL, "/") + "/v1/downloads/" + key
}

// Release is one release, its manifest verified.
type Release struct {
	Name           string
	ManifestSHA256 string
	Manifest       Manifest
	ManifestBytes  []byte
}

// ValidateRelease refuses a release name or digest of the wrong shape.
func ValidateRelease(release, manifestSHA256 string) error {
	if !releasePattern.MatchString(release) {
		return Expected("release-invalid", fmt.Sprintf("%q is not a release such as 4.5.0 or 4.5.0-rc.1.", release))
	}
	if manifestSHA256 != "" && !sha256Pattern.MatchString(manifestSHA256) {
		return Expected("manifest-sha256-invalid", fmt.Sprintf("%q is not a SHA-256 digest: 64 lowercase hexadecimal characters.", manifestSHA256))
	}
	return nil
}

// releaseManifestKey is where a release's manifest is published: the one
// address both the manifest download and the install's proxy check request.
func releaseManifestKey(release string) string {
	return "platform/releases/v" + release + "/manifest.json"
}

// PublishedDigestURL is where the release server publishes the digest beside
// a release's manifest: the address a refusal names when it is not there.
func (d Distribution) PublishedDigestURL(release string) string {
	return d.url(releaseManifestKey(release) + ".sha256")
}

// PublishedManifestDigest is the digest the release server publishes beside
// a release's manifest (manifest.json.sha256). published is false when the
// release server has no such release.
func (d Distribution) PublishedManifestDigest(ctx context.Context, release string) (manifestSHA256 string, published bool, err error) {
	if err := ValidateRelease(release, ""); err != nil {
		return "", false, err
	}
	key := releaseManifestKey(release) + ".sha256"
	body, published, err := d.downloadPublished(ctx, key, "the published digest of release "+release, 4096)
	if err != nil || !published {
		return "", false, err
	}
	if fields := strings.Fields(string(body)); len(fields) > 0 {
		manifestSHA256 = strings.ToLower(fields[0])
	}
	if !sha256Pattern.MatchString(manifestSHA256) {
		return "", false, Unexpected("release-digest-unreadable", fmt.Sprintf(
			"The digest published for release %s at %s is not a SHA-256 digest, so nothing was installed.", release, d.url(key)))
	}
	return manifestSHA256, true, nil
}

// FetchRelease reads a release's manifest and checks it against
// manifestSHA256, or, when that is empty, against the digest published beside
// it (manifest.json.sha256), the anchor of a release this machine chose itself.
func (d Distribution) FetchRelease(ctx context.Context, release, manifestSHA256 string) (Release, error) {
	if err := ValidateRelease(release, manifestSHA256); err != nil {
		return Release{}, err
	}
	key := releaseManifestKey(release)
	source := "the digest the request named"
	if manifestSHA256 == "" {
		published, found, err := d.PublishedManifestDigest(ctx, release)
		if err != nil {
			return Release{}, err
		}
		if !found {
			return Release{}, Expected("download-refused", fmt.Sprintf(
				"Could not download the published digest of release %s: %s answered 404 Not Found. Nothing was changed; check the release exists and try again.",
				release, d.url(key+".sha256")))
		}
		manifestSHA256 = published
		source = "the digest published beside it"
	}
	body, err := d.download(ctx, key, "the release manifest of "+release, documentLimit)
	if err != nil {
		return Release{}, err
	}
	if actual := digest(body); actual != manifestSHA256 {
		return Release{}, Unexpected("release-manifest-digest-mismatch", fmt.Sprintf(
			"The release manifest of %s does not match %s (expected %s, got %s), so nothing was changed. Retry; if it fails the same way, report this message.",
			release, source, manifestSHA256, actual))
	}
	return d.readManifest(release, body)
}

// PublishedManifest reads a release's manifest as the release server
// publishes it, without a digest to check it against: ManifestSHA256 is the
// digest of the bytes read, for the caller to compare with a digest it
// trusts. published is false when the release server has no such release.
func (d Distribution) PublishedManifest(ctx context.Context, release string) (manifest Release, published bool, err error) {
	if err := ValidateRelease(release, ""); err != nil {
		return Release{}, false, err
	}
	body, published, err := d.downloadPublished(ctx, releaseManifestKey(release), "the release manifest of "+release, documentLimit)
	if err != nil || !published {
		return Release{}, false, err
	}
	manifest, err = d.readManifest(release, body)
	return manifest, err == nil, err
}

// readManifest is a release's manifest from its bytes.
func (d Distribution) readManifest(release string, body []byte) (Release, error) {
	var manifest Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return Release{}, Unexpected("release-manifest-unreadable", fmt.Sprintf(
			"The release manifest of %s is not valid JSON (%v), so nothing was changed. Report this message.", release, err))
	}
	if manifest.Release != release {
		return Release{}, Unexpected("release-manifest-release-mismatch", fmt.Sprintf(
			"The release manifest at %s names release %s, not %s, so nothing was changed. Report this message.", d.url(releaseManifestKey(release)), manifest.Release, release))
	}
	return Release{Name: release, ManifestSHA256: digest(body), Manifest: manifest, ManifestBytes: body}, nil
}

func (r Release) file(component, target string) (ManifestFile, bool) {
	for _, file := range r.Manifest.Files {
		if file.Component == component && file.Target == target {
			return file, true
		}
	}
	return ManifestFile{}, false
}

// ComposeFile downloads the release's compose file, checked against the manifest.
func (d Distribution) ComposeFile(ctx context.Context, release Release) ([]byte, error) {
	file, found := release.file(componentControlPlane, targetCompose)
	if !found {
		return nil, Expected("release-without-control-plane", fmt.Sprintf(
			"Release %s publishes no control plane, so it cannot be installed here. Nothing was changed; choose a newer release.", release.Name))
	}
	return d.verified(ctx, release, file, "the control plane of "+release.Name, documentLimit)
}

// Program downloads the release's onprem-ai-ctl for target (linux-amd64, ...),
// checked against the manifest, and answers the program's bytes.
func (d Distribution) Program(ctx context.Context, release Release, target string) ([]byte, error) {
	file, found := release.file(componentControlPlaneCLI, target)
	if !found {
		return nil, Expected("release-without-program", fmt.Sprintf(
			"Release %s publishes no %s for %s, so its command line cannot be placed on this machine. Nothing was changed; choose a newer release.",
			release.Name, ProgramName, target))
	}
	archive, err := d.verified(ctx, release, file, ProgramName+" of "+release.Name, programLimit)
	if err != nil {
		return nil, err
	}
	program, err := singleFile(archive, ProgramName)
	if err != nil {
		return nil, Unexpected("release-program-unreadable", fmt.Sprintf(
			"The %s build %s of release %s does not hold the program (%v), so nothing was changed. Report this message.", ProgramName, file.File, release.Name, err))
	}
	return program, nil
}

func (d Distribution) verified(ctx context.Context, release Release, file ManifestFile, what string, limit int64) ([]byte, error) {
	key := "platform/components/" + file.Component + "/v" + release.Name + "/" + file.File
	body, err := d.download(ctx, key, what, limit)
	if err != nil {
		return nil, err
	}
	if actual := digest(body); actual != file.SHA256 {
		return nil, Unexpected("release-file-digest-mismatch", fmt.Sprintf(
			"The downloaded %s does not match its release manifest (expected %s, got %s), so nothing was changed. Retry; if it fails the same way, report this message.",
			what, file.SHA256, actual))
	}
	return body, nil
}

func (d Distribution) download(ctx context.Context, key, what string, limit int64) ([]byte, error) {
	body, published, err := d.downloadPublished(ctx, key, what, limit)
	if err == nil && !published {
		return nil, Expected("download-refused", fmt.Sprintf(
			"Could not download %s: %s answered %s (%s). Nothing was changed; check the release exists and try again.",
			what, d.url(key), "404 Not Found", strings.TrimSpace(string(body))))
	}
	return body, err
}

// downloadPublished downloads one published file. published is false when
// the release server answers that it has no such file (404): body is then the
// start of that answer.
func (d Distribution) downloadPublished(ctx context.Context, key, what string, limit int64) (body []byte, published bool, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url(key), nil)
	if err != nil {
		return nil, false, err
	}
	client := d.Client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, false, Expected("download-failed", fmt.Sprintf(
			"Could not download %s from %s (%v). Nothing was changed; check this machine's connection to it and try again.", what, d.url(key), err))
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		if response.StatusCode == http.StatusNotFound {
			return detail, false, nil
		}
		return nil, false, Expected("download-refused", fmt.Sprintf(
			"Could not download %s: %s answered %s (%s). Nothing was changed; check the release exists and try again.",
			what, d.url(key), response.Status, strings.TrimSpace(string(detail))))
	}
	body, err = io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, false, Expected("download-failed", fmt.Sprintf(
			"Could not download %s from %s (%v). Nothing was changed; try again.", what, d.url(key), err))
	}
	if int64(len(body)) > limit {
		return nil, false, Unexpected("download-too-large", fmt.Sprintf(
			"%s at %s is larger than %d bytes, so nothing was changed. Report this message.", what, d.url(key), limit))
	}
	return body, true, nil
}

func digest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// singleFile reads one named file out of a gzip tar.
func singleFile(archive []byte, name string) ([]byte, error) {
	gzipReader, err := gzip.NewReader(strings.NewReader(string(archive)))
	if err != nil {
		return nil, err
	}
	reader := tar.NewReader(gzipReader)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("no file %s in the archive", name)
		}
		if err != nil {
			return nil, err
		}
		if header.Name == name && header.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(reader, programLimit))
		}
	}
}
