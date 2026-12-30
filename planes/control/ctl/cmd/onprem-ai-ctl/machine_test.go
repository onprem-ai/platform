package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane/connectproxy"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane/testpki"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/version"
)

func sha(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// distributionServing publishes one release with its compose file and program.
func distributionServing(t *testing.T, release string) *httptest.Server {
	t.Helper()
	return distributionServingReleases(t, release, release)
}

// distributionServingReleases publishes several releases; latest is the one
// the update API names as the next release.
func distributionServingReleases(t *testing.T, latest string, releases ...string) *httptest.Server {
	t.Helper()
	// The program installs its own release: the first one published here.
	previousRelease := programVersion
	programVersion = releases[0]
	t.Cleanup(func() { programVersion = previousRelease })
	files := map[string][]byte{nextReleaseKey: []byte(latest)}
	for _, release := range releases {
		maps.Copy(files, releaseFiles(release))
	}
	server := httptest.NewServer(distributionHandler(files))
	t.Cleanup(server.Close)
	return server
}

// distributionServingTLS publishes one release over TLS, with a certificate
// from an authority no system root holds, reached as "localhost." (the
// trailing dot: neither localhost nor a loopback address, so a forward proxy
// carries requests to it): the install's own downloads take the server's own
// client, and the proxy check takes its own, which reaches the server only
// through the operator's trusted-certificate-authorities folder. It answers
// the address to name as the setting SOFTWARE_RELEASE_URL.
func distributionServingTLS(t *testing.T, release string, authority *testpki.Authority) (*httptest.Server, string) {
	t.Helper()
	previousRelease := programVersion
	programVersion = release
	t.Cleanup(func() { programVersion = previousRelease })
	files := map[string][]byte{nextReleaseKey: []byte(release)}
	maps.Copy(files, releaseFiles(release))
	server := httptest.NewUnstartedServer(distributionHandler(files))
	certificate, err := authority.ServerCertificate("localhost.")
	if err != nil {
		t.Fatal(err)
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return server, "https://" + net.JoinHostPort("localhost.", port)
}

// nextReleaseKey holds, among the files, the release the fake update API names
// as every control plane's next release.
const nextReleaseKey = "update-api/next-release"

// distributionHandler answers the release server's paths from files: the update
// API from nextReleaseKey, the downloads from the other files.
func distributionHandler(files map[string][]byte) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/updates/get-next-update" {
			if request.Method != http.MethodPost {
				http.Error(writer, "POST only", http.StatusMethodNotAllowed)
				return
			}
			next, found := files[nextReleaseKey]
			answer := map[string]any{"control_planes": []map[string]any{{"machine_id": "", "next_release": nil}}}
			if found {
				answer = map[string]any{"newest_release": string(next), "control_planes": []map[string]any{{"machine_id": "", "next_release": string(next)}}}
			}
			_ = json.NewEncoder(writer).Encode(answer)
			return
		}
		body, found := files[strings.TrimPrefix(request.URL.Path, "/v1/downloads/")]
		if !found {
			http.Error(writer, "no such object", http.StatusNotFound)
			return
		}
		_, _ = writer.Write(body)
	})
}

// releaseFiles are one release's files on the distribution service.
func releaseFiles(release string) map[string][]byte {
	return releaseFilesOfBuild(release, release)
}

// releaseFilesOfBuild are the files of a release that was built as build: a
// release candidate's files are its own build, and a stable release's files
// are the build of the candidate it was promoted from (the same bytes, under
// the stable release's name).
func releaseFilesOfBuild(release, build string) map[string][]byte {
	composeFile := []byte("services:\n  backend:\n    image: backend-" + build + "\n    restart: on-failure\n  init:\n    restart: \"no\"\n")
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	program := []byte("onprem-ai-ctl " + build)
	_ = tarWriter.WriteHeader(&tar.Header{Name: "onprem-ai-ctl", Mode: 0o755, Size: int64(len(program)), Typeflag: tar.TypeReg})
	_, _ = tarWriter.Write(program)
	_ = tarWriter.Close()
	_ = gzipWriter.Close()
	manifest, _ := json.Marshal(map[string]any{"release": release, "files": []map[string]string{
		{"component": "control-plane", "target": "compose", "file": "compose.yaml", "sha256": sha(composeFile)},
		{"component": "control-plane-cli", "target": "linux-amd64", "file": "onprem-ai-ctl-linux-amd64.tar.gz", "sha256": sha(archive.Bytes())},
	}})
	return map[string][]byte{
		manifestKey(release):             manifest,
		manifestKey(release) + ".sha256": []byte(sha(manifest) + "  manifest.json\n"),
		"platform/components/control-plane/v" + release + "/compose.yaml":                         composeFile,
		"platform/components/control-plane-cli/v" + release + "/onprem-ai-ctl-linux-amd64.tar.gz": archive.Bytes(),
	}
}

// manifestKey is where a release's manifest is published.
func manifestKey(release string) string {
	return "platform/releases/v" + release + "/manifest.json"
}

// distributionServingFiles publishes exactly files. It does not say which
// release the program is: the test does, with programIs.
func distributionServingFiles(t *testing.T, files ...map[string][]byte) *httptest.Server {
	t.Helper()
	published := map[string][]byte{}
	for _, more := range files {
		maps.Copy(published, more)
	}
	server := httptest.NewServer(distributionHandler(published))
	t.Cleanup(server.Close)
	return server
}

// programIs sets the two versions built into the program for one test: its
// stable release name and the release candidate it was built as (empty for a
// development build).
func programIs(t *testing.T, stable, candidate string) {
	t.Helper()
	previousStable, previousCandidate := programVersion, programCandidateVersion
	programVersion, programCandidateVersion = stable, candidate
	t.Cleanup(func() { programVersion, programCandidateVersion = previousStable, previousCandidate })
}

// settingsInEnvironment is the environment of a one-line install that names
// these settings as variables.
func settingsInEnvironment(settings map[string]string) func(string) string {
	return func(name string) string { return settings[name] }
}

// configFileOf is the path of the test machine's config file.
func configFileOf(root string) string {
	return filepath.Join(root, "/etc/onprem-ai/control-plane/config.env")
}

// editConfigFile rewrites the test machine's config file, as an
// administrator does.
func editConfigFile(t *testing.T, root string, edit func(content string) string) {
	t.Helper()
	content, err := os.ReadFile(configFileOf(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFileOf(root), []byte(edit(string(content))), 0o600); err != nil {
		t.Fatal(err)
	}
}

// withManifestThatDiffersFromItsPublishedDigest breaks one release's
// manifest: a defect of the release server, which the install answers with an
// unexpected failure and an error report.
func withManifestThatDiffersFromItsPublishedDigest(release string) map[string][]byte {
	files := releaseFiles(release)
	files[manifestKey(release)] = append(files[manifestKey(release)], ' ')
	return files
}

// machineCommandEnvironment is a signed-out environment whose machine is a
// scratch directory, run as root, with a recording docker.
func machineCommandEnvironment(t *testing.T, server *httptest.Server) (controlPlaneEnvironmentValues, *engine.Fake, string) {
	t.Helper()
	environment := testControlPlaneEnvironment(t, server)
	root := t.TempDir()
	docker := &engine.Fake{Answer: func(operation string) string {
		if strings.Contains(operation, "control_plane.addresses_for_config_file") {
			return `{"addresses_come_from_config_file": true}`
		}
		return ""
	}}
	environment.machine = machineEnvironment{
		layout:       controlplane.Layout{Directory: "/opt/onprem-ai/control-plane"},
		machine:      controlplane.Machine{Root: root, Chown: func(string, int, int) error { return nil }},
		stack:        docker,
		unit:         &controlplane.FakeKeeperUnit{},
		labels:       noLabels{},
		isRoot:       func() bool { return true },
		target:       "linux-amd64",
		addresses:    func() []string { return []string{"10.0.4.10"} },
		dial:         func(context.Context, string) error { return nil },
		distribution: server.URL,
	}
	return environment, docker, root
}

func TestInstallOnANewMachineInstallsTheProgramsOwnReleaseAndPrintsTheAddress(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer

	code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "The control plane 4.5.0 is running. Open https://10.0.4.10:3443/") {
		t.Errorf("the closing line names the release and the address:\n%s", stdout.String())
	}
	if program, _ := os.ReadFile(filepath.Join(root, "/opt/onprem-ai/control-plane/bin/onprem-ai-ctl")); string(program) != "onprem-ai-ctl 4.5.0" {
		t.Errorf("the program in place is %q", program)
	}
	if !slices.Contains(docker.Calls, "start") {
		t.Errorf("the stack was not started: %v", docker.Calls)
	}
}

func TestMachineCommandsRefuseWithoutRootAndChangeNothing(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	for _, command := range [][]string{{"install"}, {"join-token"}} {
		environment, docker, root := machineCommandEnvironment(t, server)
		environment.machine.isRoot = func() bool { return false }
		var stdout, stderr bytes.Buffer

		if code := run(command, environment, strings.NewReader(""), &stdout, &stderr); code != 1 {
			t.Fatalf("%v: exit %d", command, code)
		}
		if !strings.Contains(stderr.String(), "sudo onprem-ai-ctl "+command[0]) || len(docker.Calls) != 0 {
			t.Fatalf("%v must name sudo and run nothing: %s %v", command, stderr.String(), docker.Calls)
		}
		if entries, _ := os.ReadDir(root); len(entries) != 0 {
			t.Fatalf("%v wrote %v", command, entries)
		}
	}
}

func TestAnExpectedInstallFailureWritesAnErrorReportAndNamesItsFile(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, _ := machineCommandEnvironment(t, server)
	docker.Fail = func(operation string) error {
		if operation == "check" {
			return &engine.CheckError{Code: "docker-not-running", Message: "Docker is installed but its daemon does not answer (Cannot connect to the Docker daemon)."}
		}
		return nil
	}
	var stdout, stderr bytes.Buffer

	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d", code)
	}
	store, _ := environment.errorReports()
	kept, _ := store.List()
	if len(kept) != 1 {
		t.Fatalf("an expected failure wrote %d report(s), want 1", len(kept))
	}
	if !strings.Contains(stderr.String(), "Cannot connect to the Docker daemon") ||
		!strings.Contains(stderr.String(), "Report:  "+store.ArchivePath(kept[0].Report.ErrorReportID)+"\n") {
		t.Fatalf("an expected failure names docker's reason and its report's file:\n%s", stderr.String())
	}
}

func TestAnUnexpectedInstallFailureWritesAnErrorReportAndNamesIt(t *testing.T) {
	programIs(t, "4.5.0", "")
	server := distributionServingFiles(t, withManifestThatDiffersFromItsPublishedDigest("4.5.0"))
	environment, _, _ := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer

	code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	store, _ := environment.errorReports()
	kept, _ := store.List()
	if len(kept) != 1 || !strings.Contains(stderr.String(), kept[0].Report.ErrorReportID) {
		t.Fatalf("one report, named on the error line; got %d:\n%s", len(kept), stderr.String())
	}
}

func TestJoinTokenPrintsOnlyTheTwoLinesTheNodeReads(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, _ := machineCommandEnvironment(t, server)
	docker.Answer = func(operation string) string {
		if strings.Contains(operation, "control_plane.join_token_local") {
			return "join_token=___probe___token\nca_sha256=abc\n"
		}
		return ""
	}
	var stdout, stderr bytes.Buffer

	if code := run([]string{"join-token"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if stdout.String() != "join_token=___probe___token\nca_sha256=abc\n" {
		t.Fatalf("stdout is %q", stdout.String())
	}
	if !slices.Contains(docker.Calls, "exec backend python -m control_plane.join_token_local") {
		t.Fatalf("the token is not made by the installed stack: %v", docker.Calls)
	}
}

// TestANewInstallTakesTheCertificateFilesFromTheSettings: the certificate
// files are the settings TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE, which
// a new install takes as variables. A pair that cannot be the certificate is
// refused before anything runs, and the refused install leaves no config file.
func TestANewInstallTakesTheCertificateFilesFromTheSettings(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	directory := t.TempDir()
	certificate := filepath.Join(directory, "certificate.pem")
	_ = os.WriteFile(certificate, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600)
	notAKey := filepath.Join(directory, "key.pem")
	_ = os.WriteFile(notAKey, []byte("not a key\n"), 0o600)

	for name, scenario := range map[string]struct {
		variables map[string]string
		want      string
	}{
		"a relative path": {
			variables: map[string]string{"TLS_CERTIFICATE_FILE": "certificate.pem", "TLS_PRIVATE_KEY_FILE": notAKey},
			want:      "must be absolute paths",
		},
		"the certificate alone is half a pair": {
			variables: map[string]string{"TLS_CERTIFICATE_FILE": certificate},
			want:      "TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE go together",
		},
		"a key file that holds no key": {
			variables: map[string]string{"TLS_CERTIFICATE_FILE": certificate, "TLS_PRIVATE_KEY_FILE": notAKey},
			want:      "holds no PEM private key",
		},
	} {
		t.Run(name, func(t *testing.T) {
			environment, docker, root := machineCommandEnvironment(t, server)
			environment.getenv = settingsInEnvironment(scenario.variables)
			var stdout, stderr bytes.Buffer

			code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 || !strings.Contains(stderr.String(), scenario.want) || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, want the refusal %q before anything runs:\n%s", code, scenario.want, stderr.String())
			}
			if _, err := os.Stat(configFileOf(root)); err == nil {
				t.Error("the refused install left a config file")
			}
		})
	}
}

func TestInstallingAgainPutsTheInstalledReleaseBack(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, _, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("first install: %s", stderr.String())
	}
	// A newer release is published since on the default service; the repair
	// must neither move to it nor download from it: it keeps the release and
	// the service this machine was installed from.
	newer := distributionServing(t, "4.6.0")
	environment.machine.distribution = newer.URL
	// The program on the machine is still the one 4.5.0 placed.
	programVersion = "4.5.0"
	record := filepath.Join(root, "/var/lib/onprem-ai/control-plane/state/installed-release/release.json")
	stdout.Reset()

	code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("repair: %s", stderr.String())
	}
	if content, _ := os.ReadFile(record); !strings.Contains(string(content), `"release": "4.5.0"`) {
		t.Fatalf("the repair moved the release: %s", content)
	}
	if !strings.Contains(stdout.String(), "The control plane 4.5.0 is running") {
		t.Errorf("the repair names the release it put back:\n%s", stdout.String())
	}
}

// TestRemovedInstallAndUpdateFlagsAreRefusedWithTheirReplacement is rule 3 of
// docs/architecture/installation.md: no aliases. A removed flag is refused before
// anything runs, and the refusal names what replaced it.
func TestRemovedInstallAndUpdateFlagsAreRefusedWithTheirReplacement(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	for _, scenario := range []struct {
		args []string
		want string
	}{
		{[]string{"install", "--release", "4.5.0"}, "this program installs only its own release; name the release in the one-line installer's address: curl -fsSL https://get.onprem.ai/control-plane/vX.Y.Z | sh"},
		{[]string{"install", "--version", "4.5.0"}, "name the release in the one-line installer's address"},
		{[]string{"install", "--manifest-sha256=" + strings.Repeat("0", 64)}, "use --release-manifest-sha256 DIGEST"},
		{[]string{"install", "--base-url", "https://mirror.example.test"}, "use --software-release-url URL"},
		{[]string{"install", "--control-plane-gateway-address", "192.0.2.10:8443"}, "use --api-address HOST, and --api-https-port PORT for another port than 443"},
		{[]string{"install", "--control-plane-address", "192.0.2.10"}, "use --node-connect-address HOST"},
		{[]string{"install", "--api-gateway-public-base-url", "https://platform.example.test"}, "use --api-address HOST"},
		{[]string{"install", "--inference-port", "8443"}, "use --api-https-port PORT"},
		{[]string{"install", "--control-plane-admin-address=:9443"}, "use --admin-address HOST, and --admin-https-port PORT for another port than 3443"},
		{[]string{"install", "--control-plane-port", "9443"}, "use --admin-https-port PORT"},
		{[]string{"install", "--outbound-proxy-url", "http://10.0.0.9:3128"}, "set the variable HTTPS_PROXY=URL " + settingsLocation},
		{[]string{"install", "--https-proxy", "http://10.0.0.9:3128"}, "set the variable HTTPS_PROXY=URL " + settingsLocation},
		{[]string{"install", "--outbound-proxy-exceptions", "10.0.0.1"}, "set the variable NO_PROXY=LIST " + settingsLocation},
		{[]string{"install", "--no-proxy", "10.0.0.1"}, "set the variable NO_PROXY=LIST " + settingsLocation},
		{[]string{"update", "--version", "4.5.0"}, "the release server names the next release"},
		{[]string{"update", "--release", "4.5.1"}, "the release server names the next release"},
		{[]string{"update", "--release-manifest-sha256", strings.Repeat("0", 64)}, "the release server names the next release"},
		{[]string{"update", "--base-url", "https://mirror.example.test"}, "use --software-release-url URL"},
	} {
		t.Run(strings.Join(scenario.args, " "), func(t *testing.T) {
			environment, docker, _ := machineCommandEnvironment(t, server)
			var stdout, stderr bytes.Buffer

			code := run(scenario.args, environment, strings.NewReader(""), &stdout, &stderr)

			if code != 2 || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, docker ran %v; want the usage error 2 and nothing run", code, docker.Calls)
			}
			if !strings.Contains(stderr.String(), scenario.want) || !strings.Contains(stderr.String(), "Nothing was changed") {
				t.Fatalf("the refusal names %q:\n%s", scenario.want, stderr.String())
			}
			// No refusal names an option the install no longer takes as the
			// thing to use.
			refusal, _, _ := strings.Cut(stderr.String(), "\n")
			_, replacement, _ := strings.Cut(refusal, ": use ")
			for removed := range installRemovedFlags {
				if scenario.args[0] == "install" && strings.Contains(replacement, "--"+removed+" ") {
					t.Fatalf("the refusal names a removed option as the replacement:\n%s", refusal)
				}
			}
		})
	}
}

// TestANewInstallWritesItsOptionsIntoTheConfigFile: the addresses and the
// ports of an install are options. They become lines of the config file, the
// control plane's services get the addresses, and the install prints the
// address of the web UI.
func TestANewInstallWritesItsOptionsIntoTheConfigFile(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, _, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	options := []string{"install", "--api-address", "platform-4e2a.example.test", "--api-https-port", "8443", "--node-connect-address", "[fd00::5]",
		"--admin-address", "admin-4e2a.example.test", "--admin-https-port", "9443"}

	if code := run(options, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	file, _ := os.ReadFile(configFileOf(root))
	services, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/backend.generated.env"))
	compose, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"))
	for _, want := range []string{"API_ADDRESS=platform-4e2a.example.test", "NODE_CONNECT_ADDRESS=fd00::5", "ADMIN_ADDRESS=admin-4e2a.example.test"} {
		if !strings.Contains(string(file), "\n"+want+"\n") || !strings.Contains(string(services), "\n"+want+"\n") {
			t.Errorf("%s is not in the config file and in the services' settings:\n%s\n%s", want, file, services)
		}
	}
	for _, want := range []string{"API_HTTPS_PORT=8443", "ADMIN_HTTPS_PORT=9443"} {
		if !strings.Contains(string(file), "\n"+want+"\n") || !strings.Contains(string(compose), "\n"+want+"\n") {
			t.Errorf("%s is not in the config file and in the generated file:\n%s\n%s", want, file, compose)
		}
	}
	if !strings.Contains(stdout.String(), "Open https://admin-4e2a.example.test:9443/") {
		t.Errorf("the install does not print the address of the web UI:\n%s", stdout.String())
	}

	// Installing again with the same options, or none, changes nothing.
	for _, again := range [][]string{options, {"install"}} {
		stdout.Reset()
		if code := run(again, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("installing again: exit %d: %s", code, stderr.String())
		}
		if after, _ := os.ReadFile(configFileOf(root)); string(after) != string(file) {
			t.Errorf("installing again changed the config file:\n%s", after)
		}
		if !strings.Contains(stdout.String(), "Open https://admin-4e2a.example.test:9443/") {
			t.Errorf("installing again does not print the address of the web UI:\n%s", stdout.String())
		}
	}
}

// TestAConfigFileWrittenBeforeTheFirstInstallIsReadAndNotChanged: an
// unattended install writes the file first and installs without options.
func TestAConfigFileWrittenBeforeTheFirstInstallIsReadAndNotChanged(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, _, root := machineCommandEnvironment(t, server)
	content := "# written by our provisioning\nADMIN_HTTPS_PORT = 9443\nLOGIN_METHODS=\"oidc\"\nSOFTWARE_RELEASE_URL=" + environment.machine.distribution + "\n"
	if err := os.MkdirAll(filepath.Dir(configFileOf(root)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFileOf(root), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if after, _ := os.ReadFile(configFileOf(root)); string(after) != content {
		t.Errorf("the first install changed the config file:\n%s", after)
	}
	compose, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"))
	services, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/backend.generated.env"))
	if !strings.Contains(string(compose), "\nADMIN_HTTPS_PORT=9443\n") || !strings.Contains(string(services), "\nLOGIN_METHODS=oidc\n") {
		t.Errorf("the first install did not read the config file:\n%s\n%s", compose, services)
	}
	if !strings.Contains(stdout.String(), "Open https://10.0.4.10:9443/") {
		t.Errorf("the install does not print this machine's address with the file's port:\n%s", stdout.String())
	}
}

func TestStartStopAndStatusKeepTheControlPlaneAsTheOperatorAsked(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, root := machineCommandEnvironment(t, server)
	unit := &controlplane.FakeKeeperUnit{}
	environment.machine.unit = unit
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	if !slices.Equal(unit.Calls, []string{"install", "start"}) {
		t.Fatalf("the install must enable the unit, then start it once the install is done: %v", unit.Calls)
	}
	stopRecord := filepath.Join(root, "/var/lib/onprem-ai/control-plane/state/operator-stop.json")

	docker.Reset()
	stdout.Reset()
	if code := run([]string{"stop"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("stop: %s", stderr.String())
	}
	if _, err := os.Stat(stopRecord); err != nil || !slices.Contains(docker.Calls, "stop") || docker.Ran("remove") {
		t.Fatalf("stop must record itself and stop without removing: %v %v", docker.Calls, err)
	}
	if !strings.Contains(stdout.String(), "stays stopped after a reboot until sudo onprem-ai-ctl start") {
		t.Errorf("stop says how to start: %s", stdout.String())
	}

	stdout.Reset()
	docker.Services = []engine.ServiceState{{Service: "backend", State: "exited", ExitCode: 0}}
	if code := run([]string{"status"}, environment, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Fatalf("a stopped control plane's status exits 1, got %d", code)
	}
	if !strings.Contains(stdout.String(), "stopped by onprem-ai-ctl stop") || !strings.Contains(stdout.String(), "until sudo onprem-ai-ctl start") ||
		!strings.Contains(stdout.String(), "stopped (exit code 0)") {
		t.Errorf("status names the stop and the way back:\n%s", stdout.String())
	}

	docker.Reset()
	stdout.Reset()
	if code := run([]string{"start"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("start: %s", stderr.String())
	}
	if _, err := os.Stat(stopRecord); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("start left the stop record")
	}
	if !slices.Contains(docker.Calls, "start") || docker.Ran("pull") || !slices.Contains(unit.Calls, "start") {
		t.Fatalf("start must start the installed release without downloading and start the unit: %v %v", docker.Calls, unit.Calls)
	}

	stdout.Reset()
	docker.Services = []engine.ServiceState{{Service: "backend", State: "running", Health: "healthy"}, {Service: "init", State: "exited"}}
	if code := run([]string{"status", "--json"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("a healthy control plane's status exits 0, got %d: %s", code, stdout.String())
	}
	var status controlplane.Status
	if err := json.Unmarshal(stdout.Bytes(), &status); err != nil || status.Release != "4.5.0" || status.StoppedBy != nil || !status.Keeper.Active {
		t.Fatalf("status --json: %+v %v", status, err)
	}
}

func TestRunRefusesATerminal(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, _ := machineCommandEnvironment(t, server)
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("NOTIFY_SOCKET", "")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run"}, environment, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(stderr.String(), "sudo onprem-ai-ctl start") || len(docker.Calls) != 0 {
		t.Fatalf("run from a terminal must name start and run nothing: %s %v", stderr.String(), docker.Calls)
	}
}

// TestAHostUpdateInstallsAndStartsTheUnitThatKeepsTheControlPlaneRunning:
// an operator who updates on the machine gets the unit too, with the new
// release's program; the release notes promise it.
func TestAHostUpdateInstallsAndStartsTheUnitThatKeepsTheControlPlaneRunning(t *testing.T) {
	server := distributionServingReleases(t, "4.5.1", "4.5.0", "4.5.1")
	environment, _, _ := machineCommandEnvironment(t, server)
	unit := &controlplane.FakeKeeperUnit{}
	environment.machine.unit = unit
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	unit.Calls = nil
	if code := run([]string{"update"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("update: %s\n%s", stderr.String(), stdout.String())
	}
	if !slices.Equal(unit.Calls, []string{"install", "start"}) {
		t.Fatalf("a host update must install and start the unit: %v", unit.Calls)
	}
}

// TestTheOutboundProxyIsTheConfigFilesFromTheNewInstallOn walks the whole
// life of the two proxy settings: a new install takes
// HTTPS_PROXY and NO_PROXY as variables and writes them into the config
// file, a later run keeps both, a config file without the HTTPS_PROXY line
// removes the proxy alone, and a new exceptions list in the file replaces the
// saved one. The proxy address is never a host this test dials: the
// environment's transport carries the downloads, and what the test asserts
// is the saved setting and the output.
func TestTheOutboundProxyIsTheConfigFilesFromTheNewInstallOn(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, _, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	var printed strings.Builder
	install := func() {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("install: exit %d: %s", code, stderr.String())
		}
		printed.WriteString(stdout.String())
		printed.WriteString(stderr.String())
	}
	generated := func() string {
		t.Helper()
		saved, err := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"))
		if err != nil {
			t.Fatal(err)
		}
		return string(saved)
	}
	pair := []string{
		"HTTPS_PROXY=http://___probe___user:___probe___password@10.0.0.9:3128\n",
		"NO_PROXY=10.0.0.1,.internal.example.test\n",
	}

	environment.getenv = settingsInEnvironment(map[string]string{
		"HTTPS_PROXY": "http://___probe___user:___probe___password@10.0.0.9:3128", "NO_PROXY": "10.0.0.1,.internal.example.test",
	})
	install()
	configFile, _ := os.ReadFile(configFileOf(root))
	for _, want := range pair {
		if !strings.Contains(string(configFile), want) {
			t.Fatalf("the config file lacks %q:\n%s", want, configFile)
		}
		if !strings.Contains(generated(), want) {
			t.Fatalf("the generated file lacks %q:\n%s", want, generated())
		}
	}

	// A later run, without the variables, keeps both settings.
	environment.getenv = settingsInEnvironment(nil)
	install()
	for _, want := range pair {
		if !strings.Contains(generated(), want) {
			t.Errorf("a later run lost %q:\n%s", want, generated())
		}
	}

	// The config file without its HTTPS_PROXY line removes the proxy; the
	// exceptions it still names stay.
	editConfigFile(t, root, func(content string) string { return strings.Replace(content, pair[0], "", 1) })
	install()
	if strings.Contains(generated(), "HTTPS_PROXY=http") {
		t.Errorf("a config file without the line must remove the proxy:\n%s", generated())
	}
	if !strings.Contains(generated(), pair[1]) {
		t.Errorf("the exceptions must stay:\n%s", generated())
	}

	// A new exceptions list replaces the saved one without merging the two.
	editConfigFile(t, root, func(content string) string { return strings.Replace(content, pair[1], "NO_PROXY=10.0.0.2\n", 1) })
	install()
	if !strings.Contains(generated(), "NO_PROXY=10.0.0.2\n") ||
		strings.Contains(generated(), "10.0.0.1") || strings.Contains(generated(), ".internal.example.test") {
		t.Errorf("the exceptions list must be replaced, not merged:\n%s", generated())
	}

	if strings.Contains(printed.String(), "___probe___password") {
		t.Errorf("no line the command printed carries the proxy password:\n%s", printed.String())
	}
}

// TestAMachineWithoutTheConfigFileKeepsTheProxyInEffect: a machine installed
// before the config file existed has its proxy in the generated file only.
// An install takes no setting, so it keeps that proxy, and a variable changes
// nothing.
func TestAMachineWithoutTheConfigFileKeepsTheProxyInEffect(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, _, root := machineCommandEnvironment(t, server)
	environment.getenv = settingsInEnvironment(map[string]string{"HTTPS_PROXY": "http://10.0.0.9:3128", "NO_PROXY": "10.0.0.1"})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	withoutConfigFile(t, root)
	environment.getenv = settingsInEnvironment(map[string]string{"HTTPS_PROXY": "http://10.0.0.8:3128"})
	stdout.Reset()

	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("installing again: %s", stderr.String())
	}

	saved, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"))
	for _, want := range []string{"HTTPS_PROXY=http://10.0.0.9:3128\n", "NO_PROXY=10.0.0.1\n"} {
		if !strings.Contains(string(saved), want) {
			t.Errorf("the machine lost %q:\n%s", want, saved)
		}
	}
	if _, err := os.Stat(configFileOf(root)); err == nil {
		t.Error("an install on an installed machine wrote a config file")
	}
	if !strings.Contains(stdout.String(), "HTTPS_PROXY were not written") {
		t.Errorf("the install did not say that the variable was not used:\n%s", stdout.String())
	}
}

// TestTheProxyPasswordNeverReachesTheOutputOrAnErrorReport guards decision
// A run that fails with a defect writes an error report,
// and neither the lines the command printed nor the report's message and
// stack trace carry the proxy password.
func TestTheProxyPasswordNeverReachesTheOutputOrAnErrorReport(t *testing.T) {
	programIs(t, "4.5.0", "")
	server := distributionServingFiles(t, withManifestThatDiffersFromItsPublishedDigest("4.5.0"))
	environment, _, _ := machineCommandEnvironment(t, server)
	environment.getenv = settingsInEnvironment(map[string]string{"HTTPS_PROXY": "http://___probe___user:___probe___password@10.0.0.9:3128"})
	var stdout, stderr bytes.Buffer

	code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	store, _ := environment.errorReports()
	kept, _ := store.List()
	if len(kept) != 1 {
		t.Fatalf("one report was written, got %d", len(kept))
	}
	trace, _ := store.StackTrace(kept[0].Report.ErrorReportID)
	for name, text := range map[string]string{
		"stdout":                   stdout.String(),
		"stderr":                   stderr.String(),
		"the report's message":     kept[0].Report.Error.Message,
		"the report's stack trace": trace,
	} {
		if strings.Contains(text, "___probe___password") {
			t.Errorf("%s carries the proxy password:\n%s", name, text)
		}
	}
}

// TestAProxyVariableThatIsNotAProxyAddressIsRefusedBeforeAnythingRuns pins
// the classification of the variable's own value at a new install: an
// expected refusal that names the variable, the way to write a valid address
// and that nothing was changed, in the project's message layout and with the
// credentials removed, before anything runs; it writes no error report, so it
// names none, and it leaves no config file.
func TestAProxyVariableThatIsNotAProxyAddressIsRefusedBeforeAnythingRuns(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	for name, scenario := range map[string]struct {
		value string
		want  string
	}{
		"an https:// proxy":    {"https://10.0.0.9:3128", "names a https:// proxy"},
		"no host at all":       {"___probe___user:___probe___password@", "is not a proxy address"},
		"a scheme but no host": {"http://", "is not a proxy address"},
	} {
		t.Run(name, func(t *testing.T) {
			environment, docker, root := machineCommandEnvironment(t, server)
			environment.getenv = settingsInEnvironment(map[string]string{"HTTPS_PROXY": scenario.value})
			var stdout, stderr bytes.Buffer

			code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, docker ran %v; want the refusal before anything runs", code, docker.Calls)
			}
			if !assertPrintedMessageLayout(t, stderr.String()) {
				t.Errorf("a refusal names no error report file:\n%s", stderr.String())
			}
			for _, want := range []string{"Error:", "The variable HTTPS_PROXY", scenario.want, "Nothing was changed.",
				"Run the one-line installer again with HTTPS_PROXY=http://<host>:<port> before sh"} {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("the refusal lacks %q:\n%s", want, stderr.String())
				}
			}
			if strings.Contains(stdout.String()+stderr.String(), "___probe___password") {
				t.Fatalf("the refusal shows the proxy password:\n%s", stderr.String())
			}
			for _, written := range []string{filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"), configFileOf(root)} {
				if _, err := os.Stat(written); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a refused variable must write nothing (%s: %v)", written, err)
				}
			}
		})
	}
}

// TestASavedProxyThatIsNotAProxyAddressStopsInstallAndUpdate: a value the
// generated file holds that is not a proxy address stops the next install and
// the update with the file's name and the way to set or remove it, laid out
// in the project's message layout, before anything runs.
func TestASavedProxyThatIsNotAProxyAddressStopsInstallAndUpdate(t *testing.T) {
	server := distributionServingReleases(t, "4.5.1", "4.5.0", "4.5.1")
	environment, docker, root := machineCommandEnvironment(t, server)
	environment.getenv = settingsInEnvironment(map[string]string{"HTTPS_PROXY": "http://___probe___user:___probe___password@10.0.0.9:3128"})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	environment.getenv = settingsInEnvironment(nil)
	// A machine without the config file: the generated files are its settings.
	withoutConfigFile(t, root)
	dotEnv := filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env")
	saved, err := os.ReadFile(dotEnv)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := strings.Replace(string(saved), "http://___probe___user:___probe___password@10.0.0.9:3128",
		"___probe___user:___probe___password@", 1)
	if err := os.WriteFile(dotEnv, []byte(corrupted), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, command := range []string{"install", "update"} {
		t.Run(command, func(t *testing.T) {
			docker.Reset()
			stdout.Reset()
			stderr.Reset()

			code := run([]string{command}, environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, docker ran %v; want the refusal before anything runs", code, docker.Calls)
			}
			if !assertPrintedMessageLayout(t, stderr.String()) {
				t.Errorf("a refusal names no error report file:\n%s", stderr.String())
			}
			for _, want := range []string{
				"Error:",
				"HTTPS_PROXY in /var/lib/onprem-ai/control-plane/config.generated.env is not a proxy address",
				"Write HTTPS_PROXY=http://<host>:<port> in /etc/onprem-ai/control-plane/config.env",
				"Run sudo onprem-ai-ctl config apply",
			} {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("the refusal lacks %q:\n%s", want, stderr.String())
				}
			}
			if strings.Contains(stdout.String()+stderr.String(), "___probe___password") {
				t.Fatalf("the refusal shows the proxy password:\n%s", stderr.String())
			}
		})
	}
}

// TestUpdateCarriesTheSavedProxy: the update has no proxy options of its own;
// it resolves the saved pair and its downloads go on through the same
// transport the install's went through (the environment's test transport
// carries them here, so what the test proves is that the saved proxy is
// resolved and stands in the way of nothing).
func TestUpdateCarriesTheSavedProxy(t *testing.T) {
	server := distributionServingReleases(t, "4.5.1", "4.5.0", "4.5.1")
	environment, _, _ := machineCommandEnvironment(t, server)
	environment.getenv = settingsInEnvironment(map[string]string{
		"HTTPS_PROXY": "http://___probe___user:___probe___password@10.0.0.9:3128", "NO_PROXY": "10.0.0.1",
	})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"update"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("update: %s\n%s", stderr.String(), stdout.String())
	}
}

// startConnectProxy starts one in-process CONNECT forward proxy for the
// command line's tests of the install's proxy check.
func startConnectProxy(t *testing.T, options ...connectproxy.Option) *connectproxy.Proxy {
	t.Helper()
	proxy, err := connectproxy.Start(options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Stop)
	return proxy
}

// proxyTestPassword is the sign-in of every test proxy, unmistakably not a
// real one.
const proxyTestPassword = "___probe___proxy-secret"

// checkTargetHost is the host:port of the one request the proxy check makes,
// the release manifest's on the distribution service at baseURL.
func checkTargetHost(t *testing.T, baseURL string) string {
	t.Helper()
	target, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	return target.Host
}

// assertPrintedMessageLayout pins the project's operator-message layout
// (DEVELOPMENT.md, "Error messages: layout, length and cropping") on the
// message a machine command printed under its Error line: a first line that
// says what failed, Cause: with the reason, Fix: with the steps numbered
// from 1, and the error report the command wrote, when one was written, as
// the message's Report line with its whereabouts under it -- never a line
// after the message. It answers whether the message names a report.
func assertPrintedMessageLayout(t *testing.T, printed string) (reports bool) {
	t.Helper()
	const (
		errorLine = "\nError: "
		// under is the column every keyword line's text starts at, and the
		// column the lines under a keyword are indented to.
		under = "         "
	)
	at := strings.Index(printed, errorLine)
	if at < 0 {
		t.Fatalf("the command printed no Error line:\n%s", printed)
	}
	message := strings.TrimSuffix(printed[at+len(errorLine):], "\n")
	if len(message) > 1000 {
		t.Errorf("the message is %d characters, over the 1000 an operator message is written for:\n%s", len(message), message)
	}
	lines := strings.Split(message, "\n")
	if len(lines) < 3 || lines[0] == "" || strings.TrimSpace(lines[0]) != lines[0] {
		t.Fatalf("the first line must say what failed in one short sentence:\n%s", message)
	}
	if !strings.HasPrefix(lines[1], "Cause:   ") {
		t.Fatalf("the message has no Cause line:\n%s", message)
	}
	index := 2
	for index < len(lines) && strings.HasPrefix(lines[index], under) {
		index++
	}
	if index >= len(lines) || !strings.HasPrefix(lines[index], fmt.Sprintf("Fix:     %d. ", 1)) {
		t.Fatalf("the message has no Fix steps numbered from 1:\n%s", message)
	}
	index++
	for step := 2; index < len(lines) && strings.HasPrefix(lines[index], under); step++ {
		if !strings.HasPrefix(lines[index][len(under):], fmt.Sprintf("%d. ", step)) {
			t.Errorf("the Fix steps are not numbered in order; step %d is %q", step, lines[index])
		}
		index++
	}
	if index < len(lines) && strings.HasPrefix(lines[index], "Report:  ") {
		reports = true
		for index++; index < len(lines) && strings.HasPrefix(lines[index], under); index++ {
		}
	}
	if index < len(lines) && strings.HasPrefix(lines[index], "Context: ") {
		index++
	}
	if index != len(lines) {
		t.Errorf("the message holds lines beyond the layout: %v", lines[index:])
	}
	return reports
}

// operatorTrustFolder fills the machine's trusted-certificate-authorities
// folder with one certificate authority, as the operator does, and answers
// where it is.
func operatorTrustFolder(t *testing.T, root string, authority *testpki.Authority) string {
	t.Helper()
	folder := filepath.Join(root, controlplane.Layout{}.TrustedCertificateAuthoritiesDirectory())
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "operator-ca.pem"), []byte(authority.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
	return folder
}

// TestTheInstallProvesANewProxyBeforeItSavesIt checks the proxy at the
// command line: a new install given the variable HTTPS_PROXY makes one request
// to the software release URL through it before it saves anything. A proxy
// that cannot be reached, one that answers 407, and one that refuses the
// connection with its status each stop the install with the reason and the
// next step of the case in the project's message layout, write an error
// report whose id is the message's Report line -- never a line after the
// message -- and leave the generated file unwritten and no config file; the password
// never reaches a line.
func TestTheInstallProvesANewProxyBeforeItSavesIt(t *testing.T) {
	authority, err := testpki.NewAuthority("___probe___ distribution authority")
	if err != nil {
		t.Fatal(err)
	}
	server, baseURL := distributionServingTLS(t, "4.5.0", authority)
	target := checkTargetHost(t, baseURL)
	refusing := startConnectProxy(t, connectproxy.WithRefusal(http.StatusForbidden, "destination blocked by policy 7"))
	askingForSignIn := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyTestPassword))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	for name, scenario := range map[string]struct {
		proxyURL string
		want     []string
	}{
		"an unreachable proxy": {
			"http://proxyuser:" + proxyTestPassword + "@" + unreachable,
			[]string{"The control plane could not reach its proxy server at http://[REDACTED]@" + unreachable +
				" on the way to " + target + ".",
				"Check that the setting HTTPS_PROXY names the proxy this network uses and that the proxy is running",
				"If this network needs no proxy, leave HTTPS_PROXY out",
				"at a new install the one-line installer with the corrected variable before sh"},
		},
		"a proxy that answers 407": {
			askingForSignIn.URL("", ""),
			[]string{"The proxy server at http://" + askingForSignIn.Address() + " refused to open a connection to " + target + ".",
				"407 Proxy Authentication Required",
				`It answered: "sign in to the test proxy".`,
				"The proxy requires sign-in.",
				"Write the proxy's user name and password into the setting HTTPS_PROXY (http://user:password@<host>:<port>)"},
		},
		"a proxy that refuses the connection with its status": {
			refusing.URL("", ""),
			[]string{"The proxy server at http://" + refusing.Address() + " refused to open a connection to " + target + ".",
				"403 Forbidden",
				`It answered: "destination blocked by policy 7".`,
				"Ask the network team to allow connections to " + target + " through the proxy",
				"If this machine reaches " + target + " directly, name it in the setting NO_PROXY instead: NO_PROXY=localhost."},
		},
	} {
		t.Run(name, func(t *testing.T) {
			environment, docker, root := machineCommandEnvironment(t, server)
			environment.getenv = settingsInEnvironment(map[string]string{"SOFTWARE_RELEASE_URL": baseURL, "HTTPS_PROXY": scenario.proxyURL})
			var stdout, stderr bytes.Buffer

			code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			for _, want := range append(scenario.want, "Nothing was changed and nothing was saved.") {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("the error lacks %q:\n%s", want, stderr.String())
				}
			}
			if !strings.Contains(stdout.String(), "Testing the forward proxy http://") {
				t.Errorf("the install does not say the one request it makes:\n%s", stdout.String())
			}
			// The failure keeps one error report, whose file is the message's
			// Report line with what to do with it under it; the password
			// reaches neither the lines nor the report.
			store, _ := environment.errorReports()
			kept, _ := store.List()
			if len(kept) != 1 {
				t.Fatalf("one error report; got %d:\n%s", len(kept), stderr.String())
			}
			if !assertPrintedMessageLayout(t, stderr.String()) {
				t.Errorf("the written report is not named on the message's Report line:\n%s", stderr.String())
			}
			for _, want := range []string{
				"Report:  " + store.ArchivePath(kept[0].Report.ErrorReportID) + "\n",
				"         send this file to support",
			} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("the message's Report line lacks %q:\n%s", want, stderr.String())
				}
			}
			if strings.Contains(stderr.String(), "Error report "+kept[0].Report.ErrorReportID+" was") {
				t.Errorf("the report is a line after the message, want the message's Report line:\n%s", stderr.String())
			}
			trace, _ := store.StackTrace(kept[0].Report.ErrorReportID)
			for name, text := range map[string]string{
				"the lines":                stdout.String() + stderr.String(),
				"the report's message":     kept[0].Report.Error.Message,
				"the report's stack trace": trace,
			} {
				if strings.Contains(text, proxyTestPassword) {
					t.Errorf("%s carries the proxy password:\n%s", name, text)
				}
			}
			for _, written := range []string{filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"), configFileOf(root)} {
				if _, err := os.Stat(written); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the stopped install left %s (%v)", written, err)
				}
			}
			if docker.Ran("pull") || docker.Ran("start") {
				t.Errorf("the stopped install ran the stack: %v", docker.Calls)
			}
		})
	}
}

// TestTheInstallSavesAProxyThatCarriedOneRequestToTheSoftwareReleaseURL checks the command line: through a proxy that carries the
// one request, with the operator's own certificate authority trusted in
// addition to the machine's system roots, the install completes, saves the
// pair in the generated file, and never prints the proxy's password. A later
// run with a new value in the config file that cannot be proven stops before
// the generated file and keeps the saved pair.
func TestTheInstallSavesAProxyThatCarriedOneRequestToTheSoftwareReleaseURL(t *testing.T) {
	authority, err := testpki.NewAuthority("___probe___ distribution authority")
	if err != nil {
		t.Fatal(err)
	}
	server, baseURL := distributionServingTLS(t, "4.5.0", authority)
	environment, _, root := machineCommandEnvironment(t, server)
	operatorTrustFolder(t, root, authority)
	tunnel := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyTestPassword))
	dotEnv := filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env")
	environment.getenv = settingsInEnvironment(map[string]string{
		"SOFTWARE_RELEASE_URL": baseURL, "HTTPS_PROXY": tunnel.URL("proxyuser", proxyTestPassword),
	})
	var stdout, stderr bytes.Buffer

	code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Testing the forward proxy http://[REDACTED]@"+tunnel.Address()+" with one request to localhost.:") {
		t.Errorf("the install does not say the one request it makes, with the sign-in never shown:\n%s", stdout.String())
	}
	if tunnels := tunnel.Tunnels(); len(tunnels) != 1 || !strings.HasPrefix(tunnels[0], "localhost.:") {
		t.Fatalf("the proxy tunneled %v, want the one request to the software release URL", tunnels)
	}
	saved, err := os.ReadFile(dotEnv)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "HTTPS_PROXY="+tunnel.URL("proxyuser", proxyTestPassword)+"\n") {
		t.Fatalf("the generated file lacks the proxy the request proved:\n%s", saved)
	}
	if strings.Contains(stdout.String()+stderr.String(), proxyTestPassword) {
		t.Fatalf("a line carries the proxy password:\n%s%s", stdout.String(), stderr.String())
	}

	// The proxy dies, and the administrator writes a new value into the
	// config file. A value that cannot be proven stops the install before
	// the generated file, which keeps the saved pair.
	environment.getenv = settingsInEnvironment(nil)
	tunnel.Stop()
	editConfigFile(t, root, func(content string) string {
		return strings.Replace(content, tunnel.URL("proxyuser", proxyTestPassword), "http://"+tunnel.Address(), 1)
	})
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 || !strings.Contains(stderr.String(), "could not reach its proxy server") {
		t.Fatalf("exit %d, want the unreachable refusal:\n%s", code, stderr.String())
	}
	if after, err := os.ReadFile(dotEnv); err != nil || string(after) != string(saved) {
		t.Errorf("the stopped install changed the generated file:\n%s", after)
	}
}

// doctorJSONAnswer is the JSON `onprem-ai-ctl doctor --json` prints.
type doctorJSONAnswer struct {
	OK                            bool                                       `json:"ok"`
	Checks                        []controlplane.Check                       `json:"checks"`
	OutboundProxyURL              *string                                    `json:"outbound_proxy_url"`
	OutboundProxyExceptions       *string                                    `json:"outbound_proxy_exceptions"`
	OutboundProxyCheck            *controlplane.Check                        `json:"outbound_proxy_check"`
	TrustedCertificateAuthorities []controlplane.TrustedCertificateAuthority `json:"trusted_certificate_authorities"`
}

// doctorEnvironment installs a control plane whose saved forward proxy was
// proven, as the doctor's own tests need it: a TLS distribution service
// whose authority is in the install directory's
// trusted-certificate-authorities folder, and a live CONNECT proxy the
// install's request went through.
func doctorEnvironment(t *testing.T) (controlPlaneEnvironmentValues, *connectproxy.Proxy, *testpki.Authority, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	authority, err := testpki.NewAuthority("___probe___ distribution authority")
	if err != nil {
		t.Fatal(err)
	}
	server, baseURL := distributionServingTLS(t, "4.5.0", authority)
	environment, docker, root := machineCommandEnvironment(t, server)
	// Docker has its own proxy setting, as the guide "Outbound proxy" says.
	docker.ProxySetting = engine.EngineProxySetting{HTTPSProxy: "http://10.0.0.9:3128"}
	operatorTrustFolder(t, root, authority)
	tunnel := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyTestPassword))
	environment.getenv = settingsInEnvironment(map[string]string{
		"SOFTWARE_RELEASE_URL": baseURL, "HTTPS_PROXY": tunnel.URL("proxyuser", proxyTestPassword), "NO_PROXY": "10.0.0.1",
	})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	environment.getenv = os.Getenv
	docker.Services = []engine.ServiceState{
		{Service: "backend", State: "running", Health: "healthy"},
		{Service: "init", State: "exited", ExitCode: 0},
	}
	docker.Reset()
	return environment, tunnel, authority, &stdout, &stderr
}

// TestDoctorPrintsTheSavedProxyAndTheTrustedAuthoritiesAsJson checks the command line:
// after an install that proved
// and saved a forward proxy, doctor --json prints the findings with the
// saved proxy and the trusted certificate authorities as fields of their
// own, the proxy's password never shown, and the result of the doctor's own
// one request through the proxy to the software release URL.
func TestDoctorPrintsTheSavedProxyAndTheTrustedAuthoritiesAsJson(t *testing.T) {
	environment, tunnel, authority, stdout, stderr := doctorEnvironment(t)

	// The test machine cannot give the postgres secret its owner, as the
	// doctor's own test of the whole report notes, so the doctor exits 1
	// with that one finding; every other check, and the fields below, hold.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"doctor", "--json"}, environment, strings.NewReader(""), stdout, stderr); code != 1 {
		t.Fatalf("doctor --json: exit %d: %s%s", code, stdout.String(), stderr.String())
	}
	var answer doctorJSONAnswer
	if err := json.Unmarshal(stdout.Bytes(), &answer); err != nil {
		t.Fatalf("doctor --json did not print JSON: %v\n%s", err, stdout.String())
	}
	for _, check := range answer.Checks {
		if !check.OK && check.Name != "secrets" {
			t.Errorf("a check beyond the test machine's own secrets finding failed: %+v", check)
		}
	}
	if answer.OutboundProxyURL == nil || *answer.OutboundProxyURL != "http://[REDACTED]@"+tunnel.Address() {
		t.Errorf("the saved proxy address is %v, want the redacted one", answer.OutboundProxyURL)
	}
	if answer.OutboundProxyExceptions == nil || *answer.OutboundProxyExceptions != "10.0.0.1" {
		t.Errorf("the saved exceptions is %v, want 10.0.0.1", answer.OutboundProxyExceptions)
	}
	if answer.OutboundProxyCheck == nil || !answer.OutboundProxyCheck.OK ||
		!strings.Contains(answer.OutboundProxyCheck.Detail, "one request to localhost.:") ||
		!strings.Contains(answer.OutboundProxyCheck.Detail, "through the proxy was answered") {
		t.Errorf("the request's result is not a field of its own: %+v", answer.OutboundProxyCheck)
	}
	if answer.OutboundProxyCheck.Report != "" {
		t.Errorf("an answered request names an error report: %+v", answer.OutboundProxyCheck)
	}
	if len(answer.TrustedCertificateAuthorities) != 1 ||
		answer.TrustedCertificateAuthorities[0].File != "operator-ca.pem" ||
		answer.TrustedCertificateAuthorities[0].Subject != authority.Certificate.Subject.String() ||
		answer.TrustedCertificateAuthorities[0].Expiry != authority.Certificate.NotAfter.Format(time.RFC3339) {
		t.Errorf("the trusted certificate authorities are wrong: %+v", answer.TrustedCertificateAuthorities)
	}
	if strings.Contains(stdout.String(), proxyTestPassword) {
		t.Errorf("the JSON carries the proxy password:\n%s", stdout.String())
	}
	// The doctor made its own request through the proxy, after the install's.
	if tunnels := tunnel.Tunnels(); len(tunnels) != 2 {
		t.Fatalf("the proxy tunneled %v, want the install's request and the doctor's", tunnels)
	}
}

// TestDoctorNamesTheErrorReportOfAProxyThatFailedTheRequest pins the report
// rule where the doctor meets it: when the doctor's one request through the
// saved proxy fails, the check line keeps the doctor's format and carries the
// install's refusal in the project's message layout under it, the failure
// also writes an error report whose id is the check's Report line, --json
// carries the id on the check, and the password reaches neither the lines
// nor the report.
func TestDoctorNamesTheErrorReportOfAProxyThatFailedTheRequest(t *testing.T) {
	environment, tunnel, _, stdout, stderr := doctorEnvironment(t)
	// The proxy dies; the doctor's one request through it cannot be made.
	tunnel.Stop()
	stdout.Reset()
	stderr.Reset()

	if code := run([]string{"doctor"}, environment, strings.NewReader(""), stdout, stderr); code != 1 {
		t.Fatalf("a failed request must fail the doctor, exit %d:\n%s%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "could not reach its proxy server") ||
		!strings.Contains(stdout.String(), "Nothing was changed and nothing was saved.") {
		t.Fatalf("the doctor does not carry the install's refusal:\n%s", stdout.String())
	}
	store, _ := environment.errorReports()
	kept, _ := store.List()
	if len(kept) != 1 {
		t.Fatalf("the failed request wrote %d reports, want one", len(kept))
	}
	// The check line keeps its format and says what failed on itself; the
	// layout is under it, with the report's file as its Report line.
	for _, want := range []string{
		"FAIL " + controlplane.OutboundProxyCheckName + ": The control plane could not reach its proxy server",
		"\n     Cause:   ",
		"\n     Fix:     1. ",
		"\n     Report:  " + store.ArchivePath(kept[0].Report.ErrorReportID) + "\n",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("the doctor's findings do not carry the refusal in the project's layout, with the report's file as its Report line; they lack %q:\n%s", want, stdout.String())
		}
	}
	trace, _ := store.StackTrace(kept[0].Report.ErrorReportID)
	for name, text := range map[string]string{
		"the lines":                stdout.String() + stderr.String(),
		"the report's message":     kept[0].Report.Error.Message,
		"the report's stack trace": trace,
	} {
		if strings.Contains(text, proxyTestPassword) {
			t.Errorf("%s carries the proxy password:\n%s", name, text)
		}
	}

	// --json carries the report's id on the check, and the repeated failure
	// coalesces into the same report.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"doctor", "--json"}, environment, strings.NewReader(""), stdout, stderr); code != 1 {
		t.Fatalf("a failed request must fail the doctor, exit %d:\n%s%s", code, stdout.String(), stderr.String())
	}
	var answer doctorJSONAnswer
	if err := json.Unmarshal(stdout.Bytes(), &answer); err != nil {
		t.Fatalf("doctor --json did not print JSON: %v\n%s", err, stdout.String())
	}
	if answer.OutboundProxyCheck == nil || answer.OutboundProxyCheck.OK ||
		answer.OutboundProxyCheck.Report != kept[0].Report.ErrorReportID {
		t.Fatalf("the failed request's check does not carry its report's id:\n%+v\n%s", answer.OutboundProxyCheck, stdout.String())
	}
	if keptAgain, _ := store.List(); len(keptAgain) != 1 {
		t.Fatalf("the repeated failure wrote another report, want it coalesced: %d", len(keptAgain))
	}
	if strings.Contains(stdout.String(), proxyTestPassword) {
		t.Errorf("the JSON carries the proxy password:\n%s", stdout.String())
	}
}

// withoutConfigFile removes the config file the first install wrote: the
// machine is then one installed before the file existed.
func withoutConfigFile(t *testing.T, root string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, "/etc/onprem-ai/control-plane/config.env")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestANewInstallWritesTheSettingsTheEnvironmentNamesIntoTheConfigFile(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, _, root := machineCommandEnvironment(t, server)
	environment.getenv = func(name string) string {
		return map[string]string{"API_TRUSTED_PROXY_ADDRESSES": "10.0.0.2", "LOGIN_METHODS": "oidc", "ADMIN_HTTPS_PORT": "9443", "PATH": "/usr/bin"}[name]
	}
	var stdout, stderr bytes.Buffer

	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr.String())
	}

	file, err := os.ReadFile(filepath.Join(root, "/etc/onprem-ai/control-plane/config.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"API_TRUSTED_PROXY_ADDRESSES=10.0.0.2\n", "LOGIN_METHODS=oidc\n", "ADMIN_HTTPS_PORT=9443\n"} {
		if !strings.Contains(string(file), want) {
			t.Errorf("the config file lacks %q:\n%s", want, file)
		}
	}
	if strings.Contains(string(file), "PATH") {
		t.Errorf("the config file took a variable that is not a setting:\n%s", file)
	}
	// The file is the source: the generated files hold what it says.
	generated, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"))
	if !strings.Contains(string(generated), "API_TRUSTED_PROXY_ADDRESSES=10.0.0.2\n") || !strings.Contains(string(generated), "ADMIN_HTTPS_PORT=9443\n") {
		t.Errorf("the generated file is not the config file's settings:\n%s", generated)
	}
	services, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/backend.generated.env"))
	if !strings.Contains(string(services), "LOGIN_METHODS=oidc\n") {
		t.Errorf("the services' settings lack the sign-in setting:\n%s", services)
	}

	// On the installed machine the file is the administrator's: a variable
	// changes nothing, and the install says so.
	environment.getenv = func(name string) string {
		return map[string]string{"API_TRUSTED_PROXY_ADDRESSES": "10.0.0.99"}[name]
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("installing again: exit %d\n%s", code, stderr.String())
	}
	after, _ := os.ReadFile(filepath.Join(root, "/etc/onprem-ai/control-plane/config.env"))
	if string(after) != string(file) {
		t.Errorf("installing again changed the config file:\n%s", after)
	}
	if !strings.Contains(stdout.String(), "API_TRUSTED_PROXY_ADDRESSES were not written") {
		t.Errorf("the install did not say that the variable was not used:\n%s", stdout.String())
	}
}

func TestInstallPrintsTheSettingsTheEnvironmentNames(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, root := machineCommandEnvironment(t, server)
	environment.getenv = func(name string) string {
		return map[string]string{"https_proxy": "http://10.0.0.9:3128", "API_HTTPS_PORT": "8443", "HOME": "/root"}[name]
	}
	var stdout, stderr bytes.Buffer

	code := run([]string{"install", "--print-settings-from-environment"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 || stdout.String() != "API_HTTPS_PORT=8443\nHTTPS_PROXY=http://10.0.0.9:3128\n" {
		t.Fatalf("exit %d, printed %q\n%s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(root, "/etc/onprem-ai")); err == nil || len(docker.Calls) != 0 {
		t.Errorf("printing the settings changed the machine: %v", docker.Calls)
	}
}

// TestTheOptionsAreCheckedBeforeRootIsAskedFor: the one-line installer asks for
// the settings as the person who runs it, with the options it will pass on. A
// certificate file only root can read is no mistake here.
func TestTheOptionsAreCheckedBeforeRootIsAskedFor(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	for name, scenario := range map[string]struct {
		options []string
		code    int
		want    string
	}{
		"good options":           {[]string{"--api-address", "ai.example.com", "--api-https-port", "8443"}, 0, ""},
		"a certificate":          {[]string{"--tls-certificate-file", "/root/c.pem", "--tls-private-key-file", "/root/k.pem"}, 0, ""},
		"an address with a port": {[]string{"--api-address", "ai.example.com:8443"}, 1, "API_ADDRESS"},
		"a port that is none":    {[]string{"--admin-https-port", "admin"}, 1, "ADMIN_HTTPS_PORT=admin is not a port"},
	} {
		t.Run(name, func(t *testing.T) {
			environment, docker, root := machineCommandEnvironment(t, server)
			environment.getenv = func(string) string { return "" }
			var stdout, stderr bytes.Buffer
			code := run(append([]string{"install", "--print-settings-from-environment"}, scenario.options...), environment, strings.NewReader(""), &stdout, &stderr)
			if code != scenario.code || !strings.Contains(stderr.String(), scenario.want) || stdout.Len() != 0 {
				t.Errorf("exit %d, printed %q\n%s", code, stdout.String(), stderr.String())
			}
			if _, err := os.Stat(filepath.Join(root, "/etc/onprem-ai")); err == nil || len(docker.Calls) != 0 {
				t.Errorf("checking the options changed the machine: %v", docker.Calls)
			}
		})
	}
}

// TestAVariableAndAnOptionThatDifferAreRefused: nothing says which of the two
// is meant, so the refusal names both and nothing is written.
func TestAVariableAndAnOptionThatDifferAreRefused(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	for name, scenario := range map[string]struct {
		variables map[string]string
		options   []string
		want      []string
	}{
		"the port": {map[string]string{"ADMIN_HTTPS_PORT": "8443"}, []string{"--admin-https-port", "9443"}, []string{"--admin-https-port", "ADMIN_HTTPS_PORT"}},
		"the port under its earlier name": {map[string]string{"CONTROL_PLANE_PORT": "8443"}, []string{"--admin-https-port", "9443"},
			[]string{"--admin-https-port", "ADMIN_HTTPS_PORT"}},
		"the software release URL": {map[string]string{"SOFTWARE_RELEASE_URL": "https://mirror.example.test"}, []string{"--software-release-url", "https://get.onprem.ai"},
			[]string{"--software-release-url", "SOFTWARE_RELEASE_URL"}},
	} {
		t.Run(name, func(t *testing.T) {
			environment, docker, root := machineCommandEnvironment(t, server)
			environment.getenv = settingsInEnvironment(scenario.variables)
			var stdout, stderr bytes.Buffer

			code := run(append([]string{"install"}, scenario.options...), environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, docker ran %v: want the refusal and nothing run", code, docker.Calls)
			}
			assertPrintedMessageLayout(t, stderr.String())
			for _, want := range append(scenario.want, "give two values for one setting", "Nothing was changed.") {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("the refusal lacks %q:\n%s", want, stderr.String())
				}
			}
			if _, err := os.Stat(configFileOf(root)); err == nil {
				t.Error("the refusal wrote the config file")
			}
		})
	}
}

// TestAnOptionThatCannotBeAppliedIsRefusedWithWhatToWrite: an address with a
// protocol or a port names the options' settings, and nothing is written.
func TestAnOptionThatCannotBeAppliedIsRefusedWithWhatToWrite(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer

	code := run([]string{"install", "--api-address", "https://platform.example.test:8443"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 || len(docker.Calls) != 0 ||
		!strings.Contains(stderr.String(), "holds a protocol and a port: write API_ADDRESS=platform.example.test and API_HTTPS_PORT=8443") {
		t.Fatalf("exit %d, docker ran %v, want the refusal with what to write:\n%s", code, docker.Calls, stderr.String())
	}
	if _, err := os.Stat(configFileOf(root)); err == nil {
		t.Error("the refusal wrote the config file")
	}
}

// TestASavedCopyOfAnEarlierOneLineInstallerIsRefused: it hands its options
// over in variables this release does not read, so they would be lost.
func TestASavedCopyOfAnEarlierOneLineInstallerIsRefused(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	for _, arguments := range [][]string{{"install"}, {"install", "--print-settings-from-environment"}} {
		environment, docker, root := machineCommandEnvironment(t, server)
		// Run without an option, it sets the variables all the same, empty; asked
		// the way the program itself asks.
		t.Setenv("INSTALL_SCRIPT_OPTION_CONTROL_PLANE_ADMIN_ADDRESS", "")
		environment.isSet = controlPlaneEnvironment().isSet
		var stdout, stderr bytes.Buffer

		code := run(arguments, environment, strings.NewReader(""), &stdout, &stderr)

		if code != 1 || stdout.Len() != 0 || len(docker.Calls) != 0 || !strings.Contains(stderr.String(), "This copy of the one-line installer is too old") {
			t.Fatalf("%v: exit %d, printed %q, want the refusal:\n%s", arguments, code, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(configFileOf(root)); err == nil {
			t.Error("the refusal wrote the config file")
		}
	}
}

// TestAnInstallThatFailsBeforeItRecordsAReleaseRemovesTheConfigFileItWrote: while
// the machine is still a new install, a failed install removes the config
// file it wrote, and the next run writes it again from its own variables.
func TestAnInstallThatFailsBeforeItRecordsAReleaseRemovesTheConfigFileItWrote(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, root := machineCommandEnvironment(t, server)
	environment.getenv = settingsInEnvironment(map[string]string{"API_HTTPS_PORT": "8443"})
	docker.Fail = func(operation string) error {
		if operation == "check" {
			return &engine.CheckError{Code: "docker-not-running", Message: "___probe___ the daemon does not answer"}
		}
		return nil
	}
	var stdout, stderr bytes.Buffer

	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code == 0 {
		t.Fatal("want the install to fail")
	}
	if release, _ := installedOn(t, root); release != "" {
		t.Fatalf("the failure came after the record of release %q: this test needs one before it", release)
	}
	if _, err := os.Stat(configFileOf(root)); err == nil {
		t.Error("the failed install left the config file it wrote: the next run's variables would not be written")
	}

	// The next run, with another value, writes the file again.
	docker.Fail = nil
	environment.getenv = settingsInEnvironment(map[string]string{"API_HTTPS_PORT": "9443"})
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("the next run: %s", stderr.String())
	}
	if file, _ := os.ReadFile(configFileOf(root)); !strings.Contains(string(file), "API_HTTPS_PORT=9443\n") {
		t.Errorf("the next run did not write its own variable:\n%s", file)
	}
}

// TestAnInstallThatFailsAfterItRecordedAReleaseKeepsTheConfigFile: once a
// release is recorded, the machine is no new install any more, so the next
// run writes no config file. The file of the failed run is then the only home
// of the settings: it stays, and the next run with the same variables works
// from it.
func TestAnInstallThatFailsAfterItRecordedAReleaseKeepsTheConfigFile(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, root := machineCommandEnvironment(t, server)
	environment.getenv = settingsInEnvironment(map[string]string{"API_HTTPS_PORT": "8443"})
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "start") {
			return errors.New("___probe___ not healthy")
		}
		return nil
	}
	var stdout, stderr bytes.Buffer

	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code == 0 {
		t.Fatal("want the install to fail")
	}
	if release, _ := installedOn(t, root); release != "4.5.0" {
		t.Fatalf("the failure came before the record (release %q): this test needs one after it", release)
	}
	file, err := os.ReadFile(configFileOf(root))
	if err != nil || !strings.Contains(string(file), "API_HTTPS_PORT=8443\n") {
		t.Fatalf("the failed install removed the config file, the only home of the settings (%v):\n%s", err, file)
	}

	docker.Fail = nil
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("the second run with the same variables: %s", stderr.String())
	}
	generated, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"))
	if !strings.Contains(string(generated), "API_HTTPS_PORT=8443\n") {
		t.Errorf("the second run lost the setting:\n%s", generated)
	}
	if after, _ := os.ReadFile(configFileOf(root)); string(after) != string(file) {
		t.Errorf("the second run changed the config file:\n%s", after)
	}
}

// TestAnOptionThatDiffersFromTheConfigFileIsRefused: on a machine where the
// config file exists, the file is the settings. An option that gives another
// value is refused before anything runs, with the option and the file named. A
// missing line means the default. The same value, and a plain variable, are no
// refusal.
func TestAnOptionThatDiffersFromTheConfigFileIsRefused(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, root := machineCommandEnvironment(t, server)
	environment.getenv = settingsInEnvironment(map[string]string{"HTTPS_PROXY": "http://___probe___user:___probe___password@10.0.0.9:3128"})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	before, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"))

	for name, scenario := range map[string]struct{ options, want []string }{
		"an address the file does not name": {[]string{"--api-address", "platform.example.test"},
			[]string{"The option --api-address differs from the config file.", "API_ADDRESS is not set", "/etc/onprem-ai/control-plane/config.env"}},
		"another port than the default of the missing line": {[]string{"--api-https-port", "8443"},
			[]string{"--api-https-port", "The option gives API_HTTPS_PORT=8443.", "API_HTTPS_PORT is not set, so it is the default 443"}},
	} {
		t.Run(name, func(t *testing.T) {
			docker.Reset()
			stdout.Reset()
			stderr.Reset()

			code := run(append([]string{"install"}, scenario.options...), environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, docker ran %v; want the refusal before anything runs\n%s", code, docker.Calls, stderr.String())
			}
			if !assertPrintedMessageLayout(t, stderr.String()) {
				t.Errorf("an expected refusal names no error report file:\n%s", stderr.String())
			}
			for _, want := range append(scenario.want, "Nothing was changed.", "run the install again without") {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("the refusal lacks %q:\n%s", want, stderr.String())
				}
			}
			if strings.Contains(stdout.String()+stderr.String(), "___probe___password") {
				t.Errorf("the refusal shows a proxy password:\n%s", stderr.String())
			}
			if after, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env")); string(after) != string(before) {
				t.Errorf("the refused install changed the generated file")
			}
		})
	}

	// The option with the file's own value installs again, and a plain
	// variable beside it is named as not used, unless the file holds its value.
	environment.getenv = settingsInEnvironment(map[string]string{
		"HTTPS_PROXY": "http://___probe___user:___probe___password@10.0.0.9:3128", "API_HTTPS_PORT": "443", "LOGIN_METHODS": "oidc",
	})
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"install", "--api-https-port", "443"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("an option with the file's own value was refused: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "The variables LOGIN_METHODS were not written") {
		t.Errorf("the install did not name exactly the variable it did not use:\n%s", stdout.String())
	}
}

// TestTheInstallSaysWhichProxyItUsesAndWhereItCameFrom: a new install takes
// the shell's proxy and saves it; from then on the config file's is the one in
// use, and an equivalent value in the shell is no difference.
func TestTheInstallSaysWhichProxyItUsesAndWhereItCameFrom(t *testing.T) {
	const file = "/etc/onprem-ai/control-plane/config.env"
	const proxy = "http://___probe___user:___probe___password@10.0.0.9:3128"
	for name, scenario := range map[string]struct {
		first, second         map[string]string
		wantFirst, wantSecond string
		warned                bool
	}{
		"a proxy with exceptions": {
			map[string]string{"https_proxy": proxy, "no_proxy": "10.0.0.0/8,.example.test"},
			map[string]string{"HTTPS_PROXY": proxy + "/", "NO_PROXY": ".example.test, 10.0.0.0/8"},
			"==> Outbound proxy: http://[REDACTED]@10.0.0.9:3128, not for 10.0.0.0/8,.example.test (from your shell, saved in " + file + ")\n",
			"==> Outbound proxy: http://[REDACTED]@10.0.0.9:3128, not for 10.0.0.0/8,.example.test (from " + file + ")\n",
			false,
		},
		"no proxy": {
			nil, nil,
			"==> Outbound proxy: none, every connection goes directly (HTTPS_PROXY is not set in your shell)\n",
			"==> Outbound proxy: none, every connection goes directly (HTTPS_PROXY is not set in " + file + ")\n",
			false,
		},
		"only HTTP_PROXY": {
			map[string]string{"HTTP_PROXY": "http://10.0.0.9:3128"}, nil,
			"HTTPS_PROXY is not set in your shell", "HTTPS_PROXY is not set in " + file,
			true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			environment, _, _ := machineCommandEnvironment(t, distributionServing(t, "4.5.0"))
			for _, step := range []struct {
				variables map[string]string
				want      string
			}{{scenario.first, scenario.wantFirst}, {scenario.second, scenario.wantSecond}} {
				environment.getenv = settingsInEnvironment(step.variables)
				var stdout, stderr bytes.Buffer
				if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
					t.Fatalf("install: %s", stderr.String())
				}
				if !strings.Contains(stdout.String(), step.want) {
					t.Errorf("the install does not say %q:\n%s", step.want, stdout.String())
				}
				if strings.Contains(stdout.String(), "were not written") {
					t.Errorf("a value the file holds already was called not used:\n%s", stdout.String())
				}
				if warned := strings.Contains(stdout.String(), "Warning: HTTP_PROXY is set and HTTPS_PROXY is not."); warned != scenario.warned {
					t.Errorf("warned about HTTP_PROXY alone: %v, want %v:\n%s", warned, scenario.warned, stdout.String())
				}
				if strings.Contains(stdout.String(), "___probe___password") {
					t.Errorf("the proxy password was printed:\n%s", stdout.String())
				}
			}
		})
	}
}

// TestTwoDifferentProxiesInTheShellAreRefused: both spellings of one variable
// with two values name the shell, and nothing is written; an installed
// control plane does not read them, so it is not refused.
func TestTwoDifferentProxiesInTheShellAreRefused(t *testing.T) {
	environment, docker, root := machineCommandEnvironment(t, distributionServing(t, "4.5.0"))
	two := settingsInEnvironment(map[string]string{"HTTPS_PROXY": "http://10.0.0.9:3128", "https_proxy": "http://___probe___user:___probe___password@10.0.0.8:3128"})
	environment.getenv = two
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 1 || len(docker.Calls) != 0 {
		t.Fatalf("exit %d, docker ran %v; want the refusal before anything runs", code, docker.Calls)
	}
	assertPrintedMessageLayout(t, stderr.String())
	for _, want := range []string{"HTTPS_PROXY and https_proxy are both set in your shell", "[REDACTED]@10.0.0.8:3128", "unset https_proxy", "Nothing was changed."} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the refusal lacks %q:\n%s", want, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "___probe___password") {
		t.Errorf("the refusal shows the proxy password:\n%s", stderr.String())
	}
	if _, err := os.Stat(configFileOf(root)); err == nil {
		t.Error("the refused install wrote a config file")
	}

	environment.getenv = settingsInEnvironment(nil)
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	environment.getenv = two
	stderr.Reset()
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("an installed control plane does not use the shell's proxy, but refused it: %s", stderr.String())
	}
}

func TestVersionPrintsTheReleaseAndWithBuildTheCandidateItWasBuiltAs(t *testing.T) {
	previous := version.ReleaseCandidateVersion
	t.Cleanup(func() { version.ReleaseCandidateVersion = previous })
	environment := testControlPlaneEnvironment(t, distributionServing(t, "4.5.0"))
	printed := func(args ...string) string {
		var stdout, stderr bytes.Buffer
		if code := run(args, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("%v: exit %d\n%s", args, code, stderr.String())
		}
		return stdout.String()
	}
	version.ReleaseCandidateVersion = version.StableReleaseVersion + "-rc.2"
	// Programs read the first form: it never names the candidate.
	if got, want := printed("version"), "onprem-ai-ctl "+version.StableReleaseVersion+"\n"; got != want {
		t.Errorf("version printed %q, want %q", got, want)
	}
	if got, want := printed("version", "--build"), "onprem-ai-ctl "+version.StableReleaseVersion+" (built as "+version.StableReleaseVersion+"-rc.2)\n"; got != want {
		t.Errorf("version --build printed %q, want %q", got, want)
	}
	// A build that is not a release candidate has no candidate version, and
	// says so: no invented value.
	version.ReleaseCandidateVersion = ""
	if got := printed("version", "--build"); !strings.Contains(got, "not built as a release candidate") {
		t.Errorf("version --build of a build that is no candidate printed %q", got)
	}
}

// TestANewInstallRefusesAVariableThatCannotBeASetting: a variable whose value
// cannot be applied is refused as a variable, with the way to give it again,
// before anything runs; the refused install leaves no config file.
// TestANewInstallOnAPortOfAnotherProgramChangesNothing: another web server on 443 is
// the common case. The options, the defaults and a file written beforehand are
// refused before anything is downloaded, and the message names a next step that a
// machine without a control plane has.
func TestANewInstallOnAPortOfAnotherProgramChangesNothing(t *testing.T) {
	for name, scenario := range map[string]struct {
		options []string
		file    string
		want    []string
	}{
		"the default port": {nil, "", []string{"The settings of this install cannot be applied.", "API_HTTPS_PORT=443: the program ___probe___",
			"Stop the program, or choose another port: --api-https-port, --node-connect-https-port, --admin-https-port or --api-http-port", "Run the install again"}},
		"an option": {[]string{"--api-https-port", "8443", "--node-connect-https-port", "443"}, "", []string{"NODE_CONNECT_HTTPS_PORT=443: the program ___probe___"}},
		"a file written beforehand": {nil, "# ours\nADMIN_HTTPS_PORT=443\nAPI_HTTPS_PORT=8443\n", []string{"The control plane was not installed: the config file /etc/onprem-ai/control-plane/config.env cannot be used. Nothing was changed.",
			"line 2: ADMIN_HTTPS_PORT=443: the program ___probe___", "Run the install again"}},
	} {
		t.Run(name, func(t *testing.T) {
			server := distributionServing(t, "4.5.0")
			environment, docker, root := machineCommandEnvironment(t, server)
			environment.machine.machine.PortHolder = func(port int) (string, bool) { return "the program ___probe___ (process 812)", port == 443 }
			if scenario.file != "" {
				if err := os.MkdirAll(filepath.Dir(configFileOf(root)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(configFileOf(root), []byte(scenario.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer

			code := run(append([]string{"install"}, scenario.options...), environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, docker ran %v; want the refusal before anything runs", code, docker.Calls)
			}
			for _, want := range scenario.want {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("the refusal lacks %q:\n%s", want, stderr.String())
				}
			}
			if strings.Contains(stderr.String(), "config apply") {
				t.Errorf("the refusal names a command that needs an installed control plane:\n%s", stderr.String())
			}
			if after, _ := os.ReadFile(configFileOf(root)); string(after) != scenario.file {
				t.Errorf("the refused install left another config file:\n%s", after)
			}
		})
	}
}

// TestANewInstallHasNoPreviousPort: inference nodes of a new control plane know no
// other port, so none is kept open, and 443 is free for the web UI.
func TestANewInstallHasNoPreviousPort(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, _, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer

	code := run([]string{"install", "--admin-https-port", "443", "--api-https-port", "8443", "--node-connect-https-port", "9443"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	compose, _ := os.ReadFile(filepath.Join(root, "/var/lib/onprem-ai/control-plane/config.generated.env"))
	if strings.Contains(string(compose), "PREVIOUS_") || !strings.Contains(string(compose), "\nNODE_CONNECT_HTTPS_PORT=9443\n") {
		t.Errorf("the generated file:\n%s", compose)
	}
	if strings.Contains(stdout.String(), "stays open") {
		t.Errorf("a new install names a port change:\n%s", stdout.String())
	}
}

func TestANewInstallRefusesAVariableThatCannotBeASetting(t *testing.T) {
	server := distributionServing(t, "4.5.0")
	environment, docker, root := machineCommandEnvironment(t, server)
	environment.getenv = settingsInEnvironment(map[string]string{"API_HTTPS_PORT": "https"})
	var stdout, stderr bytes.Buffer

	code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 || len(docker.Calls) != 0 {
		t.Fatalf("exit %d, docker ran %v; want the refusal before anything runs", code, docker.Calls)
	}
	if !assertPrintedMessageLayout(t, stderr.String()) {
		t.Errorf("a refusal names no error report file:\n%s", stderr.String())
	}
	for _, want := range []string{"The settings of this install cannot be applied.", "API_HTTPS_PORT=https is not a port",
		"Nothing was changed.", "Run the install again with the corrected options"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the refusal lacks %q:\n%s", want, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "Cause:   line ") {
		t.Errorf("the refusal names a line of a file that does not exist:\n%s", stderr.String())
	}
	if _, err := os.Stat(configFileOf(root)); err == nil {
		t.Error("the refused install left a config file")
	}
}

// noLabels records no SELinux rule: the tests' machine is a scratch folder.
type noLabels struct{}

func (noLabels) Label(context.Context, ...string) error  { return nil }
func (noLabels) Remove(context.Context, ...string) error { return nil }
