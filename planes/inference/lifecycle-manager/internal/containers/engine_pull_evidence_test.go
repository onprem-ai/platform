package containers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// GET /info's proxy settings reach DaemonFacts as the daemon reports them,
// and an answer without the fields (Podman's) says they were not reported,
// so "no proxy" is never read into an answer that did not say.
func TestEngineDaemonFactsReadsTheDaemonsProxySettings(t *testing.T) {
	answers := map[string]struct {
		info     map[string]any
		reported bool
		https    string
	}{
		"docker with a proxy": {map[string]any{
			"HttpProxy":  "http://xxxxx:xxxxx@proxy.corp.example:3128",
			"HttpsProxy": "http://xxxxx:xxxxx@proxy.corp.example:3128",
			"NoProxy":    "localhost,127.0.0.1",
		}, true, "http://xxxxx:xxxxx@proxy.corp.example:3128"},
		"docker without a proxy": {map[string]any{"HttpProxy": "", "HttpsProxy": "", "NoProxy": ""}, true, ""},
		"podman":                 {map[string]any{"OperatingSystem": "fedora"}, false, ""},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusOK, answer.info)
			})
			facts, err := client.DaemonFacts(context.Background())
			if err != nil {
				t.Fatalf("DaemonFacts() error = %v", err)
			}
			if facts.ProxySettingsReported != answer.reported || facts.HTTPSProxy != answer.https {
				t.Fatalf("facts = %+v, want reported %v and HTTPS proxy %q", facts, answer.reported, answer.https)
			}
		})
	}
}

// The pull sends no registry credentials: the fact PullRegistrySignIn states
// for every error report, checked on the wire.
func TestEnginePullSendsNoRegistryCredentials(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("X-Registry-Auth"); auth != "" {
			t.Errorf("the pull sent X-Registry-Auth %q; PullRegistrySignIn says it pulls anonymously", auth)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"Status: Image is up to date for busybox:1.36.1"}` + "\n"))
	})
	if err := client.PullImageEventsStream(context.Background(), "busybox:1.36.1", func(ImagePullEvent) error { return nil }); err != nil {
		t.Fatalf("PullImageEventsStream() error = %v", err)
	}
	if !strings.HasPrefix(PullRegistrySignIn, "anonymously") {
		t.Fatalf("PullRegistrySignIn = %q", PullRegistrySignIn)
	}
}

// DockerErrorText is Docker's own words: the registry's message from a pull
// stream, the body with its status from an HTTP refusal, and any other error
// whole. The complete error still names the call.
func TestDockerErrorTextQuotesDockersOwnWords(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}` + "\n"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "layer store corrupt"})
	})
	pullErr := client.PullImageEventsStream(context.Background(), "busybox:9", func(ImagePullEvent) error { return nil })
	if got := DockerErrorText(pullErr); got != "manifest unknown" {
		t.Fatalf("pull cause = %q (from %v)", got, pullErr)
	}
	if !strings.Contains(pullErr.Error(), "POST /images/create") {
		t.Fatalf("the complete error lost its call: %v", pullErr)
	}
	_, inspectErr := client.InspectImage(context.Background(), "busybox:9")
	if got := DockerErrorText(inspectErr); got != `HTTP 500: {"message":"layer store corrupt"}` {
		t.Fatalf("inspect cause = %q", got)
	}
	if got := DockerErrorText(errors.New("plain")); got != "plain" {
		t.Fatalf("plain cause = %q", got)
	}
}
