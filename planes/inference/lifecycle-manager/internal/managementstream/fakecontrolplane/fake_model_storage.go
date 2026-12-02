package fakecontrolplane

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// FakeModelStorage is an in-memory model-storage origin for tests: it serves
// file listings, access grants with signed-URL-like paths, and file bytes
// over plain HTTP, so the downloader can be exercised end to end without a
// real license server. It is test infrastructure, never a deployment mode,
// and it serves one model directory's objects.
type FakeModelStorage struct {
	mu        sync.Mutex
	listener  net.Listener
	models    map[string]*FakeModel
	urlPrefix string // what access URLs look like, e.g. "http://127.0.0.1:PORT/objects"
}

// FakeModel is one model directory with its files and metadata.
type FakeModel struct {
	// DirName is the OnPrem AI repository name the control plane sees.
	DirName string
	// Files maps relative path to content.
	Files map[string][]byte
	// Signature is the SHA256SUMS.sigstore.json bytes; when empty the model
	// carries no signature and snapshot verification with signatures on
	// reports the missing signature.
	Signature []byte
}

// StartFakeModelStorage starts the origin on a free loopback port.
func StartFakeModelStorage() (*FakeModelStorage, error) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	origin := &FakeModelStorage{
		listener:  listener,
		models:    map[string]*FakeModel{},
		urlPrefix: fmt.Sprintf("http://%s/objects", listener.Addr().String()),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/objects/", origin.serveObject)
	// The same header-read bound the diagnostics endpoints carry: generous
	// for a loopback test client, and the transfers themselves stay
	// unbounded so a slow test's download is never aborted mid-body.
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return origin, nil
}

// Stop shuts the origin down.
func (o *FakeModelStorage) Stop() { _ = o.listener.Close() }

// Address is the origin's dialable address.
func (o *FakeModelStorage) Address() string { return o.listener.Addr().String() }

// AddModel registers one model directory. It derives the canonical
// SHA256SUMS over every listed object and adds it to the served files, so
// the listing and the bytes agree exactly as the real control plane's do.
// The model's Signature, when set, is served as SHA256SUMS.sigstore.json.
func (o *FakeModelStorage) AddModel(model *FakeModel) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(model.Files) == 0 {
		return fmt.Errorf("a fake model needs at least one file")
	}
	if model.Signature != nil {
		model.Files["SHA256SUMS.sigstore.json"] = model.Signature
	}
	// SHA256SUMS covers every listed payload object — the sigstore bundle is inventory metadata, never listed — sorted by
	// relative path, the canonical inventory the walk parses.
	var inventory []string
	for relativePath := range model.Files {
		if relativePath == "SHA256SUMS" || relativePath == "SHA256SUMS.sigstore.json" {
			continue
		}
		inventory = append(inventory, relativePath)
	}
	sort.Strings(inventory)
	var builder strings.Builder
	for _, relativePath := range inventory {
		digest := sha256.Sum256(model.Files[relativePath])
		fmt.Fprintf(&builder, "%s  %s\n", hex.EncodeToString(digest[:]), relativePath)
	}
	model.Files["SHA256SUMS"] = []byte(builder.String())
	o.models[model.DirName] = model
	return nil
}

// FileList answers what the control plane's list_files responder should send:
// every object below the prefix, in the contract's shape.
func (o *FakeModelStorage) FileList(dirName, prefix string) (objects []map[string]any, prefixes []string, err error) {
	o.mu.Lock()
	model, ok := o.models[dirName]
	o.mu.Unlock()
	if !ok {
		return nil, nil, fmt.Errorf("no such model: %s", dirName)
	}
	for relativePath := range model.Files {
		if strings.HasPrefix(relativePath, prefix) {
			objects = append(objects, map[string]any{
				"relative_path": relativePath,
				"size_bytes":    int64(len(model.Files[relativePath])),
			})
		}
	}
	slices.SortFunc(objects, func(left, right map[string]any) int {
		return cmp.Compare(left["relative_path"].(string), right["relative_path"].(string))
	})
	return objects, nil, nil
}

// ReadFile returns one file's bytes by relative path.
func (o *FakeModelStorage) ReadFile(dirName, relativePath string) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	model, ok := o.models[dirName]
	if !ok {
		return nil, fmt.Errorf("no such model: %s", dirName)
	}
	content, ok := model.Files[relativePath]
	if !ok {
		return nil, fmt.Errorf("no such file: %s/%s", dirName, relativePath)
	}
	return content, nil
}

// AccessURL mints a signed-URL-like path for one file. The URL never
// appears in any log line or persisted row; it is used immediately for one
// transfer.
func (o *FakeModelStorage) AccessURL(dirName, relativePath string) string {
	return o.urlPrefix + "/" + dirName + "/" + relativePath + "?X-Amz-Signature=fake-signature&X-Amz-Expires=300"
}

// SHA256SUMS renders the canonical checksum inventory for one model
// directory's payload objects, excluding the inventory metadata files.
func (o *FakeModelStorage) SHA256SUMS(dirName string) ([]byte, error) {
	o.mu.Lock()
	model, ok := o.models[dirName]
	o.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no such model: %s", dirName)
	}
	var paths []string
	for relativePath := range model.Files {
		if relativePath == "SHA256SUMS" || relativePath == "SHA256SUMS.sigstore.json" {
			continue
		}
		paths = append(paths, relativePath)
	}
	sort.Strings(paths)
	var builder strings.Builder
	for _, relativePath := range paths {
		digest := sha256.Sum256(model.Files[relativePath])
		fmt.Fprintf(&builder, "%s  %s\n", hex.EncodeToString(digest[:]), relativePath)
	}
	return []byte(builder.String()), nil
}

// serveObject serves one object's bytes by path, validating that the path
// names a registered model file; the query string (the "signature") is
// accepted without verification because this is test infrastructure.
func (o *FakeModelStorage) serveObject(writer http.ResponseWriter, request *http.Request) {
	relative := strings.TrimPrefix(request.URL.Path, "/objects/")
	slash := strings.Index(relative, "/")
	if slash < 1 {
		http.NotFound(writer, request)
		return
	}
	dirName, objectPath := relative[:slash], relative[slash+1:]
	o.mu.Lock()
	model, ok := o.models[dirName]
	o.mu.Unlock()
	if !ok {
		http.NotFound(writer, request)
		return
	}
	content, ok := model.Files[objectPath]
	if !ok {
		http.NotFound(writer, request)
		return
	}

	// Range support: the downloader sends Range: bytes=start-end and expects
	// 206 with a matching Content-Range.
	if rangeHeader := request.Header.Get("Range"); rangeHeader != "" {
		var start, end int64
		if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil {
			http.Error(writer, "invalid range", http.StatusBadRequest)
			return
		}
		if start < 0 || end >= int64(len(content)) || start > end {
			http.Error(writer, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		writer.Header().Set("Content-Range",
			fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
		writer.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
		writer.WriteHeader(http.StatusPartialContent)
		_, _ = writer.Write(content[start : end+1])
		return
	}
	writer.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
	_, _ = writer.Write(content)
}
