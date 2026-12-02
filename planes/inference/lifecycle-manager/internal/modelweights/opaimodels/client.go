// The provider client itself: the four production seams over the
// model-storage channel and direct signed-URL reads.

package opaimodels

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	sigstoreroot "github.com/sigstore/sigstore-go/pkg/root"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelstorage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// userAgent carries the node's own name, not the engine's.
const userAgent = "onprem-ai-inference-node"

// The read bounds, per the library's two call sites: metadata objects
// are read with the 1 MiB default (client.py:157), and the Sigstore bundle
// over the checksum inventory with 16 MiB (async_client.py:413-414,
// snapshot.py:171-172).
const (
	defaultMetadataMaximum = 1024 * 1024
	sigstoreBundleMaximum  = 16 * 1024 * 1024
)

// Options configures the client, mirroring the pieces of the library's
// AsyncModelClient construction the node consumes.
type Options struct {
	// HTTPClient performs the direct reads of small metadata objects
	// through their short-lived signed URLs. Nil means the client builds
	// its own with NewHTTPClient and closes it in Close.
	HTTPClient *http.Client
	// HTTPTimeout bounds each direct metadata read; the library
	// transport's own per-read timeout. Ignored when HTTPClient is set.
	HTTPTimeout time.Duration
	// OutboundProxy is the node's forward proxy the client built here reads
	// through; ignored when HTTPClient is set.
	OutboundProxy *outboundproxy.Proxy
	// The verification policy from the desired state's model-storage spec.
	VerifyChecksums  bool
	VerifySignatures bool
	SigstoreIdentity string
	SigstoreIssuer   string
	// TrustedMaterial verifies Sigstore bundles. Nil means the OnPrem AI
	// trusted root the release carries (OnpremAITrustedRoot); tests inject
	// sigstore-go's root.TrustedMaterial built from their own test
	// certificate authority.
	TrustedMaterial sigstoreroot.TrustedMaterial
}

// Client is the OnPrem AI model-storage provider client: the four seams the
// download manager consumes, over the node's model-storage channel.
type Client struct {
	channel          *modelstorage.Channel
	httpClient       *http.Client
	ownsHTTPClient   bool
	verifyChecksums  bool
	verifySignatures bool
	sigstoreIdentity string
	sigstoreIssuer   string
	trustedMaterial  sigstoreroot.TrustedMaterial
}

// NewClient builds the provider client, refusing an inconsistent
// verification policy: verifying signatures requires the signer identity
// from the model catalog's signing policy. The issuer is optional; a
// certificate from our own certificate authority carries none.
func NewClient(channel *modelstorage.Channel, options Options) (*Client, error) {
	if channel == nil {
		return nil, errors.New("the model-storage channel is required; the provider client has no other transport")
	}
	if options.VerifySignatures && strings.TrimSpace(options.SigstoreIdentity) == "" {
		return nil, errors.New(
			"sigstore_identity is required unless signature verification is disabled")
	}
	trustedMaterial := options.TrustedMaterial
	if trustedMaterial == nil {
		builtIn, err := OnpremAITrustedRoot()
		if err != nil {
			return nil, err
		}
		trustedMaterial = builtIn
	}
	httpClient := options.HTTPClient
	ownsHTTPClient := false
	if httpClient == nil {
		httpClient = NewHTTPClient(options.HTTPTimeout, options.OutboundProxy)
		ownsHTTPClient = true
	}
	return &Client{
		channel:          channel,
		httpClient:       httpClient,
		ownsHTTPClient:   ownsHTTPClient,
		verifyChecksums:  options.VerifyChecksums,
		verifySignatures: options.VerifySignatures,
		sigstoreIdentity: options.SigstoreIdentity,
		sigstoreIssuer:   options.SigstoreIssuer,
		trustedMaterial:  trustedMaterial,
	}, nil
}

// Close releases what the client owns: the download queue's Close
// stops the workers first and then closes this client.
func (c *Client) Close() {
	if c.ownsHTTPClient {
		c.httpClient.CloseIdleConnections()
	}
}

// NewHTTPClient builds the HTTP client for direct reads: redirects are
// not followed — a signed URL names one origin — every request carries the
// node's User-Agent, and a read that sees no data for the timeout fails;
// the per-read stall timeout is what this shape expresses and Go's
// whole-request http.Client.Timeout cannot, without aborting legitimately
// slow chunks. The download manager's ranged chunk
// downloads use the same client shape.
//
// proxy is the node's forward proxy: a signed URL whose host it applies to
// is read through it (nil for none).
func NewHTTPClient(timeout time.Duration, proxy *outboundproxy.Proxy) *http.Client {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	transport := &userAgentTransport{roundTripper: productionTransport(timeout, proxy)}
	return &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &stallWatchTransport{roundTripper: transport, stallAfter: timeout},
	}
}

// productionTransport is the standard production transport with the
// connection-phase timeouts a single per-read timeout covers.
func productionTransport(timeout time.Duration, proxy *outboundproxy.Proxy) http.RoundTripper {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialContext = (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext
	proxy.ConfigureTransport(base)
	base.ResponseHeaderTimeout = timeout
	base.TLSHandshakeTimeout = timeout
	base.IdleConnTimeout = 90 * time.Second
	base.ExpectContinueTimeout = time.Second
	return base
}

// stallWatchTransport fails a response body whose reads see no data for
// stallAfter, by closing the body so the blocked read returns; a failure
// here is a transport failure, which the download engine classifies as
// retryable and backs off — the same recovery a per-read
// timeout produces.
type stallWatchTransport struct {
	roundTripper http.RoundTripper
	stallAfter   time.Duration
}

func (t *stallWatchTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.roundTripper.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = newStallWatchBody(response.Body, t.stallAfter)
	return response, nil
}

// ProxyFor answers the proxy a request goes through, from the transport
// this one wraps, for the evidence of a failed download.
func (t *stallWatchTransport) ProxyFor(request *http.Request) (*url.URL, bool, error) {
	return modelweights.ProxyForTransport(t.roundTripper, request)
}

// newStallWatchBody wraps one body with the stall watchdog.
func newStallWatchBody(body io.ReadCloser, window time.Duration) io.ReadCloser {
	wrapped := &stallWatchBody{body: body, window: window}
	wrapped.timer = time.AfterFunc(window, func() {
		// Closing the body unblocks a stalled read with an error; the
		// closer below makes a late fire harmless.
		_ = body.Close()
	})
	return wrapped
}

type stallWatchBody struct {
	body   io.ReadCloser
	window time.Duration
	timer  *time.Timer
	once   sync.Once
}

func (b *stallWatchBody) Read(buffer []byte) (int, error) {
	read, err := b.body.Read(buffer)
	if err == nil && read > 0 {
		// Progress: the watchdog waits a fresh window.
		b.timer.Reset(b.window)
	}
	return read, err
}

func (b *stallWatchBody) Close() error {
	b.once.Do(func() { b.timer.Stop() })
	return b.body.Close()
}

// userAgentTransport stamps the node's User-Agent on every request.
type userAgentTransport struct {
	roundTripper http.RoundTripper
}

func (t *userAgentTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport := t.roundTripper
	if transport == nil {
		transport = http.DefaultTransport
	}
	if request.Header.Get("User-Agent") == "" {
		request = request.Clone(request.Context())
		request.Header.Set("User-Agent", userAgent)
	}
	return transport.RoundTrip(request)
}

// ProxyFor answers the proxy a request goes through, from the transport
// this one wraps, for the evidence of a failed download.
func (t *userAgentTransport) ProxyFor(request *http.Request) (*url.URL, bool, error) {
	return modelweights.ProxyForTransport(t.roundTripper, request)
}

// FetchSnapshot resolves one model directory's immutable inventory: the
// prefix walk, the checksum inventory, the
// Sigstore-bundle verification over that inventory, and the per-file access
// grants — the library's snapshot_model (snapshot.py:88-205) over this
// client's transport closures and verification policy.
//
// A non-empty files selects those paths of the directory only.
func (c *Client) FetchSnapshot(ctx context.Context, repository string, selection *providers.Selection) (*modelweights.SnapshotData, error) {
	directory, err := validateRepository(repository)
	if err != nil {
		return nil, err
	}
	if selection != nil {
		for _, file := range selection.Files {
			if _, err := validateRelativeFilePath(file); err != nil {
				return nil, err
			}
		}
	}
	return modelweights.SnapshotModel(
		ctx,
		c.listAll,
		c.ReadSmall,
		c.FetchAccess,
		directory,
		selection,
		c.verifyChecksums,
		c.verifySignatures,
		&c.sigstoreIdentity,
		&c.sigstoreIssuer,
		c.VerifySigstoreBundle,
	)
}

// listAll is one complete listing: the control plane follows pagination, so
// one request answers it. An empty
// prefix means the model root and is not itself validated.
func (c *Client) listAll(ctx context.Context, dirName, prefix string) (*modelweights.ListAllResult, error) {
	normalizedPrefix := ""
	if prefix != "" {
		var err error
		normalizedPrefix, err = validateRelativePathPrefix(prefix)
		if err != nil {
			return nil, err
		}
	}
	fileList, err := c.channel.ListFiles(ctx, dirName, normalizedPrefix)
	if err != nil {
		return nil, classifyChannelError(err)
	}
	result := &modelweights.ListAllResult{}
	for _, object := range fileList.GetObjects() {
		result.Objects = append(result.Objects, modelweights.ListedObject{
			RelativePath: object.GetRelativePath(),
			Size:         int64(object.GetSizeBytes()), //nolint:gosec // a byte size from the control plane's model-storage contract; no object storage approaches int64 bytes, so the conversion is lossless
		})
	}
	result.Prefixes = append(result.Prefixes, fileList.GetPrefixes()...)
	return result, nil
}

// FetchAccess resolves one object's short-lived signed access grant, with
// full response validation: a grant that disagrees with the request, or is
// missing its url, source id, or expiry, names every problem it has.
func (c *Client) FetchAccess(ctx context.Context, repository, objectPath string) (*modelweights.AccessGrant, error) {
	directory, err := validateRepository(repository)
	if err != nil {
		return nil, err
	}
	path, err := validateRelativeFilePath(objectPath)
	if err != nil {
		return nil, err
	}
	access, err := c.channel.Access(ctx, directory, path)
	if err != nil {
		return nil, classifyChannelError(err)
	}
	var problems []string
	if access.GetRelativePath() != path {
		problems = append(problems, fmt.Sprintf(
			"relative_path %q does not match the requested %q", access.GetRelativePath(), path))
	}
	if access.GetUrl() == "" {
		problems = append(problems, "url is empty")
	}
	if access.GetSourceId() == "" {
		problems = append(problems, "source_id is empty")
	}
	if access.GetExpiresAt() == nil {
		problems = append(problems, "expires_at is missing")
	}
	if len(problems) > 0 {
		return nil, &providerError{Message: fmt.Sprintf(
			"the control plane returned invalid model storage access for %q in %q: %s",
			path, directory, strings.Join(problems, "; "))}
	}
	return &modelweights.AccessGrant{
		URL:             access.GetUrl(),
		SourceID:        access.GetSourceId(),
		Size:            int64(access.GetSizeBytes()), //nolint:gosec // a byte size from the control plane's model-storage contract; no object storage approaches int64 bytes, so the conversion is lossless
		SHA256:          checksumOf(access.GetChecksums(), "sha256"),
		RequiredHeaders: access.GetRequiredHeaders(),
	}, nil
}

func checksumOf(checksums map[string]string, name string) *string {
	if value, ok := checksums[name]; ok && value != "" {
		return &value
	}
	return nil
}

// ReadSmall reads one bounded metadata object through its short-lived
// signed URL: the size is bounded before the
// request, the origin must be HTTPS (HTTP only for loopback tests), the
// response's own error detail is preserved, and the exact size is checked
// afterwards. No error text ever carries the URL.
func (c *Client) ReadSmall(ctx context.Context, repository, relativePath string) ([]byte, error) {
	directory, err := validateRepository(repository)
	if err != nil {
		return nil, err
	}
	path, err := validateRelativeFilePath(relativePath)
	if err != nil {
		return nil, err
	}
	maximum := defaultMetadataMaximum
	if path == "SHA256SUMS.sigstore.json" {
		maximum = sigstoreBundleMaximum
	}
	access, err := c.FetchAccess(ctx, directory, path)
	if err != nil {
		return nil, err
	}
	if access.Size > int64(maximum) {
		return nil, &providerError{Message: fmt.Sprintf(
			"model metadata file %q in %q is too large: %d bytes exceeds the %d byte limit",
			path, directory, access.Size, maximum)}
	}
	if err := validateHTTPSOrigin(access.URL); err != nil {
		return nil, &providerError{Message: fmt.Sprintf(
			"download URL for %q in %q must use an HTTPS origin", path, directory)}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, access.URL, nil)
	if err != nil {
		return nil, &transientError{Message: modelweights.RedactErrorDetail(err.Error(), 1000)}
	}
	for name, value := range access.RequiredHeaders {
		request.Header.Set(name, value)
	}
	requestEvidence := modelweights.RequestEvidence(c.httpClient, request)
	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, modelweights.WithFailureEvidence(&transientError{Message: fmt.Sprintf(
			"cannot read model metadata %q in %q: %s",
			path, directory, modelweights.RedactErrorDetail(err.Error(), 1000))}, requestEvidence)
	}
	// Nothing actionable remains on the error paths below: the body is
	// drained or abandoned with the transfer already failed, and a close
	// failure adds nothing an operator can act on.
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= http.StatusBadRequest {
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 8192))
		message := fmt.Sprintf("storage returned HTTP %d for model metadata %q in %q",
			response.StatusCode, path, directory)
		if detail := modelweights.ExtractHTTPErrorDetail(body, 1000); detail != "" {
			message = fmt.Sprintf("%s: %s", message, detail)
		}
		requestEvidence[knownerrors.DownloadHTTPResponse] = modelweights.HTTPResponseEvidence(response.Status, body)
		if readErr != nil {
			requestEvidence[knownerrors.DownloadHTTPResponse] += fmt.Sprintf(" (the body could not be read to its end: %v)", readErr)
		}
		return nil, modelweights.WithFailureEvidence(&transientError{Message: message}, requestEvidence)
	}
	body := &bytes.Buffer{}
	if _, err := io.Copy(body, io.LimitReader(response.Body, int64(maximum)+1)); err != nil {
		return nil, modelweights.WithFailureEvidence(&transientError{Message: fmt.Sprintf(
			"cannot read model metadata %q in %q: %s",
			path, directory, modelweights.RedactErrorDetail(err.Error(), 1000))}, requestEvidence)
	}
	if body.Len() > maximum {
		return nil, &providerError{Message: fmt.Sprintf(
			"invalid model metadata size for %q in %q: storage sent more than the %d byte limit",
			path, directory, maximum)}
	}
	if int64(body.Len()) != access.Size {
		return nil, &providerError{Message: fmt.Sprintf(
			"invalid model metadata size for %q in %q: expected %d bytes but received %d",
			path, directory, access.Size, body.Len())}
	}
	return body.Bytes(), nil
}

// validateHTTPSOrigin is the library's origin rule (client.py:163-172):
// HTTPS, except HTTP for loopback tests; a URL with credentials never
// qualifies.
func validateHTTPSOrigin(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("download URL must use an HTTPS origin")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("download URL must use an HTTPS origin")
	}
	if parsed.Host == "" || parsed.User != nil {
		return errors.New("download URL must use an HTTPS origin")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	hostname := strings.Trim(parsed.Hostname(), "[]")
	if hostname != "127.0.0.1" && hostname != "::1" && hostname != "localhost" {
		return errors.New("download URL must use an HTTPS origin")
	}
	return nil
}

// validateRepository checks one repository name in OnPrem AI model storage:
// its published name, one safe path component (<org>--<model>[--<variant>]),
// refused when it could hide or escape anything.
func validateRepository(value string) (string, error) {
	refuse := func(reason string) (string, error) {
		return "", &providerError{Message: fmt.Sprintf(
			"invalid repository name %q in OnPrem AI model storage: %s", value, reason)}
	}
	if value == "" || value != strings.TrimSpace(value) {
		return refuse("it must not be empty, and must not have leading or trailing spaces")
	}
	if value == "." || value == ".." || strings.HasPrefix(value, ".") ||
		strings.ContainsAny(value, "/\\") ||
		strings.ContainsFunc(value, func(r rune) bool { return r < 32 || r == 127 }) {
		return refuse("it must be one name without '/', '\\', control characters, or a leading '.', for example onprem-ai--olmOCR-bench--pages-200dpi")
	}
	return value, nil
}

// validateRelativeFilePath checks a path inside a repository: one
// path that must identify a file.
func validateRelativeFilePath(value string) (string, error) {
	normalized, err := validateRelativePath(value, false)
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(value, "/") {
		return "", &providerError{Message: "model path must identify a file"}
	}
	return normalized, nil
}

// validateRelativePathPrefix mirrors the prefix variant (client.py:105-121,
// prefix=True), which the listing walk uses.
func validateRelativePathPrefix(value string) (string, error) {
	return validateRelativePath(value, true)
}

func validateRelativePath(value string, prefix bool) (string, error) {
	invalid := func() error { return &providerError{Message: "invalid model-relative path"} }
	if value == "" || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "\\") ||
		strings.Contains(value, "\\") ||
		strings.ContainsFunc(value, func(r rune) bool { return r < 32 || r == 127 }) {
		return "", invalid()
	}
	normalized := value
	if prefix {
		normalized = strings.TrimSuffix(value, "/")
	}
	for _, segment := range strings.Split(normalized, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", invalid()
		}
	}
	if prefix {
		return normalized + "/", nil
	}
	return normalized, nil
}

// classifyChannelError maps a model-storage channel failure onto the
// provider's retry classification: the control plane's own
// refusal keeps the retryability it declared, and every operational
// failure of the channel itself — not connected, send failed, no answer in
// time — is temporary, so the download engine backs off and retries
// instead of failing the job.
func classifyChannelError(err error) error {
	var refusal *modelstorage.RefusalError
	if errors.As(err, &refusal) {
		if refusal.Retryable {
			return &transientError{Message: modelweights.RedactErrorDetail(refusal.Error(), 1000)}
		}
		return &providerError{Message: modelweights.RedactErrorDetail(refusal.Error(), 1000)}
	}
	return &transientError{Message: modelweights.RedactErrorDetail(err.Error(), 1000)}
}

// transientError mirrors TransientModelDownloadError (client.py:23-24): a
// temporary network or service failure the download engine retries.
type transientError struct {
	Message string
}

func (e *transientError) Error() string { return e.Message }

// Retryable classifies the failure for the download manager's retry policy.
func (e *transientError) Retryable() bool { return true }

// providerError mirrors ModelDownloadError (client.py:19-21): a safe,
// permanent, operator-facing refusal.
type providerError struct {
	Message string
}

func (e *providerError) Error() string { return e.Message }

// Retryable classifies the failure for the download manager's retry policy.
func (e *providerError) Retryable() bool { return false }

// redactForReport is the redaction used on text that reaches an operator:
// the node's own engine (internal/redaction), retaining every non-secret
// detail.
func redactForReport(text string) string {
	return redaction.RedactSensitiveText(text, redaction.DefaultTextLimit)
}
