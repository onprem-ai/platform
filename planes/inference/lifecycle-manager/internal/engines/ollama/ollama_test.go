package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func withSeams(t *testing.T, found bool, versionOutput string) *ollamaTestServer {
	t.Helper()
	server := &ollamaTestServer{}
	server.start()
	restore := SetSeamsForTest(func(name string) (string, error) {
		if name == "ollama" && found {
			return "/usr/local/bin/ollama", nil
		}
		return "", os.ErrNotExist
	}, func(ctx context.Context, command []string) (string, error) {
		return versionOutput, nil
	})
	restoreClient := SetHTTPClientForTest(server.httpClient())
	t.Cleanup(func() {
		restore()
		restoreClient()
		server.close()
	})
	return server
}

// ollamaTestServer fakes the Ollama local API: it records every create
// request and answers with a configurable status, so the adapter's request
// shapes and error handling are asserted against real HTTP.
type ollamaTestServer struct {
	mu       sync.Mutex
	server   *httptest.Server
	requests []map[string]any
	// handler decides the response for the n-th create request.
	handler func(requestNumber int, request map[string]any) (int, string)
}

func (s *ollamaTestServer) start() {
	s.mu.Lock()
	s.handler = func(requestNumber int, request map[string]any) (int, string) {
		return http.StatusOK, `{"status":"success"}`
	}
	s.mu.Unlock()
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request map[string]any
		_ = json.Unmarshal(body, &request)
		s.mu.Lock()
		s.requests = append(s.requests, request)
		number := len(s.requests)
		handler := s.handler
		s.mu.Unlock()
		status, payload := handler(number, request)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(payload))
	}))
}

func (s *ollamaTestServer) httpClient() *http.Client {
	// Route every request to the test server regardless of the URL the
	// adapter built.
	return &http.Client{Transport: rewritingTransport{s.server.URL}}
}

func (s *ollamaTestServer) close() { s.server.Close() }

func (s *ollamaTestServer) recordedRequests() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.requests...)
}

// rewritingTransport sends every request to the target base URL.
type rewritingTransport struct{ baseURL string }

func (t rewritingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	rewritten := request.Clone(request.Context())
	rewritten.URL.Scheme = "http"
	rewritten.URL.Host = strings.TrimPrefix(t.baseURL, "http://")
	return http.DefaultTransport.RoundTrip(rewritten)
}

func weightDirectoryWithOneGGUF(t *testing.T) string {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "Model_A")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "model.gguf"), []byte("gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	return directory
}

func TestDiscoverReportsTheCommandAndVersion(t *testing.T) {
	withSeams(t, true, "ollama version is 0.12.6")
	answer, err := New().Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	command, version := answer.Command, answer.Version
	if !reflect.DeepEqual(command, []string{"/usr/local/bin/ollama"}) {
		t.Fatalf("command = %v", command)
	}
	if version != "0.12.6" {
		t.Fatalf("version = %q", version)
	}
	if len(answer.ProbeEvidence) != 2 {
		t.Fatalf("probe evidence = %d entries, want 2 (the PATH lookup and the --version run)", len(answer.ProbeEvidence))
	}
	if answer.ProbeEvidence[1].Probe != "/usr/local/bin/ollama --version" {
		t.Fatalf("evidence[1].probe = %q", answer.ProbeEvidence[1].Probe)
	}
	if answer.ProbeEvidence[1].Output != "ollama version is 0.12.6" {
		t.Fatalf("evidence[1].output = %q", answer.ProbeEvidence[1].Output)
	}
}

func TestLaunchArgumentsAreTheServeSubcommand(t *testing.T) {
	args := New().BuildLaunchArguments([]string{}, 9123, "/weights", "0.12.6")
	if !reflect.DeepEqual(args, []string{"serve"}) {
		t.Fatalf("args = %v, want the serve subcommand", args)
	}
}

func TestLaunchEnvironmentPointsOllamaAtTheAssignedPort(t *testing.T) {
	env := New().LaunchEnvironment("127.0.0.1", 9123)
	if env["OLLAMA_HOST"] != "127.0.0.1:9123" {
		t.Fatalf("env = %v, want OLLAMA_HOST with the node's port", env)
	}
}

func TestPrepareModelRegistersTheLocalGGUFWithTheModelfileShape(t *testing.T) {
	server := withSeams(t, true, "ollama version is 0.12.6")
	weights := weightDirectoryWithOneGGUF(t)

	if err := New().PrepareModel(context.Background(), "127.0.0.1", 9123, weights); err != nil {
		t.Fatalf("PrepareModel() error = %v", err)
	}
	requests := server.recordedRequests()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want one create", len(requests))
	}
	if requests[0]["model"] != "model-a" {
		t.Fatalf("model name = %v, want the sanitized directory name", requests[0]["model"])
	}
	modelfile, _ := requests[0]["modelfile"].(string)
	if !strings.HasPrefix(modelfile, "FROM /") || !strings.HasSuffix(modelfile, "model.gguf") {
		t.Fatalf("modelfile = %q, want FROM the local GGUF path", modelfile)
	}
}

func TestPrepareModelFallsBackToTheStructuredShapeAndRemembersIt(t *testing.T) {
	server := withSeams(t, true, "ollama version is 0.12.6")
	weights := weightDirectoryWithOneGGUF(t)

	// The first request (Modelfile shape) is rejected with the field
	// unknown; the adapter must retry with the structured shape.
	server.mu.Lock()
	server.handler = func(requestNumber int, request map[string]any) (int, string) {
		if _, hasModelfile := request["modelfile"]; hasModelfile {
			return http.StatusBadRequest, `{"error":"unknown field \"modelfile\""}`
		}
		return http.StatusOK, `{"status":"success"}`
	}
	server.mu.Unlock()

	provider := New()
	if err := provider.PrepareModel(context.Background(), "127.0.0.1", 9123, weights); err != nil {
		t.Fatalf("PrepareModel() error = %v", err)
	}
	requests := server.recordedRequests()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want the Modelfile try then the structured retry", len(requests))
	}
	if _, hasModelfile := requests[1]["modelfile"]; hasModelfile {
		t.Fatalf("second request = %v, want the structured shape", requests[1])
	}
	if from, _ := requests[1]["from"].(string); !strings.HasSuffix(from, "model.gguf") {
		t.Fatalf("from = %q, want the local GGUF path", from)
	}

	// The remembered shape persists: the next prepare goes straight to the
	// structured request.
	if err := provider.PrepareModel(context.Background(), "127.0.0.1", 9124, weights); err != nil {
		t.Fatalf("second PrepareModel() error = %v", err)
	}
	if got := len(server.recordedRequests()); got != 3 {
		t.Fatalf("requests = %d, want one more (no re-probing)", got)
	}
}

func TestPrepareModelRefusesADirectoryWithoutExactlyOneGGUF(t *testing.T) {
	withSeams(t, true, "ollama version is 0.12.6")
	empty := t.TempDir()
	err := New().PrepareModel(context.Background(), "127.0.0.1", 9123, empty)
	if err == nil || !strings.Contains(err.Error(), "no .gguf file") {
		t.Fatalf("error = %v, want the complete refusal", err)
	}

	two := filepath.Join(t.TempDir(), "two")
	if err := os.MkdirAll(two, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.gguf", "b.gguf"} {
		if err := os.WriteFile(filepath.Join(two, name), []byte("gguf"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	err = New().PrepareModel(context.Background(), "127.0.0.1", 9123, two)
	if err == nil || !strings.Contains(err.Error(), "2 .gguf files") {
		t.Fatalf("error = %v, want both files named", err)
	}
}

func TestPrepareModelCarriesOllamasCompleteReasonOnFailure(t *testing.T) {
	server := withSeams(t, true, "ollama version is 0.12.6")
	weights := weightDirectoryWithOneGGUF(t)
	server.mu.Lock()
	server.handler = func(int, map[string]any) (int, string) {
		return http.StatusInternalServerError, `{"error":"the blob store is read-only"}`
	}
	server.mu.Unlock()
	err := New().PrepareModel(context.Background(), "127.0.0.1", 9123, weights)
	if err == nil {
		t.Fatal("a failed create was accepted")
	}
	if !strings.Contains(err.Error(), "read-only") || !strings.Contains(err.Error(), "500") {
		t.Fatalf("error = %v, want Ollama's status and complete reason", err)
	}
}

// TestTheVersionProbeCarriesTheDiscoveryContext pins the probe's own
// bound: the version subprocess runs under the caller's context, so a
// cancelled discovery never starts it and a hung one dies with the
// context instead of hanging the launch past its phase's time.
func TestTheVersionProbeCarriesTheDiscoveryContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	output, err := runOutput(ctx, []string{os.Args[0], "-test.run=^TestNeverReachedHelper$"})
	if err == nil {
		t.Fatalf("the version probe with a cancelled context ran anyway (output %q)", output)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the version probe with a cancelled context = %v, want the context's own refusal", err)
	}
	if strings.TrimSpace(output) != "" {
		t.Errorf("the version probe with a cancelled context printed %q, want nothing", output)
	}
}
