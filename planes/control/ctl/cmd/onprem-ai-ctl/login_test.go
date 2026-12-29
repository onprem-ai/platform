package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

// fakeAccountControlPlane answers /api/auth/me for one key, and refuses any
// other with the control plane's own reason.
func fakeAccountControlPlane(t *testing.T, validKey string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/auth/me" {
			http.NotFound(writer, request)
			return
		}
		if request.Header.Get("Authorization") != "Bearer "+validKey {
			writer.WriteHeader(http.StatusUnauthorized)
			_, _ = writer.Write([]byte(`{"detail":"This control plane API key is not known. Create one under Settings."}`))
			return
		}
		_, _ = writer.Write([]byte(`{"username":"alice","authentication_method":"control_plane_api_key"}`))
	}))
	t.Cleanup(server.Close)
	return server
}

// testMachineFacts stand in for this machine in a failure's Context line.
const testMachineFacts = "___probe___ machine"

func testControlPlaneEnvironment(t *testing.T, server *httptest.Server) controlPlaneEnvironmentValues {
	t.Helper()
	reports := errorreports.Store{Directory: filepath.Join(t.TempDir(), "error-reports")}
	return controlPlaneEnvironmentValues{
		credentialsPath: filepath.Join(t.TempDir(), "onprem-ai", "control-plane.json"),
		getenv:          func(string) string { return "" },
		transport:       server.Client().Transport,
		stdinIsTerminal: false,
		errorReports:    func() (errorreports.Store, error) { return reports, nil },
		machineFacts:    func() []machineFact { return []machineFact{{"machine", testMachineFacts}} },
	}
}

func TestLoginChecksTheKeyAndStoresItReadableOnlyByThePerson(t *testing.T) {
	server := fakeAccountControlPlane(t, "___probe___key")
	environment := testControlPlaneEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	code := run([]string{"login", server.URL}, environment,
		strings.NewReader("___probe___key\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("login failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "as alice") {
		t.Errorf("login does not name the account: %s", stdout.String())
	}
	if strings.Contains(stdout.String(), "___probe___key") {
		t.Errorf("login printed the key: %s", stdout.String())
	}
	info, err := os.Stat(environment.credentialsPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the stored sign-in has mode %v, want 0600", info.Mode().Perm())
	}
	credentials, err := loadControlPlaneCredentials(environment.credentialsPath)
	if err != nil {
		t.Fatal(err)
	}
	if credentials.ControlPlaneURL != server.URL || credentials.APIKey != "___probe___key" {
		t.Errorf("stored %+v", credentials)
	}
}

func TestLoginRefusesAKeyTheControlPlaneRefusesAndStoresNothing(t *testing.T) {
	server := fakeAccountControlPlane(t, "___probe___key")
	environment := testControlPlaneEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	code := run([]string{"login", server.URL}, environment,
		strings.NewReader("___probe___wrong\n"), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "HTTP 401") || !strings.Contains(stderr.String(), "not known") {
		t.Errorf("a refused key: exit %d, %s", code, stderr.String())
	}
	if _, err := os.Stat(environment.credentialsPath); !os.IsNotExist(err) {
		t.Errorf("a refused key was stored: %v", err)
	}
}

func TestLoginWithoutAnAddressNamesTheAddressToGive(t *testing.T) {
	// The address is the one thing login cannot find out on its own: the
	// inference node's local endpoints are reachable only by root and the
	// node's service account, and login runs as the person, without sudo.
	server := fakeAccountControlPlane(t, "___probe___key")
	environment := testControlPlaneEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"login"}, environment,
		strings.NewReader("___probe___key\n"), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "name the control plane's admin address") {
		t.Errorf("no address: exit %d, %s", code, stderr.String())
	}
	if _, err := os.Stat(environment.credentialsPath); !os.IsNotExist(err) {
		t.Errorf("a refused login stored a sign-in: %v", err)
	}
}

func TestAnUnreachableControlPlaneSaysWhereToRunTheCommand(t *testing.T) {
	server := fakeAccountControlPlane(t, "k")
	address := server.URL
	server.Close()
	environment := testControlPlaneEnvironment(t, server)
	environment.transport = nil
	var stdout, stderr bytes.Buffer
	run([]string{"login", address}, environment, strings.NewReader("k\n"), &stdout, &stderr)
	for _, want := range []string{"cannot reach the control plane's admin API at " + address, "the one you use the browser on"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the error does not say %q: %s", want, stderr.String())
		}
	}
}

func TestCommandsWithoutASignInNameLogin(t *testing.T) {
	server := fakeAccountControlPlane(t, "k")
	environment := testControlPlaneEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	code := run([]string{"api", "GET", "/api/v1/model-catalog/catalogs/list"}, environment, strings.NewReader(""), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "onprem-ai-ctl login") {
		t.Errorf("api without a sign-in: exit %d, %s", code, stderr.String())
	}
}

func TestTheRemovedCatalogCommandsNameGit(t *testing.T) {
	server := fakeAccountControlPlane(t, "k")
	environment := testControlPlaneEnvironment(t, server)
	for _, command := range [][]string{{"catalog", "push", "./d", "--catalog", "@dev-alice"}, {"catalog", "pull", "@dev-alice", "./d"}} {
		var stdout, stderr bytes.Buffer
		code := run(command, environment, strings.NewReader(""), &stdout, &stderr)
		if code != 2 || !strings.Contains(stderr.String(), "push it with git") || !strings.Contains(stderr.String(), "Nothing was changed") {
			t.Errorf("%v: exit %d, %s", command, code, stderr.String())
		}
	}
}

func TestLogoutRemovesTheStoredSignIn(t *testing.T) {
	server := fakeAccountControlPlane(t, "k")
	environment := testControlPlaneEnvironment(t, server)
	if err := storeControlPlaneCredentials(environment.credentialsPath, controlPlaneCredentials{ControlPlaneURL: server.URL, APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"logout"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("logout failed: %s", stderr.String())
	}
	if _, err := os.Stat(environment.credentialsPath); !os.IsNotExist(err) {
		t.Errorf("logout left the sign-in: %v", err)
	}
	if !strings.Contains(stdout.String(), "revoke it under Settings → MCP access") {
		t.Errorf("logout does not say the key still works: %s", stdout.String())
	}
}

func TestTheStoredSignInIsTheShapeItSays(t *testing.T) {
	content, err := json.Marshal(controlPlaneCredentials{ControlPlaneURL: "https://10.0.4.10:3443", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != `{"control_plane_url":"https://10.0.4.10:3443","control_plane_api_key":"k"}` {
		t.Errorf("stored shape %s", content)
	}
}

func TestNormalizedControlPlaneURL(t *testing.T) {
	for input, want := range map[string]string{
		"10.0.4.10:3443":           "https://10.0.4.10:3443",
		"https://10.0.4.10:3443/":  "https://10.0.4.10:3443",
		"https://[fd00::1]:3443":   "https://[fd00::1]:3443",
		"https://cp.example/model": "",
	} {
		got, err := normalizedControlPlaneURL(input)
		if want == "" {
			if err == nil {
				t.Errorf("%q: accepted as %q, want refused", input, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", input, got, err, want)
		}
	}
}

func TestLoginStoresTheCAFileFlagAndEveryCommandReadsIt(t *testing.T) {
	server := fakeAccountControlPlane(t, "___probe___key")
	environment := testControlPlaneEnvironment(t, server)
	caFile := filepath.Join(t.TempDir(), "control-plane-root.pem")
	var stdout, stderr bytes.Buffer

	// The flag may follow the address or come before it.
	for _, args := range [][]string{
		{"login", server.URL, "--control-plane-ca-file", caFile},
		{"login", "--control-plane-ca-file", caFile, server.URL},
	} {
		if code := run(args, environment, strings.NewReader("___probe___key\n"), &stdout, &stderr); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr.String())
		}
		credentials, err := loadControlPlaneCredentials(environment.credentialsPath)
		if err != nil {
			t.Fatal(err)
		}
		if credentials.ControlPlaneCAFile != caFile || credentials.ControlPlaneURL != server.URL {
			t.Fatalf("%v: stored %+v", args, credentials)
		}
	}

	// Every command reads the file again: one that is gone is named, with the fix.
	credentials, _ := loadControlPlaneCredentials(environment.credentialsPath)
	_, err := controlPlaneHTTPClient(credentials, nil)
	if err == nil || !strings.Contains(err.Error(), caFile) || !strings.Contains(err.Error(), "--control-plane-ca-file") {
		t.Fatalf("a missing CA file: want the error naming the file and the flag, got %v", err)
	}
}

func TestTheRemovedCAFileVariableIsRefusedWithTheFlag(t *testing.T) {
	server := fakeAccountControlPlane(t, "___probe___key")
	environment := testControlPlaneEnvironment(t, server)
	environment.getenv = func(name string) string {
		if name == "CONTROL_PLANE_CA_FILE" {
			return "/etc/___probe___/root.pem"
		}
		return ""
	}
	var stdout, stderr bytes.Buffer

	code := run([]string{"login", server.URL}, environment, strings.NewReader("___probe___key\n"), &stdout, &stderr)

	if code != 1 || !strings.Contains(stderr.String(), "--control-plane-ca-file /etc/___probe___/root.pem") {
		t.Fatalf("exit %d, want the refusal naming the flag:\n%s", code, stderr.String())
	}
	if _, err := os.Stat(environment.credentialsPath); !os.IsNotExist(err) {
		t.Errorf("a refused login stored a sign-in: %v", err)
	}
}

func TestASignInStoredByAnEarlierReleaseKeepsItsCertificateAuthorityFile(t *testing.T) {
	// The stored sign-in's field names are the file's own format, never the
	// command line's: a sign-in made before --control-plane-ca-file existed
	// keeps working after an update, with no new login.
	path := filepath.Join(t.TempDir(), "control-plane.json")
	earlier := `{"control_plane_url":"https://10.0.4.10:3443","control_plane_api_key":"k","ca_file":"/etc/___probe___/root.pem"}`
	if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	credentials, err := loadControlPlaneCredentials(path)
	if err != nil {
		t.Fatalf("a sign-in stored by an earlier release was refused: %v", err)
	}
	if credentials.ControlPlaneCAFile != "/etc/___probe___/root.pem" {
		t.Fatalf("certificate authority file = %q, want the stored one", credentials.ControlPlaneCAFile)
	}
}
