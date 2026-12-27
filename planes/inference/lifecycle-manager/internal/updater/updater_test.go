package updater

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// fakeDistribution serves the agreed tree: the release manifest at
// releases/v<version>/manifest.json and every component file under
// components/<component>/v<version>/, with a count of artifact downloads so
// the cache-hit test can prove the second update moves no bytes.
type fakeDistribution struct {
	server   *httptest.Server
	manifest manifest
	// artifactFetches counts component-file downloads (manifest fetches are
	// not artifacts).
	artifactFetches int
	brokenDigestFor string
	manifestBody    []byte
	// pointer is the stable pointer body at platform/latest.json;
	// manifestDigest is the manifest.json.sha256 sidecar. Empty answers 404.
	pointer        []byte
	manifestDigest string
	// nodeOverride replaces the inference-node build's bytes when set.
	nodeOverride []byte
}

func newFakeDistribution(t *testing.T, version string) *fakeDistribution {
	t.Helper()
	fake := &fakeDistribution{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(response http.ResponseWriter, request *http.Request) {
		path := request.URL.Path
		if path == "/v1/downloads/platform/latest.json" {
			if fake.pointer == nil {
				http.NotFound(response, request)
				return
			}
			_, _ = response.Write(fake.pointer)
			return
		}
		if strings.HasSuffix(path, "/manifest.json.sha256") {
			if fake.manifestDigest == "" {
				http.NotFound(response, request)
				return
			}
			_, _ = response.Write([]byte(fake.manifestDigest))
			return
		}
		if strings.HasPrefix(path, "/v1/downloads/platform/releases/") &&
			strings.HasSuffix(path, "/manifest.json") {
			requested := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/downloads/platform/releases/v"), "/manifest.json")
			if requested != fake.manifest.Release.Exact() {
				http.NotFound(response, request)
				return
			}
			if fake.brokenDigestFor != "" {
				// A file whose served bytes do not match its manifest digest.
				if strings.Contains(path, fake.brokenDigestFor) {
					corrupted := append([]byte("tampered:"), fake.manifestBody...)
					_, _ = response.Write(corrupted)
					return
				}
			}
			response.Header().Set("Content-Type", "application/json")
			_, _ = response.Write(fake.manifestBody)
			return
		}
		// Component files: find the manifest entry whose file name the path
		// ends with and serve its bytes.
		for _, file := range fake.manifest.Files {
			if strings.HasSuffix(path, "/"+file.File) {
				fake.artifactFetches++
				body := componentBytes(t, file.Component)
				if file.Component == "inference-node" && fake.nodeOverride != nil {
					body = fake.nodeOverride
				}
				if fake.brokenDigestFor == file.File {
					body = append([]byte("tampered:"), body...)
				}
				_, _ = response.Write(body)
				return
			}
		}
		http.NotFound(response, request)
	})
	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	return fake
}

// componentBytes is the on-disk content of one component's tarball: the
// lifecycle manager build carries a one-line executable, the vmagent build a
// one-line vmagent.
func componentBytes(t *testing.T, component string) []byte {
	t.Helper()
	var name, body string
	switch component {
	case "inference-node":
		name, body = "onprem-ai-node", "#!/bin/sh\necho lifecycle manager under test\n"
	case "vmagent":
		name, body = "vmagent", "#!/bin/sh\necho vmagent under test\n"
	case "control-plane-cli":
		name, body = "onprem-ai-ctl", "#!/bin/sh\necho control plane command line under test\n"
	default:
		t.Fatalf("unknown component %q", component)
	}
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarWriter.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

// mustVersion parses a release string the fixtures use, failing the test
// on anything outside the two-shape vocabulary.
func mustVersion(t *testing.T, release string) version.ReleaseVersion {
	t.Helper()
	parsed, err := version.ParseReleaseVersion(release)
	if err != nil {
		t.Fatalf("fixture version %q: %v", release, err)
	}
	return parsed
}

func digestOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// buildRelease fills the fake service with a release for the target's
// machine, returning the pin the control plane would offer.
func (fake *fakeDistribution) buildRelease(t *testing.T, release, target string) Pin {
	t.Helper()
	parsedRelease := mustVersion(t, release)
	nodeBody := componentBytes(t, "inference-node")
	vmagentBody := componentBytes(t, "vmagent")
	fake.manifest = manifest{
		Release:        parsedRelease,
		Version:        parsedRelease.StableBase(),
		Tag:            "v" + parsedRelease.Exact(),
		Revision:       "testrevision",
		VmagentVersion: "1.150.0",
		BuiltAt:        "2026-09-16T00:00:00Z",
		Files: []manifestFile{
			{Component: "inference-node", Target: target, File: "onprem-ai-inference-node-" + target + ".tar.gz", SHA256: digestOf(nodeBody), Size: int64(len(nodeBody))},
			{Component: "vmagent", Target: target, File: "vmagent-" + target + ".tar.gz", SHA256: digestOf(vmagentBody), Size: int64(len(vmagentBody))},
		},
		Images: []imageRef{
			{Component: "backend", Reference: "platform.registry.onprem.ai/platform/control-plane/backend:v" + parsedRelease.Exact(), Digest: "sha256:backenddigest"},
		},
	}
	manifestBytes, err := json.Marshal(fake.manifest)
	if err != nil {
		t.Fatal(err)
	}
	fake.manifestBody = manifestBytes
	return Pin{Version: parsedRelease, ManifestSHA256: digestOf(manifestBytes)}
}

func newTestExecutor(t *testing.T, fake *fakeDistribution) (*Executor, string, string) {
	t.Helper()
	installRoot := t.TempDir()
	cacheRoot := t.TempDir()
	executor := &Executor{
		DistributionBaseURL: fake.server.URL,
		InstallRoot:         installRoot,
		CacheDirectory:      cacheRoot,
		Target:              RuntimeTarget(),
	}
	return executor, installRoot, cacheRoot
}

func TestUpdateInstallsSideBySideAndSwitches(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)

	manifest, err := executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatalf("FetchManifest() error = %v", err)
	}
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	if err := executor.Switch(mustVersion(t, "3.1.0")); err != nil {
		t.Fatalf("Switch() error = %v", err)
	}

	// The version directory holds both binaries; the switch placed the
	// vmagent at the root; the symlink names the new version.
	if body, err := os.ReadFile(filepath.Join(installRoot, "3.1.0", "onprem-ai-node")); err != nil || !strings.Contains(string(body), "lifecycle manager under test") {
		t.Fatalf("the installed lifecycle manager binary is wrong (body=%q, err=%v)", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(installRoot, "vmagent")); err != nil || !strings.Contains(string(body), "vmagent under test") {
		t.Fatalf("the installed vmagent binary is wrong (body=%q, err=%v)", body, err)
	}
	current, err := executor.CurrentVersion()
	if err != nil || current.Exact() != "3.1.0" {
		t.Fatalf("CurrentVersion() = %q, %v; want 3.1.0", current.Exact(), err)
	}
	marker, err := executor.readMarker()
	if err != nil || marker == nil || marker.Target.Exact() != "3.1.0" || !marker.Previous.IsZero() {
		t.Fatalf("the pending-switch marker is wrong (marker=%+v, err=%v)", marker, err)
	}
}

// TestTheControlPlaneComposeFileInTheManifestIsNotTheNodes pins that the
// release manifest's control-plane entries (the deployed control plane's
// compose file and its installer, targets "compose" and "installer") are
// invisible to an inference node: their targets are no build target, so the
// node neither downloads them nor refuses the release for a component it
// does not install.
func TestTheControlPlaneComposeFileInTheManifestIsNotTheNodes(t *testing.T) {
	fake := newFakeDistribution(t, "")
	fake.buildRelease(t, "3.1.0", RuntimeTarget())
	fake.manifest.Files = append(fake.manifest.Files,
		manifestFile{
			Component: "control-plane", Target: "compose", File: "compose.yaml",
			SHA256: digestOf([]byte("services: {}\n")), Size: 13,
		},
		manifestFile{
			Component: "control-plane-cli", Target: RuntimeTarget(), File: "onprem-ai-ctl-" + RuntimeTarget() + ".tar.gz",
			SHA256: digestOf([]byte("not the node")), Size: 12,
		},
		manifestFile{
			Component: "sbom", Target: RuntimeTarget(), File: "inference-node-" + RuntimeTarget() + ".cdx.json",
			SHA256: digestOf([]byte("{}")), Size: 2,
		},
	)
	manifestBytes, err := json.Marshal(fake.manifest)
	if err != nil {
		t.Fatal(err)
	}
	fake.manifestBody = manifestBytes
	pin := Pin{Version: mustVersion(t, "3.1.0"), ManifestSHA256: digestOf(manifestBytes)}
	executor, installRoot, _ := newTestExecutor(t, fake)

	manifest, err := executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatalf("FetchManifest() error = %v", err)
	}
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatalf("Install() error = %v, want the node's own files installed and the compose entry skipped", err)
	}
	if fake.artifactFetches != 2 {
		t.Fatalf("the node fetched %d artifacts, want its own two (the compose file is the control plane's)", fake.artifactFetches)
	}
	if _, err := os.Stat(filepath.Join(installRoot, "3.1.0", "compose.yaml")); !os.IsNotExist(err) {
		t.Fatalf("the compose file must not land in the node's version directory (stat err=%v)", err)
	}
}

func TestUpdateTwiceKeepsPreviousForRollback(t *testing.T) {
	fake := newFakeDistribution(t, "")
	first := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)

	for _, pin := range []Pin{first, {}} {
		if pin.Version.IsZero() {
			second := fake.buildRelease(t, "3.2.0", RuntimeTarget())
			pin = second
		}
		manifest, err := executor.FetchManifest(context.Background(), pin)
		if err != nil {
			t.Fatalf("FetchManifest(%s) error = %v", pin.Version.Exact(), err)
		}
		if err := executor.Install(context.Background(), manifest); err != nil {
			t.Fatalf("Install(%s) error = %v", pin.Version.Exact(), err)
		}
		if err := executor.Switch(pin.Version); err != nil {
			t.Fatalf("Switch(%s) error = %v", pin.Version.Exact(), err)
		}
	}

	// Both versions are on disk; the marker names the rollback target.
	for _, version := range []string{"3.1.0", "3.2.0"} {
		if _, err := os.Stat(filepath.Join(installRoot, version, "onprem-ai-node")); err != nil {
			t.Fatalf("version %s was not kept side by side: %v", version, err)
		}
	}
	marker, _ := executor.readMarker()
	if marker == nil || marker.Previous.Exact() != "3.1.0" {
		t.Fatalf("the marker's rollback target is wrong (marker=%+v)", marker)
	}

	rolled, err := executor.Rollback()
	if err != nil || rolled.Exact() != "3.1.0" {
		t.Fatalf("Rollback() = %q, %v; want 3.1.0", rolled.Exact(), err)
	}
	current, _ := executor.CurrentVersion()
	if current.Exact() != "3.1.0" {
		t.Fatalf("after rollback CurrentVersion() = %q, want 3.1.0", current.Exact())
	}
	if marker, _ := executor.readMarker(); marker != nil {
		t.Fatalf("the marker was not cleared on rollback (marker=%+v)", marker)
	}
	// The rolled-back version's binary is still there, untouched.
	if _, err := os.Stat(filepath.Join(installRoot, "3.1.0", "onprem-ai-node")); err != nil {
		t.Fatalf("the rollback target's binary is gone: %v", err)
	}
}

func TestUpdateSecondTimeUsesTheCacheForUnchangedFiles(t *testing.T) {
	fake := newFakeDistribution(t, "")
	first := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	executor, _, _ := newTestExecutor(t, fake)

	run := func(pin Pin) {
		manifest, err := executor.FetchManifest(context.Background(), pin)
		if err != nil {
			t.Fatalf("FetchManifest(%s) error = %v", pin.Version.Exact(), err)
		}
		if err := executor.Install(context.Background(), manifest); err != nil {
			t.Fatalf("Install(%s) error = %v", pin.Version.Exact(), err)
		}
	}
	run(first)
	fetchesAfterFirst := fake.artifactFetches

	// The same release again (a re-run after a failed switch, say): every
	// byte is already in the digest cache, so nothing is downloaded.
	run(first)
	if fake.artifactFetches != fetchesAfterFirst {
		t.Fatalf("the second install downloaded artifacts again (%d fetches after the first, %d after the second)",
			fetchesAfterFirst, fake.artifactFetches)
	}
}

func TestDigestMismatchOnManifestRefusesEverything(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	fake.brokenDigestFor = "manifest.json" // served bytes will not match the pin
	executor, installRoot, _ := newTestExecutor(t, fake)

	_, err := executor.FetchManifest(context.Background(), pin)
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("FetchManifest() error = %v, want a *Failure", err)
	}
	if failure.Retryable {
		t.Fatalf("a manifest digest mismatch must be classified unexpected (failure=%+v)", failure)
	}
	if !strings.Contains(failure.Message, pin.ManifestSHA256) || !strings.Contains(failure.Message, "contact support") {
		t.Fatalf("the digest-mismatch message must name both digests and the report path: %q", failure.Message)
	}
	if _, err := os.Stat(filepath.Join(installRoot, "3.1.0")); !os.IsNotExist(err) {
		t.Fatalf("nothing may be installed when the manifest fails its pin (stat err=%v)", err)
	}
}

func TestDigestMismatchOnArtifactRefusesAndNamesTheFile(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	fake.brokenDigestFor = "vmagent-" + RuntimeTarget() + ".tar.gz"
	executor, installRoot, _ := newTestExecutor(t, fake)

	manifest, err := executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatalf("FetchManifest() error = %v", err)
	}
	err = executor.Install(context.Background(), manifest)
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("Install() error = %v, want a *Failure", err)
	}
	if failure.Retryable {
		t.Fatalf("an artifact digest mismatch must be classified unexpected (failure=%+v)", failure)
	}
	if !strings.Contains(failure.Message, "vmagent-"+RuntimeTarget()+".tar.gz") {
		t.Fatalf("the message must name the mismatching file: %q", failure.Message)
	}
	if _, err := os.Stat(filepath.Join(installRoot, "vmagent")); !os.IsNotExist(err) {
		t.Fatalf("the vmagent binary must not be installed on a digest mismatch (stat err=%v)", err)
	}
	// The version directory may exist (the node build installed first), but
	// the switch must never happen: no marker, no symlink.
	if marker, _ := executor.readMarker(); marker != nil {
		t.Fatalf("no switch marker may exist on a failed install (marker=%+v)", marker)
	}
}

// installedVersions lays out an install root by hand: one directory per
// version with its own vmagent, and current naming the active one.
func installedVersions(t *testing.T, installRoot, active string, versions ...string) {
	t.Helper()
	for _, name := range versions {
		if err := os.MkdirAll(filepath.Join(installRoot, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(installRoot, name, "vmagent"), []byte("vmagent of "+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(installRoot, active), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
}

func TestRollbackAfterAHealthyUpdateGoesBackToTheKeptVersion(t *testing.T) {
	fake := newFakeDistribution(t, "")
	executor, installRoot, _ := newTestExecutor(t, fake)
	// A healthy switch to 3.2.0 cleared its marker and kept 3.1.0 beside it.
	installedVersions(t, installRoot, "3.2.0", "3.1.0", "3.2.0")

	rolled, err := executor.Rollback()
	if err != nil || rolled.Exact() != "3.1.0" {
		t.Fatalf("Rollback() = %q, %v; want 3.1.0", rolled.Exact(), err)
	}
	current, _ := executor.CurrentVersion()
	if current.Exact() != "3.1.0" {
		t.Fatalf("after rollback CurrentVersion() = %q, want 3.1.0", current.Exact())
	}
	if marker, _ := executor.readMarker(); marker != nil {
		t.Fatalf("a rollback to a version that already ran healthy must write no marker (marker=%+v)", marker)
	}
	if body, _ := os.ReadFile(filepath.Join(installRoot, "vmagent")); string(body) != "vmagent of 3.1.0" {
		t.Fatalf("the rollback must put the kept version's own vmagent in place, got %q", body)
	}
	// The version rolled back from stays, so a second rollback goes forward
	// to it again: the node still keeps exactly one other version.
	again, err := executor.Rollback()
	if err != nil || again.Exact() != "3.2.0" {
		t.Fatalf("second Rollback() = %q, %v; want 3.2.0", again.Exact(), err)
	}
}

func TestRollbackWithoutAKeptVersionIsAnExpectedRefusalNamingRelease(t *testing.T) {
	fake := newFakeDistribution(t, "")
	executor, installRoot, _ := newTestExecutor(t, fake)
	installedVersions(t, installRoot, "3.1.0", "3.1.0")
	// Neither the update cache's staging leftovers nor the shared files
	// count as a kept version.
	if err := os.MkdirAll(filepath.Join(installRoot, ".incoming-3.0.0-123"), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := executor.Rollback()
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("Rollback() error = %v, want a *Failure", err)
	}
	if !failure.Retryable || failure.Code != "no-earlier-version-kept" {
		t.Fatalf("no kept version is an expected refusal with its own code (failure=%+v)", failure)
	}
	for _, want := range []string{"Nothing was changed", "--if-installed reinstall", "3.1.0"} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the refusal lacks %q: %q", want, failure.Message)
		}
	}
	current, _ := executor.CurrentVersion()
	if current.Exact() != "3.1.0" {
		t.Fatalf("a refused rollback moved current to %q", current.Exact())
	}
}

func TestRollbackRefusesWhenMoreThanOneOtherVersionIsKept(t *testing.T) {
	fake := newFakeDistribution(t, "")
	executor, installRoot, _ := newTestExecutor(t, fake)
	// 3.3.0 was installed but never switched to after 3.2.0 proved healthy.
	installedVersions(t, installRoot, "3.2.0", "3.1.0", "3.2.0", "3.3.0")

	_, err := executor.Rollback()
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Retryable || failure.Code != "several-versions-kept" {
		t.Fatalf("Rollback() error = %v, want the expected several-versions-kept refusal", err)
	}
	for _, want := range []string{"3.1.0, 3.3.0", "--if-installed reinstall"} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the refusal lacks %q: %q", want, failure.Message)
		}
	}
	current, _ := executor.CurrentVersion()
	if current.Exact() != "3.2.0" {
		t.Fatalf("a refused rollback moved current to %q", current.Exact())
	}
}

// The control plane's command line ships in the same release for the same
// targets; an inference node installs none of it, and it is never refused as a
// component the updater does not know.
func TestUpdateSkipsTheControlPlanesCommandLine(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	ctlBody := componentBytes(t, "control-plane-cli")
	fake.manifest.Files = append(fake.manifest.Files, manifestFile{
		Component: "control-plane-cli", Target: RuntimeTarget(), File: "onprem-ai-ctl-" + RuntimeTarget() + ".tar.gz",
		SHA256: digestOf(ctlBody), Size: int64(len(ctlBody)),
	})
	manifestBytes, err := json.Marshal(fake.manifest)
	if err != nil {
		t.Fatal(err)
	}
	fake.manifestBody = manifestBytes
	pin.ManifestSHA256 = digestOf(manifestBytes)
	executor, installRoot, _ := newTestExecutor(t, fake)

	manifest, err := executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatalf("FetchManifest() error = %v", err)
	}
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatalf("a release that also carries the control plane's command line must install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(installRoot, "3.1.0", "onprem-ai-ctl")); !os.IsNotExist(err) {
		t.Fatalf("the control plane's command line landed in the node's version directory (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(installRoot, "3.1.0", "onprem-ai-node")); err != nil {
		t.Fatalf("the node's own program is missing: %v", err)
	}
}

func TestDefaultInstallRootDerivesFromTheExecutable(t *testing.T) {
	// The test binary runs from a temp or build directory, so the derived
	// root is whatever that is; the contract worth testing is that it is the
	// executable's grandparent directory and never empty.
	root := DefaultInstallRoot()
	if root == "" {
		t.Fatal("DefaultInstallRoot() must derive a root from a real executable")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Dir(filepath.Dir(resolved)); root != want {
		t.Fatalf("DefaultInstallRoot() = %q, want the executable's grandparent %q", root, want)
	}
}

func TestFailureErrorCarriesTheMessage(t *testing.T) {
	failure := expectedFailure("code", "the message %d", 7)
	if failure.Error() != "the message 7" {
		t.Fatalf("Failure.Error() = %q", failure.Error())
	}
	if !failure.Retryable {
		t.Fatalf("expectedFailure must be retryable")
	}
}

// readInstalledBinary asserts a version directory's onprem-ai exists.
func readInstalledBinary(installRoot, version string) ([]byte, error) {
	return os.ReadFile(filepath.Join(installRoot, version, "onprem-ai-node"))
}

func TestDistributionPathsPinsTheDirectRouteShapes(t *testing.T) {
	paths := newDistributionPaths("https://get.onprem.ai/")
	if got, want := paths.manifestURL("3.1.0-rc.2"),
		"https://get.onprem.ai/v1/downloads/platform/releases/v3.1.0-rc.2/manifest.json"; got != want {
		t.Fatalf("manifestURL() = %q, want %q", got, want)
	}
	if got, want := paths.componentURL("3.1.0-rc.2", "inference-node", "onprem-ai-inference-node-linux-amd64.tar.gz"),
		"https://get.onprem.ai/v1/downloads/platform/components/inference-node/v3.1.0-rc.2/onprem-ai-inference-node-linux-amd64.tar.gz"; got != want {
		t.Fatalf("componentURL() = %q, want %q", got, want)
	}
	// The trailing slash in the base must not double a separator, and no
	// shape may carry two platform/ segments -- the same refusal the
	// installer's and the workflow's downloads_url guard makes. The check
	// starts after the scheme's own double slash.
	for _, url := range []string{paths.manifestURL("3.1.0"), paths.componentURL("3.1.0", "vmagent", "vmagent-linux-amd64.tar.gz")} {
		rest := strings.SplitN(url, "https://", 2)[1]
		if strings.Contains(rest, "//") || strings.Count(url, "platform/") != 1 {
			t.Fatalf("a distribution URL must have one separator run and one platform/ segment: %q", url)
		}
	}
}

func TestLatestStableReadsThePointerAndItsManifestDigest(t *testing.T) {
	fake := newFakeDistribution(t, "3.2.0")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	fake.pointer = []byte(`{"version":"3.2.0","release":"3.2.0","targets":{}}`)
	fake.manifestDigest = pin.ManifestSHA256 + "  manifest.json\n"
	executor, _, _ := newTestExecutor(t, fake)
	release, digest, err := executor.LatestStable(context.Background())
	if err != nil {
		t.Fatalf("LatestStable() error = %v", err)
	}
	if release != pin.Version || digest != pin.ManifestSHA256 {
		t.Fatalf("LatestStable() = %s, %s; want %s, %s", release.Exact(), digest, pin.Version.Exact(), pin.ManifestSHA256)
	}
	// The pointer may carry the digest itself; then no sidecar is read.
	fake.pointer = []byte(`{"version":"3.2.0","manifest_sha256":"` + pin.ManifestSHA256 + `"}`)
	fake.manifestDigest = ""
	if _, digest, err = executor.LatestStable(context.Background()); err != nil || digest != pin.ManifestSHA256 {
		t.Fatalf("LatestStable() with an inline digest = %s, %v", digest, err)
	}
	fake.pointer = []byte(`not json`)
	_, _, err = executor.LatestStable(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || failure.Retryable || !strings.Contains(failure.Message, "not readable by this installer") {
		t.Fatalf("an unreadable pointer must be a non-retryable defect: %v", err)
	}
}

// TestAFailedOrAbandonedInstallLeavesTheRunningVmagentUntouched pins the
// defect this change fixes: Install once replaced the shared
// <root>/vmagent immediately, so an install that failed afterwards -- or a
// pin that never switched -- left the old manager running a new release's
// vmagent indefinitely, exactly the skew the manifest's vmagent_version
// field exists to bind. The vmagent now stages in the new version's
// directory and goes to the shared path only when a switch happens.
func TestAFailedOrAbandonedInstallLeavesTheRunningVmagentUntouched(t *testing.T) {
	fake := newFakeDistribution(t, "3.2.0")
	pin := fake.buildRelease(t, "3.2.0", RuntimeTarget())
	executor, installRoot, _ := newTestExecutor(t, fake)

	// The running version's vmagent, planted as the old release's own.
	if err := os.MkdirAll(filepath.Join(installRoot, "3.1.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	runningVmagent := filepath.Join(installRoot, "vmagent")
	if err := atomicWrite(runningVmagent, []byte("#!/bin/sh\necho vmagent 3.1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// A corrupted vmagent artifact: the install verifies the digest and
	// fails AFTER the lifecycle-manager binary already extracted, which is
	// the worst case -- most of the install landed, and the running
	// vmagent must still be untouched.
	for _, file := range fake.manifest.Files {
		if file.Component == "vmagent" {
			fake.brokenDigestFor = file.File
		}
	}
	manifest, err := executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatalf("FetchManifest() error = %v", err)
	}
	if err := executor.Install(context.Background(), manifest); err == nil {
		t.Fatal("Install() with a corrupted vmagent = nil error, want the digest refusal")
	}
	if body, err := os.ReadFile(runningVmagent); err != nil || !strings.Contains(string(body), "vmagent 3.1.0") {
		t.Fatalf("the running vmagent = %q (err %v) after a failed install; a failed install must leave it untouched", body, err)
	}

	// A clean install that is then abandoned (no switch): still untouched,
	// and the vmagent waits staged in the new version's directory.
	fake.brokenDigestFor = ""
	manifest, err = executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatalf("the clean FetchManifest() error = %v", err)
	}
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatalf("the clean Install() error = %v", err)
	}
	if body, err := os.ReadFile(runningVmagent); err != nil || !strings.Contains(string(body), "vmagent 3.1.0") {
		t.Fatalf("the running vmagent = %q (err %v) after an abandoned install; only a switch may replace it", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(installRoot, "3.2.0", "vmagent")); err != nil || !strings.Contains(string(body), "vmagent under test") {
		t.Fatalf("the staged vmagent = %q (err %v), want it waiting in the new version's directory", body, err)
	}

	// The switch places the staged vmagent: this is the one moment the
	// shared path may change.
	if err := executor.Switch(pin.Version); err != nil {
		t.Fatalf("Switch() error = %v", err)
	}
	if body, err := os.ReadFile(runningVmagent); err != nil || !strings.Contains(string(body), "vmagent under test") {
		t.Fatalf("the shared vmagent = %q (err %v) after the switch, want the staged binary placed", body, err)
	}
}

func TestManifestDigestOfRefusesANonDigestSidecar(t *testing.T) {
	fake := newFakeDistribution(t, "3.2.0")
	fake.buildRelease(t, "3.2.0", RuntimeTarget())
	fake.manifestDigest = "garbage\n"
	executor, _, _ := newTestExecutor(t, fake)
	_, err := executor.ManifestDigestOf(context.Background(), mustVersion(t, "3.2.0"))
	var failure *Failure
	if !errors.As(err, &failure) || failure.Retryable || !strings.Contains(failure.Message, "not a SHA-256") {
		t.Fatalf("a malformed digest sidecar must be a defect naming the value: %v", err)
	}
}

// TestAnUnboundedDownloadIsRefusedNotBuffered pins the review finding: the
// download path once read its response with an unbounded io.ReadAll, so a
// broken distribution service answering a request with an endless stream
// would take the service account's memory with it. The read is bounded by
// the caller's stated limit now, and a response that runs past it is a
// named defect, never a bigger buffer.
func TestAnUnboundedDownloadIsRefusedNotBuffered(t *testing.T) {
	executor, _, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	unbounded := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// An endless body: the reader's bound is the only defense.
		chunk := make([]byte, 64*1024)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer unbounded.Close()

	_, err := executor.download(context.Background(), unbounded.URL, "the unbounded artifact", 1<<10)
	if err == nil {
		t.Fatal("an unbounded response was accepted; the bound must refuse it")
	}
	var failure *Failure
	if !errors.As(err, &failure) || failure.Retryable || !strings.Contains(failure.Message, "larger than the 1024 bytes") {
		t.Fatalf("the refusal = %v, want the unbounded-download defect naming the bound", err)
	}
}

// TestARetryableDownloadFailureCarriesTheBodysOwnDetail pins the review
// finding: a 5xx answer once reduced itself to "HTTP 503" in the retry
// error, discarding the bounded explanation the response body carried —
// the exact reduction the transparency rule forbids.
func TestARetryableDownloadFailureCarriesTheBodysOwnDetail(t *testing.T) {
	executor, _, _ := newTestExecutor(t, newFakeDistribution(t, ""))
	explaining := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("the release service is draining for maintenance; retry after 14:00 UTC"))
	}))
	defer explaining.Close()

	_, err := executor.download(context.Background(), explaining.URL, "the release manifest", documentDownloadLimit)
	if err == nil {
		t.Fatal("the draining service's answer was accepted as a download")
	}
	if !strings.Contains(err.Error(), "HTTP 503") ||
		!strings.Contains(err.Error(), "the release service is draining for maintenance") {
		t.Fatalf("the retry failure = %v, want the status AND the body's own explanation", err)
	}
}

// TestInstallStagesInsideTheInstallRootAndLeavesRootProgramsOut: the release
// is unpacked into a staging directory inside the install root and renamed
// into place (no staging directory survives, the cache keeps its archive),
// and the container-admission-control the build carries never lands in the service
// account's tree; a command that runs as root reads it from the verified
// archive instead.
func TestInstallStagesInsideTheInstallRootAndLeavesRootProgramsOut(t *testing.T) {
	fake := newFakeDistribution(t, "")
	pin := fake.buildRelease(t, "3.1.0", RuntimeTarget())
	// A node build that carries the proxy, the way a Linux release does.
	nodeBody := tarWithFiles(t, map[string]string{"onprem-ai-node": "#!/bin/sh\necho node\n", "container-admission-control": "#!/bin/sh\necho proxy\n"})
	fake.manifest.Files[0].SHA256 = digestOf(nodeBody)
	fake.manifest.Files[0].Size = int64(len(nodeBody))
	fake.nodeOverride = nodeBody
	manifestBytes, err := json.Marshal(fake.manifest)
	if err != nil {
		t.Fatal(err)
	}
	fake.manifestBody = manifestBytes
	pin.ManifestSHA256 = digestOf(manifestBytes)
	executor, installRoot, _ := newTestExecutor(t, fake)
	manifest, err := executor.FetchManifest(context.Background(), pin)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatal(err)
	}
	// Installing the same release again replaces it in place.
	if err := executor.Install(context.Background(), manifest); err != nil {
		t.Fatalf("a second install of the same release: %v", err)
	}
	entries, _ := os.ReadDir(installRoot)
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if strings.Join(names, ",") != "3.1.0" {
		t.Fatalf("the install root holds %v, want only the version directory (no staging directory)", names)
	}
	if _, err := os.Stat(filepath.Join(installRoot, "3.1.0", "container-admission-control")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the container-admission-control, which runs as root, was unpacked into the service account's tree (%v)", err)
	}
	body, found, err := executor.VerifiedFileFromRelease(manifest, "inference-node", "container-admission-control")
	if err != nil || !found || !strings.Contains(string(body), "echo proxy") {
		t.Fatalf("VerifiedFileFromRelease() = %q, %v, %v", body, found, err)
	}
	// A cache entry changed after the download is refused, never used.
	cached := filepath.Join(executor.CacheDirectory, "distribution-cache", fake.manifest.Files[0].SHA256)
	if err := os.WriteFile(cached, []byte("replaced"), 0o644); err != nil {
		t.Fatal(err)
	}
	var failure *Failure
	if _, _, err := executor.VerifiedFileFromRelease(manifest, "inference-node", "container-admission-control"); !errors.As(err, &failure) || failure.Code != "release-file-digest-mismatch" {
		t.Fatalf("a changed cache entry = %v, want the digest refusal", err)
	}
}

func tarWithFiles(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	for name, body := range files {
		if err := tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

// TestDownloadsTakeTheNodesForwardProxy: without an injected client the
// executor downloads through a client configured for the node's forward
// proxy (the tunnel itself and the refusals are outboundproxy's tests,
// against an in-process proxy); NO_PROXY exempts the hosts it names.
func TestDownloadsTakeTheNodesForwardProxy(t *testing.T) {
	outbound, err := outboundproxy.New(outboundproxy.ConfigurationFile, "http://10.0.0.9:3128", "mirror.example.internal")
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := (&Executor{OutboundProxy: outbound}).httpClient().Transport.(*http.Transport)
	if !ok {
		t.Fatal("the default download client has no HTTP transport")
	}
	for target, want := range map[string]string{
		"https://get.onprem.ai/v1/downloads/platform/latest.json":           "http://10.0.0.9:3128",
		"https://mirror.example.internal/v1/downloads/platform/latest.json": "",
	} {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		proxyURL, err := transport.Proxy(request)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if proxyURL != nil {
			got = proxyURL.String()
		}
		if got != want {
			t.Fatalf("proxy for %s = %q, want %q", target, got, want)
		}
	}
	injected := &http.Client{}
	if (&Executor{Client: injected, OutboundProxy: outbound}).httpClient() != injected {
		t.Fatal("an injected client must be used as it is")
	}
}
