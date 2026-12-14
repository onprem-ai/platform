package huggingface

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
)

// The Hugging Face access token: sent to the hub and to no other host, read
// anew at every request, and never part of anything the client reports.

// probeAccessToken has the shape of a Hugging Face access token and is none.
const probeAccessToken = "hf_probeNotARealToken0123456789abcdef"

// settingLocationText is where the operator stores the token, as the
// control plane's UI names it.
const settingLocationText = "Configuration → Providers → Hugging Face → Access token"

func constantAccessToken(token string) func() string {
	return func() string { return token }
}

// gatedHub is a fake hub whose repository is gated: it answers only a
// request that carries probeAccessToken.
func gatedHub(t *testing.T) *fakeHub {
	t.Helper()
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	hub.requiredAccessToken = probeAccessToken
	return hub
}

// contentNetwork is a fake content delivery network on a host of its own:
// it serves the hub's files and records every request it answers.
type contentNetwork struct {
	server *httptest.Server
	// refuseWith, when set, answers every request with that status.
	refuseWith int
	mu         sync.Mutex
	seen       []seenRequest
}

// newContentNetwork starts the content network of hub and points the hub's
// resolve answers of LFS files at it.
func newContentNetwork(t *testing.T, hub *fakeHub) *contentNetwork {
	t.Helper()
	network := &contentNetwork{}
	network.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		network.mu.Lock()
		network.seen = append(network.seen, seenRequest{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization")})
		refuseWith := network.refuseWith
		network.mu.Unlock()
		if refuseWith != 0 {
			w.WriteHeader(refuseWith)
			return
		}
		for _, prefix := range []string{"/cdn/", "/cache/"} {
			if name, ok := strings.CutPrefix(r.URL.Path, prefix); ok {
				hub.serveContent(w, r, name)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(network.server.Close)
	hub.contentNetwork = network.server.URL
	return network
}

func (n *contentNetwork) requests() []seenRequest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]seenRequest(nil), n.seen...)
}

// assertEveryRequestCarries fails unless there is at least one request and
// each carries exactly the authorization (empty: none at all).
func assertEveryRequestCarries(t *testing.T, server string, requests []seenRequest, authorization string) {
	t.Helper()
	if len(requests) == 0 {
		t.Fatalf("%s answered no request, want the requests of this test", server)
	}
	for _, request := range requests {
		if request.authorization != authorization {
			t.Fatalf("%s %s to %s carried the Authorization header %q, want %q",
				request.method, request.path, server, request.authorization, authorization)
		}
	}
}

func TestTheAccessTokenIsSentWithEveryRequestToTheHub(t *testing.T) {
	hub := gatedHub(t)
	hub.pageSize = 2 // the token goes with every page of the file list
	hub.accessToken = constantAccessToken(probeAccessToken)
	client := newTestClient(t, hub)

	// The file list, a git file read for its SHA-256, and LFS files.
	snapshot, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/repo", renameSelection...))
	if err != nil {
		t.Fatalf("FetchHuggingFaceSnapshot() of a gated repository with its token: error = %v", err)
	}
	if len(snapshot.Files) != len(renameSelection) {
		t.Fatalf("files = %v, want the selection", snapshotPaths(snapshot))
	}
	// The resolve request of a git file and of its cached copy on the hub.
	grant, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), "config.json")
	if err != nil {
		t.Fatalf("FetchHuggingFaceAccess(config.json) of a gated repository with its token: error = %v", err)
	}
	if grant.URL != hub.server.URL+"/cache/config.json" || grant.RequiredHeaders["Authorization"] != "Bearer "+probeAccessToken {
		t.Fatalf("grant = %s with headers %d, want the hub's own copy and the token for its download", grant.URL, len(grant.RequiredHeaders))
	}
	if _, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), "model-00002-of-00002.safetensors"); err != nil {
		t.Fatalf("FetchHuggingFaceAccess(LFS file) of a gated repository with its token: error = %v", err)
	}
	assertEveryRequestCarries(t, "the hub", hub.requests(), "Bearer "+probeAccessToken)
}

func TestWithoutAnAccessTokenNoRequestCarriesAnAuthorization(t *testing.T) {
	sources := map[string]func() string{
		"no source":         nil,
		"an empty token":    constantAccessToken(""),
		"a token of blanks": constantAccessToken(" \n"),
	}
	for name, source := range sources {
		t.Run(name, func(t *testing.T) {
			hub := newFakeHub(t, "org/repo", jevLikeFiles())
			hub.accessToken = source
			client := newTestClient(t, hub)
			if _, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/repo", renameSelection...)); err != nil {
				t.Fatalf("FetchHuggingFaceSnapshot() error = %v", err)
			}
			for _, file := range []string{"config.json", "model-00002-of-00002.safetensors"} {
				grant, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), file)
				if err != nil {
					t.Fatalf("FetchHuggingFaceAccess(%s) error = %v", file, err)
				}
				if len(grant.RequiredHeaders) != 0 {
					t.Fatalf("the grant of %s names %d headers, want none without a token", file, len(grant.RequiredHeaders))
				}
			}
			assertEveryRequestCarries(t, "the hub", hub.requests(), "")
		})
	}
}

// The host rule: the token goes to the hub and to no other host, neither in
// a request the client sends itself (a git file read through a redirect,
// the size asked of a redirect's location) nor in the grant the downloader
// uses for the bytes.
func TestTheAccessTokenIsNeverSentToAnotherHost(t *testing.T) {
	hub := gatedHub(t)
	hub.accessToken = constantAccessToken(probeAccessToken)
	network := newContentNetwork(t, hub)
	hub.gitFilesOnContentNetwork = true
	client := newTestClient(t, hub)

	// The snapshot reads config.json through the hub's redirect to the
	// other host.
	if _, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/repo", renameSelection...)); err != nil {
		t.Fatalf("FetchHuggingFaceSnapshot() error = %v", err)
	}
	for _, file := range []string{"config.json", "model-00002-of-00002.safetensors"} {
		// The grant of the git file asks the other host for the size.
		grant, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), file)
		if err != nil {
			t.Fatalf("FetchHuggingFaceAccess(%s) error = %v", file, err)
		}
		if !strings.HasPrefix(grant.URL, network.server.URL+"/") {
			t.Fatalf("the grant of %s is %s, want a location on the other host", file, modelweights.DownloadSource(grant.URL))
		}
		if len(grant.RequiredHeaders) != 0 {
			t.Fatalf("the grant of %s on another host names %d headers, want none: the token is for the hub only",
				file, len(grant.RequiredHeaders))
		}
	}
	assertEveryRequestCarries(t, "the hub", hub.requests(), "Bearer "+probeAccessToken)
	assertEveryRequestCarries(t, "the other host", network.requests(), "")
	methods := map[string]bool{}
	for _, request := range network.requests() {
		methods[request.method] = true
	}
	if !methods[http.MethodGet] || !methods[http.MethodHead] {
		t.Fatalf("the other host saw %v, want the read of a git file (GET) and the size of its location (HEAD)", network.requests())
	}
}

// The same host on another port or scheme is another host.
func TestTheHubIsTheEndpointsSchemeHostAndPort(t *testing.T) {
	client, err := NewClient("https://hub.example.test", http.DefaultClient, nil, constantAccessToken(probeAccessToken))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"https://hub.example.test/org/repo/resolve/x/config.json": true,
		"https://HUB.example.test/api/models/org/repo/tree/x":     true,
		"https://hub.example.test:8443/org/repo":                  false,
		"http://hub.example.test/org/repo":                        false,
		"https://cdn.hub.example.test/org/repo":                   false,
		"https://hub.example.test.attacker.example/org/repo":      false,
		"https://attacker.example/hub.example.test":               false,
		"https://user@attacker.example/?hub.example.test":         false,
	}
	for location, wantToken := range cases {
		parsed, err := url.Parse(location)
		if err != nil {
			t.Fatal(err)
		}
		token, err := client.accessTokenFor(parsed, "a file")
		if err != nil {
			t.Fatalf("accessTokenFor(%s) error = %v", location, err)
		}
		if (token != "") != wantToken {
			t.Fatalf("accessTokenFor(%s) sends a token: %v, want %v", location, token != "", wantToken)
		}
	}
}

func TestAChangedAccessTokenIsUsedByTheNextRequest(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	current := probeAccessToken
	hub.accessToken = func() string { return current }
	client := newTestClient(t, hub)

	const replacement = "hf_probeAnotherNotRealToken9876543210"
	for _, step := range []struct{ token, authorization string }{
		{probeAccessToken, "Bearer " + probeAccessToken},
		{replacement, "Bearer " + replacement},
		{"", ""}, // the administrator cleared the token
		{probeAccessToken, "Bearer " + probeAccessToken},
	} {
		current = step.token
		before := len(hub.requests())
		grant, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), "config.json")
		if err != nil {
			t.Fatalf("FetchHuggingFaceAccess() error = %v", err)
		}
		assertEveryRequestCarries(t, "the hub", hub.requests()[before:], step.authorization)
		if got := grant.RequiredHeaders["Authorization"]; got != step.authorization {
			t.Fatalf("the grant's Authorization header is %d characters, want the token in force (%d characters)",
				len(got), len(step.authorization))
		}
	}
}

// assertAccessRefusal checks the operator message of a 401 or 403: the
// message layout, the status, the next steps, an operator-sized length, no
// internal names, no credential, and a refusal that retrying alone cannot
// change.
func assertAccessRefusal(t *testing.T, err error, contains ...string) string {
	t.Helper()
	if err == nil {
		t.Fatal("the request succeeded, want it refused")
	}
	message := err.Error()
	lines := strings.Split(message, "\n")
	if !strings.HasPrefix(lines[0], "Hugging Face refused ") || !strings.HasSuffix(lines[0], ".") {
		t.Fatalf("first line = %q, want one sentence saying what was refused", lines[0])
	}
	if len(lines) < 4 || !strings.HasPrefix(lines[1], "Cause:   HTTP 40") || !strings.Contains(message, "\nFix:     1. ") {
		t.Fatalf("message =\n%s\nwant the keyword lines: Cause: with the HTTP status, then Fix: with numbered steps", message)
	}
	for _, want := range append(contains, "Retry the download under Downloads.") {
		if !strings.Contains(message, want) {
			t.Fatalf("message =\n%s\nwant it to name %q", message, want)
		}
	}
	for _, leak := range []string{
		probeAccessToken, "probeNotARealToken", "Signature=",
		"download queue", "lifecycle manager", "desired state", "management stream",
	} {
		if strings.Contains(message, leak) {
			t.Fatalf("message =\n%s\nmust not carry %q", message, leak)
		}
	}
	// Counted in bytes, as the download's stored failure text is bounded.
	if length := len(message); length > 1000 {
		t.Fatalf("the message is %d bytes, want at most 1000:\n%s", length, message)
	}
	// The download shows the refusal as its own message, not as the cause
	// of another one.
	var own interface{ OperatorMessage() string }
	if !errors.As(err, &own) || own.OperatorMessage() != message {
		t.Fatalf("error = %v, want a refusal that is its own operator message", err)
	}
	var classified interface{ Retryable() bool }
	if !errors.As(err, &classified) || classified.Retryable() {
		t.Fatalf("error = %v, want a refusal the operator acts on, not a retry", err)
	}
	return message
}

// refusedBoth asks the gated hub for the file list (a GET, whose body says
// why) and for a file (a HEAD, whose X-Error-Message header says why).
func refusedBoth(t *testing.T, client *Client) map[string]error {
	t.Helper()
	_, snapshotErr := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/repo", renameSelection...))
	_, accessErr := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), "model-00002-of-00002.safetensors")
	return map[string]error{"the file list": snapshotErr, "a file": accessErr}
}

func TestARefusalWithoutAnAccessTokenNamesWhereToStoreOne(t *testing.T) {
	hub := gatedHub(t)
	client := newTestClient(t, hub)
	for asked, err := range refusedBoth(t, client) {
		t.Run(asked, func(t *testing.T) {
			message := assertAccessRefusal(t, err,
				"HTTP 401 (Access to model org/repo is restricted.",
				"The repository is gated or private, or its name is wrong.",
				"This inference node has no Hugging Face access token from the control plane.",
				"On huggingface.co, sign in and accept the repository's terms.",
				"On huggingface.co, create an access token for that account.",
				"On the control plane, enter the token under "+settingLocationText+".",
			)
			if strings.Contains(message, "wrong or expired") {
				t.Fatalf("message =\n%s\nmust not blame a token: none was sent", message)
			}
		})
	}
	assertEveryRequestCarries(t, "the hub", hub.requests(), "")
}

func TestARefusalOfTheAccessTokenNamesTheTokenAndItsAccountsAccess(t *testing.T) {
	cases := []struct {
		name      string
		forbidden bool
		required  string
		status    string
	}{
		// The hub knows another token: this one is wrong, expired or revoked.
		{name: "a token the hub does not accept", required: "hf_probeTheTokenTheHubWants0123456789", status: "HTTP 401 ("},
		// The token is good and its account has not accepted the terms.
		{name: "an account without access", forbidden: true, required: probeAccessToken, status: "HTTP 403 (Access to model org/repo is restricted and you are not in the authorized list.)"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			hub := gatedHub(t)
			hub.requiredAccessToken = testCase.required
			hub.forbidden = testCase.forbidden
			hub.accessToken = constantAccessToken(probeAccessToken)
			client := newTestClient(t, hub)
			for asked, err := range refusedBoth(t, client) {
				message := assertAccessRefusal(t, err,
					testCase.status,
					"The access token from the control plane was sent.",
					"The token is wrong or expired, or its account has not accepted the terms of this gated repository, "+
						"or has no access to this private repository.",
					"On huggingface.co, sign in with the token's account and accept the repository's terms.",
					"create a new one on huggingface.co and enter it on the control plane under "+settingLocationText+".",
				)
				if strings.Contains(message, "has no Hugging Face access token") {
					t.Fatalf("%s: message =\n%s\nmust not say that no token is stored: one was sent", asked, message)
				}
				// The evidence for the error report holds the hub's answer,
				// and never the credential the hub repeated.
				var carrier *modelweights.FailureEvidenceError
				if !errors.As(err, &carrier) {
					t.Fatalf("%s: the refusal carries no evidence", asked)
				}
				for key, value := range carrier.Evidence {
					if strings.Contains(value, probeAccessToken) || strings.Contains(value, "probeNotARealToken") {
						t.Fatalf("%s: evidence %s carries the access token", asked, key)
					}
				}
				if answered := carrier.Evidence[knownerrors.DownloadHTTPResponse]; !strings.HasPrefix(answered, "HTTP 40") {
					t.Fatalf("%s: download_http_response = %q, want the hub's status", asked, answered)
				}
			}
			assertEveryRequestCarries(t, "the hub", hub.requests(), "Bearer "+probeAccessToken)
		})
	}
}

func TestALongRefusalDetailIsShortenedSoTheMessageKeepsItsSteps(t *testing.T) {
	for name, token := range map[string]func() string{"without a token": nil, "with a token": constantAccessToken("hf_probeTheWrongNotRealToken0123456789")} {
		t.Run(name, func(t *testing.T) {
			hub := gatedHub(t)
			hub.refusalDetail = "Access to this model is restricted. " + strings.Repeat("Read the terms of the repository. ", 40)
			hub.accessToken = token
			client := newTestClient(t, hub)
			_, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"),
				"a/long/directory/of/the/repository/model-00001-of-00002.safetensors")
			message := assertAccessRefusal(t, err, "HTTP 401 (Access to this model is restricted.", "...)", settingLocationText)
			if strings.Count(message, "Read the terms of the repository.") > 5 {
				t.Fatalf("message =\n%s\nwant the hub's detail shortened", message)
			}
		})
	}
}

// A location on another host that refuses was never sent the token, so its
// refusal blames neither a token nor a missing one.
func TestARefusalOfAnotherHostBlamesNoAccessToken(t *testing.T) {
	hub := gatedHub(t)
	hub.accessToken = constantAccessToken(probeAccessToken)
	network := newContentNetwork(t, hub)
	hub.gitFilesOnContentNetwork = true
	network.refuseWith = http.StatusForbidden
	client := newTestClient(t, hub)

	_, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), "config.json")
	host := strings.TrimPrefix(network.server.URL, "http://")
	message := assertAccessRefusal(t, err, "HTTP 403",
		"The file's storage location on "+host+" refused the request.",
		"the Hugging Face access token is never sent to it.",
		"If it is refused again, send the download's error report to support.")
	for _, wrong := range []string{"wrong or expired", "has no Hugging Face access token", settingLocationText} {
		if strings.Contains(message, wrong) {
			t.Fatalf("message =\n%s\nmust not name %q: the token was not part of this request", message, wrong)
		}
	}
	assertEveryRequestCarries(t, "the other host", network.requests(), "")
}

// A token that cannot be a header value is refused before any request,
// with where to enter it again, and without repeating it.
func TestAnAccessTokenThatCannotBeSentIsRefusedWithoutARequest(t *testing.T) {
	for name, token := range map[string]string{
		"a line break inside": "hf_probeNotAReal\nToken0123456789abcdef",
		"a space inside":      "hf_probeNotAReal Token0123456789abcdef",
		"a character outside": "hf_probeNotARealTöken0123456789abcdef",
	} {
		t.Run(name, func(t *testing.T) {
			hub := newFakeHub(t, "org/repo", jevLikeFiles())
			hub.accessToken = constantAccessToken(token)
			client := newTestClient(t, hub)
			_, err := client.FetchHuggingFaceSnapshot(context.Background(), testSource("org/repo"))
			if err == nil {
				t.Fatal("the snapshot succeeded with a token that cannot be sent")
			}
			message := err.Error()
			for _, want := range []string{
				"Hugging Face was not asked for the file list of org/repo.",
				"\nCause:   The Hugging Face access token from the control plane holds",
				"\nFix:     1. On the control plane, enter the token again under " + settingLocationText + ".",
				"Retry the download under Downloads.",
			} {
				if !strings.Contains(message, want) {
					t.Fatalf("message =\n%s\nwant it to name %q", message, want)
				}
			}
			if strings.Contains(message, "hf_probe") || strings.Contains(message, "oken0123456789abcdef") {
				t.Fatalf("message =\n%s\nmust not repeat the token", message)
			}
			var classified interface{ Retryable() bool }
			if !errors.As(err, &classified) || classified.Retryable() {
				t.Fatalf("error = %v, want a refusal the operator acts on, not a retry", err)
			}
			if requests := hub.requests(); len(requests) != 0 {
				t.Fatalf("the hub answered %d requests, want none", len(requests))
			}
		})
	}
}

// A gated repository lists its files to a request without access too: HTTP
// 200, with every LFS id masked by asterisks. That answer is a refusal of
// access, and the operator reads it as one: not as a malformed id, and not
// as a defect of the deploy profile.
func TestAFileListWithMaskedIDsIsAnAccessRefusal(t *testing.T) {
	cases := []struct {
		name        string
		accessToken func() string
		contains    []string
		excludes    string
	}{
		{
			name: "without an access token",
			contains: []string{
				"This inference node has no Hugging Face access token from the control plane.",
				"On huggingface.co, sign in and accept the repository's terms.",
				"On huggingface.co, create an access token for that account.",
				"On the control plane, enter the token under " + settingLocationText + ".",
			},
			excludes: "wrong or expired",
		},
		{
			name:        "with an access token whose account has no access",
			accessToken: constantAccessToken(probeAccessToken),
			contains: []string{
				"The access token from the control plane was sent.",
				"On huggingface.co, sign in with the token's account and accept the repository's terms.",
				"read access to public gated repositories",
			},
			excludes: "has no Hugging Face access token",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			hub := newFakeHub(t, "org/repo", jevLikeFiles())
			hub.maskedFileList = true
			hub.accessToken = testCase.accessToken
			client := newTestClient(t, hub)
			_, err := client.FetchHuggingFaceSnapshot(context.Background(), testSource("org/repo"))
			if err == nil {
				t.Fatal("the snapshot succeeded, want it refused")
			}
			message := err.Error()
			lines := strings.Split(message, "\n")
			if lines[0] != "Hugging Face gives no access to the gated repository org/repo." {
				t.Fatalf("first line = %q, want one sentence naming the gated repository", lines[0])
			}
			if len(lines) < 4 || !strings.HasPrefix(lines[1], "Cause:   ") || !strings.Contains(message, "\nFix:     1. ") {
				t.Fatalf("message =\n%s\nwant the keyword lines: Cause:, then Fix: with numbered steps", message)
			}
			for _, want := range append(testCase.contains, "Retry the download under Downloads.") {
				if !strings.Contains(message, want) {
					t.Fatalf("message =\n%s\nwant it to name %q", message, want)
				}
			}
			for _, unwanted := range []string{testCase.excludes, "not a SHA-256", "deploy profile", probeAccessToken, "probeNotARealToken"} {
				if strings.Contains(message, unwanted) {
					t.Fatalf("message =\n%s\nmust not carry %q", message, unwanted)
				}
			}
			if length := len(message); length > 1000 {
				t.Fatalf("the message is %d bytes, want at most 1000:\n%s", length, message)
			}
			var own interface{ OperatorMessage() string }
			if !errors.As(err, &own) || own.OperatorMessage() != message {
				t.Fatalf("error = %v, want a refusal that is its own operator message", err)
			}
			var classified interface{ Retryable() bool }
			if !errors.As(err, &classified) || classified.Retryable() {
				t.Fatalf("error = %v, want a refusal the operator acts on, not a retry", err)
			}
			var carrier *modelweights.FailureEvidenceError
			if !errors.As(err, &carrier) {
				t.Fatal("the refusal carries no evidence")
			}
			for key, value := range carrier.Evidence {
				if strings.Contains(value, probeAccessToken) || strings.Contains(value, "probeNotARealToken") {
					t.Fatalf("evidence %s carries the access token", key)
				}
			}
			if answered := carrier.Evidence[knownerrors.DownloadHTTPResponse]; !strings.HasPrefix(answered, "HTTP 200") {
				t.Fatalf("download_http_response = %q, want the hub's status", answered)
			}
		})
	}
}
