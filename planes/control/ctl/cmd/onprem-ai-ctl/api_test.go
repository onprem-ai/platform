package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// apiControlPlane records the one request it receives and answers with status
// and body.
type apiControlPlane struct {
	server        *httptest.Server
	method        string
	path          string
	query         string
	authorization string
	contentType   string
	body          string
}

func newAPIControlPlane(t *testing.T, status int, answer string) *apiControlPlane {
	t.Helper()
	fake := &apiControlPlane{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		fake.method, fake.path, fake.query = request.Method, request.URL.Path, request.URL.RawQuery
		fake.authorization = request.Header.Get("Authorization")
		fake.contentType = request.Header.Get("Content-Type")
		fake.body = string(body)
		writer.WriteHeader(status)
		_, _ = writer.Write([]byte(answer))
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func apiSignedInEnvironment(t *testing.T, server *httptest.Server) controlPlaneEnvironmentValues {
	t.Helper()
	environment := testControlPlaneEnvironment(t, server)
	if err := storeControlPlaneCredentials(environment.credentialsPath, controlPlaneCredentials{
		ControlPlaneURL: server.URL, APIKey: "___probe___key",
	}); err != nil {
		t.Fatal(err)
	}
	return environment
}

func TestAPISendsTheRouteWithTheStoredKeyAndPrintsTheAnswer(t *testing.T) {
	fake := newAPIControlPlane(t, http.StatusOK, `{"users":[{"username":"alice"}]}`)
	environment := apiSignedInEnvironment(t, fake.server)
	var stdout, stderr bytes.Buffer

	code := run(
		[]string{"api", "get", "/api/v1/control-plane/api-keys/list?include_revoked=true"},
		environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("api failed (%d): %s", code, stderr.String())
	}
	if fake.method != http.MethodGet || fake.path != "/api/v1/control-plane/api-keys/list" || fake.query != "include_revoked=true" {
		t.Errorf("sent %s %s?%s", fake.method, fake.path, fake.query)
	}
	if fake.authorization != "Bearer ___probe___key" {
		t.Errorf("sent Authorization %q", fake.authorization)
	}
	if !strings.Contains(stdout.String(), "\"username\": \"alice\"") {
		t.Errorf("the answer is not printed indented: %s", stdout.String())
	}
}

func TestAPISendsABodyInlineFromAFileOrFromStandardInput(t *testing.T) {
	bodyFile := filepath.Join(t.TempDir(), "body.json")
	if err := os.WriteFile(bodyFile, []byte(`{"from":"file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		data, stdin, want string
	}{
		{data: `{"from":"inline"}`, want: `{"from":"inline"}`},
		{data: "@" + bodyFile, want: `{"from":"file"}`},
		{data: "-", stdin: `{"from":"stdin"}`, want: `{"from":"stdin"}`},
	} {
		fake := newAPIControlPlane(t, http.StatusOK, `{}`)
		environment := apiSignedInEnvironment(t, fake.server)
		var stdout, stderr bytes.Buffer
		code := run(
			[]string{"api", "POST", "/api/v1/users/deactivate", "--data", testCase.data},
			environment, strings.NewReader(testCase.stdin), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("api failed (%d): %s", code, stderr.String())
		}
		if fake.body != testCase.want || fake.contentType != "application/json" {
			t.Errorf("--data %s sent %q as %q", testCase.data, fake.body, fake.contentType)
		}
	}
}

func TestAPIPrintsTheRefusalWithItsErrorReportID(t *testing.T) {
	fake := newAPIControlPlane(t, http.StatusForbidden,
		`{"detail":"This needs the permission users:write.","error_report_id":"___probe___report"}`)
	environment := apiSignedInEnvironment(t, fake.server)
	var stdout, stderr bytes.Buffer

	code := run([]string{"api", "POST", "/api/v1/users/deactivate", "--data", `{}`},
		environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 {
		t.Fatalf("a refusal exits %d, want 1", code)
	}
	for _, want := range []string{"HTTP 403", "users:write", "error report ___probe___report"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the refusal lacks %q: %s", want, stderr.String())
		}
	}
}

func TestAPISendsNothingForAMistakeInTheCommand(t *testing.T) {
	fake := newAPIControlPlane(t, http.StatusOK, `{}`)
	environment := apiSignedInEnvironment(t, fake.server)
	for _, testCase := range []struct {
		args []string
		want string
	}{
		{args: []string{"api", "GET"}, want: "name the METHOD and the PATH"},
		{args: []string{"api", "PATCH", "/api/v1/users/list"}, want: "GET, POST, PUT or DELETE"},
		{args: []string{"api", "GET", "https://10.0.4.10:3443/api/v1/users/list"}, want: "starts with /api/"},
		{args: []string{"api", "POST", "/api/v1/users/deactivate", "--data", "not json"}, want: "not JSON"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(testCase.args, environment, strings.NewReader(""), &stdout, &stderr)
		if code != 2 || !strings.Contains(stderr.String(), testCase.want) {
			t.Errorf("%v exited %d: %s", testCase.args, code, stderr.String())
		}
	}
	if fake.method != "" {
		t.Errorf("a refused command sent %s %s", fake.method, fake.path)
	}
}

func TestAPIWithoutASignInSaysHowToSignIn(t *testing.T) {
	fake := newAPIControlPlane(t, http.StatusOK, `{}`)
	environment := testControlPlaneEnvironment(t, fake.server)
	var stdout, stderr bytes.Buffer

	code := run([]string{"api", "GET", "/api/v1/users/list"},
		environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 || !strings.Contains(stderr.String(), "onprem-ai-ctl login") {
		t.Errorf("exited %d: %s", code, stderr.String())
	}
}
