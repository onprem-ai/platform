package rootprograms

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// probeRequestID is the request id these tests write. It is unmistakably not a real
// one, in the shape the repository's test values use, because a plausible id written
// into a file that looks like a production one is a real record with a bug in it.
const probeRequestID = "___probe___request-1"

func TestParseRequestAcceptsTheTwoFieldsAndNothingElse(t *testing.T) {
	for _, release := range []string{"3.2.0", "3.2.0-rc.3", "10.11.12"} {
		t.Run(release, func(t *testing.T) {
			body := fmt.Sprintf(`{"request_id":%q,"release":%q}`, probeRequestID, release)
			parsed, err := parseRequest([]byte(body))
			if err != nil {
				t.Fatalf("parseRequest(%s) error = %v, want the request accepted", body, err)
			}
			if parsed.requestID != probeRequestID {
				t.Fatalf("request id = %q, want %q", parsed.requestID, probeRequestID)
			}
			if want, _ := version.ParseReleaseVersion(release); parsed.release != want {
				t.Fatalf("release = %q, want %q", parsed.release.Exact(), release)
			}
		})
	}
}

func TestParseRequestRefusesWhatTheInferenceNodeDidNotAskFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "a field no request has",
			body: `{"request_id":"___probe___request-1","release":"3.2.0","target":"linux-amd64"}`,
			want: `"target"`,
		},
		{
			name: "a missing request id",
			body: `{"release":"3.2.0"}`,
			want: "names no request_id",
		},
		{
			name: "an empty request id",
			body: `{"request_id":"","release":"3.2.0"}`,
			want: "request_id is empty",
		},
		{
			name: "a blank request id",
			body: `{"request_id":"   ","release":"3.2.0"}`,
			want: "request_id is empty",
		},
		{
			name: "a missing release",
			body: `{"request_id":"___probe___request-1"}`,
			want: "names no release",
		},
		{
			name: "a release that is not a release version",
			body: `{"request_id":"___probe___request-1","release":"3.2"}`,
			want: "is not a release version",
		},
		{
			name: "a release with the v prefix it never carries",
			body: `{"request_id":"___probe___request-1","release":"v3.2.0"}`,
			want: "is not a release version",
		},
		{
			name: "a release that is not a piece of text",
			body: `{"request_id":"___probe___request-1","release":3}`,
			want: "release is not a piece of text",
		},
		{
			name: "a request id that is not a piece of text",
			body: `{"request_id":7,"release":"3.2.0"}`,
			want: "request_id is not a piece of text",
		},
		{
			name: "the same field twice",
			body: `{"request_id":"___probe___request-1","request_id":"___probe___other-2","release":"3.2.0"}`,
			want: `names "request_id" twice`,
		},
		{
			name: "a second value after the request",
			body: `{"request_id":"___probe___request-1","release":"3.2.0"} {"request_id":"___probe___other-2","release":"3.1.0"}`,
			want: "more than one value",
		},
		{
			name: "a list instead of a set of named fields",
			body: `["___probe___request-1","3.2.0"]`,
			want: "one value rather than a set of named fields",
		},
		{
			name: "an empty file",
			body: "",
			want: "empty file",
		},
		{
			name: "a request cut short",
			body: `{"request_id":"___probe___request-1","release":`,
			want: `ends in the middle of its field "release"`,
		},
		{
			name: "a request field whose text is longer than any release can be",
			body: `{"request_id":"___probe___request-1","release":"` + strings.Repeat("9", 2000) + `"}`,
			want: "longer than any release can be",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseRequest([]byte(tc.body))
			reason := refusalReason(t, err)
			if !strings.Contains(reason, tc.want) {
				t.Fatalf("the refusal %q does not name %q", reason, tc.want)
			}
		})
	}
}

func TestParseRequestNamesTheUpdateItRefusedWhenTheFileNamedIt(t *testing.T) {
	// A refusal has to be answerable: the inference node matches an answer to its
	// update by the request id, so a request that is refused for naming one field too
	// many still has to come back with the identifiers it did name.
	body := `{"request_id":"___probe___request-1","release":"3.2.0","target":"linux-amd64"}`
	parsed, err := parseRequest([]byte(body))
	refusalReason(t, err)
	if parsed.requestID != probeRequestID {
		t.Fatalf("the refusal lost the request id: %q", parsed.requestID)
	}
	if parsed.release.Exact() != "3.2.0" {
		t.Fatalf("the refusal lost the release: %q", parsed.release.Exact())
	}
}

func TestParseRequestNeverQuotesARefusedValueBackInFull(t *testing.T) {
	// The file is the service account's, and a refusal travels to the control plane's
	// update panel. Quoting a field's whole content back would give a compromised
	// account a channel to write arbitrary text through root.
	body := `{"request_id":"___probe___request-1","release":"` + strings.Repeat("defect", 400) + `"}`
	_, err := parseRequest([]byte(body))
	if reason := refusalReason(t, err); len(reason) > 500 {
		t.Fatalf("the refusal repeats the field's content instead of naming the problem: %q", reason)
	}
}

func TestReadRequestRefusesARequestThatIsNotTheFileItNames(t *testing.T) {
	t.Run("a link the service account placed", func(t *testing.T) {
		trial := newTestRoot(t)
		other := filepath.Join(trial.root, "someones-else-file")
		if err := os.WriteFile(other, []byte("not a request"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, filepath.Join(trial.root, trial.layout.RootProgramsRequestFile)); err != nil {
			t.Fatal(err)
		}
		reason := refusalReason(t, readRequestError(trial))
		if !strings.Contains(reason, "not through a link") {
			t.Fatalf("the refusal %q does not say that a link is not read", reason)
		}
	})

	t.Run("a directory in its place", func(t *testing.T) {
		trial := newTestRoot(t)
		if err := os.Mkdir(filepath.Join(trial.root, trial.layout.RootProgramsRequestFile), 0o750); err != nil {
			t.Fatal(err)
		}
		if reason := refusalReason(t, readRequestError(trial)); !strings.Contains(reason, "not a plain file") {
			t.Fatalf("the refusal %q does not say what was found", reason)
		}
	})

	t.Run("a file larger than any request is", func(t *testing.T) {
		trial := newTestRoot(t)
		body := `{"request_id":"___probe___request-1","release":"3.2.0","padding":"` +
			strings.Repeat("p", maxRequestFileBytes) + `"}`
		trial.writeRequest(body)
		if _, err := readRequest(trial.deps); err == nil {
			t.Fatal("an oversized request was read")
		} else if reason := refusalReason(t, err); !strings.Contains(reason, "longer than any request") {
			t.Fatalf("the refusal %q does not name the size as the reason", reason)
		}
	})
}

// readRequestError reads the trial's request and returns only the error, for the
// cases where the point is the refusal rather than what came back with it.
func readRequestError(trial *testRoot) error {
	trial.t.Helper()
	_, err := readRequest(trial.deps)
	return err
}

// refusalReason takes the refusal of a request out of an error, and fails the test
// when the error is not one. A refusal and a failure to read a file at all are
// different answers, and the tests say which one they expect.
func refusalReason(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("no error at all, want a refusal of the request")
	}
	var refused *refusal
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a refusal of the request rather than a failure to read it", err)
	}
	return refused.reason
}
