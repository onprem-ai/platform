package controlplane

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane/testpki"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

const testTarget = "linux-amd64"

// proxiedHost is the host name the tests reach a proxied server through:
// "localhost." (the trailing dot), which a forward proxy carries (Go's proxy
// rules never send localhost or a loopback address through one, and the
// absolute name is neither) while it still resolves on this machine.
const proxiedHost = "localhost."

// fakeDistribution serves releases: their manifests, digests, compose files and
// onprem-ai-ctl builds, plain HTTP or TLS.
type fakeDistribution struct {
	mutex  sync.Mutex
	files  map[string][]byte
	server *httptest.Server
	// baseURL is where the distribution answers: the plain server's own
	// address, or the TLS server's with the host a forward proxy carries
	// ("localhost.", the trailing dot: neither localhost nor a loopback
	// address).
	baseURL string
}

func newFakeDistribution(t *testing.T) *fakeDistribution {
	t.Helper()
	fake := &fakeDistribution{files: map[string][]byte{}}
	fake.server = httptest.NewServer(fake)
	fake.baseURL = fake.server.URL
	t.Cleanup(fake.server.Close)
	return fake
}

// newFakeTLSDistribution serves over TLS, with a certificate from an
// authority no system root holds, reached as "localhost." (the trailing dot:
// neither localhost nor a loopback address, so a forward proxy carries
// requests to it): the install's own downloads take the server's own client,
// and the proxy check takes its own, which reaches the server only through
// the operator's trusted-certificate-authorities folder.
func newFakeTLSDistribution(t *testing.T, authority *testpki.Authority) *fakeDistribution {
	t.Helper()
	fake := &fakeDistribution{files: map[string][]byte{}}
	fake.server = httptest.NewUnstartedServer(fake)
	certificate, err := authority.ServerCertificate(proxiedHost)
	if err != nil {
		t.Fatal(err)
	}
	fake.server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	fake.server.StartTLS()
	_, port, err := net.SplitHostPort(fake.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fake.baseURL = "https://" + net.JoinHostPort(proxiedHost, port)
	t.Cleanup(fake.server.Close)
	return fake
}

func (fake *fakeDistribution) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	fake.mutex.Lock()
	body, found := fake.files[strings.TrimPrefix(request.URL.Path, "/v1/downloads/")]
	fake.mutex.Unlock()
	if !found {
		http.Error(writer, "no such object", http.StatusNotFound)
		return
	}
	_, _ = writer.Write(body)
}

func programArchive(t *testing.T, program string) []byte {
	t.Helper()
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: ProgramName, Mode: 0o755, Size: int64(len(program)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tarWriter.Write([]byte(program))
	_ = tarWriter.Close()
	_ = gzipWriter.Close()
	return archive.Bytes()
}

// publish publishes a release whose compose file and program carry its name,
// and answers the manifest's digest.
func (fake *fakeDistribution) publish(t *testing.T, release string) string {
	t.Helper()
	return fake.publishWithServices(t, release, " {}")
}

// publishWithServices publishes a release whose compose file has the given
// services block after "services:" (" {}" for none).
func (fake *fakeDistribution) publishWithServices(t *testing.T, release, services string) string {
	t.Helper()
	composeFile := []byte("# the control plane of " + release + "\nservices:" + services + "\n")
	archive := programArchive(t, "onprem-ai-ctl "+release)
	manifest := Manifest{Release: release, Files: []ManifestFile{
		{Component: componentControlPlane, Target: targetCompose, File: "compose.yaml", SHA256: digest(composeFile)},
		{Component: componentControlPlaneCLI, Target: testTarget, File: "onprem-ai-ctl-" + testTarget + ".tar.gz", SHA256: digest(archive)},
	}, Images: []ManifestImage{
		{Component: "backend", Reference: "r/platform/control-plane/backend:v" + release, Digest: "sha256:" + digest([]byte("backend "+release))},
		{Component: "load-generator", Reference: "r/platform/control-plane/load-generator:v" + release,
			Digest: "sha256:" + digest([]byte("load-generator "+release)), OnDemand: true},
	}}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.files["platform/releases/v"+release+"/manifest.json"] = manifestBytes
	fake.files["platform/releases/v"+release+"/manifest.json.sha256"] = []byte(digest(manifestBytes) + "  manifest.json\n")
	fake.files["platform/components/control-plane/v"+release+"/compose.yaml"] = composeFile
	fake.files["platform/components/control-plane-cli/v"+release+"/onprem-ai-ctl-"+testTarget+".tar.gz"] = archive
	fake.files["platform/latest.json"] = fmt.Appendf(nil, `{"version": %q}`, release)
	return digest(manifestBytes)
}

// testMachine is a scratch filesystem whose owner changes are recorded.
type testMachine struct {
	Machine
	owners map[string]int
}

func newTestMachine(t *testing.T) *testMachine {
	t.Helper()
	machine := &testMachine{owners: map[string]int{}}
	root := t.TempDir()
	// Every owner the machine ever got, kept apart from owners, which a test
	// clears to see what one step changed.
	given := map[string]int{}
	machine.Machine = Machine{
		Root: root,
		// The steps of a Linux machine (the container engine's certs.d
		// files), whatever machine runs the tests.
		OperatingSystem: "linux",
		Chown: func(path string, uid, _ int) error {
			machine.owners[strings.TrimPrefix(path, root)] = uid
			given[path] = uid
			return nil
		},
		Owner: func(path string) (int, bool) {
			uid, ok := given[path]
			return uid, ok
		},
	}
	return machine
}

func (m *testMachine) mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(filepath.Join(m.Root, path))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return info.Mode().Perm()
}

func (m *testMachine) read(t *testing.T, path string) string {
	t.Helper()
	content, err := m.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return string(content)
}

const testDirectory = "/opt/onprem-ai/control-plane"

func newTestInstaller(t *testing.T) (Installer, *testMachine, *engine.Fake, *fakeDistribution) {
	t.Helper()
	return newTestInstallerOver(t, newFakeDistribution(t))
}

// newTestInstallerOver builds the installer over the given distribution
// service; the TLS one is reached as "localhost.", so a forward proxy carries
// the proxy check's request to it.
func newTestInstallerOver(t *testing.T, distribution *fakeDistribution) (Installer, *testMachine, *engine.Fake, *fakeDistribution) {
	t.Helper()
	machine := newTestMachine(t)
	docker := &engine.Fake{Answer: addressesInConfigFile}
	var said []string
	installer := Installer{
		Layout:       Layout{Directory: testDirectory},
		Machine:      machine.Machine,
		Stack:        docker,
		Distribution: Distribution{BaseURL: distribution.baseURL, Client: distribution.server.Client()},
		Target:       testTarget,
		Addresses:    func() []string { return []string{"10.0.4.10", "cp-1"} },
		// The check that the published ports answer connects to nothing real.
		Dial: func(context.Context, string) error { return nil },
		Say:  func(format string, arguments ...any) { said = append(said, fmt.Sprintf(format, arguments...)) },
	}
	return installer, machine, docker, distribution
}

// addressesInConfigFile is what a release answers an update that asks for the
// addresses in the database, on a machine whose config file has them already.
func addressesInConfigFile(operation string) string {
	if strings.Contains(operation, storedAddressesModule) {
		return `{"addresses_come_from_config_file": true}` + "\n"
	}
	return ""
}

// withoutConfigFile removes the administrator's config file the first
// install wrote: the machine is then one installed before the file existed,
// whose install options still choose its settings.
func (m *testMachine) withoutConfigFile(t *testing.T, layout Layout) {
	t.Helper()
	if err := os.Remove(m.Path(layout.AdministratorConfigFile())); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// withConfigFile writes the administrator's config file with this content, as
// an administrator does before an install or between two commands.
func (m *testMachine) withConfigFile(t *testing.T, layout Layout, content string) {
	t.Helper()
	if err := m.Directory(layout.AdministratorConfigDirectory(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.WriteFile(layout.AdministratorConfigFile(), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// withCompleteConfigFile writes the administrator's config file with every
// setting that is in effect on the machine: the machine of a new install,
// whose config file is the only place of its settings. The update tests start
// from it, because an update refuses a machine with settings outside the file.
func (m *testMachine) withCompleteConfigFile(t *testing.T, layout Layout) {
	t.Helper()
	names, _, err := m.SettingsOutsideTheConfigFile(layout)
	if err != nil {
		t.Fatal(err)
	}
	compose, err := m.ReadEnvironment(layout.EnvironmentFile())
	if err != nil {
		t.Fatal(err)
	}
	services, err := m.ReadEnvironment(layout.SettingsFile())
	if err != nil {
		t.Fatal(err)
	}
	// The settings a config file on the machine already names stay.
	active := map[string]string{}
	if before, found, err := m.ReadAdministratorConfig(layout); err != nil {
		t.Fatal(err)
	} else if found {
		for name, value := range before.Values {
			active[name] = value
		}
	}
	for _, written := range names {
		name := settingOf(written)
		if active[name] = compose[name]; active[name] == "" {
			active[name] = services[name]
		}
		// The router's address under the name releases before 4.1.0 wrote.
		if active[name] == "" && name == "API_TRUSTED_PROXY_ADDRESSES" {
			active[name] = compose["EDGE_TRUSTED_ROUTER_ADDRESSES"]
		}
	}
	if err := m.WriteNewAdministratorConfigFile(layout, active); err != nil {
		t.Fatal(err)
	}
}
