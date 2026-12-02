package modelimages

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// recordedReport is one call of the error report recorder seam.
type recordedReport struct {
	code, message string
	retryable     bool
	context       map[string]string
}

// reportRecorder collects the recorder seam's calls; the pull task calls it
// on its own goroutine, so it is mutex-guarded.
type reportRecorder struct {
	mu      sync.Mutex
	reports []recordedReport
}

func (r *reportRecorder) record(code, message string, retryable bool, errorContext map[string]string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, recordedReport{code: code, message: message, retryable: retryable, context: errorContext})
	return "report-" + code
}

func (r *reportRecorder) all() []recordedReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedReport(nil), r.reports...)
}

// newDockerAPIServer serves handler on a real unix socket, the transport the
// Docker daemon uses, and returns the real Engine API client dialing it.
func newDockerAPIServer(t *testing.T, handler http.HandlerFunc) *containers.EngineClient {
	t.Helper()
	// A short directory: t.TempDir can exceed sockaddr_un's path limit.
	directory, err := os.MkdirTemp("", "sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", filepath.Join(directory, "docker.sock"))
	if err != nil {
		t.Fatalf("could not listen on a unix socket: %v", err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client, err := containers.Dial(listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("could not dial the test daemon: %v", err)
	}
	t.Cleanup(client.Close)
	return client
}

// realisticPullStream is what Docker 27 streams for a pull of a two-layer
// image whose second layer the registry refuses mid-download.
const realisticPullStream = `{"status":"Pulling from vllm/vllm-openai","id":"v1"}
{"status":"Pulling fs layer","progressDetail":{},"id":"a1b2c3d4e5f6"}
{"status":"Pulling fs layer","progressDetail":{},"id":"0f9e8d7c6b5a"}
{"status":"Waiting","progressDetail":{},"id":"0f9e8d7c6b5a"}
{"status":"Downloading","progressDetail":{"current":1048576,"total":2097152},"progress":"[=====>    ]  1.049MB/2.097MB","id":"a1b2c3d4e5f6"}
{"status":"Download complete","progressDetail":{},"id":"a1b2c3d4e5f6"}
{"status":"Extracting","progressDetail":{"current":2097152,"total":2097152},"id":"a1b2c3d4e5f6"}
{"status":"Pull complete","progressDetail":{},"id":"a1b2c3d4e5f6"}
{"status":"Downloading","progressDetail":{"current":536870912,"total":4294967296},"progress":"[=>        ]  536.9MB/4.295GB","id":"0f9e8d7c6b5a"}
{"errorDetail":{"message":"toomanyrequests: You have reached your pull rate limit. You may increase the limit by authenticating and upgrading: https://www.docker.com/increase-rate-limit"},"error":"toomanyrequests: You have reached your pull rate limit. You may increase the limit by authenticating and upgrading: https://www.docker.com/increase-rate-limit"}
`

// A pull the registry refuses mid-download writes an error report that
// answers support from Docker's own answers: how far the pull got, the
// proxy the daemon pulls through (its password removed), the free space on
// Docker's data root, and that the pull signed in anonymously. The operator
// message is two lines: what failed, and Docker's reason.
func TestAPullFailureReportCarriesThePullEvidenceFromDockersAnswers(t *testing.T) {
	dataRoot := t.TempDir()
	var sawRegistryAuth sync.Once
	registryAuthSent := false
	client := newDockerAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/images/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such image: vllm/vllm-openai:v1"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			if r.Header.Get("X-Registry-Auth") != "" {
				sawRegistryAuth.Do(func() { registryAuthSent = true })
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(realisticPullStream))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"DockerRootDir":"` + dataRoot + `","Driver":"overlay2",` +
				`"HttpProxy":"http://proxyuser:s3cr3t-pass@proxy.corp.example:3128",` +
				`"HttpsProxy":"http://proxyuser:s3cr3t-pass@proxy.corp.example:3128",` +
				`"NoProxy":"localhost,127.0.0.1,10.0.0.0/8"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	reconciler := NewReconciler(NewEngineClientAdapter(client), nil, nil)
	recorder := &reportRecorder{}
	reconciler.SetErrorReportRecorder(recorder.record)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")

	reports := recorder.all()
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want one for the failed pull", len(reports))
	}
	report := reports[0]
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	wantMessage := "Image pull failed: " + pinned + ".\nCause: toomanyrequests: You have reached your pull rate limit. " +
		"You may increase the limit by authenticating and upgrading: https://www.docker.com/increase-rate-limit"
	if report.code != reasonPullFailed || report.message != wantMessage {
		t.Fatalf("report = %q %q, want %q %q", report.code, report.message, reasonPullFailed, wantMessage)
	}
	for _, generic := range []string{"check the logs", "contact support", "try again", "Check this node's access"} {
		if strings.Contains(report.message, generic) {
			t.Errorf("the message carries generic advice %q: %s", generic, report.message)
		}
	}
	want := map[string][]string{
		knownerrors.ImageReference:    {pinned},
		knownerrors.ImagePullProgress: {"1 of 2 layers done; 514.0 MiB (538968064 bytes) of 4.00 GiB (4297064448 bytes) downloaded"},
		knownerrors.ProxyInUse:        {"proxy.corp.example:3128", "HttpsProxy", "NoProxy localhost,127.0.0.1,10.0.0.0/8"},
		knownerrors.DockerDiskSpace:   {"free of", dataRoot, "statfs"},
		knownerrors.RegistrySignIn:    {"anonymously", "no X-Registry-Auth header", "to docker.io"},
	}
	for key, fragments := range want {
		value, present := report.context[key]
		if !present {
			t.Errorf("the report lacks %s: %v", key, report.context)
			continue
		}
		for _, fragment := range fragments {
			if !strings.Contains(value, fragment) {
				t.Errorf("%s = %q, want it to contain %q", key, value, fragment)
			}
		}
	}
	if _, present := report.context[knownerrors.LatestCause]; present {
		t.Errorf("a first failure has no latest cause: %v", report.context)
	}
	for key, value := range report.context {
		if strings.Contains(value, "s3cr3t-pass") || strings.Contains(value, "proxyuser") {
			t.Errorf("%s carries the proxy credentials: %q", key, value)
		}
	}
	if registryAuthSent {
		t.Error("the pull sent X-Registry-Auth, but registry_sign_in says it pulled anonymously")
	}
}

// The progress line counts only the layers whose size Docker reported, and
// says so; a pull that failed before any layer says that instead.
func TestPullProgressEvidenceSaysWhatTheTotalCovers(t *testing.T) {
	if got := pullProgressEvidence(PullProgress{}); !strings.Contains(got, "no layer announced") {
		t.Fatalf("no layers = %q", got)
	}
	got := pullProgressEvidence(PullProgress{
		CompletedLayers: 1, TotalLayers: 3, SizedLayers: 2,
		CompletedBytes: 3 << 30, TotalBytes: 5 << 30, ExtractingLayers: 1,
	})
	for _, want := range []string{
		"1 of 3 layers done", "3.00 GiB (3221225472 bytes) of 5.00 GiB (5368709120 bytes) downloaded",
		"covers the 2 of 3 layers", "1 layers were extracting",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("progress = %q, want %q", got, want)
		}
	}
}

// A daemon with no proxy says so; an answer that carries no proxy fields at
// all (Podman's) leaves proxy_in_use out and says why.
func TestProxyEvidenceTellsNoProxyFromAnUnreportedOne(t *testing.T) {
	text, ok := proxyInUseEvidence(containers.DaemonFacts{ProxySettingsReported: true})
	if !ok || !strings.HasPrefix(text, "none:") {
		t.Fatalf("no proxy = %q %v", text, ok)
	}
	client := newFakeImageDockerClient()
	client.info = containers.DaemonFacts{DataRootDirectory: t.TempDir()}
	evidence := PullFailureEvidence(context.Background(), client, "registry.example.com/team/model:v1", PullProgress{})
	if _, present := evidence[knownerrors.ProxyInUse]; present {
		t.Fatalf("an unreported proxy is not a measured fact: %v", evidence)
	}
	if !strings.Contains(evidence[proxyInUseNotRead], "carries no proxy settings") {
		t.Fatalf("the reason it is absent = %q", evidence[proxyInUseNotRead])
	}
	if !strings.HasSuffix(evidence[knownerrors.RegistrySignIn], "to registry.example.com") {
		t.Fatalf("registry_sign_in = %q, want the registry named", evidence[knownerrors.RegistrySignIn])
	}
}

// A data root whose mount hangs (NFS or iSCSI, a likely reason the pull
// failed) cannot hold the failure's report: statfs gets the same bounded
// window as GET /info, and when it runs out the free space is left out with
// the reason.
func TestAHungDataRootMountDoesNotHoldThePullFailureEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeImageDockerClient()
		root := "/srv/docker-on-nfs"
		client.info = containers.DaemonFacts{DataRootDirectory: root, ProxySettingsReported: true}
		// The statfs stand-in blocks until the test ends, as a hung mount
		// holds the kernel call.
		gate := make(chan struct{})
		defer close(gate)
		hungStatfs := func(string, *syscallStatT) error {
			<-gate
			return nil
		}

		evidence := pullFailureEvidence(
			context.Background(), client, "vllm/vllm-openai:v1", PullProgress{}, hungStatfs)

		if _, present := evidence[knownerrors.DockerDiskSpace]; present {
			t.Fatalf("docker_disk_space is present for a statfs that never answered: %v", evidence)
		}
		reason := evidence[dockerDiskSpaceNotMeasured]
		for _, want := range []string{root, "statfs", "did not answer within 10s"} {
			if !strings.Contains(reason, want) {
				t.Fatalf("the reason = %q, want %q in it", reason, want)
			}
		}
		if _, present := evidence[knownerrors.ProxyInUse]; !present {
			t.Fatalf("the proxy read before the hung statfs is lost: %v", evidence)
		}
	})
}

// Docker's free space that cannot be measured is left out, never invented:
// the reason (the statfs refusal, or GET /info failing) is in the report.
func TestDockerDiskSpaceThatCannotBeMeasuredIsLeftOutWithTheReason(t *testing.T) {
	client := newFakeImageDockerClient()
	missing := filepath.Join(t.TempDir(), "not-visible-to-this-service")
	client.info = containers.DaemonFacts{DataRootDirectory: missing, ProxySettingsReported: true}
	evidence := PullFailureEvidence(context.Background(), client, "vllm/vllm-openai:v1", PullProgress{})
	if _, present := evidence[knownerrors.DockerDiskSpace]; present {
		t.Fatalf("docker_disk_space is present for a path statfs refuses: %v", evidence)
	}
	if reason := evidence[dockerDiskSpaceNotMeasured]; !strings.Contains(reason, missing) || !strings.Contains(reason, "statfs") {
		t.Fatalf("the reason = %q, want the path and the statfs refusal", reason)
	}

	client.infoError = errors.New("Docker API GET /info failed: dial unix /var/run/docker.sock: connect: connection refused")
	evidence = PullFailureEvidence(context.Background(), client, "vllm/vllm-openai:v1", PullProgress{})
	for _, key := range []string{knownerrors.DockerDiskSpace, knownerrors.ProxyInUse} {
		if _, present := evidence[key]; present {
			t.Errorf("%s is present although GET /info failed: %v", key, evidence)
		}
	}
	for _, key := range []string{dockerDiskSpaceNotMeasured, proxyInUseNotRead} {
		if !strings.Contains(evidence[key], "connection refused") {
			t.Errorf("%s = %q, want Docker's complete reason", key, evidence[key])
		}
	}
}

// A pull retried by a newer revision that fails for another reason keeps the
// streak's first message, and latest_cause names the newest cause; a success
// ends the streak.
func TestARetriedPullThatFailsForAnotherReasonCarriesTheLatestCause(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullError[pinned] = errors.New("toomanyrequests: You have reached your pull rate limit")
	reconciler := NewReconciler(client, nil, nil)
	recorder := &reportRecorder{}
	reconciler.SetErrorReportRecorder(recorder.record)
	specs := []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}

	_ = reconciler.Reconcile(context.Background(), 1, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	client.mu.Lock()
	client.pullError[pinned] = errors.New("unauthorized: authentication required")
	client.mu.Unlock()
	_ = reconciler.Reconcile(context.Background(), 2, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")

	reports := recorder.all()
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want one per failed attempt", len(reports))
	}
	if reports[1].message != reports[0].message || !strings.Contains(reports[1].message, "toomanyrequests") {
		t.Fatalf("the second report's message = %q, want the streak's first message %q", reports[1].message, reports[0].message)
	}
	if got := reports[1].context[knownerrors.LatestCause]; got != "unauthorized: authentication required" {
		t.Fatalf("latest_cause = %q, want the newest cause", got)
	}
	// The observation shows the operator the current failure.
	image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]
	if !strings.Contains(image.Error.Message, "unauthorized: authentication required") {
		t.Fatalf("the resource's message = %q, want the current cause", image.Error.Message)
	}

	// A success ends the streak: the next failure starts a new one.
	client.mu.Lock()
	delete(client.pullError, pinned)
	client.mu.Unlock()
	_ = reconciler.Reconcile(context.Background(), 3, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	client.mu.Lock()
	delete(client.images, pinned)
	client.pullError[pinned] = errors.New("unauthorized: authentication required")
	client.mu.Unlock()
	_ = reconciler.Reconcile(context.Background(), 4, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	reports = recorder.all()
	last := reports[len(reports)-1]
	if _, present := last.context[knownerrors.LatestCause]; present || !strings.Contains(last.message, "unauthorized") {
		t.Fatalf("the failure after a success = %q %v, want a new streak", last.message, last.context)
	}
}

// The Docker calls that wrote no report before write one now, through the
// same recorder: an inspect while reconciling, an inspect while observing, a
// refused removal and an unreadable tracked list, each with the full text.
func TestTheImageLoopsOtherFailuresWriteAnErrorReport(t *testing.T) {
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	dockerText := "Docker API GET /images/" + pinned + "/json returned HTTP 500: " +
		`{"message":"error reading the image store: input/output error"}`

	t.Run("inspect while reconciling", func(t *testing.T) {
		client := newFakeImageDockerClient()
		client.inspectError[pinned] = errors.New(dockerText)
		reconciler := NewReconciler(client, nil, nil)
		recorder := &reportRecorder{}
		reconciler.SetErrorReportRecorder(recorder.record)
		_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
		reports := recorder.all()
		if len(reports) != 1 || reports[0].code != ReasonDockerCallFailed {
			t.Fatalf("reports = %+v, want one model-image-docker-call-failed", reports)
		}
		if !strings.Contains(reports[0].message, "input/output error") ||
			!strings.Contains(reports[0].context[errorTextContextKey], dockerText) ||
			reports[0].context[knownerrors.ImageReference] != pinned {
			t.Fatalf("report = %+v, want Docker's full text and the image", reports[0])
		}
		// A repeat of the streak is recorded again; the writer coalesces it.
		_ = reconciler.Reconcile(context.Background(), 2, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
		if reports = recorder.all(); len(reports) != 2 || reports[1].message != reports[0].message {
			t.Fatalf("reports = %+v, want the repeat recorded with the streak's message", reports)
		}
	})

	t.Run("inspect while observing", func(t *testing.T) {
		client := newFakeImageDockerClient()
		reconciler := NewReconciler(client, nil, nil)
		reconciler.tracked["vllm/vllm-openai:v1"] = StateRecord{
			ModelImageID: "vllm/vllm-openai:v1", ImageReference: "vllm/vllm-openai:v1",
			ExpectedDigest: "sha256:" + strings.Repeat("a", 64), DesiredStateRevision: 1,
		}
		client.inspectError[pinned] = errors.New(dockerText)
		recorder := &reportRecorder{}
		reconciler.SetErrorReportRecorder(recorder.record)
		image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]
		reports := recorder.all()
		if len(reports) != 1 || reports[0].code != ReasonDockerCallFailed || image.Error.Code != ReasonDockerCallFailed {
			t.Fatalf("reports = %+v, error = %+v, want one model-image-docker-call-failed", reports, image.Error)
		}
		if !strings.HasPrefix(image.Error.Message, "Image check failed: "+pinned+".\nCause: ") {
			t.Fatalf("message = %q, want the two-line layout", image.Error.Message)
		}
	})

	t.Run("refused removal", func(t *testing.T) {
		client := newFakeImageDockerClient()
		reconciler := NewReconciler(client, nil, nil)
		_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
		waitSettled(t, reconciler, "vllm/vllm-openai:v1")
		recorder := &reportRecorder{}
		reconciler.SetErrorReportRecorder(recorder.record)
		refusal := "Docker API DELETE /images/" + pinned + " returned HTTP 409: " +
			`{"message":"conflict: unable to remove repository reference (must force) - container 71f2 is using its referenced image"}`
		client.mu.Lock()
		client.removeError[pinned] = errors.New(refusal)
		client.mu.Unlock()
		_ = reconciler.Reconcile(context.Background(), 2, nil)
		reports := recorder.all()
		if len(reports) != 1 || reports[0].code != reasonRemovalFailed {
			t.Fatalf("reports = %+v, want one model-image-removal-failed", reports)
		}
		if reports[0].context[knownerrors.ImageReference] != pinned || reports[0].context[errorTextContextKey] != refusal {
			t.Fatalf("context = %v, want the image and Docker's full text", reports[0].context)
		}
	})

	t.Run("unreadable tracked list", func(t *testing.T) {
		reconciler := NewReconciler(newFakeImageDockerClient(),
			&refusingListStore{err: errors.New("disk I/O error reading the model images table")}, nil)
		recorder := &reportRecorder{}
		reconciler.SetErrorReportRecorder(recorder.record)
		_ = reconciler.ObserveDetailed(context.Background())
		reports := recorder.all()
		if len(reports) != 1 || reports[0].code != ReasonDockerCallFailed ||
			!strings.Contains(reports[0].message, "disk I/O error") {
			t.Fatalf("reports = %+v, want one report with the store's full text", reports)
		}
	})
}
