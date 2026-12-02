package diagnostics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServerServeAndShutdown(t *testing.T) {
	snapshotCalls := 0
	server := New(
		func() Snapshot {
			snapshotCalls++
			return Snapshot{
				ManagementConnected:  true,
				Initialized:          true,
				InferenceNodeID:      "test-id",
				DisplayName:          "test-node",
				DesiredStateRevision: 5,
				MetricsForwarding:    strPtr("connected"),
			}
		},
		func() ([]byte, bool) { return []byte("# metrics\n"), true },
		"test-version", nil)
	socketPath := shortSocketPath(t)
	if err := server.Listen(socketPath); err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	info, err := os.Stat(socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Type() != os.ModeSocket || info.Mode().Perm() != 0o600 {
		t.Fatalf("the socket is %v, want a socket only its owner may open (0600)", info.Mode())
	}

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(ctx) }()

	// Listen has already bound the socket. One request waits for Serve to
	// accept it; success is an actual response, never a loop timing out.
	probeContext, probeCancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer probeCancel()
	client := Client(socketPath, 30*time.Second)
	defer client.CloseIdleConnections()
	request, requestErr := http.NewRequestWithContext(probeContext, http.MethodGet, URL("/healthz"), nil)
	if requestErr != nil {
		t.Fatal(requestErr)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("the bound diagnostics listener did not serve healthz: %v", err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", response.StatusCode)
	}

	// Shutdown.
	cancel()
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve() returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve() did not return after cancellation")
	}

	// The endpoint is no longer reachable.
	request, requestErr = http.NewRequestWithContext(probeContext, http.MethodGet, URL("/healthz"), nil)
	if requestErr != nil {
		t.Fatalf("building the healthz probe request: %v", requestErr)
	}
	if response, err := client.Do(request); err == nil {
		// Nothing actionable remains: the probe only asserts that the
		// connection is now refused.
		_ = response.Body.Close()
		t.Fatal("the server is still serving after shutdown")
	}
	// Closing the listener removes the socket file, so the next start
	// finds a clean path.
	if _, err := os.Lstat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("the socket file is still there after shutdown (lstat err=%v)", err)
	}
}

// shortSocketPath is a socket path in a short temporary directory: a Unix
// socket path has a length limit, and a test's own directory can be long.
func shortSocketPath(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "diag")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return SocketPath(directory)
}

func TestReadinessReportsMetricsForwardingFields(t *testing.T) {
	phase := "retrying"
	detail := "vmagent exited"
	server := New(
		func() Snapshot {
			return Snapshot{
				ManagementConnected:    true,
				Initialized:            true,
				MetricsForwarding:      &phase,
				MetricsForwardingError: &detail,
			}
		},
		nil, "v", nil)
	handler := server.Handler()

	// A retrying vmagent makes the node not ready.
	recorder := newRecordingHandler(handler)
	recorder.get("/readyz")
	if recorder.status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (vmagent retrying)", recorder.status)
	}
	var body readinessBody
	if err := json.Unmarshal(recorder.body, &body); err != nil {
		t.Fatal(err)
	}
	if body.MetricsForwarding == nil || *body.MetricsForwarding != "retrying" {
		t.Fatalf("metrics_forwarding = %v", body.MetricsForwarding)
	}
	if body.MetricsForwardingError == nil || *body.MetricsForwardingError != "vmagent exited" {
		t.Fatalf("metrics_forwarding_error = %v", body.MetricsForwardingError)
	}

	// A connected vmagent makes the node ready.
	phase = "connected"
	recorder = newRecordingHandler(handler)
	recorder.get("/readyz")
	if recorder.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (vmagent connected)", recorder.status)
	}
}

func TestMetricsServesNotReadyWithoutSource(t *testing.T) {
	server := New(func() Snapshot { return Snapshot{} }, nil, "v", nil)
	recorder := newRecordingHandler(server.Handler())
	recorder.get("/metrics")
	if recorder.status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 without a metrics source", recorder.status)
	}
}

func TestMetricsServesTheSourceBodyVerbatim(t *testing.T) {
	expectedBody := "# HELP test_metric A test.\n# TYPE test_metric gauge\ntest_metric 42\n"
	server := New(
		func() Snapshot { return Snapshot{} },
		func() ([]byte, bool) { return []byte(expectedBody), true },
		"v", nil)
	recorder := newRecordingHandler(server.Handler())
	recorder.get("/metrics")
	if recorder.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.status)
	}
	if string(recorder.body) != expectedBody {
		t.Fatalf("body = %q, want the source body verbatim", recorder.body)
	}
	if !strings.Contains(recorder.contentType, "text/plain; version=0.0.4") {
		t.Fatalf("content-type = %q", recorder.contentType)
	}
}

func TestMetricsForwardingFailedRule(t *testing.T) {
	// failed → not ready.
	if !metricsForwardingFailed(strPtr("failed")) {
		t.Fatal("failed should make the node not ready")
	}
	// retrying → not ready.
	if !metricsForwardingFailed(strPtr("retrying")) {
		t.Fatal("retrying should make the node not ready")
	}
	// connected → ready.
	if metricsForwardingFailed(strPtr("connected")) {
		t.Fatal("connected should NOT make the node not ready")
	}
	// nil → no opinion.
	if metricsForwardingFailed(nil) {
		t.Fatal("nil should NOT make the node not ready")
	}
}

func TestListenRefusesASocketPathTheSystemCannotHoldAndNamesTheFix(t *testing.T) {
	server := New(func() Snapshot { return Snapshot{} }, nil, "v", nil)
	long := SocketPath("/" + strings.Repeat("d", 200))
	err := server.Listen(long)
	if err == nil || !strings.Contains(err.Error(), "INFERENCE_NODE_DATA_DIRECTORY") || !strings.Contains(err.Error(), long) {
		t.Fatalf("Listen(%q) error = %v, want the refusal naming the path and the setting", long, err)
	}
}

func TestListenOnAnUnusablePathNamesTheSocket(t *testing.T) {
	server := New(func() Snapshot { return Snapshot{} }, nil, "v", nil)
	missing := SocketPath(filepath.Join(t.TempDir(), "absent"))
	err := server.Listen(missing)
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("Listen(%q) error = %v, want the reason naming the socket", missing, err)
	}
}

func strPtr(s string) *string { return &s }

// recordingHandler wraps an http.Handler with a single GET.
type recordingHandler struct {
	handler     http.Handler
	status      int
	body        []byte
	contentType string
}

func newRecordingHandler(handler http.Handler) *recordingHandler {
	return &recordingHandler{handler: handler}
}

func (r *recordingHandler) get(path string) {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
	r.handler.ServeHTTP(recorder, request)
	r.status = recorder.Code
	r.body = recorder.Body.Bytes()
	r.contentType = recorder.Header().Get("Content-Type")
}
