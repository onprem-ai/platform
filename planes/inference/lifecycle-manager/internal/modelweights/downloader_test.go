package modelweights

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testOrigin is a controllable HTTP origin serving one file with Range
// support, so the downloader's chunked transfer can be exercised.
type testOrigin struct {
	server   *httptest.Server
	content  []byte
	mu       sync.Mutex
	requests int
	failNext int // when > 0, the next N range requests return 503
}

func newTestOrigin(t *testing.T, content []byte) *testOrigin {
	t.Helper()
	origin := &testOrigin{content: content}
	origin.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin.mu.Lock()
		origin.requests++
		fail := origin.failNext > 0
		if fail {
			origin.failNext--
		}
		origin.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		rangeHeader := r.Header.Get("Range")
		if rangeHeader == "" {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(origin.content)))
			_, _ = w.Write(origin.content)
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if start < 0 || end >= int64(len(origin.content)) || start > end {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range",
			fmt.Sprintf("bytes %d-%d/%d", start, end, len(origin.content)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(origin.content[start : end+1])
	}))
	t.Cleanup(origin.server.Close)
	return origin
}

func TestDownloadFileDownloadsAndVerifies(t *testing.T) {
	content := make([]byte, 256*1024) // 256 KiB, 4 chunks of 64 KiB
	for i := range content {
		content[i] = byte(i % 251)
	}
	origin := newTestOrigin(t, content)
	digest := sha256.Sum256(content)
	expectedSHA := fmt.Sprintf("%x", digest)

	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: origin.server.URL, SourceID: "test-source", Size: int64(len(content)), SHA256: &expectedSHA}, nil
	})

	partialPath := filepath.Join(t.TempDir(), "partial.bin")
	markComplete := func(chunkIndex int64, completedBytes int64, rate int64) {}
	completed := map[int64]bool{}

	result, err := downloadFile(
		context.Background(), origin.server.Client(), provider,
		partialPath, "test-source", int64(len(content)), &expectedSHA, completed,
		markComplete, 64*1024, 2, 8, func() bool { return false }, nil,
	)
	if err != nil {
		t.Fatalf("downloadFile() error = %v, want nil", err)
	}
	if result != expectedSHA {
		t.Fatalf("digest = %q, want %q", result, expectedSHA)
	}
	// The partial file has the exact content.
	onDisk, _ := os.ReadFile(partialPath)
	if len(onDisk) != len(content) {
		t.Fatalf("size = %d, want %d", len(onDisk), len(content))
	}
}

func TestDownloadFileResumesCompletedChunks(t *testing.T) {
	content := make([]byte, 256*1024)
	for i := range content {
		content[i] = byte(i % 251)
	}
	origin := newTestOrigin(t, content)
	digest := sha256.Sum256(content)
	expectedSHA := fmt.Sprintf("%x", digest)

	// Pre-write chunks 0 and 1 into the partial file (simulating a previous
	// interrupted download).
	partialPath := filepath.Join(t.TempDir(), "partial.bin")
	file, _ := os.Create(partialPath)
	_ = file.Truncate(int64(len(content)))
	_, _ = file.WriteAt(content[:128*1024], 0)
	_ = file.Close()
	completed := map[int64]bool{0: true, 1: true} // 2 of 4 chunks done

	requestsBefore := 0
	origin.mu.Lock()
	requestsBefore = origin.requests
	origin.mu.Unlock()

	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: origin.server.URL, SourceID: "test-source", Size: int64(len(content)), SHA256: &expectedSHA}, nil
	})

	result, err := downloadFile(
		context.Background(), origin.server.Client(), provider,
		partialPath, "test-source", int64(len(content)), &expectedSHA, completed,
		nil, 64*1024, 2, 8, func() bool { return false }, nil,
	)
	if err != nil {
		t.Fatalf("downloadFile() error = %v, want nil", err)
	}
	if result != expectedSHA {
		t.Fatalf("digest mismatch on resume")
	}

	// Only the incomplete chunks (2 and 3) were fetched: 2 requests, not 4.
	origin.mu.Lock()
	newRequests := origin.requests - requestsBefore
	origin.mu.Unlock()
	if newRequests != 2 {
		t.Fatalf("requests = %d, want 2 (only the incomplete chunks)", newRequests)
	}
}

func TestDownloadFileRetriesOn503AndSucceeds(t *testing.T) {
	content := make([]byte, 64*1024) // 1 chunk
	origin := newTestOrigin(t, content)
	digest := sha256.Sum256(content)
	expectedSHA := fmt.Sprintf("%x", digest)

	// The first two requests fail with 503; the third succeeds.
	origin.mu.Lock()
	origin.failNext = 2
	origin.mu.Unlock()

	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: origin.server.URL, SourceID: "test-source", Size: int64(len(content)), SHA256: &expectedSHA}, nil
	})

	partialPath := filepath.Join(t.TempDir(), "partial.bin")
	_, err := downloadFile(
		context.Background(), origin.server.Client(), provider,
		partialPath, "test-source", int64(len(content)), &expectedSHA, map[int64]bool{},
		nil, 64*1024, 1, 8, func() bool { return false }, nil,
	)
	if err != nil {
		t.Fatalf("downloadFile() error = %v, want nil after retries", err)
	}
}

func TestDownloadFileRefusesNonHTTPSOrigins(t *testing.T) {
	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: "http://storage.example.com/file.bin", Size: 100}, nil
	})
	partialPath := filepath.Join(t.TempDir(), "partial.bin")
	_, err := downloadFile(
		context.Background(), http.DefaultClient, provider,
		partialPath, "", 100, nil, map[int64]bool{},
		nil, 64*1024, 1, 8, func() bool { return false }, nil,
	)
	if err == nil || !strings.Contains(err.Error(), "HTTPS origin") {
		t.Fatalf("error = %v, want the HTTPS-origin refusal", err)
	}
}

func TestDownloadFileAcceptsHTTPLoopback(t *testing.T) {
	content := []byte("loopback content")
	origin := newTestOrigin(t, content) // httptest serves on 127.0.0.1
	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: origin.server.URL, SourceID: "test-source", Size: int64(len(content))}, nil
	})
	partialPath := filepath.Join(t.TempDir(), "partial.bin")
	_, err := downloadFile(
		context.Background(), origin.server.Client(), provider,
		partialPath, "test-source", int64(len(content)), nil, map[int64]bool{},
		nil, 64*1024, 1, 8, func() bool { return false }, nil,
	)
	if err != nil {
		t.Fatalf("downloadFile() error = %v, want nil (loopback HTTP is allowed)", err)
	}
}

func TestDownloadFileDetectsChecksumMismatch(t *testing.T) {
	content := []byte("some content that will be corrupted")
	origin := newTestOrigin(t, content)
	wrongSHA := "0000000000000000000000000000000000000000000000000000000000000000"

	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: origin.server.URL, Size: int64(len(content)), SHA256: &wrongSHA}, nil
	})
	partialPath := filepath.Join(t.TempDir(), "partial.bin")
	_, err := downloadFile(
		context.Background(), origin.server.Client(), provider,
		partialPath, "test-source", int64(len(content)), &wrongSHA, map[int64]bool{},
		nil, 64*1024, 1, 8, func() bool { return false }, nil,
	)
	if err == nil || !strings.Contains(err.Error(), "SHA-256 verification failed") {
		t.Fatalf("error = %v, want the checksum mismatch", err)
	}
}

func TestDownloadFileHonorsCancellation(t *testing.T) {
	content := make([]byte, 4*1024*1024) // enough to take a moment
	origin := newTestOrigin(t, content)
	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: origin.server.URL, SourceID: "test-source", Size: int64(len(content))}, nil
	})
	partialPath := filepath.Join(t.TempDir(), "partial.bin")
	cancelled := false
	_, err := downloadFile(
		context.Background(), origin.server.Client(), provider,
		partialPath, "test-source", int64(len(content)), nil, map[int64]bool{},
		nil, 64*1024, 1, 8, func() bool { return true }, nil, // cancel immediately
	)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("error = %v, want the cancellation", err)
	}
	cancelled = true
	_ = cancelled
}

func TestValidateDownloadURL(t *testing.T) {
	valid := []string{
		"https://storage.example.com/file",
		"http://127.0.0.1:8080/file",
		"http://localhost/file",
		"http://[::1]:8080/file",
	}
	for _, url := range valid {
		if err := validateDownloadURL(url); err != nil {
			t.Fatalf("validateDownloadURL(%q) = %v, want accepted", url, err)
		}
	}
	invalid := map[string]string{
		"http://storage.example.com/file": "HTTPS origin",
		"ftp://storage.example.com/file":  "HTTPS origin",
		"http://user:pass@127.0.0.1/file": "HTTPS origin",
		"not-a-url":                       "HTTPS origin",
	}
	for url, wantFragment := range invalid {
		err := validateDownloadURL(url)
		if err == nil || !strings.Contains(err.Error(), wantFragment) {
			t.Fatalf("validateDownloadURL(%q) = %v, want a refusal containing %q", url, err, wantFragment)
		}
	}
}

func TestDownloadFileInterruptionAndResumeWithoutRedownloading(t *testing.T) {
	// The risk spike: interrupt mid-download, restart, and resume without
	// re-downloading the completed chunks.
	content := make([]byte, 4*1024*1024) // 4 MiB, 64 chunks of 64 KiB
	for i := range content {
		content[i] = byte(i % 251)
	}
	origin := newTestOrigin(t, content)
	digest := sha256.Sum256(content)
	expectedSHA := fmt.Sprintf("%x", digest)
	partialPath := filepath.Join(t.TempDir(), "partial.bin")

	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: origin.server.URL, SourceID: "test-source", Size: int64(len(content)), SHA256: &expectedSHA}, nil
	})

	// Phase 1: start the download, cancel after enough chunks complete.
	var completedChunks = map[int64]bool{}
	var mutex sync.Mutex
	seenChunks := 0
	cancelAfter := 20 // cancel after 20 chunks complete
	cancelled := false

	_, err := downloadFile(
		context.Background(), origin.server.Client(), provider,
		partialPath, "test-source", int64(len(content)), &expectedSHA, map[int64]bool{},
		func(chunkIndex int64, completedBytes int64, rate int64) {
			mutex.Lock()
			completedChunks[chunkIndex] = true
			seenChunks++
			if seenChunks >= cancelAfter {
				cancelled = true
			}
			mutex.Unlock()
		},
		64*1024, 4, 8,
		func() bool {
			mutex.Lock()
			defer mutex.Unlock()
			return cancelled
		},
		nil,
	)
	if err == nil {
		t.Fatal("the interrupted download should have returned an error")
	}

	// Count the completed chunks from phase 1.
	mutex.Lock()
	phase1Completed := len(completedChunks)
	mutex.Unlock()
	if phase1Completed < 10 {
		t.Fatalf("phase 1 completed only %d chunks, want at least 10 before the interruption", phase1Completed)
	}

	// Phase 2: resume with the completed chunks. The origin's request count
	// proves we only fetch the incomplete chunks.
	origin.mu.Lock()
	requestsBeforeResume := origin.requests
	origin.mu.Unlock()

	result, err := downloadFile(
		context.Background(), origin.server.Client(), provider,
		partialPath, "test-source", int64(len(content)), &expectedSHA, completedChunks,
		nil, 64*1024, 4, 8, func() bool { return false }, nil,
	)
	if err != nil {
		t.Fatalf("resume downloadFile() error = %v, want nil", err)
	}
	if result != expectedSHA {
		t.Fatalf("resume digest = %q, want %q", result, expectedSHA)
	}

	// Verify: the on-disk file matches the original content.
	onDisk, _ := os.ReadFile(partialPath)
	if len(onDisk) != len(content) {
		t.Fatalf("resumed size = %d, want %d", len(onDisk), len(content))
	}
	for i := range content {
		if onDisk[i] != content[i] {
			t.Fatalf("resumed content mismatch at byte %d", i)
		}
	}

	// The resume only fetched the incomplete chunks.
	origin.mu.Lock()
	resumeRequests := origin.requests - requestsBeforeResume
	origin.mu.Unlock()
	totalChunks := int64(len(content)) / (64 * 1024)
	expectedResumeChunks := totalChunks - int64(phase1Completed)
	if int64(resumeRequests) > expectedResumeChunks+2 { // small tolerance for refreshes
		t.Fatalf("resume requests = %d, want at most %d (only the incomplete chunks)",
			resumeRequests, expectedResumeChunks+2)
	}
}

// TestDownloadFileFailsFastCancellingInFlightSiblingChunks pins the
// errgroup semantics the hand-rolled semaphore once lacked: when one
// chunk's download fails, the in-flight siblings' requests are cancelled
// through the group's context instead of running to completion — the
// transfer returns the first chunk's error whole, and a sibling parked on
// a never-ending response is aborted by that cancellation. Under the old
// bookkeeping this test cannot even return: the parked sibling holds the
// WaitGroup forever, which is the behavior change made visible.
func TestDownloadFileFailsFastCancellingInFlightSiblingChunks(t *testing.T) {
	content := make([]byte, 128*1024) // two 64 KiB chunks
	for i := range content {
		content[i] = byte(i % 251)
	}
	digest := sha256.Sum256(content)
	expectedSHA := fmt.Sprintf("%x", digest)

	// The sibling's abort is observable where it happens: the handler
	// parks until its own request context ends — which only the client's
	// cancellation can end, because it never writes a response.
	siblingAborted := make(chan struct{}, 1)
	hungHandler := func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		siblingAborted <- struct{}{}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
			// The first chunk fails at once, no retries.
			http.Error(w, "the storage service is draining", http.StatusServiceUnavailable)
			return
		}
		hungHandler(w, r)
	}))
	defer server.Close()

	provider := newAccessProvider(func(context.Context) (*AccessGrant, error) {
		return &AccessGrant{URL: server.URL, SourceID: "test-source", Size: int64(len(content)), SHA256: &expectedSHA}, nil
	})

	partialPath := filepath.Join(t.TempDir(), "partial.bin")
	// requestRetries 0: chunk zero fails on its first attempt and cancels
	// the group; workers 2 so the sibling is genuinely in flight beside it.
	_, err := downloadFile(
		context.Background(), server.Client(), provider,
		partialPath, "test-source", int64(len(content)), &expectedSHA, map[int64]bool{},
		func(int64, int64, int64) {}, 64*1024, 2, 0, func() bool { return false }, nil,
	)
	if err == nil {
		t.Fatal("the transfer succeeded although its first chunk failed")
	}
	if !strings.Contains(err.Error(), "storage temporarily returned HTTP 503") {
		t.Fatalf("the transfer's error = %v, want the first chunk's storage refusal whole", err)
	}
	// The sibling was aborted by the group's cancellation, not served: the
	// transfer's return already joined it (the group waits for every
	// closure), and the handler observed its request context end.
	select {
	case <-siblingAborted:
	case <-time.After(30 * time.Second):
		t.Fatal("the in-flight sibling was never cancelled; the first chunk's failure must abort it")
	}
}
