package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const testRepository = "registry.example.invalid/platform/control-plane/update-job"

// fakeDocker is the daemon the control-plane proxy talks to: it records
// every request it receives and answers the few the proxy makes.
type fakeDocker struct {
	mu         sync.Mutex
	requests   []string
	createBody []byte
	// containers the daemon knows: id -> (labels, image)
	containers map[string]fakeContainer
	// names the proxy gave containers at create -> their ids
	names      map[string]string
	pullStream string
}

type fakeContainer struct {
	labels map[string]string
	image  string
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{containers: map[string]fakeContainer{}, names: map[string]string{}, pullStream: `{"status":"Pulled"}` + "\n"}
}

func (d *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = append(d.requests, r.Method+" "+r.URL.RequestURI())
	switch {
	case r.URL.Path == "/_ping":
		_, _ = w.Write([]byte("OK"))
	case r.URL.Path == "/system/df":
		_, _ = w.Write([]byte(`{"LayersSize":1000,"Containers":[{"SizeRw":5,"State":"exited","Command":"run --password=___probe___","Labels":{"a":"b"}}]}`))
	case r.URL.Path == "/images/create":
		_, _ = w.Write([]byte(d.pullStream))
	case r.URL.Path == "/containers/create":
		d.createBody, _ = io.ReadAll(r.Body)
		var body struct {
			Image  string            `json:"Image"`
			Labels map[string]string `json:"Labels"`
		}
		_ = json.Unmarshal(d.createBody, &body)
		id := "aaaaaaaaaaaa1111"
		d.containers[id] = fakeContainer{labels: body.Labels, image: body.Image}
		d.names[r.URL.Query().Get("name")] = id
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"` + id + `","Warnings":[]}`))
	case strings.HasSuffix(r.URL.Path, "/json") && strings.HasPrefix(r.URL.Path, "/containers/"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/json")
		if named, isName := d.names[id]; isName {
			id = named // the daemon answers a name with the container's real id
		}
		container, known := d.containers[id]
		if !known {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container: ` + id + `"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":     id,
			"Config": map[string]any{"Labels": container.labels, "Image": container.image},
			"State":  map[string]any{"Status": "exited", "ExitCode": 0},
		})
	case strings.HasSuffix(r.URL.Path, "/start"):
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(r.URL.Path, "/logs"):
		_, _ = w.Write([]byte("the job's log"))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (d *fakeDocker) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.requests...)
}

func newUpdateJobProxy(t *testing.T, docker *fakeDocker) *httptest.Server {
	t.Helper()
	return newConfiguredUpdateJobProxy(t, docker, updateJobConfiguration{
		ImageRepository:    testRepository,
		InstallDirectory:   "/opt/onprem-ai/control-plane",
		DataDirectory:      "/var/lib/onprem-ai/control-plane",
		ConfigDirectory:    "/etc/onprem-ai",
		DockerSocket:       "/var/run/docker.sock",
		SoftwareReleaseURL: "https://distribution.example.invalid",
		ExtraHosts:         []string{"distribution.example.invalid:192.0.2.7"},
		LogMaxSize:         "150m",
	})
}

func newConfiguredUpdateJobProxy(t *testing.T, docker *fakeDocker, configuration updateJobConfiguration) *httptest.Server {
	t.Helper()
	daemon := httptest.NewServer(docker)
	t.Cleanup(daemon.Close)
	proxy := httptest.NewServer(&updateJobHandler{
		configuration: configuration,
		docker:        daemon.Client(),
		dockerBaseURL: daemon.URL,
		logger:        discardLogger(),
	})
	t.Cleanup(proxy.Close)
	return proxy
}

func validJobRequest() map[string]string {
	return map[string]string{
		"image_digest":      "sha256:" + strings.Repeat("a", 64),
		"target_release":    "3.3.0-rc.2",
		"manifest_sha256":   strings.Repeat("b", 64),
		"update_request_id": "0b7f7a3c-9a9e-4b1e-8f0e-2d9c3a1b4c5d",
	}
}

func post(t *testing.T, url string, body any) (*http.Response, string) {
	t.Helper()
	payload, _ := json.Marshal(body)
	response, err := http.Post(url, "application/json", strings.NewReader(string(payload)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	text, _ := io.ReadAll(response.Body)
	return response, string(text)
}

// TestAnUpdateJobIsCreatedFromTheProxysOwnDescription pins the product: the
// caller names a digest and three values, and the container the daemon is
// asked for is the proxy's own description -- the one repository, the three
// mounts, no privileges -- with the caller's values only where they belong.
// The operator's own certificate authorities reach the job as they reach
// every control plane service: the folder of the install directory, mounted
// read-only at the one path, with the one variable that names it, so the
// job's program (its image has no shell, so it runs no entrypoint script)
// merges them into the image's system roots itself.
func TestAnUpdateJobIsCreatedFromTheProxysOwnDescription(t *testing.T) {
	docker := newFakeDocker()
	proxy := newUpdateJobProxy(t, docker)

	response, text := post(t, proxy.URL+"/update-jobs/create", validJobRequest())
	if response.StatusCode != http.StatusCreated || !strings.Contains(text, `"Id":"aaaaaaaaaaaa1111"`) {
		t.Fatalf("create = %d %s, want 201 with the daemon's container id", response.StatusCode, text)
	}
	seen := docker.seen()
	wantPull := "POST /images/create?" + url.Values{"fromImage": {testRepository}, "tag": {"sha256:" + strings.Repeat("a", 64)}}.Encode()
	if len(seen) != 2 ||
		seen[0] != wantPull ||
		seen[1] != "POST /containers/create?name=onprem-ai-update-job-0b7f7a3c-9a9e-4b1e-8f0e-2d9c3a1b4c5d" {
		t.Fatalf("the daemon saw %q, want the pull by digest then the create", seen)
	}
	var created struct {
		Image      string            `json:"Image"`
		Env        []string          `json:"Env"`
		Labels     map[string]string `json:"Labels"`
		HostConfig struct {
			Binds       []string `json:"Binds"`
			Privileged  bool     `json:"Privileged"`
			CapDrop     []string `json:"CapDrop"`
			CapAdd      []string `json:"CapAdd"`
			SecurityOpt []string `json:"SecurityOpt"`
			NetworkMode string   `json:"NetworkMode"`
			ExtraHosts  []string `json:"ExtraHosts"`
			LogConfig   struct {
				Type   string            `json:"Type"`
				Config map[string]string `json:"Config"`
			} `json:"LogConfig"`
		} `json:"HostConfig"`
	}
	if err := json.Unmarshal(docker.createBody, &created); err != nil {
		t.Fatal(err)
	}
	if created.Image != testRepository+"@sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("Image = %q", created.Image)
	}
	wantBinds := []string{
		"/var/run/docker.sock:/var/run/docker.sock",
		"/opt/onprem-ai/control-plane:/opt/onprem-ai/control-plane",
		"/var/lib/onprem-ai/control-plane:/var/lib/onprem-ai/control-plane",
		"/etc/onprem-ai:/etc/onprem-ai:ro",
		"onprem-ai-control-plane_trusted-certificate-authorities-bundle:/var/lib/onprem-ai/trusted-certificate-authorities-bundle:ro",
	}
	if strings.Join(created.HostConfig.Binds, ",") != strings.Join(wantBinds, ",") {
		t.Fatalf("Binds = %q, want exactly %q", created.HostConfig.Binds, wantBinds)
	}
	if created.HostConfig.Privileged || strings.Join(created.HostConfig.CapDrop, ",") != "ALL" ||
		strings.Join(created.HostConfig.CapAdd, ",") != "CHOWN,DAC_OVERRIDE,FOWNER" ||
		strings.Join(created.HostConfig.SecurityOpt, ",") != "no-new-privileges,label=disable" || created.HostConfig.NetworkMode != "bridge" {
		t.Fatalf("the host configuration grants more than the job needs: %+v", created.HostConfig)
	}
	if strings.Join(created.HostConfig.ExtraHosts, ",") != "distribution.example.invalid:192.0.2.7" {
		t.Fatalf("ExtraHosts = %q, want the machine's entries", created.HostConfig.ExtraHosts)
	}
	if logConfig := created.HostConfig.LogConfig; logConfig.Type != "json-file" ||
		logConfig.Config["max-size"] != "150m" || logConfig.Config["max-file"] != "3" {
		t.Fatalf("LogConfig = %+v, want json-file capped at 3 files of the configured 150m", logConfig)
	}
	wantEnv := []string{
		"UPDATE_TARGET_RELEASE=3.3.0-rc.2",
		"UPDATE_MANIFEST_SHA256=" + strings.Repeat("b", 64),
		"UPDATE_REQUEST_ID=0b7f7a3c-9a9e-4b1e-8f0e-2d9c3a1b4c5d",
		"CONTROL_PLANE_INSTALL_DIRECTORY=/opt/onprem-ai/control-plane",
		"CONTROL_PLANE_DATA_DIRECTORY=/var/lib/onprem-ai/control-plane",
		"SSL_CERT_FILE=/var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem",
		"SOFTWARE_RELEASE_URL=https://distribution.example.invalid",
		// No proxy saved: the two settings are handed on empty, which every
		// reader takes as no proxy.
		"HTTPS_PROXY=",
		"NO_PROXY=",
	}
	if strings.Join(created.Env, "|") != strings.Join(wantEnv, "|") {
		t.Fatalf("Env = %q, want %q", created.Env, wantEnv)
	}
	if created.Labels[UpdateJobLabel] != "0b7f7a3c-9a9e-4b1e-8f0e-2d9c3a1b4c5d" {
		t.Fatalf("Labels = %v", created.Labels)
	}
}

// TestTheSavedForwardProxyReachesTheUpdateJob checks proxy propagation:
// the compose stack reads the proxy it saved in .env into this
// service's environment (HTTPS_PROXY and NO_PROXY), and every update-job's
// container receives both unchanged. The job is no compose service, so its
// environment is the description this proxy writes; its own program reads
// the saved settings from the mounted .env itself, and these two variables
// give every other program in the job's container the same settings.
// NO_PROXY carries the loopback addresses and the compose services already
// (the compose file builds the one list), so nothing the job starts sends
// the machine's internal traffic to the proxy. The lowercase spellings stay
// out: the job's image holds Go programs, which read HTTPS_PROXY and
// NO_PROXY first.
func TestTheSavedForwardProxyReachesTheUpdateJob(t *testing.T) {
	docker := newFakeDocker()
	proxy := newConfiguredUpdateJobProxy(t, docker, updateJobConfiguration{
		ImageRepository:    testRepository,
		InstallDirectory:   "/opt/onprem-ai/control-plane",
		DataDirectory:      "/var/lib/onprem-ai/control-plane",
		ConfigDirectory:    "/etc/onprem-ai",
		DockerSocket:       "/var/run/docker.sock",
		SoftwareReleaseURL: "https://distribution.example.invalid",
		ExtraHosts:         []string{"distribution.example.invalid:192.0.2.7"},
		HTTPSProxy:         "http://___probe___sign-in@10.0.0.9:3128",
		NoProxy:            "updates.example.com,localhost,127.0.0.1,::1,postgres,backend,edge",
	})
	response, text := post(t, proxy.URL+"/update-jobs/create", validJobRequest())
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s, want 201", response.StatusCode, text)
	}
	var created struct {
		Env []string `json:"Env"`
	}
	if err := json.Unmarshal(docker.createBody, &created); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"HTTPS_PROXY=http://___probe___sign-in@10.0.0.9:3128",
		"NO_PROXY=updates.example.com,localhost,127.0.0.1,::1,postgres,backend,edge",
	} {
		found := false
		for _, entry := range created.Env {
			if entry == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("the job's environment lacks %q; it holds %q", want, created.Env)
		}
	}
	for _, lowercase := range []string{"https_proxy=", "no_proxy="} {
		for _, entry := range created.Env {
			if strings.HasPrefix(entry, lowercase) {
				t.Fatalf("the job's environment holds %q, a spelling no program in the job reads; it holds %q", entry, created.Env)
			}
		}
	}
}

// TestAFieldTheProxyDoesNotKnowIsIgnoredAndReachesNothing pins the tolerant
// read: the update-sidecar of another release can ask during an update, so a
// field this proxy does not know never refuses the request. It also changes
// nothing: the container description the daemon receives is byte for byte the
// one of the request without the field, so a Privileged or a Binds field a
// caller adds gives the job nothing.
func TestAFieldTheProxyDoesNotKnowIsIgnoredAndReachesNothing(t *testing.T) {
	plainDocker := newFakeDocker()
	if response, text := post(t, newUpdateJobProxy(t, plainDocker).URL+"/update-jobs/create", validJobRequest()); response.StatusCode != http.StatusCreated {
		t.Fatalf("the request without the fields = %d %s, want 201", response.StatusCode, text)
	}

	request := map[string]any{
		"___probe___field_of_a_later_release": "___probe___",
		"Privileged":                          true,
		"HostConfig":                          map[string]any{"Binds": []string{"/:/host"}, "Privileged": true},
	}
	for key, value := range validJobRequest() {
		request[key] = value
	}
	docker := newFakeDocker()
	response, text := post(t, newUpdateJobProxy(t, docker).URL+"/update-jobs/create", request)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s, want 201: a field the proxy does not know is ignored", response.StatusCode, text)
	}
	if len(docker.createBody) == 0 || string(docker.createBody) != string(plainDocker.createBody) {
		t.Fatalf("the unknown fields changed the container description:\nwith them    %s\nwithout them %s",
			docker.createBody, plainDocker.createBody)
	}
}

// TestACreateRequestOutsideItsShapeNeverReachesTheDaemon pins the refusals:
// every field the proxy reads has one shape, and the daemon hears nothing
// about a refused request.
func TestACreateRequestOutsideItsShapeNeverReachesTheDaemon(t *testing.T) {
	cases := map[string]func(map[string]any){
		"a tag, not a digest":                  func(r map[string]any) { r["image_digest"] = "latest" },
		"an uppercase digest":                  func(r map[string]any) { r["image_digest"] = "sha256:" + strings.Repeat("A", 64) },
		"a digest carrying a second reference": func(r map[string]any) { r["image_digest"] = "sha256:" + strings.Repeat("a", 64) + "@evil" },
		"a release with a newline":             func(r map[string]any) { r["target_release"] = "3.3.0\nEVIL=1" },
		"a release that is not one":            func(r map[string]any) { r["target_release"] = "latest" },
		"a short manifest digest":              func(r map[string]any) { r["manifest_sha256"] = "abc" },
		"a request id that is no uuid":         func(r map[string]any) { r["update_request_id"] = "../../etc" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			docker := newFakeDocker()
			proxy := newUpdateJobProxy(t, docker)
			request := map[string]any{}
			for key, value := range validJobRequest() {
				request[key] = value
			}
			mutate(request)
			response, text := post(t, proxy.URL+"/update-jobs/create", request)
			if response.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d %s, want 400", response.StatusCode, text)
			}
			if len(docker.seen()) != 0 {
				t.Fatalf("the daemon heard %q about a refused request", docker.seen())
			}
		})
	}
}

// TestAFailedPullIsRefusedWithTheDaemonsReason pins error transparency: a
// pull that fails inside its progress stream (the daemon answers 200 and
// reports the failure in the stream) is not a created job, and the
// refusal carries the daemon's own words.
func TestAFailedPullIsRefusedWithTheDaemonsReason(t *testing.T) {
	docker := newFakeDocker()
	docker.pullStream = `{"status":"Pulling"}` + "\n" + `{"error":"manifest unknown: ___probe___ no such digest"}` + "\n"
	proxy := newUpdateJobProxy(t, docker)
	response, text := post(t, proxy.URL+"/update-jobs/create", validJobRequest())
	if response.StatusCode != http.StatusBadGateway || !strings.Contains(text, "___probe___ no such digest") {
		t.Fatalf("create = %d %s, want 502 carrying the daemon's reason", response.StatusCode, text)
	}
	for _, request := range docker.seen() {
		if strings.HasPrefix(request, "POST /containers/create") {
			t.Fatal("a container was created after the pull failed")
		}
	}
}

// TestOnlyTheProxysOwnJobsCanBeStartedAndRead pins the other half: start,
// inspect and logs reach a container only when the daemon says it carries
// the update-job label and the update-job repository.
func TestOnlyTheProxysOwnJobsCanBeStartedAndRead(t *testing.T) {
	docker := newFakeDocker()
	docker.containers["bbbbbbbbbbbb2222"] = fakeContainer{labels: map[string]string{"other": "1"}, image: "postgres@sha256:x"}
	docker.containers["cccccccccccc3333"] = fakeContainer{labels: map[string]string{UpdateJobLabel: "x"}, image: "evil/job@sha256:x"}
	proxy := newUpdateJobProxy(t, docker)
	if response, text := post(t, proxy.URL+"/update-jobs/create", validJobRequest()); response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", response.StatusCode, text)
	}

	for _, foreign := range []string{"bbbbbbbbbbbb2222", "cccccccccccc3333"} {
		response, _ := post(t, proxy.URL+"/update-jobs/"+foreign+"/start", nil)
		if response.StatusCode != http.StatusForbidden {
			t.Fatalf("starting the foreign container %s answered %d, want 403", foreign, response.StatusCode)
		}
	}
	for _, request := range docker.seen() {
		if strings.HasSuffix(request, "/start") {
			t.Fatalf("the daemon was asked to start a foreign container: %s", request)
		}
	}

	response, _ := post(t, proxy.URL+"/update-jobs/aaaaaaaaaaaa1111/start", nil)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("starting the proxy's own job answered %d, want 204", response.StatusCode)
	}
	logs, err := http.Get(proxy.URL + "/update-jobs/aaaaaaaaaaaa1111/logs")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(logs.Body)
	_ = logs.Body.Close()
	if logs.StatusCode != http.StatusOK || string(body) != "the job's log" {
		t.Fatalf("logs = %d %q", logs.StatusCode, body)
	}
	inspection, err := http.Get(proxy.URL + "/update-jobs/aaaaaaaaaaaa1111")
	if err != nil {
		t.Fatal(err)
	}
	_ = inspection.Body.Close()
	if inspection.StatusCode != http.StatusOK {
		t.Fatalf("inspect = %d", inspection.StatusCode)
	}
	missing, err := http.Get(proxy.URL + "/update-jobs/dddddddddddd4444")
	if err != nil {
		t.Fatal(err)
	}
	missingBody, _ := io.ReadAll(missing.Body)
	_ = missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound || !strings.Contains(string(missingBody), "No such container") {
		t.Fatalf("an unknown container = %d %s, want the daemon's 404 and reason", missing.StatusCode, missingBody)
	}
}

// TestEverythingElseIsRefused pins that no Docker operation passes through
// the control-plane proxy by name: its vocabulary is its own.
func TestEverythingElseIsRefused(t *testing.T) {
	docker := newFakeDocker()
	proxy := newUpdateJobProxy(t, docker)
	for _, operation := range []string{
		"POST /containers/create",
		"POST /v1.51/containers/create",
		"GET /containers/json",
		"POST /images/create",
		"POST /build",
		"POST /update-jobs/../containers/create",
		"POST /update-jobs/not-an-id/start",
		"DELETE /update-jobs/aaaaaaaaaaaa1111",
	} {
		method, path, _ := strings.Cut(operation, " ")
		request, _ := http.NewRequest(method, proxy.URL+path, nil)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s answered %d, want a refusal", operation, response.StatusCode)
		}
	}
	for _, request := range docker.seen() {
		t.Fatalf("the daemon heard %q through the control-plane proxy", request)
	}
}

// TestTheUpdateJobOfOneRequestIsFoundByTheRequest pins the lookup the
// update-sidecar uses instead of remembering container ids: the job created
// for a request is found by the request id, and nothing else is.
func TestTheUpdateJobOfOneRequestIsFoundByTheRequest(t *testing.T) {
	docker := newFakeDocker()
	proxy := newUpdateJobProxy(t, docker)
	if response, text := post(t, proxy.URL+"/update-jobs/create", validJobRequest()); response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", response.StatusCode, text)
	}
	found, err := http.Get(proxy.URL + "/update-jobs/by-request/0b7f7a3c-9a9e-4b1e-8f0e-2d9c3a1b4c5d")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(found.Body)
	_ = found.Body.Close()
	if found.StatusCode != http.StatusOK || !strings.Contains(string(body), `"Id":"aaaaaaaaaaaa1111"`) {
		t.Fatalf("lookup = %d %s, want the job's description", found.StatusCode, body)
	}
	absent, err := http.Get(proxy.URL + "/update-jobs/by-request/11111111-2222-4333-8444-555555555555")
	if err != nil {
		t.Fatal(err)
	}
	_ = absent.Body.Close()
	if absent.StatusCode != http.StatusNotFound {
		t.Fatalf("an unknown request answered %d, want 404", absent.StatusCode)
	}
	bad, err := http.Get(proxy.URL + "/update-jobs/by-request/..%2f..%2fcontainers")
	if err != nil {
		t.Fatal(err)
	}
	_ = bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("a malformed request id answered %d, want 400", bad.StatusCode)
	}
}

func TestHostEntriesAreNameAndAddressOnly(t *testing.T) {
	hosts, err := ParseExtraHosts(" a.example.invalid:192.0.2.1 , b:2001:db8::1,")
	if err != nil || strings.Join(hosts, "|") != "a.example.invalid:192.0.2.1|b:2001:db8::1" {
		t.Fatalf("ParseExtraHosts = %q, %v", hosts, err)
	}
	for _, bad := range []string{"no-address", "a:b c", "-a:1.2.3.4", "a:1.2.3.4;rm"} {
		if _, err := ParseExtraHosts(bad); err == nil {
			t.Fatalf("ParseExtraHosts(%q) was accepted", bad)
		}
	}
}

// TestTheUpdateJobMountsTheEngineSocketFromTheHost: the admission control runs
// in a container and reaches the engine through its own mount, but the
// update-job it creates is a sibling on the host: it mounts the host's socket,
// which on a Podman machine is Podman's, at the path its docker CLI reads.
func TestTheUpdateJobMountsTheEngineSocketFromTheHost(t *testing.T) {
	if got := socketOnHost("/run/podman/podman.sock", "/var/run/docker.sock"); got != "/run/podman/podman.sock" {
		t.Fatalf("socketOnHost = %q, want the host path given", got)
	}
	if got := socketOnHost("", "/var/run/docker.sock"); got != "/var/run/docker.sock" {
		t.Fatalf("socketOnHost = %q, want the program's own socket when no host path is given", got)
	}
}

// TestTheEnginesDiskUsageIsAnsweredInItsSizesOnly: the control plane reads
// what the engine's stores hold; a container's command, labels and the like
// never leave the proxy, and a query is not passed on.
func TestTheEnginesDiskUsageIsAnsweredInItsSizesOnly(t *testing.T) {
	docker := newFakeDocker()
	proxy := newUpdateJobProxy(t, docker)
	response, err := http.Get(proxy.URL + "/system/df?verbose=1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("answer = %d %s, want the engine's sizes", response.StatusCode, body)
	}
	var usage engineDiskUsage
	if err := json.Unmarshal(body, &usage); err != nil {
		t.Fatal(err)
	}
	if usage.LayersSize != 1000 || len(usage.Containers) != 1 || usage.Containers[0].SizeRw != 5 || usage.Containers[0].State != "exited" {
		t.Fatalf("usage = %+v, want the engine's sizes and states", usage)
	}
	if strings.Contains(string(body), "___probe___") || strings.Contains(string(body), "Labels") {
		t.Fatalf("the answer %s carries more than sizes and states", body)
	}
	if seen := docker.seen(); len(seen) != 1 || seen[0] != "GET /system/df" {
		t.Fatalf("the engine saw %v, want GET /system/df only", seen)
	}
}
