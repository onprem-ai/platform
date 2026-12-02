// Package huggingface is the Hugging Face source of the model weight
// downloader: the snapshot of one repository at a pinned commit, and the
// short-lived access grant for one of its files. The download itself is the
// downloader's own durable, chunked, resumable pull; this package only
// answers what the files are and where their bytes are.
//
// The snapshot is the repository's recursive file list at the pinned commit
// (GET /api/models/<repository>/tree/<revision>?recursive=true, following
// the Link header's next pages), narrowed by the desired state's selection.
// Large files are stored in Hugging Face's LFS or Xet storage and carry
// their size and SHA-256 in that listing. A small file carries only its git
// blob id, so the snapshot reads it (it is bounded in size), checks it
// against that id, and computes its SHA-256. Every file of the snapshot
// therefore has the SHA-256 the download verifies.
//
// A file's bytes are reached through GET /<repository>/resolve/<revision>/<path>,
// which answers with a redirect to a signed location on Hugging Face's
// content delivery network (or, for a small file, to a cached copy on
// huggingface.co itself). The redirect is read, not followed: its location
// is the access grant's URL, refreshed by the downloader when it expires.
//
// A repository its owner renamed answers its old name with a redirect to
// the same request under the new name, on the same host. The client follows
// exactly that redirect, once per request: for the tree listing and for a
// resolve request, when the location is the same request (the same commit,
// the same file) for another repository. The rest of the snapshot and every
// access grant then use the new name, while the download keeps the source
// and the model weights cache key the desired state names: the bytes at the
// pinned commit are the same. Every rename followed is logged with the next
// step for the operator (change the repository in the deploy profile). Any
// other redirect of these requests (to another host, to another commit, a
// second rename) is refused with the repository the location names and the
// next step.
//
// Errors cross this boundary classified: transientError for failures the
// downloader retries with backoff (a network failure, a 5xx, 429), and
// providerError for permanent refusals an operator must act on (an unknown
// repository or commit, a gated repository, a file the commit does not
// have). Both carry the complete reason and never a signed URL.
package huggingface

import (
	"context"
	"crypto/sha1" //nolint:gosec // git names a blob by its SHA-1; it is checked here as the source's identity of the bytes, and the download is verified by SHA-256
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// DefaultEndpoint is Hugging Face's public hub.
const DefaultEndpoint = "https://huggingface.co"

// smallFileMaximum bounds the bytes the snapshot reads to checksum one file
// stored in git rather than in LFS or Xet storage. Git storage holds the
// small files of a repository (configuration, templates, tokenizer
// settings); a larger one is refused with its size rather than read.
const smallFileMaximum = 16 * 1024 * 1024

// treeErrorDetailMaximum bounds the response detail kept from a refusal.
const treeErrorDetailMaximum = 1000

// Client answers the downloader's two Hugging Face questions over one HTTP
// client, which never follows redirects (the location IS the answer).
type Client struct {
	endpoint   string
	httpClient *http.Client
	logger     *slog.Logger
	// renamesLogged holds the renames an access grant followed and logged
	// (old name to new name), so a download of many files logs each rename
	// once per process rather than once per file.
	renamesLogged sync.Map
}

// NewClient builds the client against the hub at endpoint (DefaultEndpoint
// in production; a test server in tests). httpClient must not follow
// redirects. logger receives the repository renames the client follows; nil
// discards them.
func NewClient(endpoint string, httpClient *http.Client, logger *slog.Logger) (*Client, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && !isLoopback(parsed)) {
		return nil, fmt.Errorf("the Hugging Face endpoint %q must be an https URL", endpoint)
	}
	if httpClient == nil {
		return nil, errors.New("the Hugging Face source requires an HTTP client")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Client{endpoint: strings.TrimSuffix(endpoint, "/"), httpClient: httpClient, logger: logger}, nil
}

// treeEntry is one entry of the repository tree listing.
type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	// OID is the git blob id (SHA-1) of the file's git content: the file
	// itself for a file stored in git, the LFS pointer for one that is not.
	OID string `json:"oid"`
	// LFS is present for a file stored in LFS or Xet storage; its OID is
	// the SHA-256 of the file's content.
	LFS *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

// FetchHuggingFaceSnapshot resolves the snapshot of one source: every file
// the selection names at the pinned commit, each with its SHA-256.
func (c *Client) FetchHuggingFaceSnapshot(ctx context.Context, source modelweights.JobSource) (*modelweights.SnapshotData, error) {
	revision := source.Revision
	entries, repository, err := c.listTree(ctx, source.Repository, revision)
	if err != nil {
		return nil, err
	}
	if repository != source.Repository {
		c.logRename(slog.LevelWarn, source.Repository, repository, revision)
	}
	selected, err := selectFiles(entries, source.Selection)
	if err != nil {
		return nil, &providerError{Message: fmt.Sprintf("Hugging Face repository %s at commit %s: %s", repository, revision, err)}
	}
	files := make([]modelweights.SnapshotFile, 0, len(selected))
	for _, entry := range selected {
		digest, err := c.fileSHA256(ctx, repository, revision, entry)
		if err != nil {
			return nil, err
		}
		files = append(files, modelweights.SnapshotFile{
			ObjectPath:   entry.Path,
			RelativePath: entry.Path,
			Size:         entry.Size,
			SourceID:     revision + ":" + entry.OID,
			SHA256:       &digest,
		})
	}
	return modelweights.NewSnapshot("", files), nil
}

// FetchHuggingFaceAccess resolves where one file's bytes are: the location
// the hub redirects the file's resolve URL to. The grant carries the size
// and SHA-256 the hub states for it, so the downloader notices a source that
// changed under the pinned commit. A renamed repository is followed to its
// new name here as in the snapshot, on every grant, so nothing about the
// rename is stored.
func (c *Client) FetchHuggingFaceAccess(ctx context.Context, source modelweights.JobSource, objectPath string) (*modelweights.AccessGrant, error) {
	repository, revision := source.Repository, source.Revision
	response, err := c.headResolve(ctx, repository, revision, objectPath) //nolint:bodyclose // headResolve closes the HEAD answer's body before it returns
	if err != nil {
		return nil, err
	}
	shape := resolveShape(revision, objectPath)
	if isRedirect(response) && shape.names(response) {
		renamed, err := c.followRename(response, repository, revision, shape, fmt.Sprintf("%s in %s at commit %s", objectPath, repository, revision))
		if err != nil {
			return nil, err
		}
		if _, logged := c.renamesLogged.LoadOrStore(repository+" "+renamed, true); !logged {
			c.logRename(slog.LevelInfo, repository, renamed, revision)
		}
		repository = renamed
		if response, err = c.headResolve(ctx, repository, revision, objectPath); err != nil { //nolint:bodyclose // headResolve closes the HEAD answer's body before it returns
			return nil, err
		}
		if isRedirect(response) && shape.names(response) {
			return nil, renameRefused(fmt.Sprintf("%s in %s at commit %s", objectPath, repository, revision),
				source.Repository, inspectRedirect(response, shape), "a second redirect after the rename from "+source.Repository)
		}
	}
	if failure := c.refusal(response, fmt.Sprintf("%s in %s at commit %s", objectPath, repository, revision), nil); failure != nil {
		return nil, failure
	}
	if commit := response.Header.Get("X-Repo-Commit"); commit != "" && commit != revision {
		return nil, &providerError{Message: fmt.Sprintf(
			"Hugging Face answered %s in %s from commit %s, not the pinned commit %s",
			objectPath, repository, commit, revision)}
	}
	resolveURL := c.resolveURL(repository, revision, objectPath)
	location := response.Header.Get("Location")
	switch {
	case isRedirect(response) && location != "":
		resolved, err := response.Request.URL.Parse(location)
		if err != nil || (resolved.Scheme != "https" && !isLoopback(resolved)) {
			return nil, &providerError{Message: fmt.Sprintf("Hugging Face redirected %s in %s to an invalid location", objectPath, repository)}
		}
		location = resolved.String()
	case response.StatusCode == http.StatusOK:
		location = resolveURL
	default:
		return nil, &providerError{Message: fmt.Sprintf(
			"Hugging Face answered %s in %s with HTTP %d and no location", objectPath, repository, response.StatusCode)}
	}
	size, err := c.fileSize(ctx, response, location, fmt.Sprintf("%s in %s", objectPath, repository))
	if err != nil {
		return nil, err
	}
	grant := &modelweights.AccessGrant{URL: location, Size: size}
	if etag := strings.Trim(response.Header.Get("X-Linked-Etag"), `"`); sha256Pattern.MatchString(etag) {
		grant.SHA256 = &etag
	}
	return grant, nil
}

// headResolve asks the hub where one file's bytes are (HEAD on its resolve
// URL), without following the answer's redirect. The answer's body is
// closed: a HEAD answer's status and headers are all it carries.
func (c *Client) headResolve(ctx context.Context, repository, revision, objectPath string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, c.resolveURL(repository, revision, objectPath), nil)
	if err != nil {
		return nil, &providerError{Message: fmt.Sprintf("could not build the request for %s in %s: %s", objectPath, repository, err)}
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, modelweights.WithFailureEvidence(&transientError{Message: fmt.Sprintf(
			"could not reach Hugging Face for %s in %s: %s",
			objectPath, repository, modelweights.RedactErrorDetail(err.Error(), treeErrorDetailMaximum))},
			modelweights.RequestEvidence(c.httpClient, request))
	}
	// Nothing actionable remains: a HEAD response has no body worth reading.
	_ = response.Body.Close()
	return response, nil
}

// listTree reads the recursive tree listing at the pinned commit, every
// page of it, and returns it with the repository that answered it: the
// repository asked for, or its new name when the hub answered with a
// rename (followed once).
func (c *Client) listTree(ctx context.Context, repository, revision string) ([]treeEntry, string, error) {
	asked := repository
	next := c.endpoint + "/api/models/" + escapeRepository(repository) + "/tree/" + url.PathEscape(revision) +
		"?recursive=true&expand=false"
	shape := treeShape(revision)
	var entries []treeEntry
	for page := 0; next != ""; page++ {
		if page > 1000 {
			return nil, "", &providerError{Message: fmt.Sprintf("the file list of Hugging Face repository %s has more than 1000 pages", repository)}
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, "", &providerError{Message: fmt.Sprintf("could not build the file list request for %s: %s", repository, err)}
		}
		response, err := c.httpClient.Do(request)
		if err != nil {
			return nil, "", modelweights.WithFailureEvidence(&transientError{Message: fmt.Sprintf(
				"could not reach Hugging Face to list repository %s: %s",
				repository, modelweights.RedactErrorDetail(err.Error(), treeErrorDetailMaximum))},
				modelweights.RequestEvidence(c.httpClient, request))
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 64*1024*1024))
		// Nothing actionable remains: the body was read to its bound.
		_ = response.Body.Close()
		described := fmt.Sprintf("the file list of %s at commit %s", repository, revision)
		if isRedirect(response) {
			if repository != asked {
				return nil, "", renameRefused(described, asked, inspectRedirect(response, shape), "a second redirect after the rename from "+asked)
			}
			renamed, err := c.followRename(response, repository, revision, shape, described)
			if err != nil {
				return nil, "", err
			}
			repository = renamed
			next = inspectRedirect(response, shape).location.String()
			continue
		}
		if failure := c.refusal(response, fmt.Sprintf("repository %s at commit %s", repository, revision), body); failure != nil {
			return nil, "", failure
		}
		if response.StatusCode != http.StatusOK {
			return nil, "", &providerError{Message: fmt.Sprintf(
				"Hugging Face answered the file list of %s with HTTP %d", repository, response.StatusCode)}
		}
		if readErr != nil {
			return nil, "", &transientError{Message: fmt.Sprintf("could not read the file list of %s: %s", repository, readErr)}
		}
		var pageEntries []treeEntry
		if err := json.Unmarshal(body, &pageEntries); err != nil {
			return nil, "", &providerError{Message: fmt.Sprintf("Hugging Face answered the file list of %s with something that is not a file list: %s", repository, err)}
		}
		entries = append(entries, pageEntries...)
		next, err = nextPage(response, request.URL)
		if err != nil {
			return nil, "", &providerError{Message: fmt.Sprintf("Hugging Face answered the file list of %s with an invalid next page: %s", repository, err)}
		}
	}
	return entries, repository, nil
}

// requestShape is the path of one hub request, as a function of the
// repository it names: the tree listing or a file's resolve URL.
type requestShape struct {
	// prefix and marker enclose the repository in the path.
	prefix, marker string
	// rest is the path after the marker: the revision, and for a resolve
	// URL the file.
	rest string
}

func treeShape(revision string) requestShape {
	return requestShape{prefix: "/api/models/", marker: "/tree/", rest: revision}
}

func resolveShape(revision, objectPath string) requestShape {
	return requestShape{prefix: "/", marker: "/resolve/", rest: revision + "/" + objectPath}
}

// split names the repository and the rest of a path of this shape; ok is
// false for a path of another shape. A Hugging Face repository is named
// "<name>" or "<organization>/<name>", so a path whose repository part has
// more segments (the hub's cached copy of a file, for one) is another shape.
func (s requestShape) split(path string) (repository, rest string, ok bool) {
	after, found := strings.CutPrefix(path, s.prefix)
	if !found {
		return "", "", false
	}
	repository, rest, found = strings.Cut(after, s.marker)
	if !found || repository == "" || strings.Count(repository, "/") > 1 {
		return "", "", false
	}
	return repository, rest, true
}

// names reports whether a redirect's location is a request of this shape
// on the hub that answered: a rename to follow or to refuse. A resolve
// answer's other redirects (to the content network, to the hub's cached
// copy) are the access grant.
func (s requestShape) names(response *http.Response) bool {
	target := inspectRedirect(response, s)
	return target.location != nil && target.sameHost && target.repository != ""
}

// redirectTarget is what a redirect's location says, in the terms of the
// request it answered. Only its repository, its host and its revision ever
// reach a message: the location itself may be a signed URL.
type redirectTarget struct {
	location   *url.URL
	sameHost   bool
	repository string
	// sameRequest is true when the location is the request it answers,
	// under the repository it names: the same revision, file and query.
	sameRequest bool
	revision    string
}

func inspectRedirect(response *http.Response, shape requestShape) redirectTarget {
	location := response.Header.Get("Location")
	if location == "" {
		return redirectTarget{}
	}
	resolved, err := response.Request.URL.Parse(location)
	if err != nil {
		return redirectTarget{}
	}
	asked := response.Request.URL
	target := redirectTarget{location: resolved, sameHost: resolved.Scheme == asked.Scheme && resolved.Host == asked.Host}
	repository, rest, ok := shape.split(resolved.Path)
	if !ok {
		return target
	}
	target.repository = repository
	target.revision, _, _ = strings.Cut(rest, "/")
	target.sameRequest = target.sameHost && rest == shape.rest &&
		resolved.Query().Encode() == asked.Query().Encode()
	return target
}

// followRename returns the new name of repository when the redirect the
// hub answered is a rename: the same request, on the same host, for
// another repository. Any other redirect is refused.
func (c *Client) followRename(response *http.Response, repository, revision string, shape requestShape, described string) (string, error) {
	target := inspectRedirect(response, shape)
	switch {
	case target.location == nil:
		return "", renameRefused(described, repository, target, "a redirect without a usable location")
	case !target.sameHost:
		return "", renameRefused(described, repository, target, "a redirect to another host ("+target.location.Hostname()+")")
	case target.repository == "":
		return "", renameRefused(described, repository, target, "a redirect to a location that names no repository")
	case target.repository == repository:
		return "", renameRefused(described, repository, target, "a redirect back to the same repository")
	case target.revision != revision:
		return "", renameRefused(described, repository, target,
			fmt.Sprintf("a redirect to repository %s at commit %s, not the pinned commit %s", target.repository, target.revision, revision))
	case !target.sameRequest:
		return "", renameRefused(described, repository, target, "a redirect to repository "+target.repository+" for another request")
	}
	return target.repository, nil
}

// renameRefused is the refusal of a redirect the client does not follow:
// the cause, the repository the location names when it names one, and the
// operator's next step. It never carries the location itself.
func renameRefused(described, repository string, target redirectTarget, cause string) error {
	found := "Find the repository's current name on huggingface.co"
	nextStep := "change the repository in the deploy profile to that name"
	if target.repository != "" && target.repository != repository {
		found = "The location names the repository " + target.repository + ": its owner may have renamed or moved " + repository
		nextStep = "change the repository in the deploy profile to " + target.repository + " if it holds the pinned commit"
	}
	return &providerError{Message: fmt.Sprintf(
		"Hugging Face answered %s with a redirect this node does not follow (%s); it follows only a rename to the same commit on the same host. "+
			"%s. Next step: %s, push the catalog, remove this download under Downloads, and request it again",
		described, cause, found, nextStep)}
}

// logRename tells the operator about a rename the client followed: the
// download goes on under the new name, and the deploy profile still names
// the old one.
func (c *Client) logRename(level slog.Level, oldRepository, newRepository, revision string) {
	c.logger.Log(context.Background(), level,
		fmt.Sprintf("Hugging Face renamed the repository %s to %s; this download continues from %s at the same commit. "+
			"Change the repository in the deploy profile to %s", oldRepository, newRepository, newRepository, newRepository),
		"provider", "huggingface", "old_repository", oldRepository, "new_repository", newRepository, "revision", revision)
}

func isRedirect(response *http.Response) bool {
	return response.StatusCode >= 300 && response.StatusCode < 400
}

// fileSHA256 is one file's SHA-256: the LFS object id when the file is in
// LFS or Xet storage, otherwise computed over the file's bytes after they
// are checked against the git blob id.
func (c *Client) fileSHA256(ctx context.Context, repository, revision string, entry treeEntry) (string, error) {
	if entry.LFS != nil {
		if !sha256Pattern.MatchString(entry.LFS.OID) {
			return "", &providerError{Message: fmt.Sprintf("Hugging Face lists %s in %s with an LFS id that is not a SHA-256", entry.Path, repository)}
		}
		return entry.LFS.OID, nil
	}
	if entry.Size > smallFileMaximum {
		return "", &providerError{Message: fmt.Sprintf(
			"%s in %s is %d bytes and stored in git, so Hugging Face publishes no SHA-256 for it; "+
				"files in git storage are read to compute one only up to %d bytes", entry.Path, repository, entry.Size, smallFileMaximum)}
	}
	content, err := c.readFile(ctx, repository, revision, entry.Path, entry.Size)
	if err != nil {
		return "", err
	}
	blob := sha1.New() //nolint:gosec // the git blob id is SHA-1 by definition; see the import
	blob.Write([]byte("blob " + strconv.Itoa(len(content)) + "\x00"))
	blob.Write(content)
	if hex.EncodeToString(blob.Sum(nil)) != entry.OID {
		return "", &transientError{Message: fmt.Sprintf(
			"the bytes Hugging Face served for %s in %s do not match its git blob id %s", entry.Path, repository, entry.OID)}
	}
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:]), nil
}

// readFile reads one small file at the pinned commit, following the hub's
// redirects to its cached copy.
func (c *Client) readFile(ctx context.Context, repository, revision, filePath string, size int64) ([]byte, error) {
	target := c.resolveURL(repository, revision, filePath)
	described := fmt.Sprintf("%s in %s at commit %s", filePath, repository, revision)
	for hop := 0; hop < 5; hop++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, &providerError{Message: fmt.Sprintf("could not build the request for %s: %s", described, err)}
		}
		response, err := c.httpClient.Do(request)
		if err != nil {
			return nil, modelweights.WithFailureEvidence(&transientError{Message: fmt.Sprintf(
				"could not reach Hugging Face for %s: %s", described, modelweights.RedactErrorDetail(err.Error(), treeErrorDetailMaximum))},
				modelweights.RequestEvidence(c.httpClient, request))
		}
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			location := response.Header.Get("Location")
			// Nothing actionable remains: a redirect's body is not read.
			_ = response.Body.Close()
			next, err := response.Request.URL.Parse(location)
			if location == "" || err != nil {
				return nil, &providerError{Message: fmt.Sprintf("Hugging Face redirected %s to an invalid location", described)}
			}
			if next.Scheme != "https" && !isLoopback(next) {
				return nil, &providerError{Message: fmt.Sprintf("Hugging Face redirected %s to a location that is not https", described)}
			}
			target = next.String()
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, smallFileMaximum+1))
		// Nothing actionable remains: the body was read to its bound.
		_ = response.Body.Close()
		if failure := c.refusal(response, described, body); failure != nil {
			return nil, failure
		}
		if response.StatusCode != http.StatusOK {
			return nil, &providerError{Message: fmt.Sprintf("Hugging Face answered %s with HTTP %d", described, response.StatusCode)}
		}
		if readErr != nil {
			return nil, &transientError{Message: fmt.Sprintf("could not read %s: %s", described, modelweights.RedactErrorDetail(readErr.Error(), treeErrorDetailMaximum))}
		}
		if int64(len(body)) != size {
			return nil, &transientError{Message: fmt.Sprintf("Hugging Face served %d bytes for %s, its file list says %d", len(body), described, size)}
		}
		return body, nil
	}
	return nil, &providerError{Message: fmt.Sprintf("Hugging Face redirected %s more than 5 times", described)}
}

func (c *Client) resolveURL(repository, revision, filePath string) string {
	return c.endpoint + "/" + escapeRepository(repository) + "/resolve/" + url.PathEscape(revision) + "/" + escapePath(filePath)
}

// refusal is classifyStatus with the refusal's evidence for the download's
// error report: where the request went, the status and body the hub
// answered, and the proxy the request took.
func (c *Client) refusal(response *http.Response, described string, body []byte) error {
	failure := classifyStatus(response, described, body)
	if failure == nil {
		return nil
	}
	evidence := modelweights.RequestEvidence(c.httpClient, response.Request)
	evidence[knownerrors.DownloadHTTPResponse] = modelweights.HTTPResponseEvidence(response.Status, body)
	return modelweights.WithFailureEvidence(failure, evidence)
}

// classifyStatus turns a refusal into the error the downloader acts on, or
// nil for a response that is not a refusal. 401 and 403 from the hub mean
// the repository is gated or private (this node sends no token), 404 an
// unknown repository, commit or file; 408, 429 and 5xx are temporary.
func classifyStatus(response *http.Response, described string, body []byte) error {
	status := response.StatusCode
	if status < 400 {
		return nil
	}
	detail := modelweights.ExtractHTTPErrorDetail(body, treeErrorDetailMaximum)
	if detail == "" {
		detail = response.Header.Get("X-Error-Message")
	}
	suffix := ""
	if detail != "" {
		suffix = " (" + modelweights.RedactErrorDetail(detail, treeErrorDetailMaximum) + ")"
	}
	switch {
	case status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500:
		return &transientError{Message: fmt.Sprintf(
			"Hugging Face is temporarily refusing %s: HTTP %d%s; the download retries on its own", described, status, suffix)}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &providerError{Message: fmt.Sprintf(
			"Hugging Face refused %s: HTTP %d%s. The repository is gated or private, or does not exist; "+
				"this node downloads public repositories only. Choose a public repository, or publish the model "+
				"to OnPrem AI model storage", described, status, suffix)}
	case status == http.StatusNotFound:
		return &providerError{Message: fmt.Sprintf(
			"Hugging Face has no %s: HTTP 404%s. Check the repository, the pinned commit and the file names in the deploy profile",
			described, suffix)}
	default:
		return &providerError{Message: fmt.Sprintf("Hugging Face refused %s: HTTP %d%s", described, status, suffix)}
	}
}

// fileSize is the file's size as the hub states it: X-Linked-Size on the
// resolve answer for a file in LFS or Xet storage. A file stored in git has
// none there (the redirect's own length is the redirect's body), so its
// size is the length the location it redirects to states.
func (c *Client) fileSize(ctx context.Context, resolveAnswer *http.Response, location, described string) (int64, error) {
	if value := resolveAnswer.Header.Get("X-Linked-Size"); value != "" {
		return parseByteCount(value, described)
	}
	if resolveAnswer.StatusCode == http.StatusOK {
		return parseByteCount(resolveAnswer.Header.Get("Content-Length"), described)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, location, nil)
	if err != nil {
		return 0, &providerError{Message: fmt.Sprintf("could not build the request for %s: %s", described, err)}
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return 0, modelweights.WithFailureEvidence(&transientError{Message: fmt.Sprintf(
			"could not reach Hugging Face for %s: %s", described, modelweights.RedactErrorDetail(err.Error(), treeErrorDetailMaximum))},
			modelweights.RequestEvidence(c.httpClient, request))
	}
	// Nothing actionable remains: a HEAD response has no body worth reading.
	_ = response.Body.Close()
	if failure := c.refusal(response, described, nil); failure != nil {
		return 0, failure
	}
	if response.StatusCode != http.StatusOK {
		return 0, &providerError{Message: fmt.Sprintf(
			"Hugging Face answered the location of %s with HTTP %d instead of the file", described, response.StatusCode)}
	}
	return parseByteCount(response.Header.Get("Content-Length"), described)
}

func parseByteCount(value, described string) (int64, error) {
	size, err := strconv.ParseInt(value, 10, 64)
	if err != nil || size < 0 {
		return 0, &providerError{Message: fmt.Sprintf("Hugging Face stated the size of %s as %q, which is not a byte count", described, value)}
	}
	return size, nil
}

var (
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	linkNext      = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)
)

// nextPage is the Link header's next page, resolved against the request.
func nextPage(response *http.Response, base *url.URL) (string, error) {
	match := linkNext.FindStringSubmatch(response.Header.Get("Link"))
	if match == nil {
		return "", nil
	}
	next, err := base.Parse(match[1])
	if err != nil {
		return "", err
	}
	if next.Host != base.Host || next.Scheme != base.Scheme {
		return "", fmt.Errorf("the next page %s is on another host", next.Redacted())
	}
	return next.String(), nil
}

// selectFiles narrows the tree to the desired selection: exactly the listed
// files (none for an empty list), or without a selection every file of the
// repository except dotfiles (the git attributes file and other dotfiles are
// never model files).
func selectFiles(entries []treeEntry, selection *providers.Selection) ([]treeEntry, error) {
	byPath := map[string]treeEntry{}
	for _, entry := range entries {
		if entry.Type != "file" {
			continue
		}
		if entry.LFS != nil {
			entry.Size = entry.LFS.Size
		}
		byPath[entry.Path] = entry
	}
	selected := []treeEntry{}
	if selection != nil {
		for _, name := range selection.Files {
			entry, ok := byPath[name]
			if !ok {
				return nil, fmt.Errorf("the commit has no file %s", name)
			}
			selected = append(selected, entry)
		}
		return selected, nil
	}
	for full, entry := range byPath {
		if hiddenComponent(full) {
			continue
		}
		selected = append(selected, entry)
	}
	if len(selected) == 0 {
		return nil, errors.New("the repository holds no files at this commit")
	}
	return selected, nil
}

func hiddenComponent(relative string) bool {
	for _, component := range strings.Split(relative, "/") {
		if strings.HasPrefix(component, ".") {
			return true
		}
	}
	return false
}

// escapeRepository escapes "<organization>/<repository>" segment by segment.
func escapeRepository(repository string) string { return escapePath(repository) }

func escapePath(value string) string {
	segments := strings.Split(value, "/")
	for index, segment := range segments {
		segments[index] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

func isLoopback(parsed *url.URL) bool {
	if parsed.Scheme != "http" {
		return false
	}
	host := strings.Trim(parsed.Hostname(), "[]")
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// transientError is a failure the downloader retries with backoff.
type transientError struct {
	Message string
}

func (e *transientError) Error() string { return e.Message }

// Retryable classifies the failure for the downloader's retry policy.
func (e *transientError) Retryable() bool { return true }

// providerError is a permanent refusal an operator acts on.
type providerError struct {
	Message string
}

func (e *providerError) Error() string { return e.Message }

// Retryable classifies the failure for the downloader's retry policy.
func (e *providerError) Retryable() bool { return false }
