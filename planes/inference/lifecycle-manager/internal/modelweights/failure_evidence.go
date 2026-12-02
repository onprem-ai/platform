// The evidence a download failure carries to its error report: where the
// failing request went, what the server answered, which proxy the request
// took, and the disk space at a shortage. The failure site knows these facts
// and nothing later can reconstruct them, so they ride the error itself
// (FailureEvidenceError) up to the download manager, which keeps the newest
// failure's evidence per download for the observation that writes the
// report (Manager.FailureEvidence). The keys are the known errors' evidence
// keys (contracts/error-codes/known-errors.yaml).

package modelweights

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"syscall"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// evidenceValueLimit is the crop of one evidence value: the stored and
// transferred limit of an error's text. A cropped value ends in "...".
const evidenceValueLimit = 5000

// httpResponseBodyReadLimit bounds the bytes read from a refusal's body:
// enough for any error document a storage or a proxy answers with.
const httpResponseBodyReadLimit = 8192

// httpResponseBodyEvidenceLimit is the crop of a refusal's body inside the
// download_http_response evidence.
const httpResponseBodyEvidenceLimit = 2000

// httpResponseDetailMessageLimit is the crop of a refusal's detail inside
// the failure's own text (the operator message's Cause line).
const httpResponseDetailMessageLimit = 300

// FailureEvidenceError carries a download failure's evidence beside the
// failure itself. It is transparent: Error is the wrapped failure's text
// and errors.Is / errors.As see through it, so the retry classification and
// every message are the failure's own.
type FailureEvidenceError struct {
	Err      error
	Evidence map[string]string
}

func (e *FailureEvidenceError) Error() string { return e.Err.Error() }

func (e *FailureEvidenceError) Unwrap() error { return e.Err }

// WithFailureEvidence attaches evidence to a failure; a nil failure or no
// evidence returns the failure unchanged.
func WithFailureEvidence(err error, evidence map[string]string) error {
	if err == nil || len(evidence) == 0 {
		return err
	}
	return &FailureEvidenceError{Err: err, Evidence: evidence}
}

// failureEvidenceOf collects the evidence of every FailureEvidenceError in
// the failure's tree. An outer value wins over an inner one for the same
// key: the outer site wrapped the failure knowing more.
func failureEvidenceOf(err error) map[string]string {
	evidence := map[string]string{}
	var walk func(error)
	walk = func(current error) {
		if current == nil {
			return
		}
		// The walk visits every wrapped error itself; errors.As stops at the
		// first match, and every carrier in the tree adds evidence.
		if carrier, ok := current.(*FailureEvidenceError); ok { //nolint:errorlint // the walk below unwraps every level itself
			for key, value := range carrier.Evidence {
				if _, set := evidence[key]; !set && value != "" {
					evidence[key] = value
				}
			}
		}
		switch unwrapping := current.(type) { //nolint:errorlint // a tree walk over Unwrap; errors.As would stop at the first match
		case interface{ Unwrap() []error }:
			for _, inner := range unwrapping.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(unwrapping.Unwrap())
		}
	}
	walk(err)
	return evidence
}

// DownloadSource is where a request went: scheme, host and path. The query
// and the fragment are removed whole (a signed URL's signature lives
// there), and so is any user information. Empty for a URL that does not
// parse: an unparsed URL may hold anything.
func DownloadSource(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	source := url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path, RawPath: parsed.RawPath}
	return source.String()
}

// RequestEvidence is the evidence of one request the download sent: its
// source and the proxy it went through. A proxy the client cannot name is
// left out rather than guessed.
func RequestEvidence(client *http.Client, request *http.Request) map[string]string {
	evidence := map[string]string{}
	if request == nil || request.URL == nil {
		return evidence
	}
	if source := DownloadSource(request.URL.String()); source != "" {
		evidence[knownerrors.DownloadSource] = source
	}
	if proxy, known := ProxyInUse(client, request); known {
		evidence[knownerrors.ProxyInUse] = proxy
	}
	return evidence
}

// HTTPResponseEvidence is the download_http_response evidence: the status
// line and the body, redacted and cropped.
func HTTPResponseEvidence(status string, body []byte) string {
	text := redaction.RedactSensitiveText(string(body), httpResponseBodyEvidenceLimit)
	if text == "" {
		return fmt.Sprintf("HTTP %s, empty body", status)
	}
	return fmt.Sprintf("HTTP %s: %s", status, text)
}

// HTTPResponseDetail is a refusal's body as one short clause for the
// failure's own text: the error document's detail field, or its text,
// redacted and cropped; empty for an empty body.
func HTTPResponseDetail(body []byte) string {
	detail := ExtractHTTPErrorDetail(body, httpResponseDetailMessageLimit)
	if detail == "" {
		return ""
	}
	return ": " + detail
}

// RequestProxyResolver is a round tripper that can say which proxy a
// request goes through: a wrapper around a transport answers for the
// transport it wraps. known is false when the answer cannot be given.
type RequestProxyResolver interface {
	ProxyFor(request *http.Request) (proxyURL *url.URL, known bool, err error)
}

// ProxyForTransport answers which proxy a request through the round
// tripper goes through: nil for a direct request; known is false for a
// round tripper that cannot say.
func ProxyForTransport(transport http.RoundTripper, request *http.Request) (*url.URL, bool, error) {
	if transport == nil {
		transport = http.DefaultTransport
	}
	switch typed := transport.(type) {
	case RequestProxyResolver:
		return typed.ProxyFor(request)
	case *http.Transport:
		if typed.Proxy == nil {
			return nil, true, nil
		}
		proxyURL, err := typed.Proxy(request)
		return proxyURL, true, err
	default:
		return nil, false, nil
	}
}

// ProxyInUse is the proxy_in_use evidence of one request: the proxy's
// address without its credentials, or that the request goes direct.
// known is false when the client cannot say.
func ProxyInUse(client *http.Client, request *http.Request) (string, bool) {
	var transport http.RoundTripper
	if client != nil {
		transport = client.Transport
	}
	proxyURL, known, err := ProxyForTransport(transport, request)
	if !known {
		return "", false
	}
	host := request.URL.Host
	if err != nil {
		return redaction.RedactSensitiveText(fmt.Sprintf(
			"the proxy setting could not be applied to %s: %v", host, err), evidenceValueLimit), true
	}
	if proxyURL == nil {
		return fmt.Sprintf("none: the request to %s goes direct, no proxy is configured for it", host), true
	}
	return outboundproxy.Redacted(proxyURL), true
}

// diskSpaceEvidence is the disk_space evidence: the directory written, its
// free bytes, and the bytes the download still needs there.
func diskSpaceEvidence(path string, available, needed int64) string {
	return fmt.Sprintf("%s: %s free, %s needed", path, exactByteWords(available), exactByteWords(needed))
}

// exactByteWords is a byte count in words with the exact count beside it:
// "4.2 GB (4200000000 bytes)", or "512 bytes".
func exactByteWords(bytes int64) string {
	words := byteWords(bytes)
	if words == fmt.Sprintf("%d bytes", bytes) {
		return words
	}
	return fmt.Sprintf("%s (%d bytes)", words, bytes)
}

// downloadProgressEvidence is the download_progress evidence from the
// job's own progress columns.
func downloadProgressEvidence(job Job) string {
	bytes := exactByteWords(job.CompletedBytes) + " done"
	if job.TotalBytes != nil {
		bytes = fmt.Sprintf("%s of %s", exactByteWords(job.CompletedBytes), exactByteWords(*job.TotalBytes))
	}
	if job.TotalFiles == nil {
		return bytes + ", the file list was not resolved yet"
	}
	return fmt.Sprintf("%s, %d of %d files", bytes, job.CompletedFiles, *job.TotalFiles)
}

// causeDigits matches the numbers inside a cause's text.
var causeDigits = regexp.MustCompile(`[0-9]+`)

// causeKey is what tells two failures of a streak apart: the HTTP status a
// server refused with, else the system error a write or a connection
// ended with, else the failure's text with its numbers removed, so a
// different byte count, chunk or attempt is the same cause, and a different
// status or reason is not.
func causeKey(err error) string {
	var transfer *transferError
	if errors.As(err, &transfer) && transfer.HTTPStatus > 0 {
		return fmt.Sprintf("HTTP %d", transfer.HTTPStatus)
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return "system error " + errno.Error()
	}
	return causeDigits.ReplaceAllString(err.Error(), "#")
}

// DownloadFailureEvidence is a download's newest failure as the download
// manager saw it: the evidence for its error report, its text, and the
// cause keys that tell whether a streak's cause changed.
type DownloadFailureEvidence struct {
	// Evidence is the newest failure's evidence, by known-error key.
	Evidence map[string]string
	// LatestCause is the newest failure's text, redacted, cropped at the
	// evidence limit.
	LatestCause string
	// LatestCauseKey and FirstCauseKey are the cause keys of the newest
	// failure and of the first failure of its streak.
	LatestCauseKey string
	FirstCauseKey  string
}

// CauseChanged says the streak's newest failure has another cause than
// its first one.
func (e DownloadFailureEvidence) CauseChanged() bool {
	return e.FirstCauseKey != "" && e.LatestCauseKey != e.FirstCauseKey
}
