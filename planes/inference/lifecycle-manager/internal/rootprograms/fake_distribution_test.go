package rootprograms

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// publishedFile and publishedManifest are the release manifest as the download service
// publishes it. These tests write that file themselves rather than hand the program
// the update package's own structure: the manifest is a published document, and a test
// that built the Go value would keep passing when the document this program reads had
// changed shape. The field names below are the published ones, because reading them is
// what an install depends on.
type publishedFile struct {
	Component string `json:"component"`
	Target    string `json:"target"`
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
}

type publishedManifest struct {
	Release  version.ReleaseVersion `json:"release"`
	Version  string                 `json:"version"`
	Tag      string                 `json:"tag"`
	Revision string                 `json:"revision"`
	BuiltAt  string                 `json:"built_at"`
	Files    []publishedFile        `json:"files"`
}

// fakeDistribution is the download service these tests answer with: one release,
// published the way a real one is published, at the addresses the update package builds
// from a base URL. The base URL is the one thing the fake cannot choose, because the
// program reads it from the configuration file only root writes, so a test writes that
// file with this server's address in it.
//
// It is a server and not a hand-written double because the verification an install
// performs is the code under test. A double that answered "the digest did not match"
// would be testing the double; this one serves a manifest whose bytes are not the ones
// its own published digest describes, or a build that is not what the manifest hashed,
// and it is the run's checks that fail.
type fakeDistribution struct {
	server  *httptest.Server
	release version.ReleaseVersion
	// programs are the bytes of each program the build carries, by the name the build
	// carries it under.
	programs map[string][]byte
	// manifestBody and buildBody are what the service serves for the two documents.
	manifestBody []byte
	buildBody    []byte
	// publishedDigest is what the manifest's sidecar says. It is the digest of the
	// manifest served here until a test tampers with one side of that pair; the
	// sidecar then still says what it said, and that disagreement is the mismatch.
	publishedDigest string
	// buildName is the file name the manifest publishes the build under.
	buildName string

	mu     sync.Mutex
	served []string
}

func newFakeDistribution(t *testing.T, release string) *fakeDistribution {
	t.Helper()
	parsed, err := version.ParseReleaseVersion(release)
	if err != nil {
		t.Fatalf("the fixture release %q is not one: %v", release, err)
	}
	fake := &fakeDistribution{release: parsed, programs: map[string][]byte{}}
	for _, name := range programNames() {
		fake.programs[name] = []byte("#!/bin/sh\necho " + name + " under test\n")
	}
	fake.publish(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(response http.ResponseWriter, request *http.Request) {
		path := request.URL.Path
		fake.record(path)
		switch {
		case strings.HasSuffix(path, "/manifest.json.sha256"):
			_, _ = response.Write([]byte(fake.publishedDigest + "  releases/v" + fake.release.Exact() + "/manifest.json\n"))
		case strings.HasSuffix(path, "/manifest.json"):
			_, _ = response.Write(fake.manifestBody)
		case strings.Contains(path, "/"+inferenceNodeComponent+"/v"+fake.release.Exact()+"/"):
			_, _ = response.Write(fake.buildBody)
		default:
			// Nothing else was published: a request naming another release, another
			// component or another path gets what the real service gives it.
			http.NotFound(response, request)
		}
	})
	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	return fake
}

// publish renders the release from the programs it carries: the build archive, then the
// manifest that names that archive and hashes it, then the digest published beside the
// manifest. It runs again whenever a test changes what the build carries, so the three
// stay a sound release and the only wrong thing is what a test broke on purpose.
func (f *fakeDistribution) publish(t *testing.T) {
	t.Helper()
	f.buildName = fmt.Sprintf("onprem-ai-inference-node-%s.tar.gz", updater.RuntimeTarget())
	f.buildBody = buildArchive(t, f.programs)
	body, err := json.Marshal(publishedManifest{
		Release:  f.release,
		Version:  f.release.StableBase(),
		Tag:      "v" + f.release.Exact(),
		Revision: "0123456789abcdef",
		BuiltAt:  "2026-10-01T00:00:00Z",
		Files: []publishedFile{{
			Component: inferenceNodeComponent,
			Target:    updater.RuntimeTarget(),
			File:      f.buildName,
			SHA256:    digestOf(f.buildBody),
			Size:      int64(len(f.buildBody)),
		}},
	})
	if err != nil {
		t.Fatalf("the fixture manifest could not be rendered: %v", err)
	}
	f.manifestBody = body
	f.publishedDigest = digestOf(body)
}

// tamperWithManifest serves a manifest that is not the file its published digest
// describes, which is the case a downgrade of the trust anchor looks like from a
// machine: the digest beside the file still says what it said.
func (f *fakeDistribution) tamperWithManifest() {
	f.manifestBody = append([]byte("# tampered by a test, not the published release\n"), f.manifestBody...)
}

// tamperWithBuild serves a build that is not what the manifest hashed. The manifest
// keeps saying what it said, so the only disagreement is between the bytes and the
// digest the release published for them.
func (f *fakeDistribution) tamperWithBuild() {
	f.buildBody = append([]byte("# tampered by a test, not the published release\n"), f.buildBody...)
}

// dropsProgram publishes the release without one of the programs it carried: a
// complete, honestly published release that simply does not carry what root runs.
func (f *fakeDistribution) dropsProgram(t *testing.T, name string) {
	t.Helper()
	if _, found := f.programs[name]; !found {
		t.Fatalf("the fixture release carries no %s to drop; it carries %v", name, slices.Sorted(maps.Keys(f.programs)))
	}
	delete(f.programs, name)
	f.publish(t)
}

// configuration is the body of the configuration file only root writes, naming this
// service as the download service of this inference node. A program may not be handed
// the address it is supposed to find on its own, so a test writes the same line root
// writes and this program reads the address from the file.
func (f *fakeDistribution) configuration() string {
	return "DISTRIBUTION_BASE_URL=" + f.server.URL + "\n"
}

// client is the HTTP client to fetch this service with.
func (f *fakeDistribution) client() *http.Client { return f.server.Client() }

// record notes one served path, so a test can say that a refused request cost no
// download at all.
func (f *fakeDistribution) record(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.served = append(f.served, path)
}

// requestsServed is every path the service was asked for, in order.
func (f *fakeDistribution) requestsServed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	served := make([]string, len(f.served))
	copy(served, f.served)
	return served
}

// buildArchive renders the inference node's build: one tarball holding each program at
// its top level, under the name it is installed as.
func buildArchive(t *testing.T, programs map[string][]byte) []byte {
	t.Helper()
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, name := range slices.Sorted(maps.Keys(programs)) {
		body := programs[name]
		if err := tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write(body); err != nil {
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

// digestOf is the SHA-256 of a body in the form the release publishes digests in.
func digestOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
