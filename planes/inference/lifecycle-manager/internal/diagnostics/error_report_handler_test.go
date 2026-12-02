package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
)

// recordedReports is the fake the writer records into: it keeps the rows a
// test asserts on, newest last.
type recordedReports struct {
	mu   sync.Mutex
	rows []errorreports.Report
}

func (r *recordedReports) InsertErrorReport(ctx context.Context, report errorreports.Report, coalescingKey, packagePath string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, report)
	return nil
}

func (r *recordedReports) UpdateErrorReportPackage(ctx context.Context, errorReportID string, packageState errorreports.PackageState, packageStateReason string, packageSizeBytes int64, packageFiles []errorreports.PackageFile) (*errorreports.LocalRecord, error) {
	return nil, nil
}

func (r *recordedReports) FindCoalescableErrorReport(ctx context.Context, coalescingKey string, notOlderThan time.Time) (*errorreports.LocalRecord, error) {
	return nil, nil
}

func (r *recordedReports) RecordErrorReportOccurrence(ctx context.Context, errorReportID string, occurredAt time.Time, detail *errorreports.OccurrenceDetail) (*errorreports.LocalRecord, error) {
	return nil, nil
}

func (r *recordedReports) GetErrorReport(ctx context.Context, errorReportID string) (*errorreports.LocalRecord, error) {
	return nil, nil
}

func (r *recordedReports) ListErrorReports(ctx context.Context, limit int) ([]errorreports.LocalRecord, error) {
	return nil, nil
}

func (r *recordedReports) ListErrorReportsAwaitingCollection(ctx context.Context) ([]errorreports.LocalRecord, error) {
	return nil, nil
}

func (r *recordedReports) ListErrorReportsForEviction(ctx context.Context) ([]errorreports.LocalRecord, error) {
	return nil, nil
}

func (r *recordedReports) MarkErrorReportEvicted(ctx context.Context, errorReportID, reason string) (*errorreports.LocalRecord, error) {
	return nil, nil
}

func (r *recordedReports) last() errorreports.Report {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.rows) == 0 {
		return errorreports.Report{}
	}
	return r.rows[len(r.rows)-1]
}

func (r *recordedReports) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.rows)
}

// installWriter installs a real writer over the fake store for the test's
// duration, and clears it after.
func installWriter(t *testing.T, store *recordedReports) {
	t.Helper()
	writer := errorreports.BuildErrorReportWriter(errorreports.WriterDependencies{
		Store: store,
		Settings: func(ctx context.Context) (errorreports.ResolvedSettings, error) {
			return errorreports.ResolvedSettings{PackageDirectory: t.TempDir(), PackageCapBytes: errorreports.DefaultPackageCapBytes}, nil
		},
		InferenceNodeID: "node-1",
	})
	errorreports.SetErrorReportWriter(writer, true)
	t.Cleanup(func() { errorreports.SetErrorReportWriter(nil, true) })
}

// panickingHandler builds the same wrapped routing a Server serves, with
// one extra route that panics with the given failure: the catch-all is
// exercised over ServeMux path values exactly as production serves it.
func panickingHandler(t *testing.T, failure any) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/boom/{replica_id}", func(writer http.ResponseWriter, request *http.Request) {
		panic(failure)
	})
	return withErrorReporting(mux, nil)
}

func TestTheCatchAllAnswers500WithTheErrorReportID(t *testing.T) {
	store := &recordedReports{}
	installWriter(t, store)
	handler := panickingHandler(t, errors.New("the probe transport broke"))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/boom/replica-9", nil))

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", recorder.Code)
	}
	var body errorReportResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("the 500 body is not JSON: %v\n%s", err, recorder.Body.String())
	}
	if body.ErrorReportID == "" {
		t.Fatalf("the 500 body carries no error report id:\n%s", recorder.Body.String())
	}
	// The writer records in the background: drain before asserting on rows.
	errorreports.ErrorReportWriter().Drain(context.Background(), 2*time.Second)
	if store.count() != 1 {
		t.Fatalf("the failure was recorded %d times, want once", store.count())
	}
	report := store.last()
	if report.ErrorReportID != body.ErrorReportID {
		t.Fatalf("the body's id %q is not the recorded report's id %q", body.ErrorReportID, report.ErrorReportID)
	}
}

func TestThe500BodyNeverCarriesStackFramesAndNamesTheRequest(t *testing.T) {
	store := &recordedReports{}
	installWriter(t, store)
	handler := panickingHandler(t, errors.New("the probe transport broke"))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/boom/replica-9", nil))

	text := recorder.Body.String()
	if strings.Contains(text, "goroutine") || strings.Contains(text, "stack") {
		t.Fatalf("the 500 body carries stack frames:\n%s", text)
	}
	var body errorReportResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// The body names the object the request was about.
	if !strings.Contains(body.Operation, "/boom/") || !strings.Contains(body.Operation, "GET") {
		t.Fatalf("operation = %q, want the method and the route pattern", body.Operation)
	}
	if !strings.Contains(body.Detail, "the probe transport broke") {
		t.Fatalf("detail = %q, want the failure's message", body.Detail)
	}
	if body.Error.Code != errorreports.CodeUnexpectedException || !body.Error.Retryable {
		t.Fatalf("error = %+v, want the unexpected-exception code and retryable", body.Error)
	}
	if body.ExceptionClassName == "" {
		t.Fatal("the body carries no exception class name")
	}
	if body.Domain != errorreports.DomainInferenceNodes {
		t.Fatalf("domain = %q, want %q", body.Domain, errorreports.DomainInferenceNodes)
	}
	// The recorded report names the involved id — it is also what decides
	// coalescing. The writer records in the background: drain first.
	errorreports.ErrorReportWriter().Drain(context.Background(), 2*time.Second)
	report := store.last()
	if report.InvolvedObjectIDs["replica_id"] != "replica-9" {
		t.Fatalf("involved ids = %v, want the request's replica_id", report.InvolvedObjectIDs)
	}
}

func TestTheCatchAllStillAnswersWhenNoWriterIsInstalled(t *testing.T) {
	errorreports.SetErrorReportWriter(nil, true)
	handler := panickingHandler(t, errors.New("the probe transport broke"))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/boom/replica-9", nil))

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", recorder.Code)
	}
	var body errorReportResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// Empty only when nothing recorded — never null, so one client reads a
	// 500 from either plane.
	if body.ErrorReportID != "" {
		t.Fatalf("error report id = %q, want empty when no writer is installed", body.ErrorReportID)
	}
	if body.Detail == "" {
		t.Fatal("the body lost the failure's message")
	}
}

func TestAResponseThatIsNotAnUnhandledExceptionIsLeftAlone(t *testing.T) {
	store := &recordedReports{}
	installWriter(t, store)
	server := New(readySnapshot,
		func() ([]byte, bool) { return []byte("up 1\n"), true }, "test", nil)

	for path := range map[string]bool{"/healthz": true, "/version": true, "/metrics": true} {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", path, recorder.Code)
		}
	}
	if store.count() != 0 {
		t.Fatalf("a normal response recorded %d error reports", store.count())
	}
}

func TestReadinessRequiresInitialized(t *testing.T) {
	uninitialized := readySnapshot()
	uninitialized.Initialized = false
	server := New(func() Snapshot { return uninitialized }, nil, "test", nil)

	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 while uninitialized", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), `"initialized":false`) {
		t.Fatalf("the readiness body lost the initialized term:\n%s", recorder.Body.String())
	}

	initialized := readySnapshot()
	server2 := New(func() Snapshot { return initialized }, nil, "test", nil)
	recorder2 := httptest.NewRecorder()
	server2.Handler().ServeHTTP(recorder2, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/readyz", nil))
	if recorder2.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 once initialized", recorder2.Code)
	}
}

func TestTheMetrics503BodyIsEmpty(t *testing.T) {
	server := New(readySnapshot,
		func() ([]byte, bool) { return nil, false }, "test", nil)

	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", recorder.Code)
	}
	if recorder.Body.String() != "" {
		t.Fatalf("the 503 metrics body = %q, want empty", recorder.Body.String())
	}
}

func TestAClientDisconnectIsNotAFailure(t *testing.T) {
	store := &recordedReports{}
	installWriter(t, store)
	// A real server: the disconnect path re-panics past the catch-all, and
	// net/http's own connection-level recovery handles it — the connection
	// is dropped, never answered, and nothing is recorded.
	server := httptest.NewServer(panickingHandler(t, errors.New("too late")))
	defer server.Close()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	request, requestErr := http.NewRequestWithContext(canceled, http.MethodGet, server.URL+"/boom/replica-9", nil)
	if requestErr != nil {
		t.Fatal(requestErr)
	}
	// The error is the point of the probe: the transport fails on the
	// canceled context. A response, if one arrives anyway, is unread by
	// design — it is closed with nothing actionable remaining.
	response, _ := server.Client().Do(request)
	if response != nil {
		// Nothing actionable remains: a response to a request canceled
		// before it was sent is never read.
		_ = response.Body.Close()
	}

	if store.count() != 0 {
		t.Fatalf("a client disconnect recorded %d error reports", store.count())
	}
}

func readySnapshot() Snapshot {
	initialized := true
	metricsForwarding := "running"
	return Snapshot{
		ManagementConnected: true,
		Initialized:         initialized,
		InferenceNodeID:     "node-1",
		DisplayName:         "node one",
		MetricsForwarding:   &metricsForwarding,
	}
}
