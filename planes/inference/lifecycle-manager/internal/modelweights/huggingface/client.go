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
// A gated or private repository is read with the Hugging Face access token
// an administrator stores on the control plane, which the desired state
// carries to this node. The client reads the token at every request, so a
// token that was changed or cleared counts from the next request on, and
// sends it as "Authorization: Bearer <token>" to the hub and to no other
// host (see accessTokenFor): never to the content delivery network or the
// storage a hub redirect points to, whose signed locations need none.
// Without a token every request is sent as it is to a public repository.
// The token never enters a message, a log line, evidence or the download's
// stored state.
//
// Errors cross this boundary classified: transientError for failures the
// downloader retries with backoff (a network failure, a 5xx, 429), and
// providerError for permanent refusals an operator must act on (an unknown
// repository or commit, a gated or private repository the token does not
// open, a file the commit does not have). Both carry the complete reason
// and never a signed URL or the access token.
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
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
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

// accessRefusalDetailMaximum bounds the response detail inside the message
// of a 401 or 403, so the message with its steps stays within an operator
// message's 1000 characters. The refusal's evidence keeps the longer body.
const accessRefusalDetailMaximum = 160

// settingLocation is where an administrator stores the Hugging Face access
// token on the control plane.
const settingLocation = "Configuration → Providers → Hugging Face → Access token"

// retryDownloadStep is the last step of every access refusal.
const retryDownloadStep = "Retry the download under Downloads."

// Client answers the downloader's two Hugging Face questions over one HTTP
// client, which never follows redirects (the location IS the answer).
type Client struct {
	endpoint string
	// hub is the endpoint, parsed: the one scheme and host the access token
	// is sent to.
	hub        *url.URL
	httpClient *http.Client
	logger     *slog.Logger
	// accessToken answers the Hugging Face access token of the desired
	// state in force at the moment it is called, empty for none. Nil sends
	// no token.
	accessToken func() string
	// renamesLogged holds the renames an access grant followed and logged
	// (old name to new name), so a download of many files logs each rename
	// once per process rather than once per file.
	renamesLogged sync.Map
}

// NewClient builds the client against the hub at endpoint (DefaultEndpoint
// in production; a test server in tests). httpClient must not follow
// redirects. logger receives the repository renames the client follows; nil
// discards them. accessToken answers the Hugging Face access token to send
// to the hub, empty for none; the client calls it at every request and
// keeps no copy, so it must answer from the desired state in force. Nil
// sends no token.
func NewClient(endpoint string, httpClient *http.Client, logger *slog.Logger, accessToken func() string) (*Client, error) {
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
	return &Client{
		endpoint: strings.TrimSuffix(endpoint, "/"), hub: parsed,
		httpClient: httpClient, logger: logger, accessToken: accessToken,
	}, nil
}

// newRequest builds one request of this client, with the access token when
// the request goes to the hub (accessTokenFor). Every request the client
// sends is built here, so no request can carry the token past that rule.
func (c *Client) newRequest(ctx context.Context, method, target, described string) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, &providerError{Message: fmt.Sprintf("could not build the request for %s: %s",
			described, modelweights.RedactErrorDetail(err.Error(), treeErrorDetailMaximum))}
	}
	token, err := c.accessTokenFor(request.URL, described)
	if err != nil {
		return nil, err
	}
	if token != "" {
		request.Header.Set(authorizationHeader, authorizationScheme+token)
	}
	return request, nil
}

// isHub reports whether a location is on the hub itself: the endpoint's
// scheme and host, port included.
func (c *Client) isHub(location *url.URL) bool {
	return location != nil && location.Scheme == c.hub.Scheme && strings.EqualFold(location.Host, c.hub.Host)
}

// accessTokenFor is the host rule of the access token, in one place: the
// token a request to target carries, empty for none. Only a request to the
// hub itself (isHub) carries the token in force. A location on any other
// host (the content delivery network, Xet or LFS storage, anything a
// redirect names) gets none: its signed URL is its own authorization, and
// the token is the administrator's credential for Hugging Face alone.
func (c *Client) accessTokenFor(target *url.URL, described string) (string, error) {
	if !c.isHub(target) {
		return "", nil
	}
	return c.currentAccessToken(described)
}

const (
	authorizationHeader = "Authorization"
	authorizationScheme = "Bearer "
)

// currentAccessToken reads the access token now. A token that cannot be a
// header value (a space, a line break, a character outside printable
// ASCII) is refused here with the next step: sent as it is, the request
// would fail before it left this node and read as an unreachable hub.
func (c *Client) currentAccessToken(described string) (string, error) {
	if c.accessToken == nil {
		return "", nil
	}
	token := strings.TrimSpace(c.accessToken())
	for _, character := range token {
		if character < '!' || character > '~' {
			return "", &operatorRefusal{Message: operatormessage.Message{
				What: fmt.Sprintf("Hugging Face was not asked for %s.", described),
				Cause: []string{"The Hugging Face access token from the control plane holds a space, a line break " +
					"or another character that no access token has, so it cannot be sent."},
				Fix: []string{
					"On the control plane, enter the token again under " + settingLocation + ".",
					retryDownloadStep,
				},
			}.String()}
		}
	}
	return token, nil
}

// sentAccessToken is the access token a request carried, empty for none.
func sentAccessToken(request *http.Request) string {
	if request == nil {
		return ""
	}
	token, found := strings.CutPrefix(request.Header.Get(authorizationHeader), authorizationScheme)
	if !found {
		return ""
	}
	return token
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
	// A location on the hub itself (a file stored in git, or its cached
	// copy) is read with the access token, as the resolve request was; a
	// location anywhere else carries none (accessTokenFor). The grant lives in
	// this process's memory for one file's download and is never stored. A
	// refusal of it asks for a new grant, which reads the token again.
	grantLocation, err := url.Parse(location)
	if err != nil {
		return nil, &providerError{Message: fmt.Sprintf("Hugging Face redirected %s in %s to an invalid location", objectPath, repository)}
	}
	token, err := c.accessTokenFor(grantLocation, fmt.Sprintf("%s in %s", objectPath, repository))
	if err != nil {
		return nil, err
	}
	grant := &modelweights.AccessGrant{URL: location, Size: size}
	if token != "" {
		grant.RequiredHeaders = map[string]string{authorizationHeader: authorizationScheme + token}
	}
	if etag := strings.Trim(response.Header.Get("X-Linked-Etag"), `"`); sha256Pattern.MatchString(etag) {
		grant.SHA256 = &etag
	}
	return grant, nil
}

// headResolve asks the hub where one file's bytes are (HEAD on its resolve
// URL), without following the answer's redirect. The answer's body is
// closed: a HEAD answer's status and headers are all it carries.
func (c *Client) headResolve(ctx context.Context, repository, revision, objectPath string) (*http.Response, error) {
	request, err := c.newRequest(ctx, http.MethodHead, c.resolveURL(repository, revision, objectPath),
		fmt.Sprintf("%s in %s", objectPath, repository))
	if err != nil {
		return nil, err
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
		request, err := c.newRequest(ctx, http.MethodGet, next, "the file list of "+repository)
		if err != nil {
			return nil, "", err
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
		if hasMaskedFileID(pageEntries) {
			sent := sentAccessToken(request) != ""
			evidence := modelweights.RequestEvidence(c.httpClient, request)
			evidence[knownerrors.DownloadHTTPResponse] = modelweights.HTTPResponseEvidence(response.Status, body)
			return nil, "", modelweights.WithFailureEvidence(
				&operatorRefusal{Message: maskedFileListRefusal(repository, sent)}, evidence)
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
		// Each hop is built anew, so the access token goes with the hops on
		// the hub and with no hop a redirect sends elsewhere (accessTokenFor).
		request, err := c.newRequest(ctx, http.MethodGet, target, described)
		if err != nil {
			return nil, err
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
// answered, and the proxy the request took. The access token the request
// carried is removed from the answer before anything is built from it.
func (c *Client) refusal(response *http.Response, described string, body []byte) error {
	sent := sentAccessToken(response.Request)
	if sent != "" {
		body = []byte(withoutAccessToken(string(body), sent))
	}
	asked := askedOtherHost
	switch {
	case sent != "":
		asked = askedHubWithAccessToken
	case response.Request != nil && c.isHub(response.Request.URL):
		asked = askedHubWithoutAccessToken
	}
	failure := classifyStatus(response, described, body, asked)
	if failure == nil {
		return nil
	}
	evidence := modelweights.RequestEvidence(c.httpClient, response.Request)
	evidence[knownerrors.DownloadHTTPResponse] = modelweights.HTTPResponseEvidence(response.Status, body)
	return modelweights.WithFailureEvidence(failure, evidence)
}

// withoutAccessToken removes the access token a request carried from a
// text of its answer: a server that repeats the credential back must not
// put it into a message or evidence, whatever the token looks like.
func withoutAccessToken(text, token string) string {
	if token == "" {
		return text
	}
	return strings.ReplaceAll(text, token, redaction.Redacted)
}

// requestAuthority is who a refused request asked, and with what: it
// decides the next step a 401 or 403 names.
type requestAuthority int

const (
	// askedHubWithoutAccessToken: the hub, with no access token in force.
	askedHubWithoutAccessToken requestAuthority = iota
	// askedHubWithAccessToken: the hub, with the access token.
	askedHubWithAccessToken
	// askedOtherHost: the location a hub redirect named on another host,
	// which never gets the access token.
	askedOtherHost
)

// classifyStatus turns a refusal into the error the downloader acts on, or
// nil for a response that is not a refusal. 401 and 403 mean the repository
// is gated or private and the request's credential did not open it
// (accessRefusal names the next step for each case), 404 an unknown
// repository, commit or file; 408, 429 and 5xx are temporary.
func classifyStatus(response *http.Response, described string, body []byte, asked requestAuthority) error {
	status := response.StatusCode
	if status < 400 {
		return nil
	}
	detail := modelweights.ExtractHTTPErrorDetail(body, treeErrorDetailMaximum)
	if detail == "" {
		detail = withoutAccessToken(response.Header.Get("X-Error-Message"), sentAccessToken(response.Request))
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
		host := ""
		if response.Request != nil && response.Request.URL != nil {
			host = response.Request.URL.Host
		}
		return &operatorRefusal{Message: accessRefusal(described, status, detail, asked, host)}
	case status == http.StatusNotFound:
		return &providerError{Message: fmt.Sprintf(
			"Hugging Face has no %s: HTTP 404%s. Check the repository, the pinned commit and the file names in the deploy profile",
			described, suffix)}
	default:
		return &providerError{Message: fmt.Sprintf("Hugging Face refused %s: HTTP %d%s", described, status, suffix)}
	}
}

// accessRefusal is the operator message of a 401 or 403, in the message
// layout: what was refused, the status with the answer's bounded detail,
// and the steps for the case at hand. Without an access token the step is
// to store one; with one, the token or its account's access is what to
// correct. It never carries the token.
func accessRefusal(described string, status int, detail string, asked requestAuthority, host string) string {
	answer := fmt.Sprintf("HTTP %d", status)
	if detail != "" {
		answer += " (" + redaction.RedactSensitiveText(
			modelweights.RedactErrorDetail(detail, treeErrorDetailMaximum), accessRefusalDetailMaximum) + ")"
	}
	message := operatormessage.Message{What: fmt.Sprintf("Hugging Face refused %s.", described)}
	switch asked {
	case askedHubWithAccessToken:
		message.Cause = []string{
			answer,
			"The access token from the control plane was sent. The token is wrong or expired, " +
				"or its account has not accepted the terms of this gated repository, or has no access to this private repository.",
		}
		message.Fix = []string{
			"On huggingface.co, sign in with the token's account and accept the repository's terms. " +
				"For a private repository, ask its owner for access.",
			"If the token is wrong or expired: create a new one on huggingface.co and enter it on the control plane under " +
				settingLocation + ".",
			retryDownloadStep,
		}
	case askedHubWithoutAccessToken:
		message.Cause = []string{
			answer,
			"The repository is gated or private, or its name is wrong. This inference node has no Hugging Face access token " +
				"from the control plane.",
		}
		message.Fix = []string{
			"On huggingface.co, sign in and accept the repository's terms. " +
				"For a private repository, use an account that has access.",
			"On huggingface.co, create an access token for that account.",
			"On the control plane, enter the token under " + settingLocation + ".",
			retryDownloadStep,
		}
	default:
		message.Cause = []string{
			answer,
			fmt.Sprintf("The file's storage location on %s refused the request. Hugging Face named that location; "+
				"the Hugging Face access token is never sent to it.", host),
		}
		message.Fix = []string{
			retryDownloadStep,
			"If it is refused again, send the download's error report to support.",
		}
	}
	return message.String()
}

// hasMaskedFileID is true for a file list in which an LFS id is masked: all
// asterisks in place of the SHA-256. The hub lists a gated repository that
// way to a request that has no access to it, with HTTP 200, so the answer is
// a refusal of access and not a file list to download from.
func hasMaskedFileID(entries []treeEntry) bool {
	for _, entry := range entries {
		if entry.LFS != nil && entry.LFS.OID != "" && strings.Trim(entry.LFS.OID, "*") == "" {
			return true
		}
	}
	return false
}

// maskedFileListRefusal is the operator message of a file list with masked
// ids (hasMaskedFileID), in the message layout. sent says whether the
// request carried the access token: without one the step is to store one;
// with one, its account's access to the repository is what to correct. It
// never carries the token.
func maskedFileListRefusal(repository string, sent bool) string {
	message := operatormessage.Message{What: fmt.Sprintf("Hugging Face gives no access to the gated repository %s.", repository)}
	if sent {
		message.Cause = []string{
			"Hugging Face listed the files without their checksums, as it does for a gated repository without access.",
			"The access token from the control plane was sent. Its account has not accepted the terms of this repository, " +
				"or the token may not read gated repositories.",
		}
		message.Fix = []string{
			"On huggingface.co, sign in with the token's account and accept the repository's terms.",
			"For a fine-grained token: in the token's settings on huggingface.co, allow read access to public gated repositories.",
			retryDownloadStep,
		}
		return message.String()
	}
	message.Cause = []string{
		"Hugging Face listed the files without their checksums, as it does for a gated repository without access.",
		"This inference node has no Hugging Face access token from the control plane.",
	}
	message.Fix = []string{
		"On huggingface.co, sign in and accept the repository's terms.",
		"On huggingface.co, create an access token for that account.",
		"On the control plane, enter the token under " + settingLocation + ".",
		retryDownloadStep,
	}
	return message.String()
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
	request, err := c.newRequest(ctx, http.MethodHead, location, described)
	if err != nil {
		return 0, err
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

// operatorRefusal is a permanent refusal whose text is a complete operator
// message in the message layout: what was refused, Cause: and the numbered
// Fix: steps. The download shows it to the operator as it is
// (OperatorMessage) and does not set it under a sentence of its own.
type operatorRefusal struct {
	Message string
}

func (e *operatorRefusal) Error() string { return e.Message }

// Retryable classifies the failure for the downloader's retry policy.
func (e *operatorRefusal) Retryable() bool { return false }

// OperatorMessage is the refusal's own message for the operator.
func (e *operatorRefusal) OperatorMessage() string { return e.Message }
