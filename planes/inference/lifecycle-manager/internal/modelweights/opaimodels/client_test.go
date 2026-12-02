// The provider client tests: the four seams against a fake provider — a
// model-storage channel responder answering from an in-memory model plus an
// HTTP origin serving the bytes — with the failure statuses, complete
// reasons, and license redaction asserted. No real provider, no license
// key, no network beyond the in-process origin.

package opaimodels

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelstorage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"google.golang.org/protobuf/types/known/timestamppb"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeProvider is the provider behind the channel: model directories with
// their files (payload and metadata) answered over the management-stream
// message shapes, with the bytes themselves on an HTTP origin the access
// grants point at. Requests are recorded so the tests can assert the seams
// went through the channel — the node's whole authentication.
type fakeProvider struct {
	mu          sync.Mutex
	server      *httptest.Server
	models      map[string]map[string][]byte
	refusals    map[string]*platformv1.ErrorDetail // by "<dir>/<path>", for access
	listRefusal *platformv1.ErrorDetail
	requests    []string
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	provider := &fakeProvider{
		models:   map[string]map[string][]byte{},
		refusals: map[string]*platformv1.ErrorDetail{},
	}
	provider.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relative := strings.TrimPrefix(r.URL.Path, "/objects/")
		slash := strings.Index(relative, "/")
		if slash < 1 {
			http.NotFound(w, r)
			return
		}
		provider.mu.Lock()
		content, ok := provider.models[relative[:slash]][relative[slash+1:]]
		provider.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
		_, _ = w.Write(content)
	}))
	t.Cleanup(provider.server.Close)
	return provider
}

// addCompleteModel registers one model directory with its payloads and the
// canonical SHA256SUMS over every listed object — the inventory the
// snapshot walk requires to match.
func (p *fakeProvider) addCompleteModel(t *testing.T, dirName string, payloads map[string][]byte) {
	t.Helper()
	files := map[string][]byte{}
	var inventory []string
	for path, content := range payloads {
		files[path] = content
		inventory = append(inventory, path)
	}
	sort.Strings(inventory)
	var sums strings.Builder
	for _, path := range inventory {
		digest := sha256.Sum256(files[path])
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(digest[:]), path)
	}
	files["SHA256SUMS"] = []byte(sums.String())
	p.mu.Lock()
	defer p.mu.Unlock()
	p.models[dirName] = files
}

// refuseAccess makes the provider refuse one object's access grant with the
// given error detail.
func (p *fakeProvider) refuseAccess(dirName, path string, detail *platformv1.ErrorDetail) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refusals[dirName+"/"+path] = detail
}

// channel builds a model-storage channel whose sender answers from this
// provider — the shape the management client installs in production. The
// sender dispatches synchronously; the channel's waiter is buffered, so
// that cannot deadlock.
func (p *fakeProvider) channel() *modelstorage.Channel {
	var channel *modelstorage.Channel
	channel = modelstorage.NewChannel(func(ctx context.Context, request *platformv1.ModelStorageRequest) error {
		response := p.respond(request)
		channel.Dispatch(response)
		return nil
	}, time.Duration(modelstorage.RequestTimeoutSeconds*float64(time.Second)))
	return channel
}

// respond builds the response for one request, under the provider's lock.
func (p *fakeProvider) respond(request *platformv1.ModelStorageRequest) *platformv1.ModelStorageResponse {
	p.mu.Lock()
	defer p.mu.Unlock()
	requestID := request.GetRequestId()
	switch branch := request.GetRequest().(type) {
	case *platformv1.ModelStorageRequest_ListFiles:
		dirName, prefix := branch.ListFiles.GetDirectoryName(), branch.ListFiles.GetPrefix()
		p.requests = append(p.requests, "list:"+dirName+":"+prefix)
		if p.listRefusal != nil {
			return &platformv1.ModelStorageResponse{RequestId: requestID, Error: p.listRefusal}
		}
		fileList := &platformv1.ModelStorageFileList{DirectoryName: dirName, Prefix: prefix}
		for path, content := range p.models[dirName] {
			if strings.HasPrefix(path, prefix) {
				fileList.Objects = append(fileList.Objects, &platformv1.ModelStorageFile{
					RelativePath: path, SizeBytes: uint64(len(content)),
				})
			}
		}
		slices.SortFunc(fileList.Objects, func(left, right *platformv1.ModelStorageFile) int {
			return cmp.Compare(left.GetRelativePath(), right.GetRelativePath())
		})
		return &platformv1.ModelStorageResponse{
			RequestId: requestID,
			Response:  &platformv1.ModelStorageResponse_FileList{FileList: fileList},
		}
	case *platformv1.ModelStorageRequest_Access:
		dirName, path := branch.Access.GetDirectoryName(), branch.Access.GetRelativePath()
		p.requests = append(p.requests, "access:"+dirName+":"+path)
		if refusal, ok := p.refusals[dirName+"/"+path]; ok {
			return &platformv1.ModelStorageResponse{RequestId: requestID, Error: refusal}
		}
		content, ok := p.models[dirName][path]
		if !ok {
			return &platformv1.ModelStorageResponse{RequestId: requestID, Error: &platformv1.ErrorDetail{
				Code:      "model-storage-error",
				Message:   fmt.Sprintf("no such file: %s/%s", dirName, path),
				Retryable: false,
			}}
		}
		digest := sha256.Sum256(content)
		return &platformv1.ModelStorageResponse{
			RequestId: requestID,
			Response: &platformv1.ModelStorageResponse_Access{Access: &platformv1.ModelStorageAccess{
				RelativePath: path,
				Url:          p.server.URL + "/objects/" + dirName + "/" + path,
				SizeBytes:    uint64(len(content)),
				SourceId:     "provider-source-id",
				ExpiresAt:    timestamppb.New(time.Now().Add(5 * time.Minute)),
				Checksums:    map[string]string{"sha256": hex.EncodeToString(digest[:])},
				RequiredHeaders: map[string]string{
					"X-Custom-Provider-Header": "provider-value",
				},
			}},
		}
	default:
		return &platformv1.ModelStorageResponse{RequestId: requestID, Error: &platformv1.ErrorDetail{
			Code: "model-storage-error", Message: "the request carried no branch", Retryable: false,
		}}
	}
}

// requestsSeen returns the requests the provider answered, for asserting
// the seams rode the channel.
func (p *fakeProvider) requestsSeen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.requests...)
}

// newFakeChannel is a minimal channel for the tests that need no provider
// answers (the constructor tests).
func newFakeChannel(t *testing.T) *modelstorage.Channel {
	t.Helper()
	return newFakeProvider(t).channel()
}

// newTestClient builds the client over the fake provider.
func newTestClient(t *testing.T, provider *fakeProvider, options Options) *Client {
	t.Helper()
	if options.HTTPClient == nil {
		options.HTTPClient = provider.server.Client()
	}
	client, err := NewClient(provider.channel(), options)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(client.Close)
	return client
}

func TestFetchSnapshotWalksTheListingAndBuildsTheInventory(t *testing.T) {
	provider := newFakeProvider(t)
	dirName := "org--repo--variant"
	payloadA := []byte("weights-bytes-0123456789")
	payloadB := []byte(`{"model_type":"test"}`)
	provider.addCompleteModel(t, dirName, map[string][]byte{
		"model.safetensors": payloadA,
		"config.json":       payloadB,
	})
	client := newTestClient(t, provider, Options{VerifyChecksums: true})

	snapshot, err := client.FetchSnapshot(context.Background(), dirName, nil)
	if err != nil {
		t.Fatalf("FetchSnapshot() error = %v", err)
	}
	if snapshot.Repository != dirName {
		t.Fatalf("repository = %q, want %q", snapshot.Repository, dirName)
	}
	// The two payload files, sorted by relative path.
	if len(snapshot.Files) != 2 {
		t.Fatalf("files = %d, want 2 (config.json, model.safetensors)", len(snapshot.Files))
	}
	if snapshot.Files[0].RelativePath != "config.json" ||
		snapshot.Files[1].RelativePath != "model.safetensors" {
		t.Fatalf("file order = %q, %q", snapshot.Files[0].RelativePath, snapshot.Files[1].RelativePath)
	}
	if snapshot.TotalBytes != int64(len(payloadA)+len(payloadB)) {
		t.Fatalf("total_bytes = %d", snapshot.TotalBytes)
	}
	// The snapshot digest is the digest of the canonical SHA256SUMS.
	var sums strings.Builder
	for _, file := range snapshot.Files {
		if file.SHA256 == nil {
			t.Fatalf("file %s carries no checksum", file.RelativePath)
		}
		fmt.Fprintf(&sums, "%s  %s\n", *file.SHA256, file.RelativePath)
	}
	digest := sha256.Sum256([]byte(sums.String()))
	if snapshot.SnapshotSHA256 != "sha256:"+hex.EncodeToString(digest[:]) {
		t.Fatalf("snapshot digest = %q, want the canonical SHA256SUMS digest", snapshot.SnapshotSHA256)
	}
	// The seams rode the channel: one listing and one access per file.
	seen := strings.Join(provider.requestsSeen(), "\n")
	for _, needed := range []string{
		"list:" + dirName + ":",
		"access:" + dirName + ":config.json",
		"access:" + dirName + ":model.safetensors",
	} {
		if !strings.Contains(seen, needed) {
			t.Fatalf("the provider never saw %q; requests:\n%s", needed, seen)
		}
	}
}

func TestFetchAccessReturnsTheCompleteGrant(t *testing.T) {
	provider := newFakeProvider(t)
	dirName := "org--repo"
	content := []byte("payload-bytes")
	provider.addCompleteModel(t, dirName, map[string][]byte{"model.bin": content})
	client := newTestClient(t, provider, Options{})

	grant, err := client.FetchAccess(context.Background(), dirName, "model.bin")
	if err != nil {
		t.Fatalf("FetchAccess() error = %v", err)
	}
	if grant.URL == "" || grant.SourceID != "provider-source-id" || grant.Size != int64(len(content)) {
		t.Fatalf("grant = %+v, want the complete grant", grant)
	}
	if grant.SHA256 == nil || *grant.SHA256 != hex.EncodeToString(sha256Sum(content)) {
		t.Fatalf("grant checksum = %v, want the provider's sha256", grant.SHA256)
	}
	if grant.RequiredHeaders["X-Custom-Provider-Header"] != "provider-value" {
		t.Fatalf("required headers = %v, want the provider's", grant.RequiredHeaders)
	}
}

func TestFetchAccessRefusesAnIncompleteGrant(t *testing.T) {
	dirName := "org--repo"

	// A grant with no source id and no expiry: every problem is named.
	var channel *modelstorage.Channel
	channel = modelstorage.NewChannel(func(ctx context.Context, request *platformv1.ModelStorageRequest) error {
		channel.Dispatch(&platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Response: &platformv1.ModelStorageResponse_Access{Access: &platformv1.ModelStorageAccess{
				RelativePath: "model.bin",
				Url:          "https://storage.example/signed",
				SizeBytes:    1,
			}},
		})
		return nil
	}, time.Second)
	incomplete, err := NewClient(channel, Options{})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = incomplete.FetchAccess(context.Background(), dirName, "model.bin")
	if err == nil ||
		!strings.Contains(err.Error(), "source_id is empty") ||
		!strings.Contains(err.Error(), "expires_at is missing") ||
		!strings.Contains(err.Error(), "invalid model storage access") {
		t.Fatalf("error = %v, want every problem named", err)
	}
}

func TestFetchAccessCarriesTheControlPlanesRefusal(t *testing.T) {
	provider := newFakeProvider(t)
	dirName := "org--repo"
	provider.addCompleteModel(t, dirName, map[string][]byte{"model.bin": []byte("x")})
	client := newTestClient(t, provider, Options{})

	// A permanent refusal keeps its code and message and is not retryable.
	provider.refuseAccess(dirName, "model.bin", &platformv1.ErrorDetail{
		Code: "model-not-published", Message: "the model directory is not published", Retryable: false,
	})
	_, err := client.FetchAccess(context.Background(), dirName, "model.bin")
	if err == nil || !strings.Contains(err.Error(), "model-not-published") ||
		!strings.Contains(err.Error(), "the model directory is not published") {
		t.Fatalf("error = %v, want the refusal's code and message", err)
	}
	if !asRetryable(err, false) {
		t.Fatalf("error = %T, want a permanent provider error", err)
	}

	// A retryable refusal is transient, so the engine backs off.
	provider.refuseAccess(dirName, "model.bin", &platformv1.ErrorDetail{
		Code: "storage-busy", Message: "storage is busy", Retryable: true,
	})
	_, err = client.FetchAccess(context.Background(), dirName, "model.bin")
	if !asRetryable(err, true) {
		t.Fatalf("error = %T (%v), want a transient provider error", err, err)
	}
}

// asRetryable asserts an error's classification through the interface the
// download manager's retry policy reads.
func asRetryable(err error, want bool) bool {
	type classifier interface {
		error
		Retryable() bool
	}
	var classified classifier
	if !errors.As(err, &classified) {
		return false
	}
	return classified.Retryable() == want
}

func TestFetchSnapshotCarriesARefusedListingThroughTheRetryClassification(t *testing.T) {
	provider := newFakeProvider(t)
	provider.mu.Lock()
	provider.listRefusal = &platformv1.ErrorDetail{
		Code: "model-storage-request-rejected", Message: "License server returned HTTP 404: ___probe___ no such model", Retryable: false,
	}
	provider.mu.Unlock()
	client := newTestClient(t, provider, Options{VerifyChecksums: true})

	_, err := client.FetchSnapshot(context.Background(), "any-model", nil)
	if err == nil || !strings.Contains(err.Error(), "model-storage-request-rejected") {
		t.Fatalf("error = %v, want the listing refusal carried through the snapshot walk", err)
	}
	if !asRetryable(err, false) {
		t.Fatalf("error = %T, want a permanent classification", err)
	}
}

func TestReadSmallReadsTheExactMetadataBytes(t *testing.T) {
	provider := newFakeProvider(t)
	dirName := "org--repo"
	provider.addCompleteModel(t, dirName, map[string][]byte{"model.bin": []byte("payload")})
	client := newTestClient(t, provider, Options{})

	content, err := client.ReadSmall(context.Background(), dirName, "SHA256SUMS")
	if err != nil {
		t.Fatalf("ReadSmall() error = %v", err)
	}
	if !strings.Contains(string(content), "model.bin") {
		t.Fatalf("content = %q, want the SHA256SUMS inventory", content)
	}
}

func TestReadSmallRefusesOversizedMetadata(t *testing.T) {
	provider := newFakeProvider(t)
	dirName := "org--repo"
	// A metadata object larger than the 1 MiB bound.
	big := make([]byte, 1024*1024+1)
	provider.addCompleteModel(t, dirName, map[string][]byte{"model.bin": []byte("x")})
	provider.mu.Lock()
	provider.models[dirName]["SHA256SUMS"] = big
	provider.mu.Unlock()
	client := newTestClient(t, provider, Options{})

	_, err := client.ReadSmall(context.Background(), dirName, "SHA256SUMS")
	if err == nil || !strings.Contains(err.Error(), "is too large") ||
		!strings.Contains(err.Error(), "exceeds the 1048576 byte limit") {
		t.Fatalf("error = %v, want the size-bound refusal with the limit", err)
	}
}

func TestReadSmallSurfacesStorageFailureDetailAndRedactsTheLicenseKey(t *testing.T) {
	provider := newFakeProvider(t)
	dirName := "org--repo"
	provider.addCompleteModel(t, dirName, map[string][]byte{"model.bin": []byte("x")})
	// The origin refuses the metadata read with a JSON body that embeds a
	// license key and a signed URL: the operator sees the reason, never
	// the secrets.
	provider.mu.Lock()
	provider.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail":"license ONPRM-ABCDE-FGHIJ-KLMNO-PQRST-UVWXY rejected for url https://storage.example/signed?X-Amz-Signature=secret"}`))
	})
	provider.mu.Unlock()
	client := newTestClient(t, provider, Options{})

	_, err := client.ReadSmall(context.Background(), dirName, "SHA256SUMS")
	if err == nil {
		t.Fatal("ReadSmall() = nil, want the storage failure")
	}
	message := err.Error()
	if !strings.Contains(message, "storage returned HTTP 403") {
		t.Fatalf("error = %q, want the status", message)
	}
	if !strings.Contains(message, "license") || !strings.Contains(message, "rejected") {
		t.Fatalf("error = %q, want the response's own reason", message)
	}
	if strings.Contains(message, "ONPRM-ABCDE") {
		t.Fatalf("error = %q, want the license key redacted", message)
	}
	if strings.Contains(message, "storage.example") {
		t.Fatalf("error = %q, want the signed URL redacted", message)
	}
	if !asRetryable(err, true) {
		t.Fatalf("error = %T, want a transient classification (storage errors retry)", err)
	}
}

func TestReadSmallRefusesANonHTTPSOrigin(t *testing.T) {
	provider := newFakeProvider(t)
	dirName := "org--repo"

	// A non-loopback plain-HTTP URL is refused before any request is made.
	var channel *modelstorage.Channel
	channel = modelstorage.NewChannel(func(ctx context.Context, request *platformv1.ModelStorageRequest) error {
		channel.Dispatch(&platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Response: &platformv1.ModelStorageResponse_Access{Access: &platformv1.ModelStorageAccess{
				RelativePath: "SHA256SUMS",
				Url:          "http://storage.example/signed",
				SizeBytes:    4,
				SourceId:     "provider-source-id",
				ExpiresAt:    timestamppb.New(time.Now().Add(time.Minute)),
			}},
		})
		return nil
	}, time.Second)
	plainHTTP, err := NewClient(channel, Options{HTTPClient: provider.server.Client()})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = plainHTTP.ReadSmall(context.Background(), dirName, "SHA256SUMS")
	if err == nil || !strings.Contains(err.Error(), "must use an HTTPS origin") {
		t.Fatalf("error = %v, want the HTTPS-origin refusal", err)
	}
}

func TestReadSmallRefusesASizeMismatch(t *testing.T) {
	provider := newFakeProvider(t)
	dirName := "org--repo"
	provider.addCompleteModel(t, dirName, map[string][]byte{"model.bin": []byte("x")})
	// A grant that promises more bytes than the origin serves: the exact
	// size check names both sizes.
	var channel *modelstorage.Channel
	channel = modelstorage.NewChannel(func(ctx context.Context, request *platformv1.ModelStorageRequest) error {
		channel.Dispatch(&platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Response: &platformv1.ModelStorageResponse_Access{Access: &platformv1.ModelStorageAccess{
				RelativePath: "SHA256SUMS",
				Url:          provider.server.URL + "/objects/" + dirName + "/SHA256SUMS",
				SizeBytes:    2048,
				SourceId:     "provider-source-id",
				ExpiresAt:    timestamppb.New(time.Now().Add(time.Minute)),
			}},
		})
		return nil
	}, time.Second)
	dishonest, err := NewClient(channel, Options{HTTPClient: provider.server.Client()})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = dishonest.ReadSmall(context.Background(), dirName, "SHA256SUMS")
	if err == nil || !strings.Contains(err.Error(), "expected 2048 bytes but received") {
		t.Fatalf("error = %v, want the exact-size mismatch naming both sizes", err)
	}
}

func TestClientRefusesInvalidRepositoryNamesAndPaths(t *testing.T) {
	provider := newFakeProvider(t)
	client := newTestClient(t, provider, Options{})

	for _, badDirectory := range []string{"", " leading", "trailing ", "with/slash", "with\\backslash", ".", "..", "control\x01"} {
		if _, err := client.FetchAccess(context.Background(), badDirectory, "model.bin"); err == nil ||
			!strings.Contains(err.Error(), fmt.Sprintf("invalid repository name %q in OnPrem AI model storage", badDirectory)) {
			t.Fatalf("repository %q error = %v, want the invalid-name refusal naming it", badDirectory, err)
		}
	}
	for _, badPath := range []string{"", "/absolute", "back\\slash", "a//b", "a/../b", "trailing/", "control\x01"} {
		if _, err := client.FetchAccess(context.Background(), "dir", badPath); err == nil {
			t.Fatalf("path %q was accepted, want the refusal", badPath)
		}
	}
	// A dotfile is an ordinary model file, and the metadata names the
	// engine reads are valid relative paths.
	if _, err := validateRelativeFilePath(".gitattributes"); err != nil {
		t.Fatalf(".gitattributes error = %v, want accepted", err)
	}
	if _, err := validateRelativeFilePath("SHA256SUMS.sigstore.json"); err != nil {
		t.Fatalf("SHA256SUMS.sigstore.json error = %v, want accepted", err)
	}
	// A trailing slash on a file path: the segment validation refuses it
	// first, since the empty trailing segment is an invalid relative path,
	// before the file-identification rule.
	if _, err := validateRelativeFilePath("dir/"); err == nil ||
		!strings.Contains(err.Error(), "invalid model-relative path") {
		t.Fatalf("error = %v, want the invalid-relative-path refusal", err)
	}
	// The prefix form normalizes to a trailing slash.
	prefixed, err := validateRelativePathPrefix("sub/dir")
	if err != nil || prefixed != "sub/dir/" {
		t.Fatalf("prefix = %q (%v), want sub/dir/", prefixed, err)
	}
}

type stalledResponseTransport struct{ body io.ReadCloser }

func (s stalledResponseTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: s.body, Request: request}, nil
}

func TestNewHTTPClientFailsAStalledReadWithinTheWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Exercise the production client and watchdog with an in-memory body.
		// Neither a real socket nor the runner's scheduling controls time.
		reader, writer := io.Pipe()
		defer func() {
			if err := writer.Close(); err != nil {
				t.Error(err)
			}
		}()
		const window = 150 * time.Millisecond
		client := NewHTTPClient(window, nil)
		client.Transport.(*stallWatchTransport).roundTripper.(*userAgentTransport).roundTripper = stalledResponseTransport{body: reader}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://___probe___.invalid/file", nil)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			response, err := client.Do(request)
			if err != nil {
				_ = reader.CloseWithError(err)
				done <- err
				return
			}
			defer func() {
				if err := response.Body.Close(); err != nil {
					t.Error(err)
				}
			}()
			_, err = io.ReadAll(response.Body)
			done <- err
		}()
		if _, err := io.WriteString(writer, "some-bytes"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the read and its watchdog reset are complete
		synctest.Sleep(window - time.Nanosecond)
		select {
		case err := <-done:
			t.Fatalf("the read ended before its idle deadline: %v", err)
		default:
		}
		synctest.Sleep(time.Nanosecond)
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("the stalled read ended without an error")
			}
		default:
			t.Fatal("the stalled read remained open after its exact idle deadline")
		}
	})
}

func TestClientRedactionHelperKeepsNonSecretDetail(t *testing.T) {
	// The redaction used on provider error text: the reason survives, the
	// secrets do not.
	redacted := modelweights.RedactErrorDetail(
		"request to https://provider.example/v1/models failed with Bearer ONPRM-TOKEN-VALUE", 1000)
	if strings.Contains(redacted, "ONPRM") || strings.Contains(redacted, "provider.example") {
		t.Fatalf("redacted = %q, want the URL and bearer removed", redacted)
	}
	if !strings.Contains(redacted, "request to") || !strings.Contains(redacted, "failed with") {
		t.Fatalf("redacted = %q, want the non-secret detail kept", redacted)
	}
}

func sha256Sum(content []byte) []byte {
	digest := sha256.Sum256(content)
	return digest[:]
}
