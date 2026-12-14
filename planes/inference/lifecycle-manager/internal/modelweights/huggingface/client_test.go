package huggingface

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // the fake hub names git blobs by SHA-1, as git does
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

const testRevision = "0123456789abcdef0123456789abcdef01234567"

// fakeFile is one file of the fake hub's repository at testRevision.
type fakeFile struct {
	content []byte
	// lfs files are listed with their SHA-256 and served through a
	// redirect to the fake content network; the others are served from
	// the hub itself, as git files are.
	lfs bool
}

// fakeHub is a Hugging Face hub with one repository at one commit: the tree
// listing (paged), the resolve redirects, and the content network.
type fakeHub struct {
	server     *httptest.Server
	repository string
	files      map[string]fakeFile
	pageSize   int
	// treeStatus, when set, answers the tree listing with that status.
	treeStatus int
	// corruptGitFile serves wrong bytes for a git file.
	corruptGitFile string
	// oldRepository, when set, is the repository's name before its owner
	// renamed it: the tree listing and the resolve URLs under it answer
	// 307 with the same request under repository, as the hub does.
	oldRepository string
	// renameLocation, when set, replaces the location of that 307 (a
	// redirect to another host, another commit, another repository).
	renameLocation func(r *http.Request, renamed string) string
	// servedCommit, when set, is the X-Repo-Commit the resolve answers
	// carry instead of testRevision.
	servedCommit string
	// accessToken, when set, is the access token source the test clients
	// built over this hub read (newTestClient). The download stack reads the
	// reconciler's instead, as a node does.
	accessToken func() string
	// requiredAccessToken, when set, makes the repository a gated one: the
	// file list, the resolve answers and the hub's own copies of files are
	// refused unless the request carries this token as a bearer.
	requiredAccessToken string
	// forbidden answers a request that carries the required token with 403,
	// the way an account that has not accepted a gated repository's terms
	// is refused.
	forbidden bool
	// maskedFileList answers the file list with every LFS id masked by
	// asterisks, as the hub lists a gated repository to a request that has
	// no access to it: HTTP 200, and no checksum.
	maskedFileList bool
	// refusalDetail, when set, replaces the detail of a gated refusal.
	refusalDetail string
	// contentNetwork, when set, is another host the resolve answers of LFS
	// files point to instead of this server's own /cdn/.
	contentNetwork string
	// gitFilesOnContentNetwork points the resolve answers of git files to
	// contentNetwork too, so the client itself asks the other host.
	gitFilesOnContentNetwork bool
	mu                       sync.Mutex
	treeRequests             int
	// seen is every request this server answered, in order.
	seen []seenRequest
}

// seenRequest is one request a fake server answered: its method, its path
// and the Authorization header it carried, empty for none.
type seenRequest struct {
	method, path, authorization string
}

// requests is every request the hub answered so far.
func (h *fakeHub) requests() []seenRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]seenRequest(nil), h.seen...)
}

// refuseUnlessAuthorized answers a request to a gated repository that does
// not carry the required token, as the hub does: 401 without a usable
// token, 403 for an account without access. The reason is in the body and
// in X-Error-Message, which is all a HEAD answer carries. It reports
// whether it answered.
func (h *fakeHub) refuseUnlessAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if h.requiredAccessToken == "" {
		return false
	}
	authorization := r.Header.Get("Authorization")
	status, detail := 0, ""
	switch {
	case authorization == "":
		status = http.StatusUnauthorized
		detail = "Access to model " + h.repository + " is restricted. You must have access to it and be authenticated to access it. Please log in."
	case authorization != "Bearer "+h.requiredAccessToken:
		// The real hub does not repeat the credential; this one does, so the
		// tests see that the client removes it from everything it reports.
		status = http.StatusUnauthorized
		detail = "Invalid credentials in Authorization header: " + authorization
	case h.forbidden:
		status = http.StatusForbidden
		detail = "Access to model " + h.repository + " is restricted and you are not in the authorized list."
	default:
		return false
	}
	if h.refusalDetail != "" {
		detail = h.refusalDetail
	}
	w.Header().Set("X-Error-Message", detail)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": detail})
	return true
}

func newFakeHub(t *testing.T, repository string, files map[string]fakeFile) *fakeHub {
	t.Helper()
	hub := &fakeHub{repository: repository, files: files}
	hub.server = httptest.NewServer(http.HandlerFunc(hub.serve))
	t.Cleanup(hub.server.Close)
	return hub
}

func sha256Hex(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

func gitBlobID(content []byte) string {
	blob := sha1.New() //nolint:gosec // git blob ids are SHA-1
	blob.Write([]byte("blob " + strconv.Itoa(len(content)) + "\x00"))
	blob.Write(content)
	return hex.EncodeToString(blob.Sum(nil))
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.seen = append(h.seen, seenRequest{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization")})
	h.mu.Unlock()
	// A signed content network location is its own authorization; every
	// other path of a gated repository needs the token.
	if !strings.HasPrefix(r.URL.Path, "/cdn/") && h.refuseUnlessAuthorized(w, r) {
		return
	}
	treePrefix := "/api/models/" + h.repository + "/tree/" + testRevision
	resolvePrefix := "/" + h.repository + "/resolve/" + testRevision + "/"
	if h.oldRepository != "" {
		renamedPath := ""
		if after, ok := strings.CutPrefix(r.URL.Path, "/api/models/"+h.oldRepository+"/tree/"); ok {
			renamedPath = "/api/models/" + h.repository + "/tree/" + after
		} else if after, ok := strings.CutPrefix(r.URL.Path, "/"+h.oldRepository+"/resolve/"); ok {
			renamedPath = "/" + h.repository + "/resolve/" + after
		}
		if renamedPath != "" {
			renamed := *r.URL
			renamed.Path = renamedPath
			location := renamed.RequestURI()
			if h.renameLocation != nil {
				location = h.renameLocation(r, renamedPath)
			}
			// The hub's rename answer: a relative location, no commit, no size.
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/models/") && strings.Contains(r.URL.Path, "/tree/"):
		h.serveTree(w, r, treePrefix)
	case strings.HasPrefix(r.URL.Path, resolvePrefix):
		h.serveResolve(w, r, strings.TrimPrefix(r.URL.Path, resolvePrefix))
	case strings.HasPrefix(r.URL.Path, "/resolve/"):
		w.WriteHeader(http.StatusNotFound)
	case strings.HasPrefix(r.URL.Path, "/cdn/"):
		h.serveContent(w, r, strings.TrimPrefix(r.URL.Path, "/cdn/"))
	case strings.HasPrefix(r.URL.Path, "/cache/"):
		h.serveContent(w, r, strings.TrimPrefix(r.URL.Path, "/cache/"))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (h *fakeHub) serveTree(w http.ResponseWriter, r *http.Request, treePrefix string) {
	h.mu.Lock()
	h.treeRequests++
	h.mu.Unlock()
	if h.treeStatus != 0 {
		w.WriteHeader(h.treeStatus)
		_, _ = fmt.Fprintf(w, `{"error":"refused with %d"}`, h.treeStatus)
		return
	}
	if !strings.HasPrefix(r.URL.Path, treePrefix) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"Invalid rev id"}`))
		return
	}
	if r.URL.Path != treePrefix {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"the tree listing names a path below the commit"}`))
		return
	}
	var paths []string
	for name := range h.files {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	start := 0
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		_, _ = fmt.Sscanf(cursor, "%d", &start)
	}
	end := len(paths)
	if h.pageSize > 0 && start+h.pageSize < end {
		end = start + h.pageSize
		next := *r.URL
		query := next.Query()
		query.Set("cursor", fmt.Sprintf("%d", end))
		next.RawQuery = query.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, h.server.URL, next.RequestURI()))
	}
	var entries []map[string]any
	for _, name := range paths[start:end] {
		file := h.files[name]
		entry := map[string]any{"type": "file", "path": name, "size": len(file.content), "oid": gitBlobID(file.content)}
		if file.lfs {
			entry["oid"] = gitBlobID([]byte("pointer " + name))
			id := sha256Hex(file.content)
			if h.maskedFileList {
				id = strings.Repeat("*", len(id))
			}
			entry["lfs"] = map[string]any{"oid": id, "size": len(file.content), "pointerSize": 130}
		}
		entries = append(entries, entry)
	}
	entries = append(entries, map[string]any{"type": "directory", "path": "a-directory", "size": 0, "oid": "x"})
	_ = json.NewEncoder(w).Encode(entries)
}

func (h *fakeHub) serveResolve(w http.ResponseWriter, r *http.Request, name string) {
	file, ok := h.files[name]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	commit := testRevision
	if h.servedCommit != "" {
		commit = h.servedCommit
	}
	w.Header().Set("X-Repo-Commit", commit)
	if file.lfs {
		w.Header().Set("X-Linked-Size", fmt.Sprintf("%d", len(file.content)))
		w.Header().Set("X-Linked-Etag", `"`+sha256Hex(file.content)+`"`)
		contentNetwork := h.server.URL
		if h.contentNetwork != "" {
			contentNetwork = h.contentNetwork
		}
		w.Header().Set("Location", contentNetwork+"/cdn/"+name+"?Signature=secret-signature")
		w.WriteHeader(http.StatusFound)
		return
	}
	w.Header().Set("X-Linked-Etag", `"`+gitBlobID(file.content)+`"`)
	if h.gitFilesOnContentNetwork {
		w.Header().Set("Location", h.contentNetwork+"/cache/"+name)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}
	w.Header().Set("Location", "/cache/"+name)
	w.WriteHeader(http.StatusTemporaryRedirect)
}

func (h *fakeHub) serveContent(w http.ResponseWriter, r *http.Request, name string) {
	file, ok := h.files[name]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	content := file.content
	if name == h.corruptGitFile {
		content = append([]byte("tampered "), content...)[:len(content)]
	}
	http.ServeContent(w, r, name, time.Time{}, strings.NewReader(string(content)))
}

func newTestClient(t *testing.T, hub *fakeHub) *Client {
	t.Helper()
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	client, err := NewClient(hub.server.URL, httpClient, nil, hub.accessToken)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// testSource is the whole repository at testRevision.
func testSource(repository string) modelweights.JobSource {
	return modelweights.JobSource{Provider: providers.HuggingFace, Repository: repository, Revision: testRevision}
}

// selectedSource is exactly the named files of the repository at
// testRevision; no names is an empty selection.
func selectedSource(repository string, files ...string) modelweights.JobSource {
	source := testSource(repository)
	source.Selection = &providers.Selection{Files: append([]string{}, files...)}
	return source
}

func jevLikeFiles() map[string]fakeFile {
	return map[string]fakeFile{
		".gitattributes":                         {content: []byte("*.safetensors filter=lfs\n")},
		"README.md":                              {content: []byte("# card\n")},
		"config.json":                            {content: []byte(`{"model_type":"qwen3_5_text"}`)},
		"model-00001-of-00002.safetensors":       {content: []byte("first shard bytes"), lfs: true},
		"model-00002-of-00002.safetensors":       {content: []byte("second shard bytes"), lfs: true},
		"model.safetensors.index.json":           {content: []byte(`{"weight_map":{}}`)},
		"adapter_vllm/adapter_config.json":       {content: []byte(`{"r":32}`)},
		"adapter_vllm/adapter_model.safetensors": {content: []byte("adapter bytes"), lfs: true},
		"vl/serve_decide.py":                     {content: []byte("print('not downloaded')\n")},
	}
}

func snapshotPaths(snapshot *modelweights.SnapshotData) []string {
	var paths []string
	for _, file := range snapshot.Files {
		paths = append(paths, file.RelativePath)
	}
	return paths
}

func TestSnapshotOfASelectionCarriesEverySHA256AndExactlyTheSelectedFiles(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	hub.pageSize = 3 // the listing spans several pages
	client := newTestClient(t, hub)

	snapshot, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/repo",
		"config.json", "model-00001-of-00002.safetensors", "adapter_vllm/adapter_model.safetensors"))
	if err != nil {
		t.Fatalf("FetchHuggingFaceSnapshot() error = %v", err)
	}
	want := "adapter_vllm/adapter_model.safetensors,config.json,model-00001-of-00002.safetensors"
	if got := strings.Join(snapshotPaths(snapshot), ","); got != want {
		t.Fatalf("files = %s, want %s (exactly the selection, no other shard of the set)", got, want)
	}
	files := jevLikeFiles()
	var total int64
	for _, file := range snapshot.Files {
		if file.SHA256 == nil || *file.SHA256 != sha256Hex(files[file.ObjectPath].content) {
			t.Fatalf("%s sha256 = %v, want the content's SHA-256 (git files are hashed, LFS files carry it)", file.RelativePath, file.SHA256)
		}
		if file.RelativePath != file.ObjectPath {
			t.Fatalf("relative path = %s, object path = %s, want the repository path for both", file.RelativePath, file.ObjectPath)
		}
		total += file.Size
	}
	if snapshot.TotalBytes != total || !strings.HasPrefix(snapshot.SnapshotSHA256, "sha256:") {
		t.Fatalf("snapshot = %+v, want the total and a digest over the SHA256SUMS", snapshot)
	}
}

func TestSnapshotOfTheWholeRepositoryHoldsEveryFileExceptDotfiles(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	client := newTestClient(t, hub)

	snapshot, err := client.FetchHuggingFaceSnapshot(context.Background(), testSource("org/repo"))
	if err != nil {
		t.Fatalf("FetchHuggingFaceSnapshot() error = %v", err)
	}
	var want []string
	for name := range jevLikeFiles() {
		if !strings.HasPrefix(name, ".") {
			want = append(want, name)
		}
	}
	sort.Strings(want)
	if got := strings.Join(snapshotPaths(snapshot), ","); got != strings.Join(want, ",") {
		t.Fatalf("files = %s, want every file except dotfiles: %s", got, strings.Join(want, ","))
	}
}

func TestSnapshotOfAnEmptySelectionHoldsNoFile(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	client := newTestClient(t, hub)

	snapshot, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/repo"))
	if err != nil {
		t.Fatalf("FetchHuggingFaceSnapshot() error = %v", err)
	}
	if len(snapshot.Files) != 0 || snapshot.TotalBytes != 0 {
		t.Fatalf("files = %v (%d bytes), want none for an empty selection", snapshotPaths(snapshot), snapshot.TotalBytes)
	}
}

func TestSnapshotRefusalsNameTheCauseAndTheirRetryClass(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		selection *[]string
		retryable bool
		contains  string
	}{
		{"a file the commit does not have", 0, &[]string{"missing.json"}, false, "the commit has no file missing.json"},
		{"a gated repository", http.StatusUnauthorized, nil, false, "gated or private"},
		{"an unknown commit", http.StatusNotFound, nil, false, "Check the repository, the pinned commit"},
		{"a rate limit", http.StatusTooManyRequests, nil, true, "retries on its own"},
		{"a hub outage", http.StatusBadGateway, nil, true, "HTTP 502"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			hub := newFakeHub(t, "org/repo", jevLikeFiles())
			hub.treeStatus = testCase.status
			client := newTestClient(t, hub)
			source := testSource("org/repo")
			if testCase.selection != nil {
				source = selectedSource("org/repo", *testCase.selection...)
			}
			_, err := client.FetchHuggingFaceSnapshot(context.Background(), source)
			if err == nil || !strings.Contains(err.Error(), testCase.contains) {
				t.Fatalf("error = %v, want one naming %q", err, testCase.contains)
			}
			var classified interface{ Retryable() bool }
			if !errors.As(err, &classified) || classified.Retryable() != testCase.retryable {
				t.Fatalf("retryable = %v, want %v", classified, testCase.retryable)
			}
		})
	}
}

func TestSnapshotRefusesAGitFileWhoseBytesDoNotMatchItsBlobID(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	hub.corruptGitFile = "config.json"
	client := newTestClient(t, hub)
	_, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/repo", "config.json"))
	if err == nil || !strings.Contains(err.Error(), "do not match its git blob id") {
		t.Fatalf("error = %v, want the blob id mismatch", err)
	}
}

func TestAccessOfAnLFSFileIsTheContentNetworkLocationWithSizeAndSHA256(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	client := newTestClient(t, hub)
	grant, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), "model-00002-of-00002.safetensors")
	if err != nil {
		t.Fatalf("FetchHuggingFaceAccess() error = %v", err)
	}
	content := jevLikeFiles()["model-00002-of-00002.safetensors"].content
	if !strings.HasPrefix(grant.URL, hub.server.URL+"/cdn/") || grant.Size != int64(len(content)) ||
		grant.SHA256 == nil || *grant.SHA256 != sha256Hex(content) {
		t.Fatalf("grant = %+v, want the content network location, the size and the SHA-256", grant)
	}
}

func TestAccessOfAGitFileFollowsItsCachedCopyForTheSize(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	client := newTestClient(t, hub)
	grant, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), "config.json")
	if err != nil {
		t.Fatalf("FetchHuggingFaceAccess() error = %v", err)
	}
	if grant.URL != hub.server.URL+"/cache/config.json" || grant.Size != int64(len(jevLikeFiles()["config.json"].content)) {
		t.Fatalf("grant = %+v, want the cached copy and its size", grant)
	}
	if grant.SHA256 != nil {
		t.Fatalf("sha256 = %s, want none: a git file's etag is its blob id, not a SHA-256", *grant.SHA256)
	}
}

func TestAccessRefusalsNeverCarryTheSignedLocation(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	client := newTestClient(t, hub)
	_, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/repo"), "nope.bin")
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") || strings.Contains(err.Error(), "Signature=") {
		t.Fatalf("error = %v, want the 404 without any signed location", err)
	}
}

func TestNewClientRefusesAnEndpointThatIsNotHTTPS(t *testing.T) {
	if _, err := NewClient("http://huggingface.co", http.DefaultClient, nil, nil); err == nil {
		t.Fatal("NewClient() accepted a plain http endpoint")
	}
}

// renamedHub is the fake hub of a repository renamed from org/old to
// org/new: the old name answers every tree and resolve request with a 307
// to the same request under the new name.
func renamedHub(t *testing.T) *fakeHub {
	t.Helper()
	hub := newFakeHub(t, "org/new", jevLikeFiles())
	hub.oldRepository = "org/old"
	return hub
}

// renameSelection holds a git file and LFS files, so the rename is followed
// for both kinds of resolve request.
var renameSelection = []string{"config.json", "model-00001-of-00002.safetensors", "adapter_vllm/adapter_model.safetensors"}

func TestARenamedRepositoryHasTheSameSnapshotAsItsNewName(t *testing.T) {
	hub := renamedHub(t)
	hub.pageSize = 2 // the listing under the new name spans several pages
	var logged bytes.Buffer
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	client, err := NewClient(hub.server.URL, httpClient, slog.New(slog.NewTextHandler(&logged, nil)), nil)
	if err != nil {
		t.Fatal(err)
	}

	throughRename, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/old", renameSelection...))
	if err != nil {
		t.Fatalf("FetchHuggingFaceSnapshot(old name) error = %v", err)
	}
	direct, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/new", renameSelection...))
	if err != nil {
		t.Fatalf("FetchHuggingFaceSnapshot(new name) error = %v", err)
	}
	if throughRename.SnapshotSHA256 != direct.SnapshotSHA256 || throughRename.TotalBytes != direct.TotalBytes {
		t.Fatalf("snapshot through the rename = %s (%d bytes), under the new name = %s (%d bytes), want the same",
			throughRename.SnapshotSHA256, throughRename.TotalBytes, direct.SnapshotSHA256, direct.TotalBytes)
	}
	files := jevLikeFiles()
	for _, file := range throughRename.Files {
		if file.SHA256 == nil || *file.SHA256 != sha256Hex(files[file.ObjectPath].content) {
			t.Fatalf("%s sha256 = %v, want the content's SHA-256", file.RelativePath, file.SHA256)
		}
	}
	line := logged.String()
	for _, want := range []string{"level=WARN", "org/old", "org/new", "Change the repository in the deploy profile to org/new"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log = %q, want it to name %q", line, want)
		}
	}
}

func TestAccessThroughARenameIsTheNewNamesAccess(t *testing.T) {
	hub := renamedHub(t)
	var logged bytes.Buffer
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	client, err := NewClient(hub.server.URL, httpClient, slog.New(slog.NewTextHandler(&logged, nil)), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.json", "model-00002-of-00002.safetensors"} {
		throughRename, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/old"), name)
		if err != nil {
			t.Fatalf("FetchHuggingFaceAccess(old name, %s) error = %v", name, err)
		}
		direct, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/new"), name)
		if err != nil {
			t.Fatalf("FetchHuggingFaceAccess(new name, %s) error = %v", name, err)
		}
		if throughRename.URL != direct.URL || throughRename.Size != direct.Size ||
			(throughRename.SHA256 == nil) != (direct.SHA256 == nil) ||
			(direct.SHA256 != nil && *throughRename.SHA256 != *direct.SHA256) {
			t.Fatalf("%s: grant through the rename = %+v, under the new name = %+v, want the same", name, throughRename, direct)
		}
	}
	if count := strings.Count(logged.String(), "Change the repository in the deploy profile to org/new"); count != 1 {
		t.Fatalf("log = %q, want the rename logged once for the files of one download", logged.String())
	}
}

func TestAccessThroughARenameStillChecksThePinnedCommit(t *testing.T) {
	hub := renamedHub(t)
	hub.servedCommit = "fedcba9876543210fedcba9876543210fedcba98"
	client := newTestClient(t, hub)
	_, err := client.FetchHuggingFaceAccess(context.Background(), testSource("org/old"), "model-00002-of-00002.safetensors")
	if err == nil || !strings.Contains(err.Error(), "not the pinned commit "+testRevision) {
		t.Fatalf("error = %v, want the commit mismatch under the new name", err)
	}
}

// assertRenameRefusal checks a refused redirect's message: the cause, the
// next step, no signed location, an operator-sized length, not retryable.
func assertRenameRefusal(t *testing.T, err error, contains ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("the redirect was followed, want it refused")
	}
	message := err.Error()
	contains = append(contains, "change the repository in the deploy profile", "push the catalog",
		"remove this download under Downloads, and request it again")
	for _, want := range contains {
		if !strings.Contains(message, want) {
			t.Fatalf("error = %q, want it to name %q", message, want)
		}
	}
	for _, leak := range []string{"Signature=", "HTTP 307", "download queue", "lifecycle manager"} {
		if strings.Contains(message, leak) {
			t.Fatalf("error = %q, must not carry %q", message, leak)
		}
	}
	if len(message) > 1000 {
		t.Fatalf("error is %d characters, want at most 1000: %q", len(message), message)
	}
	var classified interface{ Retryable() bool }
	if !errors.As(err, &classified) || classified.Retryable() {
		t.Fatalf("error = %v, want a refusal that retrying cannot change", err)
	}
}

func TestARedirectToAnotherHostIsRefusedWithItsCause(t *testing.T) {
	hub := renamedHub(t)
	hub.renameLocation = func(r *http.Request, renamed string) string {
		return "https://mirror.example.invalid" + renamed + "?" + r.URL.RawQuery + "&Signature=secret-signature"
	}
	client := newTestClient(t, hub)
	_, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/old", renameSelection...))
	assertRenameRefusal(t, err, "another host (mirror.example.invalid)", "change the repository in the deploy profile to org/new")
}

func TestARenameToAnotherCommitIsRefused(t *testing.T) {
	const otherRevision = "fedcba9876543210fedcba9876543210fedcba98"
	for _, kind := range []string{"file list", "resolve"} {
		t.Run(kind, func(t *testing.T) {
			hub := renamedHub(t)
			hub.renameLocation = func(r *http.Request, renamed string) string {
				return strings.Replace(renamed, testRevision, otherRevision, 1) + "?" + r.URL.RawQuery
			}
			client := newTestClient(t, hub)
			var err error
			if kind == "file list" {
				_, err = client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/old", renameSelection...))
			} else {
				_, err = client.FetchHuggingFaceAccess(context.Background(), testSource("org/old"), "model-00002-of-00002.safetensors")
			}
			assertRenameRefusal(t, err, "commit "+otherRevision+", not the pinned commit "+testRevision,
				"change the repository in the deploy profile to org/new")
		})
	}
}

func TestARenameLoopIsRefused(t *testing.T) {
	// org/old answers with org/new, and org/new answers with org/old.
	hub := newFakeHub(t, "org/old", jevLikeFiles())
	hub.oldRepository = "org/new"
	first := newFakeHub(t, "org/new", jevLikeFiles())
	first.oldRepository = "org/old"
	hub.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "org/old") {
			first.serve(w, r)
			return
		}
		hub.serve(w, r)
	})
	client := newTestClient(t, hub)
	_, err := client.FetchHuggingFaceSnapshot(context.Background(), selectedSource("org/old", renameSelection...))
	assertRenameRefusal(t, err, "a second redirect after the rename from org/old")
	_, err = client.FetchHuggingFaceAccess(context.Background(), testSource("org/old"), "config.json")
	assertRenameRefusal(t, err, "a second redirect after the rename from org/old")
}
