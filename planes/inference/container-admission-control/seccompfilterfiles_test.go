package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
)

// createSetup is a forwarding handler with the inference node's admission
// over a fake engine that records each creation it receives and, at that
// moment, the content of the file the creation's security option names.
type createSetup struct {
	handler   *forwardingHandler
	listen    string
	received  [][]byte
	fileAtAll []string
}

func newCreateSetup(t *testing.T, engine string) *createSetup {
	t.Helper()
	setup := &createSetup{listen: filepath.Join(t.TempDir(), "container-admission-control.sock")}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		setup.received = append(setup.received, body)
		fileContent := ""
		for _, option := range securityOptionsOf(t, body) {
			if path, found := strings.CutPrefix(option, "seccomp="); found && filepath.IsAbs(path) {
				content, err := os.ReadFile(path)
				if err != nil {
					t.Errorf("the engine could not read the filter file the creation names: %v", err)
				}
				fileContent = string(content)
			}
		}
		setup.fileAtAll = append(setup.fileAtAll, fileContent)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"created"}`))
	}))
	t.Cleanup(fake.Close)
	policy := testPolicy(nil)
	setup.handler = &forwardingHandler{
		dockerSocket:       "unused (the client dials the fake server)",
		allowed:            inferenceNodeAllowlist,
		client:             fake.Client(),
		logger:             discardLogger(),
		admission:          &policy,
		seccompFilterFiles: newSeccompFilterFiles(engine, setup.listen),
	}
	setup.handler.client.Transport = rewriteTo(fake.URL, fake.Client().Transport)
	return setup
}

func (s *createSetup) create(body []byte) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	s.handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1.44/containers/create?name=replica", strings.NewReader(string(body))))
	return response
}

func securityOptionsOf(t *testing.T, body []byte) []string {
	t.Helper()
	var request struct {
		HostConfig struct {
			SecurityOpt []string
		}
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("the creation is not JSON: %v", err)
	}
	return request.HostConfig.SecurityOpt
}

// withoutSecurityOptions is a creation as a JSON value with its security
// options taken out: what must not change between the node and the engine.
func withoutSecurityOptions(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("the creation is not JSON: %v", err)
	}
	delete(request["HostConfig"].(map[string]any), "SecurityOpt")
	return request
}

func creationWithFilter(t *testing.T) (body, filter []byte) {
	t.Helper()
	filter = iouringseccomp.AdmittedFilters()[0]
	return withField(t, "HostConfig.SecurityOpt", []string{iouringseccomp.SecurityOption(filter)}), filter
}

// TestPodmanGetsTheSeccompFilterAsAFile: Podman reads a filter only from a
// file, so the creation reaches it with the path of this program's copy,
// which holds the admitted filter byte for byte at that moment. Nothing else
// in the creation changes.
func TestPodmanGetsTheSeccompFilterAsAFile(t *testing.T) {
	setup := newCreateSetup(t, enginePodman)
	body, filter := creationWithFilter(t)
	if response := setup.create(body); response.Code != http.StatusCreated {
		t.Fatalf("the creation answered %d %q, want it forwarded", response.Code, response.Body.String())
	}
	options := securityOptionsOf(t, setup.received[0])
	wantDirectory := filepath.Join(filepath.Dir(setup.listen), "seccomp-filters")
	if len(options) != 1 || filepath.Dir(strings.TrimPrefix(options[0], "seccomp=")) != wantDirectory {
		t.Fatalf("Podman received the security options %q, want one path below %s", options, wantDirectory)
	}
	if setup.fileAtAll[0] != string(filter) {
		t.Fatal("the file Podman was sent to did not hold the admitted filter when the creation arrived")
	}
	if !reflect.DeepEqual(withoutSecurityOptions(t, setup.received[0]), withoutSecurityOptions(t, body)) {
		t.Fatal("a field other than the security option changed on the way to Podman")
	}
}

// TestDockerGetsTheSeccompFilterAsText: the Docker Engine API reads the
// filter's text, so the creation is forwarded byte for byte and no file is
// written.
func TestDockerGetsTheSeccompFilterAsText(t *testing.T) {
	setup := newCreateSetup(t, engineDocker)
	body, _ := creationWithFilter(t)
	if response := setup.create(body); response.Code != http.StatusCreated {
		t.Fatalf("the creation answered %d %q, want it forwarded", response.Code, response.Body.String())
	}
	if string(setup.received[0]) != string(body) {
		t.Fatal("Docker received another creation than the node sent")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(setup.listen), "seccomp-filters")); !os.IsNotExist(err) {
		t.Fatalf("a filter directory exists on Docker: %v", err)
	}
}

// TestACreationWithoutAFilterReachesPodmanAsItCame: most replicas ship no
// filter and run under the engine's default.
func TestACreationWithoutAFilterReachesPodmanAsItCame(t *testing.T) {
	setup := newCreateSetup(t, enginePodman)
	body := []byte(nodeRequests(t)["replica-nvidia-runtime"])
	if response := setup.create(body); response.Code != http.StatusCreated {
		t.Fatalf("the creation answered %d %q, want it forwarded", response.Code, response.Body.String())
	}
	if string(setup.received[0]) != string(body) {
		t.Fatal("Podman received another creation than the node sent")
	}
}

// TestAChangedFilterFileIsPutBackBeforePodmanReadsIt: the file is looked at
// at every creation, so what Podman reads is always the admitted filter.
func TestAChangedFilterFileIsPutBackBeforePodmanReadsIt(t *testing.T) {
	setup := newCreateSetup(t, enginePodman)
	body, filter := creationWithFilter(t)
	setup.create(body)
	path := strings.TrimPrefix(securityOptionsOf(t, setup.received[0])[0], "seccomp=")
	if err := os.WriteFile(path, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	setup.create(body)
	if len(setup.fileAtAll) != 2 || setup.fileAtAll[1] != string(filter) {
		t.Fatal("Podman was sent to a filter file that was not the admitted filter")
	}
}

// TestAFilterFileThatCannotBeWrittenStopsTheCreation: without the file
// Podman would refuse the container with a message about a path; the
// creation stops here with the path and the reason instead.
func TestAFilterFileThatCannotBeWrittenStopsTheCreation(t *testing.T) {
	setup := newCreateSetup(t, enginePodman)
	blocked := filepath.Join(filepath.Dir(setup.listen), "seccomp-filters")
	if err := os.WriteFile(blocked, []byte("a file where the directory belongs"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, _ := creationWithFilter(t)
	response := setup.create(body)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("the creation answered %d, want 500", response.Code)
	}
	if answer := response.Body.String(); !strings.Contains(answer, blocked) || !strings.Contains(answer, "Podman") {
		t.Fatalf("the answer %q names neither the path nor why the file is needed", answer)
	}
	if len(setup.received) != 0 {
		t.Fatal("the creation reached Podman without its filter file")
	}
}

// TestARefusedCreationWritesNoFilterFile: the admission comes first, so a
// filter that is not an admitted one never becomes a file.
func TestARefusedCreationWritesNoFilterFile(t *testing.T) {
	setup := newCreateSetup(t, enginePodman)
	body := withField(t, "HostConfig.SecurityOpt", []string{"seccomp=unconfined"})
	if response := setup.create(body); response.Code != http.StatusForbidden {
		t.Fatalf("the creation answered %d, want 403", response.Code)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(setup.listen), "seccomp-filters")); !os.IsNotExist(err) {
		t.Fatalf("a filter directory exists after a refused creation: %v", err)
	}
	if len(setup.received) != 0 {
		t.Fatal("a refused creation reached Podman")
	}
}
