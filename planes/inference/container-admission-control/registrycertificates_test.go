package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

// testAuthorityPEM is one self-signed certificate authority in PEM.
func testAuthorityPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "___probe___ inspecting proxy authority"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// pullSetup is a forwarding handler with registry certificates over a
// trusted certificate authorities folder and a certs.d in temporary
// directories, and a fake Docker that records, at the moment each pull
// reaches it, the content of the platform's file for one registry.
type pullSetup struct {
	handler       *forwardingHandler
	trusted       string
	certificates  string
	pulls         []string
	fileAtThePull map[string]string
	watchRegistry string
}

func newPullSetup(t *testing.T, engine string) *pullSetup {
	t.Helper()
	setup := &pullSetup{fileAtThePull: map[string]string{}}
	base := t.TempDir()
	setup.trusted = filepath.Join(base, "trusted-certificate-authorities")
	setup.certificates = filepath.Join(base, "certs.d")
	if err := os.Mkdir(setup.trusted, 0o755); err != nil {
		t.Fatal(err)
	}
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		image := r.URL.Query().Get("fromImage")
		setup.pulls = append(setup.pulls, image)
		if setup.watchRegistry != "" {
			content, err := os.ReadFile(filepath.Join(setup.certificates, setup.watchRegistry, trustedauthorities.RegistryFileName))
			if err == nil {
				setup.fileAtThePull[image] = string(content)
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"Pulling"}`))
	}))
	t.Cleanup(docker.Close)
	certificates, err := newRegistryCertificates(engine)
	if err != nil {
		t.Fatal(err)
	}
	certificates.trustedDirectory = setup.trusted
	certificates.certificatesDirectory = setup.certificates
	setup.handler = &forwardingHandler{
		dockerSocket:         "unused (the client dials the fake server)",
		allowed:              inferenceNodeAllowlist,
		client:               docker.Client(),
		logger:               discardLogger(),
		registryCertificates: certificates,
	}
	setup.handler.client.Transport = rewriteTo(docker.URL, docker.Client().Transport)
	return setup
}

// rewriteTo sends every request to the fake Docker, the way the unix-socket
// transport ignores the address a forwarded request names.
func rewriteTo(target string, next http.RoundTripper) http.RoundTripper {
	parsed, _ := url.Parse(target)
	return roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		request.URL.Scheme = parsed.Scheme
		request.URL.Host = parsed.Host
		return next.RoundTrip(request)
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func (s *pullSetup) pull(t *testing.T, image string) {
	t.Helper()
	response := httptest.NewRecorder()
	target := "/v1.44/images/create?fromImage=" + url.QueryEscape(image) + "&tag=v1"
	s.handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, target, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("the pull of %s answered %d %q, want it forwarded", image, response.Code, response.Body.String())
	}
}

func (s *pullSetup) trust(t *testing.T, name string, content []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.trusted, name), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (s *pullSetup) registryFile(registry string) (string, error) {
	content, err := os.ReadFile(filepath.Join(s.certificates, registry, trustedauthorities.RegistryFileName))
	return string(content), err
}

// TestAPullWritesItsRegistrysFileBeforeItIsForwarded: the engine reads the
// file at the pull, so it is in place when the pull reaches the engine.
func TestAPullWritesItsRegistrysFileBeforeItIsForwarded(t *testing.T) {
	for _, engine := range []string{engineDocker, enginePodman} {
		t.Run(engine, func(t *testing.T) {
			setup := newPullSetup(t, engine)
			authority := testAuthorityPEM(t)
			setup.trust(t, "proxy.pem", authority)
			setup.watchRegistry = "registry.example.com:5000"

			setup.pull(t, "registry.example.com:5000/team/model:v1")

			if got := setup.fileAtThePull["registry.example.com:5000/team/model:v1"]; got != string(authority) {
				t.Fatalf("the file at the pull = %q, want the folder's certificate", got)
			}
		})
	}
}

// TestDockerHubOnDockerGetsNoFileAndNoError: Docker never reads certs.d for
// Docker Hub; Podman does.
func TestDockerHubOnDockerGetsNoFileAndNoError(t *testing.T) {
	docker := newPullSetup(t, engineDocker)
	docker.trust(t, "proxy.pem", testAuthorityPEM(t))
	docker.pull(t, "vllm/vllm-openai:v0.9")
	if _, err := os.Stat(filepath.Join(docker.certificates, trustedauthorities.DockerHub)); !os.IsNotExist(err) {
		t.Fatalf("Docker Hub on Docker got a certs.d folder: %v", err)
	}
	if len(docker.pulls) != 1 {
		t.Fatalf("pulls = %v, want the one forwarded", docker.pulls)
	}

	podman := newPullSetup(t, enginePodman)
	authority := testAuthorityPEM(t)
	podman.trust(t, "proxy.pem", authority)
	podman.pull(t, "vllm/vllm-openai:v0.9")
	if got, err := podman.registryFile(trustedauthorities.DockerHub); err != nil || got != string(authority) {
		t.Fatalf("Docker Hub on Podman: file %q, %v; want the folder's certificate", got, err)
	}
}

// TestAnEmptyFolderRemovesThePlatformsFileAndKeepsTheOperators: a folder
// that holds no usable certificate (here: only a refused file) takes the
// platform's file away at the next pull; the operator's own file stays.
func TestAnEmptyFolderRemovesThePlatformsFileAndKeepsTheOperators(t *testing.T) {
	setup := newPullSetup(t, enginePodman)
	setup.trust(t, "proxy.pem", testAuthorityPEM(t))
	setup.pull(t, "registry.example.com/team/model:v1")
	operatorsFile := filepath.Join(setup.certificates, "registry.example.com", "ca.crt")
	if err := os.WriteFile(operatorsFile, []byte("___probe___ the operator's own"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(setup.trusted, "proxy.pem")); err != nil {
		t.Fatal(err)
	}
	setup.trust(t, "notes.txt", []byte("___probe___ not a certificate"))
	setup.pull(t, "registry.example.com/team/model:v2")

	if _, err := setup.registryFile("registry.example.com"); !os.IsNotExist(err) {
		t.Fatalf("the platform's file must be removed: %v", err)
	}
	if content, err := os.ReadFile(operatorsFile); err != nil || string(content) != "___probe___ the operator's own" {
		t.Fatalf("the operator's file was touched: %q, %v", content, err)
	}
}

// TestAFailedWriteNeverBlocksThePull: the pull may still work (a registry
// that needs no certificate of the operator's), and when it does not, the
// engine's own error names the certificate.
func TestAFailedWriteNeverBlocksThePull(t *testing.T) {
	setup := newPullSetup(t, engineDocker)
	setup.trust(t, "proxy.pem", testAuthorityPEM(t))
	// A link where the certs.d is: root never writes through a link.
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, setup.certificates); err != nil {
		t.Fatal(err)
	}
	setup.pull(t, "registry.example.com/team/model:v1")
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("a file was written through the link: %v", entries)
	}
	if len(setup.pulls) != 1 {
		t.Fatalf("pulls = %v, want the one forwarded", setup.pulls)
	}
}

func TestARegistryNameCertsDCannotHoldIsForwardedUntouched(t *testing.T) {
	setup := newPullSetup(t, enginePodman)
	setup.trust(t, "proxy.pem", testAuthorityPEM(t))
	setup.pull(t, "bad_host.example.com/team/model:v1")
	if entries, _ := os.ReadDir(setup.certificates); len(entries) != 0 {
		t.Fatalf("certs.d got %v for a registry name it cannot hold", entries)
	}
	if len(setup.pulls) != 1 {
		t.Fatalf("pulls = %v, want the one forwarded", setup.pulls)
	}
}

func TestOnlyAnImagePullWritesAFile(t *testing.T) {
	setup := newPullSetup(t, enginePodman)
	setup.trust(t, "proxy.pem", testAuthorityPEM(t))
	response := httptest.NewRecorder()
	setup.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/v1.44/images/registry.example.com/team/model:v1/json", nil))
	if entries, _ := os.ReadDir(setup.certificates); len(entries) != 0 {
		t.Fatalf("an image inspection wrote %v", entries)
	}
}

func TestTheContainerEngineIsNamedFromItsVocabulary(t *testing.T) {
	if writer, err := newRegistryCertificates(""); writer != nil || err != nil {
		t.Fatalf("no engine = %v, %v; want no writer and no error", writer, err)
	}
	docker, err := newRegistryCertificates(engineDocker)
	if err != nil || docker.certificatesDirectory != trustedauthorities.DockerCertificatesDirectory || !docker.docker ||
		docker.trustedDirectory != trustedauthorities.LinuxDirectory {
		t.Fatalf("docker = %+v, %v", docker, err)
	}
	podman, err := newRegistryCertificates(enginePodman)
	if err != nil || podman.certificatesDirectory != trustedauthorities.PodmanCertificatesDirectory || podman.docker {
		t.Fatalf("podman = %+v, %v", podman, err)
	}
	if _, err := newRegistryCertificates("containerd"); err == nil {
		t.Fatal("an engine outside docker and podman must be refused")
	}
}
