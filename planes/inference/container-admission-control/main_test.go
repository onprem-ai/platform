package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A parameter stands for one path segment, so an allowed operation never
// admits one below it, and an image's {name} spans the segments of a
// reference with a registry and a namespace.
func TestAnAllowedOperationNeverAdmitsAnotherBelowIt(t *testing.T) {
	for _, operation := range []string{
		"POST /containers/abc123/exec",
		"POST /containers/abc123/attach",
		"GET /containers/abc123/attach/ws",
		"GET /containers/abc123/json/extra",
		"DELETE /containers/abc123/extra",
		"DELETE /containers/",
		"DELETE /networks/",
		"POST /containers-no-such-collection",
		"GET /images//json",
	} {
		method, path, _ := strings.Cut(operation, " ")
		if inferenceNodeAllowlist.matches(method, path) {
			t.Errorf("the allowlist admitted %s", operation)
		}
	}
	for _, operation := range []string{
		"GET /images/registry.example.com:5000/team/model:v1/json",
		"DELETE /images/registry.example.com/team/model@sha256:0123",
		"DELETE /v1.44/networks/3cadd4ee2f47",
	} {
		method, path, _ := strings.Cut(operation, " ")
		if !inferenceNodeAllowlist.matches(method, path) {
			t.Errorf("the allowlist refused %s", operation)
		}
	}
}

// TestTheProxyForwardsAllowlistedRequestsAndRefusesTheRest exercises the
// forwarding loop end to end over a fake Docker socket: an allowed request
// travels whole (method, path, body, and the answer), and a refused one
// answers 403 without the Docker socket ever seeing it.
func TestTheProxyForwardsAllowlistedRequestsAndRefusesTheRest(t *testing.T) {
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			w.Header().Set("X-Docker-Fake", "answered")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer docker.Close()

	handler := &forwardingHandler{
		dockerSocket: "unused (the transport below dials the fake server)",
		allowed:      routeList{{http.MethodGet, "/_ping"}},
		client:       docker.Client(),
		logger:       discardLogger(),
	}

	response := httptest.NewRecorder()
	pingURL := docker.URL + "/_ping"
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, pingURL, nil))
	if response.Code != http.StatusOK || response.Body.String() != "OK" ||
		response.Header().Get("X-Docker-Fake") != "answered" {
		t.Fatalf("the forwarded answer = %d %q %q", response.Code, response.Body.String(), response.Header().Get("X-Docker-Fake"))
	}

	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, httptest.NewRequest(http.MethodPost, docker.URL+"/build", nil))
	if refused.Code != http.StatusForbidden {
		t.Fatalf("the refused request answered %d, want 403", refused.Code)
	}
	if !strings.Contains(refused.Body.String(), "allowlist") {
		t.Fatalf("the refusal = %q, want the allowlist reason", refused.Body.String())
	}
}

// TestTheListenSocketIsCreatedWithTheServiceAccountsPermissions pins the
// ownership story: the proxy creates its own socket (never following a
// stale one), 0660, so the service account reaches it without the docker
// group, and a leftover socket from a crashed proxy is replaced.
// TestDotSegmentsCannotSpellARefusedOperationUnderAnAllowedPrefix pins
// the defect this change fixes: the allowlist once matched the request
// path as raw text, so a path of dot segments under an allowed prefix
// (/containers/../networks/create) matched the containers/ prefix and was
// forwarded WHOLE — and Docker's own router then resolved the segments to
// the network creation the proxy had refused. The match and the forward
// both use the canonical path now: what matches is what Docker executes.
func TestDotSegmentsCannotSpellARefusedOperationUnderAnAllowedPrefix(t *testing.T) {
	allowed := routeList{
		{http.MethodGet, "/containers/json"},
		{http.MethodGet, "/containers/{id}/json"},
		{http.MethodGet, "/_ping"},
	}

	// The raw spellings whose canonical form ESCAPES the allowed prefix:
	// each resolves to a refused operation, and the allowlist says so on
	// the resolved name.
	for _, bypass := range []string{
		"/containers/../networks/create",
		"/containers/../build",
		"/v1.44/containers/../networks/create",
	} {
		if allowed.matches(http.MethodGet, bypass) {
			t.Fatalf("the dot-segment path %q matched the allowlist; the canonical form names a refused operation", bypass)
		}
		if allowed.matches(http.MethodPost, bypass) {
			t.Fatalf("the dot-segment path %q matched the allowlist for POST", bypass)
		}
	}
	// A traversal that cancels WITHIN the prefix (/containers/abc/.. is
	// /containers) stays an operation under it — the canonical
	// /containers/networks/create — where Docker's own router answers the
	// bogus per-container action with 404. The property the fix holds is
	// that the spelling never changes WHICH operation runs: the canonical
	// form is the only thing matched and forwarded.
	if canonicalPath("/containers/abc/../networks/create") != "/containers/networks/create" {
		t.Fatal("a within-prefix traversal resolved outside the prefix")
	}
	// The canonical form is what the segments spell: each of these IS the
	// operation the raw spelling resolves to, and the allowlist refuses
	// them by name too.
	for _, resolved := range []string{"/networks/create", "/build"} {
		if allowed.matches(http.MethodGet, resolved) || allowed.matches(http.MethodPost, resolved) {
			t.Fatalf("the resolved path %q matched the allowlist", resolved)
		}
	}
	// An allowed operation spelled with dot segments still works: the
	// canonical form is what Docker executes, and it is allowlisted.
	if !allowed.matches(http.MethodGet, "/containers/./json") {
		t.Fatal("the dot-segment spelling of an allowed operation was refused; the canonical /containers/json is allowed")
	}
	if !allowed.matches(http.MethodGet, "/v1.44/containers/abc/../json") {
		t.Fatal("the version-negotiated dot-segment spelling of an allowed operation was refused")
	}
	// Canonicalization itself: duplicate slashes collapse, a trailing
	// slash survives (the prefix matching depends on it), and a traversal
	// above the root clamps at the root.
	if canonicalPath("/containers//json") != "/containers/json" {
		t.Fatal("duplicate slashes did not collapse")
	}
	if canonicalPath("/containers/") != "/containers/" {
		t.Fatal("the trailing slash did not survive canonicalization")
	}
	if canonicalPath("/../_ping") != "/_ping" {
		t.Fatal("a traversal above the root did not clamp at the root")
	}
}

// TestTheForwardedRequestCarriesTheCanonicalPathNotTheRawSpelling pins
// the forward's half of the same defect: even a request the allowlist
// allows must reach Docker in the form the proxy matched, so the daemon's
// own router has no segments to resolve that the allowlist never saw.
func TestTheForwardedRequestCarriesTheCanonicalPathNotTheRawSpelling(t *testing.T) {
	var forwardedPath string
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwardedPath = r.URL.Path
		if r.URL.Path == "/containers/json" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer docker.Close()

	handler := &forwardingHandler{
		dockerSocket: "unused (the transport below dials the fake server)",
		allowed:      routeList{{http.MethodGet, "/containers/json"}, {http.MethodGet, "/containers/{id}/json"}},
		client:       docker.Client(),
		logger:       discardLogger(),
	}

	// The allowed operation, spelled with dot segments and a duplicate
	// slash: the allowlist matched the canonical /containers/json, and
	// that canonical form is what Docker must receive — never the raw
	// spelling the daemon could resolve differently.
	response := httptest.NewRecorder()
	dotted := docker.URL + "/containers/./json"
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, dotted, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("the allowed dotted request answered %d (%s), want the forwarded 200", response.Code, response.Body.String())
	}
	if forwardedPath != "/containers/json" {
		t.Fatalf("the forwarded path = %q, want the canonical /containers/json the allowlist matched", forwardedPath)
	}
}

// TestPercentEncodedDotSegmentsAreRefusedThroughTheHandler pins the
// encoded spelling end to end: net/http percent-decodes the request path
// before the handler sees it, so %2e%2e arrives at the allowlist as
// literal dot segments — and the canonicalization resolves them. The
// allowlist decides on the decoded, canonical form; an encoded traversal
// is a traversal, and the handler refuses it as the operation it names.
func TestPercentEncodedDotSegmentsAreRefusedThroughTheHandler(t *testing.T) {
	var sawRequest bool
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sawRequest = true
		w.WriteHeader(http.StatusOK)
	}))
	defer docker.Close()

	handler := &forwardingHandler{
		dockerSocket: "unused (the transport below dials the fake server)",
		allowed:      routeList{{http.MethodGet, "/containers/json"}, {http.MethodGet, "/containers/{id}/json"}},
		client:       docker.Client(),
		logger:       discardLogger(),
	}

	response := httptest.NewRecorder()
	encoded := docker.URL + "/containers/%2e%2e/networks/create"
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, encoded, nil))
	if response.Code != http.StatusForbidden {
		t.Fatalf("the percent-encoded traversal answered %d (%s), want the 403 of the operation it names", response.Code, response.Body.String())
	}
	if sawRequest {
		t.Fatal("the percent-encoded traversal was forwarded to the Docker socket; the decoded form names a refused operation")
	}
}

func TestTheListenSocketIsCreatedWithTheServiceAccountsPermissions(t *testing.T) {
	listenPath := filepath.Join(t.TempDir(), "proxy.sock")
	// A crashed previous proxy left its socket behind.
	if err := os.WriteFile(listenPath, []byte("stale"), 0o660); err != nil {
		t.Fatal(err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	listener, err := listenReplacingStaleSocket(listenPath, currentGroup(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()

	information, err := os.Stat(listenPath)
	if err != nil {
		t.Fatal(err)
	}
	if information.Mode().Perm() != 0o660 {
		t.Fatalf("the socket's permissions = %o, want 0660", information.Mode().Perm())
	}
	// The stale socket was replaced, not followed: the file answers as a
	// socket now, over its own unix dialer.
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", listenPath)
			},
		},
	}
	response, err := client.Get("http://docker.invalid/")
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("the replaced socket did not answer: %v %v", response, err)
	}
	_ = response.Body.Close()
}

// TestThePolicyIsRequiredAndNamedFromItsVocabulary pins the -policy flag:
// the two policies start, a start without one is refused with both names (the
// flag has no default, so no start line runs a policy it does not state), and
// an unknown name is refused with the vocabulary, never a silent default.
func TestThePolicyIsRequiredAndNamedFromItsVocabulary(t *testing.T) {
	for _, policy := range []string{"inference-node", "control-plane"} {
		if err := checkPolicy(policy); err != nil {
			t.Fatalf("the policy %q was refused: %v", policy, err)
		}
	}
	for _, refused := range []string{"", "node", "everything"} {
		err := checkPolicy(refused)
		if err == nil {
			t.Fatalf("the policy %q was accepted; only inference-node and control-plane exist", refused)
		}
		if !strings.Contains(err.Error(), "inference-node") || !strings.Contains(err.Error(), "control-plane") {
			t.Fatalf("the refusal of %q = %q, want both policy names", refused, err.Error())
		}
	}
	if err := checkPolicy(""); !strings.Contains(err.Error(), "required") {
		t.Fatalf("the refusal of a missing policy = %q, want it to say the flag is required", err.Error())
	}
}

// discardLogger keeps the handler's warning logs out of the test output.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// currentGroup is the test's own group name, so the unprivileged test
// process can hand the socket to a group it already belongs to.
func currentGroup(t *testing.T) string {
	t.Helper()
	groupID := os.Getgid()
	group, err := user.LookupGroupId(strconv.Itoa(groupID))
	if err != nil {
		t.Fatalf("could not look up the test's own group: %v", err)
	}
	return group.Name
}

func TestTheAllowlistMatchesVersionNegotiatedPaths(t *testing.T) {
	// The node negotiates by prefixing /v1.44/; the allowlist names the
	// unversioned operation, and the prefix is stripped before matching,
	// so a future API version change updates the node's constant, not
	// this list.
	if !inferenceNodeAllowlist.matches("GET", "/v1.44/containers/json") {
		t.Fatal("the version-negotiated containers/json was refused")
	}
	if !inferenceNodeAllowlist.matches("POST", "/v1.44/images/create") {
		t.Fatal("the version-negotiated images/create was refused")
	}
	if !inferenceNodeAllowlist.matches("DELETE", "/v1.44/containers/abc123") {
		t.Fatal("the version-negotiated container removal was refused")
	}
	if inferenceNodeAllowlist.matches("POST", "/v1.44/build") {
		t.Fatal("the version-negotiated build was allowed")
	}
	if inferenceNodeAllowlist.matches("POST", "/v1.44/containers/abc123/exec") {
		t.Fatal("the version-negotiated exec was allowed")
	}
	// The strip does not eat non-version prefixes.
	if stripVersionPrefix("/var/run/docker.sock") != "/var/run/docker.sock" {
		t.Fatal("a non-version path was stripped")
	}
	if stripVersionPrefix("/vXYZ/containers/json") != "/vXYZ/containers/json" {
		t.Fatal("a non-numeric v-prefix was stripped")
	}
}

// fakeDockerOnSocket serves handler on a unix socket in a temporary directory,
// the way the machine's Docker answers, and returns the socket's path.
func fakeDockerOnSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return socket
}

// TestALongAnswerStreamsPastTheAnswerTimeout: the answer timeout bounds how
// long Docker takes to start answering, never the answer itself, and each
// chunk reaches the caller when Docker sends it. The fake Docker answers at
// once and holds its second chunk until the test releases it: the first chunk
// must arrive while the second is held (a buffered copy would hold both), and
// the second must still arrive after the answer timeout has passed.
func TestALongAnswerStreamsPastTheAnswerTimeout(t *testing.T) {
	const answerTimeout = 50 * time.Millisecond
	release := make(chan struct{})
	socket := fakeDockerOnSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("first chunk\n"))
		w.(http.Flusher).Flush()
		<-release
		_, _ = w.Write([]byte("second chunk\n"))
	}))
	handler := &forwardingHandler{
		allowed: routeList{{http.MethodGet, "/containers/{id}/logs"}},
		client:  unixSocketClient(socket, answerTimeout),
		logger:  discardLogger(),
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	response, err := http.Get(server.URL + "/containers/abc123/logs?follow=1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	first := make([]byte, len("first chunk\n"))
	if _, err := io.ReadFull(response.Body, first); err != nil {
		t.Fatalf("the first chunk did not arrive: %v", err)
	}
	// The stream is open past the answer timeout: that much time passes on a
	// timer before the fake Docker sends the rest.
	<-time.After(4 * answerTimeout)
	close(release)
	rest, err := io.ReadAll(response.Body)
	if err != nil || string(rest) != "second chunk\n" {
		t.Fatalf("the rest of the answer = %q, %v; want the second chunk, the stream not cut at the answer timeout", rest, err)
	}
}

// TestADockerThatNeverAnswersIsGivenUpAfterTheAnswerTimeout: the other half.
// A Docker that accepts the request and never starts answering is given up
// with 502 and the reason, instead of holding the caller forever.
func TestADockerThatNeverAnswersIsGivenUpAfterTheAnswerTimeout(t *testing.T) {
	hold := make(chan struct{})
	defer close(hold)
	socket := fakeDockerOnSocket(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hold }))
	handler := &forwardingHandler{
		allowed: routeList{{http.MethodGet, "/_ping"}},
		client:  unixSocketClient(socket, 50*time.Millisecond),
		logger:  discardLogger(),
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/_ping", nil))
	if response.Code != http.StatusBadGateway {
		t.Fatalf("a Docker that never answered = %d %q, want 502", response.Code, response.Body.String())
	}
}

func TestProxyFromEnvironmentTakesEverySpellingAndRefusesConflicts(t *testing.T) {
	environment := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	for _, spelling := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		https, no, err := proxyFromEnvironment(environment(map[string]string{spelling: "http://10.0.0.9:3128", "no_proxy": "10.0.0.1"}))
		if err != nil || https != "http://10.0.0.9:3128" || no != "10.0.0.1" {
			t.Fatalf("%s: %q, %q, %v", spelling, https, no, err)
		}
	}
	_, _, err := proxyFromEnvironment(environment(map[string]string{"HTTPS_PROXY": "http://10.0.0.9:3128", "https_proxy": "http://10.0.0.8:3128"}))
	if err == nil || !strings.Contains(err.Error(), "HTTPS_PROXY") || !strings.Contains(err.Error(), "https_proxy") ||
		!strings.Contains(err.Error(), "Cause:") || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("error = %v, want both spellings named in the Cause/Fix layout", err)
	}
	if strings.Contains(err.Error(), "10.0.0.9") {
		t.Fatalf("the refusal must not repeat the values, which may carry a password: %v", err)
	}
}
