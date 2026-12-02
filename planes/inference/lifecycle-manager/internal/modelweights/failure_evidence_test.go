// A download failure carries the evidence support needs to find its cause
// from the first error report: where the request went (a signed URL's
// query removed), what the server answered, the proxy it took, and the
// disk space at a shortage.
package modelweights

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// signedQuery is a signed URL's query: every part of it is a credential.
const signedQuery = "?X-Amz-Credential=___probe___credential&X-Amz-Signature=___probe___signature"

// downloadOnce downloads one 64 KiB file from rawURL with one request and
// no retry, through client.
func downloadOnce(t *testing.T, client *http.Client, rawURL string) error {
	t.Helper()
	const size = 64 * 1024
	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: rawURL, SourceID: "___probe___source", Size: size}, nil
	})
	_, err := downloadFile(
		context.Background(), client, provider,
		filepath.Join(t.TempDir(), "partial.bin"), "___probe___source", size, nil, map[int64]bool{},
		nil, size, 1, 0, func() bool { return false }, nil,
	)
	if err == nil {
		t.Fatal("downloadFile() succeeded, want the failure")
	}
	return err
}

func assertNoCredential(t *testing.T, what, text string) {
	t.Helper()
	for _, secret := range []string{"___probe___credential", "___probe___signature", "___probe___password", "___probe___token"} {
		if strings.Contains(text, secret) {
			t.Errorf("%s carries the secret %s: %q", what, secret, text)
		}
	}
}

func TestARefusedChunkCarriesTheAnswerItsSourceAndItsProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"detail": "object models/___probe___model/shard-1 is not in bucket ___probe___bucket", `+
			`"authorization": "Bearer ___probe___token"}`)
	}))
	t.Cleanup(server.Close)

	err := downloadOnce(t, server.Client(), server.URL+"/models/shard-1"+signedQuery)

	// The failure's own text names the status and the server's reason.
	for _, want := range []string{"storage returned HTTP 404", "is not in bucket ___probe___bucket"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure %q does not say %q", err.Error(), want)
		}
	}
	assertNoCredential(t, "the failure", err.Error())
	if isRetryable(err) {
		t.Error("a 404 became retryable through its evidence")
	}

	evidence := failureEvidenceOf(err)
	if got, want := evidence[knownerrors.DownloadSource], server.URL+"/models/shard-1"; got != want {
		t.Errorf("download_source = %q, want %q (the query removed whole)", got, want)
	}
	response := evidence[knownerrors.DownloadHTTPResponse]
	for _, want := range []string{"HTTP 404 Not Found", "is not in bucket ___probe___bucket"} {
		if !strings.Contains(response, want) {
			t.Errorf("download_http_response %q does not say %q", response, want)
		}
	}
	if !strings.HasPrefix(evidence[knownerrors.ProxyInUse], "none: the request to ") {
		t.Errorf("proxy_in_use = %q, want that the request went direct", evidence[knownerrors.ProxyInUse])
	}
	for key, value := range evidence {
		assertNoCredential(t, key, value)
	}
}

func TestARequestThroughAProxyNamesTheProxyWithoutItsPassword(t *testing.T) {
	// A proxy nothing listens on: the request fails reaching it.
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyAddress := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	proxyURL, err := url.Parse("http://___probe___user:___probe___password@" + proxyAddress)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	failure := downloadOnce(t, client, "http://127.0.0.1:9/models/shard-1"+signedQuery)

	if !isRetryable(failure) {
		t.Errorf("a request that reached nobody is not retryable: %v", failure)
	}
	if !strings.Contains(failure.Error(), "the request to 127.0.0.1:9 failed") {
		t.Errorf("the failure %q does not name the host it went to", failure.Error())
	}
	assertNoCredential(t, "the failure", failure.Error())
	evidence := failureEvidenceOf(failure)
	if got := evidence[knownerrors.ProxyInUse]; !strings.Contains(got, proxyAddress) {
		t.Errorf("proxy_in_use = %q, want the proxy %s", got, proxyAddress)
	}
	if got, want := evidence[knownerrors.DownloadSource], "http://127.0.0.1:9/models/shard-1"; got != want {
		t.Errorf("download_source = %q, want %q", got, want)
	}
	for key, value := range evidence {
		assertNoCredential(t, key, value)
	}
}

func TestDownloadSourceKeepsSchemeHostAndPathOnly(t *testing.T) {
	cases := map[string]string{
		"https://___probe___user:___probe___password@storage.example:9000/bucket/model.bin" + signedQuery + "#part": "https://storage.example:9000/bucket/model.bin",
		"https://cdn.example/repos/a%2Fb/file.safetensors":                                                          "https://cdn.example/repos/a%2Fb/file.safetensors",
		"not a url":           "",
		"/relative/path/only": "",
	}
	for raw, want := range cases {
		if got := DownloadSource(raw); got != want {
			t.Errorf("DownloadSource(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestTheSpaceCheckNamesFreeAndNeededBytes(t *testing.T) {
	staging := t.TempDir()
	if _, known := availableBytes(staging); !known {
		t.Skip("this platform does not report free space")
	}
	err := ensureSpaceFor(nil, staging, []File{{RelativePath: "model.bin", ExpectedSize: 1 << 60}})
	if err == nil {
		t.Fatal("a download of 1 EiB fit on the test disk")
	}
	if !isRetryable(err) {
		t.Error("a space shortage is not retryable")
	}
	diskSpace := failureEvidenceOf(err)[knownerrors.DiskSpace]
	for _, want := range []string{staging + ":", " free, ", fmt.Sprintf("(%d bytes) needed", int64(1<<60)+spaceMargin)} {
		if !strings.Contains(diskSpace, want) {
			t.Errorf("disk_space %q does not say %q", diskSpace, want)
		}
	}
	for _, generic := range []string{"check the logs", "contact support"} {
		if strings.Contains(err.Error(), generic) {
			t.Errorf("the failure %q carries the generic advice %q", err.Error(), generic)
		}
	}
}

func TestAWriteOutOfSpaceCarriesTheDiskSpace(t *testing.T) {
	staging := t.TempDir()
	if _, known := availableBytes(staging); !known {
		t.Skip("this platform does not report free space")
	}
	if err := os.WriteFile(filepath.Join(staging, "model.bin"), make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	pending := []File{{RelativePath: "model.bin", ExpectedSize: 1000}, {RelativePath: "other.bin", ExpectedSize: 24}}
	outOfSpace := fmt.Errorf("could not download model.bin: %w",
		&os.PathError{Op: "write", Path: filepath.Join(staging, "model.bin"), Err: syscall.ENOSPC})

	withEvidence := withDiskSpaceEvidence(outOfSpace, staging, pending)
	if !errors.Is(withEvidence, syscall.ENOSPC) || withEvidence.Error() != outOfSpace.Error() {
		t.Fatalf("the failure with evidence = %v, want the same failure", withEvidence)
	}
	diskSpace := failureEvidenceOf(withEvidence)[knownerrors.DiskSpace]
	if !strings.HasPrefix(diskSpace, staging+": ") || !strings.HasSuffix(diskSpace, "924 bytes needed") {
		t.Errorf("disk_space = %q, want the staging directory's free bytes and the 924 bytes still needed", diskSpace)
	}

	other := errors.New("could not download model.bin: connection reset")
	if got := withDiskSpaceEvidence(other, staging, pending); got != other { //nolint:errorlint // identity: the same value must come back unchanged
		t.Errorf("a failure that is not a space shortage changed: %v", got)
	}
}

func TestTheProgressEvidenceIsTheJobsOwn(t *testing.T) {
	total, files := int64(4_200_000_000), int64(10)
	job := Job{CompletedBytes: 1_100_000_000, TotalBytes: &total, CompletedFiles: 3, TotalFiles: &files}
	if got, want := downloadProgressEvidence(job),
		"1.1 GB (1100000000 bytes) of 4.2 GB (4200000000 bytes), 3 of 10 files"; got != want {
		t.Errorf("download_progress = %q, want %q", got, want)
	}
	if got, want := downloadProgressEvidence(Job{}), "0 bytes done, the file list was not resolved yet"; got != want {
		t.Errorf("download_progress before the file list = %q, want %q", got, want)
	}
}

func TestTheCauseKeyTellsCausesApart(t *testing.T) {
	sameCause := []error{
		&transferError{Message: "storage temporarily returned HTTP 503: busy", HTTPStatus: 503, Retryable: true},
		&transferError{Message: "storage temporarily returned HTTP 503: still busy", HTTPStatus: 503, Retryable: true},
	}
	if causeKey(sameCause[0]) != causeKey(sameCause[1]) {
		t.Error("two refusals with the same status are different causes")
	}
	if causeKey(sameCause[0]) == causeKey(&transferError{Message: "storage returned HTTP 404", HTTPStatus: 404}) {
		t.Error("a 503 and a 404 are the same cause")
	}
	if causeKey(errors.New("short of 120 bytes")) != causeKey(errors.New("short of 4096 bytes")) {
		t.Error("two shortages that differ only in their numbers are different causes")
	}
}
