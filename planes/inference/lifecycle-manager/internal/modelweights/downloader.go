// The resumable ranged download of one file: Range-206 requests over a
// signed URL, strict Content-Range and Content-Length validation, pre-sized
// partial files with pwrite at chunk offsets, per-chunk fsync, the
// retry/backoff policy, and the final SHA-256 verification. The signed URL
// never appears in a log line or a persisted row.

package modelweights

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"golang.org/x/sync/errgroup"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// Transfer constants: the frozen transfer defaults.
const (
	DefaultChunkSize      = 64 * 1024 * 1024
	DefaultRangeWorkers   = 4
	DefaultRequestRetries = 8
	defaultInitialBackoff = 0.5
	defaultMaxBackoff     = 60.0
	DefaultTimeout        = 60 * time.Second
)

// retryableHTTPStatuses is the set of HTTP statuses that make a chunk
// request retryable.
var retryableHTTPStatuses = map[int]bool{
	401: true, 403: true, 408: true, 429: true, 500: true, 502: true, 503: true, 504: true,
}

// permanentOSErrors is the set of OS errors that fail a write permanently:
// permissions, quota, no space, a read-only filesystem.
var permanentOSErrors = map[syscall.Errno]bool{
	syscall.EACCES: true, syscall.EDQUOT: true, syscall.ENOSPC: true, syscall.EROFS: true,
}

// accessProvider caches one access grant behind a lock and re-fetches when
// the signed URL expires.
type accessProvider struct {
	fetch   func(ctx context.Context) (*AccessGrant, error)
	mu      sync.Mutex
	current *AccessGrant
}

// AccessGrant is one short-lived signed URL grant: the URL, the source id,
// the size, the expected checksum, and the headers the request must send.
// The headers may hold a credential (the Hugging Face access token, for a
// location on the hub itself): a grant lives in memory for one file's
// download, its headers go to its URL and nowhere else (the HTTP client
// follows no redirect), and nothing stores or reports them.
type AccessGrant struct {
	URL             string
	SourceID        string
	Size            int64
	SHA256          *string
	RequiredHeaders map[string]string
}

// newAccessProvider creates the provider over the fetch function.
func newAccessProvider(fetch func(ctx context.Context) (*AccessGrant, error)) *accessProvider {
	return &accessProvider{fetch: fetch}
}

// Get returns the cached grant or fetches a fresh one; a changed source,
// size, or checksum between accesses is a permanent "source model changed"
// error.
func (p *accessProvider) Get(ctx context.Context, refresh bool) (*AccessGrant, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current != nil && !refresh {
		return p.current, nil
	}
	fresh, err := p.fetch(ctx)
	if err != nil {
		return nil, err
	}
	if p.current != nil {
		if fresh.SourceID != p.current.SourceID ||
			fresh.Size != p.current.Size {
			return nil, &transferError{Message: "source model changed while downloading"}
		}
		if fresh.SHA256 != nil && p.current.SHA256 != nil && *fresh.SHA256 != *p.current.SHA256 {
			return nil, &transferError{Message: "source model checksum changed while downloading"}
		}
	}
	p.current = fresh
	return fresh, nil
}

// transferError carries the retry classification. RetryAfter is the
// Retry-After delay the storage's refusal answered with; it floors the
// retry's backoff. Nil when the refusal carried none.
type transferError struct {
	Message    string
	Retryable  bool
	HTTPStatus int
	RetryAfter *float64
	// ResetFile marks the failure class whose remedy is resetting the
	// partial file and starting the download over (a final checksum
	// mismatch): the pull job keys its reset on this flag, never on the
	// error's wording — a message is prose, and prose once decided state.
	ResetFile bool
}

func (e *transferError) Error() string { return e.Message }

// chunkRange is one chunk's byte range within a file.
type chunkRange struct {
	Index int64
	Start int64
	End   int64
}

// downloadFile downloads one file into a pre-sized partial file at the
// staging path, resuming from the completed chunk set. It returns the
// file's SHA-256 digest.
func downloadFile(
	ctx context.Context,
	client *http.Client,
	provider *accessProvider,
	partialPath string,
	expectedSourceID string,
	expectedSize int64,
	expectedSHA256 *string,
	completedChunks map[int64]bool,
	markComplete func(chunkIndex int64, completedBytes int64, bytesPerSecond int64),
	chunkSize int64,
	workers int,
	requestRetries int,
	shouldCancel func() bool,
	onError func(chunkIndex int64, attempt int, err error, retryable bool, httpStatus int, backoffSeconds float64),
) (string, error) {
	if chunkSize < 1 {
		return "", fmt.Errorf("chunk_size must be positive")
	}

	access, err := provider.Get(ctx, false)
	if err != nil {
		return "", err
	}
	if access.SourceID != "" && expectedSourceID != "" && access.SourceID != expectedSourceID {
		return "", &transferError{Message: "source model changed while downloading"}
	}
	if access.Size != expectedSize {
		return "", &transferError{Message: "source model changed while downloading"}
	}
	// The expected checksum must be a valid sha256 in hex or base64.
	if expectedSHA256 != nil {
		if _, err := parseExpectedSHA256(*expectedSHA256); err != nil {
			return "", &transferError{Message: "invalid expected model checksum"}
		}
	}
	// The provider's checksum must match the expected one.
	if expectedSHA256 != nil && access.SHA256 != nil {
		supplied, _ := parseExpectedSHA256(*expectedSHA256)
		current, _ := parseExpectedSHA256(*access.SHA256)
		if current != nil && supplied != nil && *current != *supplied {
			return "", &transferError{Message: "source model checksum changed while downloading"}
		}
	}

	// Compute the chunk ranges.
	var chunks []chunkRange
	var index int64
	for start := int64(0); start < expectedSize; start += chunkSize {
		end := start + chunkSize - 1
		if end >= expectedSize {
			end = expectedSize - 1
		}
		chunks = append(chunks, chunkRange{Index: index, Start: start, End: end})
		index++
	}

	// Validate the persisted chunk set is a subset of the current indexes.
	for chunkIndex := range completedChunks {
		if chunkIndex < 0 || chunkIndex >= int64(len(chunks)) {
			return "", fmt.Errorf("invalid persisted chunk state")
		}
	}

	// Pre-size the partial file.
	file, err := openPreSized(partialPath, expectedSize)
	if err != nil {
		return "", fmt.Errorf("could not prepare the partial file at %s: %w", partialPath, err)
	}
	// Nothing actionable remains: every chunk was fsynced and the digest
	// was verified through a separate open before this Close runs.
	defer func() { _ = file.Close() }()

	// Track completion.
	var completedBytes int64
	var writeMu sync.Mutex

	// Download the incomplete chunks with bounded concurrency through
	// errgroup: SetLimit is the slot pool, and the group's context is the
	// fail-fast path — the first chunk error cancels it, every in-flight
	// sibling's request aborts through its own context checks, and Wait
	// returns that first error whole. The hand-rolled semaphore and
	// firstErr bookkeeping this replaces let in-flight siblings run to
	// completion after one chunk had already doomed the transfer,
	// spending bandwidth on bytes the retry would re-fetch anyway; either
	// way the retry resumes from the chunks that completed, so the
	// behavior change is strictly the early stop.
	startedAt := time.Now()
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(max(workers, 1))
	for _, chunk := range chunks {
		if shouldCancel() || groupCtx.Err() != nil {
			break
		}
		if completedChunks[chunk.Index] {
			writeMu.Lock()
			completedBytes += chunk.End - chunk.Start + 1
			writeMu.Unlock()
			continue
		}
		group.Go(func() error {
			// The caller's cancellation (a lost lease, a shutdown) is the
			// caller's to classify below; a groupCtx ended by a SIBLING's
			// error leaves the group that error to return — and nil here
			// is load-bearing: returning the derived context error would
			// race the failing sibling to the group's first-error slot and
			// could mask its real reason with a bare cancellation.
			if shouldCancel() || groupCtx.Err() != nil {
				return nil //nolint:nilerr // the group owns the real first error; a derived cancellation must not mask it
			}
			if err := downloadChunk(groupCtx, client, provider, file, chunk, expectedSize, requestRetries, shouldCancel, onError, &writeMu); err != nil {
				// The error rides the group: in-flight siblings see
				// groupCtx end and abort their requests.
				return err
			}
			writeMu.Lock()
			completedBytes += chunk.End - chunk.Start + 1
			elapsed := time.Since(startedAt).Seconds()
			var rate int64
			if elapsed > 0 {
				rate = int64(float64(completedBytes) / elapsed)
			}
			snapshotCompleted, snapshotRate := completedBytes, rate
			writeMu.Unlock()
			if markComplete != nil {
				markComplete(chunk.Index, snapshotCompleted, snapshotRate)
			}
			return nil
		})
	}
	if waitErr := group.Wait(); waitErr != nil {
		return "", waitErr
	}
	if shouldCancel() || ctx.Err() != nil {
		return "", &transferError{Message: "download cancelled", Retryable: false}
	}

	// Final size verification.
	if info, err := file.Stat(); err == nil && info.Size() != expectedSize {
		return "", fmt.Errorf("final size verification failed")
	}

	// Final SHA-256 verification.
	digest, err := hashFile(partialPath)
	if err != nil {
		return "", fmt.Errorf("could not hash the partial file: %w", err)
	}
	if expectedSHA256 != nil && digest != *expectedSHA256 {
		return "", &transferError{
			Message:   "final SHA-256 verification failed",
			Retryable: true, // the partial file is reset and the download retried
			ResetFile: true,
		}
	}
	return digest, nil
}

// downloadChunk downloads one chunk with retries, strict validation, and
// the backoff policy. The retry loop only decides whether to try again;
// fetchChunkOnce does the work.
func downloadChunk(
	ctx context.Context,
	client *http.Client,
	provider *accessProvider,
	file io.WriterAt,
	chunk chunkRange,
	totalSize int64,
	requestRetries int,
	shouldCancel func() bool,
	onError func(chunkIndex int64, attempt int, err error, retryable bool, httpStatus int, backoffSeconds float64),
	writeMu *sync.Mutex,
) error {
	var lastErr error
	for attempt := 0; attempt <= requestRetries; attempt++ {
		if shouldCancel() {
			return &transferError{Message: "download cancelled"}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		err := fetchChunkOnce(ctx, client, provider, file, chunk, totalSize, attempt, shouldCancel, onError, writeMu)
		if err == nil {
			return nil
		}
		lastErr = err

		// A permanent error stops immediately; a retryable one backs off.
		var transfer *transferError
		retryable := errors.As(err, &transfer) && transfer.Retryable
		if !retryable {
			return err
		}
		// One delay per retryable attempt: the jittered exponential backoff,
		// floored by the refusal's Retry-After when it carried one.
		var retryAfter *float64
		if transfer != nil {
			retryAfter = transfer.RetryAfter
		}
		delay := backoffDelayWithRetryAfter(attempt, defaultInitialBackoff, defaultMaxBackoff, retryAfter)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(delay * float64(time.Second))):
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("chunk download exhausted retries")
	}
	return lastErr
}

// fetchChunkOnce performs one chunk-download attempt: refresh the access,
// validate the URL, send the ranged request, validate the response, read
// the body, write at the chunk's offset, and fsync. It returns nil on
// success, a *transferError with Retryable set for a temporary failure
// (the caller decides whether to retry), or a permanent error.
func fetchChunkOnce(
	ctx context.Context,
	client *http.Client,
	provider *accessProvider,
	file io.WriterAt,
	chunk chunkRange,
	totalSize int64,
	attempt int,
	shouldCancel func() bool,
	onError func(chunkIndex int64, attempt int, err error, retryable bool, httpStatus int, backoffSeconds float64),
	writeMu *sync.Mutex,
) error {
	// Refresh the signed URL every second retry attempt.
	access, err := provider.Get(ctx, attempt > 0 && attempt%2 == 0)
	if err != nil {
		if onError != nil {
			onError(chunk.Index, attempt, err, false, 0, 0)
		}
		return err
	}

	// Validate the URL: HTTPS-only, with the loopback exception.
	if err := validateDownloadURL(access.URL); err != nil {
		if onError != nil {
			onError(chunk.Index, attempt, err, false, 0, 0)
		}
		return err
	}

	request, err := http.NewRequestWithContext(ctx, "GET", access.URL, nil)
	if err != nil {
		if onError != nil {
			onError(chunk.Index, attempt, err, true, 0, backoffDelayWithRetryAfter(attempt, defaultInitialBackoff, defaultMaxBackoff, nil))
		}
		return &transferError{Message: err.Error(), Retryable: true}
	}
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", chunk.Start, chunk.End))
	for name, value := range access.RequiredHeaders {
		request.Header.Set(name, value)
	}

	// The evidence of this request for the failure's error report: where
	// it went (the signed URL's query removed) and the proxy it took.
	requestEvidence := RequestEvidence(client, request)
	response, err := client.Do(request)
	if err != nil {
		if onError != nil {
			onError(chunk.Index, attempt, err, true, 0, backoffDelayWithRetryAfter(attempt, defaultInitialBackoff, defaultMaxBackoff, nil))
		}
		return WithFailureEvidence(&transferError{Message: requestFailureText(request, err), Retryable: true}, requestEvidence)
	}

	// Strict status validation.
	if response.StatusCode != http.StatusPartialContent {
		status := response.StatusCode
		// The refusal's body says why: read bounded, it rides the failure's
		// text (its detail) and its evidence (the cropped body). A body
		// that cannot be read is said so in the evidence.
		body, readErr := io.ReadAll(io.LimitReader(response.Body, httpResponseBodyReadLimit))
		// Nothing actionable remains: the transfer already failed and the
		// body was read as far as it is used.
		_ = response.Body.Close()
		evidence := maps.Clone(requestEvidence)
		evidence[knownerrors.DownloadHTTPResponse] = HTTPResponseEvidence(response.Status, body)
		if readErr != nil {
			evidence[knownerrors.DownloadHTTPResponse] += fmt.Sprintf(" (the body could not be read to its end: %v)", readErr)
		}
		detail := HTTPResponseDetail(body)
		if retryableHTTPStatuses[status] {
			// On 401/403 the signed URL expired: refresh it immediately,
			// before the retryable error and its backoff.
			if status == 401 || status == 403 {
				if _, refreshErr := provider.Get(ctx, true); refreshErr != nil {
					return WithFailureEvidence(refreshErr, evidence)
				}
			}
			message := fmt.Sprintf("storage temporarily returned HTTP %d%s", status, detail)
			// The refusal's Retry-After floors this attempt's backoff:
			// parsed here, carried on the error so the retry loop sleeps
			// the same delay the event records.
			retryAfter := parseRetryAfter(response.Header.Get("Retry-After"))
			delay := backoffDelayWithRetryAfter(attempt, defaultInitialBackoff, defaultMaxBackoff, retryAfter)
			transferErr := &transferError{
				Message: message, Retryable: true, HTTPStatus: status, RetryAfter: retryAfter,
			}
			if onError != nil {
				onError(chunk.Index, attempt, transferErr, true, status, delay)
			}
			return WithFailureEvidence(transferErr, evidence)
		}
		if status == http.StatusPreconditionFailed {
			err := &transferError{Message: "source model changed (If-Match failed)" + detail, HTTPStatus: status}
			if onError != nil {
				onError(chunk.Index, attempt, err, false, status, 0)
			}
			return WithFailureEvidence(err, evidence)
		}
		if status == http.StatusRequestedRangeNotSatisfiable {
			err := &transferError{Message: "server rejected byte range" + detail, HTTPStatus: status}
			if onError != nil {
				onError(chunk.Index, attempt, err, false, status, 0)
			}
			return WithFailureEvidence(err, evidence)
		}
		err := &transferError{Message: fmt.Sprintf("storage returned HTTP %d%s", status, detail), HTTPStatus: status}
		if onError != nil {
			onError(chunk.Index, attempt, err, false, status, 0)
		}
		return WithFailureEvidence(err, evidence)
	}

	// Content-Range must match the requested range exactly.
	contentRange := response.Header.Get("Content-Range")
	expectedRange := fmt.Sprintf("bytes %d-%d/%d", chunk.Start, chunk.End, totalSize)
	if contentRange != expectedRange {
		// Nothing actionable remains: the transfer already failed and the
		// body is being abandoned.
		_ = response.Body.Close()
		err := fmt.Errorf("invalid Content-Range response: got %q, want %q", contentRange, expectedRange)
		if onError != nil {
			onError(chunk.Index, attempt, err, false, response.StatusCode, 0)
		}
		return WithFailureEvidence(err, requestEvidence)
	}

	// Content-Length must equal the chunk length.
	expectedLength := chunk.End - chunk.Start + 1
	if response.ContentLength != expectedLength {
		// Nothing actionable remains: the transfer already failed and the
		// body is being abandoned.
		_ = response.Body.Close()
		err := fmt.Errorf("invalid ranged Content-Length: got %d, want %d", response.ContentLength, expectedLength)
		if onError != nil {
			onError(chunk.Index, attempt, err, false, response.StatusCode, 0)
		}
		return WithFailureEvidence(err, requestEvidence)
	}

	// Read the body, writing at the chunk's offset, with the over-long
	// and short-stream guards.
	var bytesRead int64
	buffer := make([]byte, 64*1024)
	for bytesRead < expectedLength {
		read, readErr := response.Body.Read(buffer)
		if read > 0 {
			if bytesRead+int64(read) > expectedLength {
				// Nothing actionable remains: the transfer already failed
				// and the body is being abandoned.
				_ = response.Body.Close()
				err := fmt.Errorf("range response exceeded expected length")
				if onError != nil {
					onError(chunk.Index, attempt, err, false, response.StatusCode, 0)
				}
				return WithFailureEvidence(err, requestEvidence)
			}
			writeMu.Lock()
			_, writeErr := file.WriteAt(buffer[:read], chunk.Start+bytesRead)
			writeMu.Unlock()
			if writeErr != nil {
				// Nothing actionable remains: the transfer already failed
				// and the body is being abandoned.
				_ = response.Body.Close()
				if onError != nil {
					onError(chunk.Index, attempt, writeErr, !isPermanentOSError(writeErr), 0, backoffDelayWithRetryAfter(attempt, defaultInitialBackoff, defaultMaxBackoff, nil))
				}
				if isPermanentOSError(writeErr) {
					return writeErr
				}
				return &transferError{Message: writeErr.Error(), Retryable: true}
			}
			bytesRead += int64(read)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			// Nothing actionable remains: the transfer already failed and
			// the body is being abandoned.
			_ = response.Body.Close()
			if onError != nil {
				onError(chunk.Index, attempt, readErr, true, 0, backoffDelayWithRetryAfter(attempt, defaultInitialBackoff, defaultMaxBackoff, nil))
			}
			return WithFailureEvidence(&transferError{Message: readErr.Error(), Retryable: true}, requestEvidence)
		}
	}
	// Nothing actionable remains: the body was drained (or hit the short
	// stream below); a close failure costs only connection reuse.
	_ = response.Body.Close()

	if bytesRead == expectedLength {
		// fsync the chunk.
		if syncer, ok := file.(interface{ Sync() error }); ok {
			_ = syncer.Sync()
		}
		return nil
	}
	// A short stream: retryable.
	if onError != nil {
		onError(chunk.Index, attempt, &transferError{Message: "truncated ranged response", Retryable: true}, true, 0, backoffDelayWithRetryAfter(attempt, defaultInitialBackoff, defaultMaxBackoff, nil))
	}
	return WithFailureEvidence(&transferError{Message: "truncated ranged response", Retryable: true}, requestEvidence)
}

// requestFailureText is a request that got no answer in words: the host it
// went to and the transport's own reason. The URL itself stays out of the
// text (a signed URL's query is a credential); download_source holds where
// it went.
func requestFailureText(request *http.Request, err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return RedactErrorDetail(fmt.Sprintf("the request to %s failed: %v", request.URL.Host, err), evidenceValueLimit)
}

// HTTPS-only with the loopback exception.
func validateDownloadURL(rawURL string) error {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return &transferError{Message: "download URL must use an HTTPS origin"}
	}
	// The prefix check above guarantees "://" is present, so Cut always splits.
	scheme, host, _ := strings.Cut(rawURL, "://")
	if slash := strings.Index(host, "/"); slash >= 0 {
		host = host[:slash]
	}
	if at := strings.Index(host, "@"); at >= 0 {
		return &transferError{Message: "download URL must use an HTTPS origin"}
	}
	if scheme != "https" {
		// The loopback exception.
		hostname := host
		if colon := strings.LastIndex(hostname, ":"); colon >= 0 {
			hostname = hostname[:colon]
		}
		hostname = strings.Trim(hostname, "[]")
		if hostname != "127.0.0.1" && hostname != "::1" && hostname != "localhost" {
			return &transferError{Message: "download URL must use an HTTPS origin"}
		}
	}
	return nil
}

func isPermanentOSError(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return permanentOSErrors[errno]
	}
	return false
}

// openPreSized opens (creating if needed) the partial file at the exact
// expected size.
func openPreSized(path string, size int64) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), cachedFileSetDirectoryMode); err != nil {
		return nil, err
	}
	// The partial path is the pull job's staging path, constructed from the
	// job's destination, not operator input.
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, cachedFileSetFileMode) //nolint:gosec // staging path from the pull job's destination, not operator input
	if err != nil {
		return nil, err
	}
	if err := file.Truncate(size); err != nil {
		// Nothing actionable remains: the truncate error is already returned.
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// hashFile computes the SHA-256 of a file in 8 MiB blocks.
func hashFile(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // staging-tree path the pull job constructed, not operator input
	if err != nil {
		return "", err
	}
	// Nothing actionable remains: a read-only handle's close failure has no
	// operator consequence.
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	buffer := make([]byte, 8*1024*1024)
	for {
		read, err := file.Read(buffer)
		if read > 0 {
			digest.Write(buffer[:read])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// parseExpectedSHA256 accepts a 64-character hex digest or a 32-byte
// base64-encoded digest, returning the raw bytes.
func parseExpectedSHA256(value string) (*[32]byte, error) {
	if len(value) == 64 {
		digest, err := hex.DecodeString(value)
		if err == nil && len(digest) == 32 {
			var result [32]byte
			copy(result[:], digest)
			return &result, nil
		}
	}
	// base64-encoded 32-byte digest
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err == nil && len(decoded) == 32 {
		var result [32]byte
		copy(result[:], decoded)
		return &result, nil
	}
	return nil, fmt.Errorf(
		"the expected SHA-256 digest %q is neither a 64-character hex digest nor a base64-encoded 32-byte digest "+
			"(its length is %d); a digest in any other shape is refused before any bytes are downloaded",
		value, len(value))
}
