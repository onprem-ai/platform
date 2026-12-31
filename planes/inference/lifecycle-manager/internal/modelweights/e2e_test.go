package modelweights

import (
	"context"
	"crypto/sha256"
	"fmt"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// e2eOrigin is a controllable HTTP origin with Range support.
type e2eOrigin struct {
	server *httptest.Server
	files  map[string][]byte
	// remainingChunks holds every request after the first arrival. Chunk
	// workers may acquire their slots in any order, so selecting range 0
	// here would deadlock when the other workers occupied every slot.
	remainingChunks    <-chan struct{}
	firstChunkReleased atomic.Bool
}

func newE2EOrigin(t *testing.T, files map[string][]byte) *e2eOrigin {
	t.Helper()
	origin := &e2eOrigin{files: files}
	origin.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relative := strings.TrimPrefix(r.URL.Path, "/objects/")
		content, ok := origin.files[relative]
		if !ok {
			http.NotFound(w, r)
			return
		}
		rangeHeader := r.Header.Get("Range")
		if rangeHeader == "" {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
			_, _ = w.Write(content)
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if start < 0 || end >= int64(len(content)) || start > end {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if origin.remainingChunks != nil && !origin.firstChunkReleased.CompareAndSwap(false, true) {
			select {
			case <-origin.remainingChunks:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[start : end+1])
	}))
	t.Cleanup(origin.server.Close)
	return origin
}

// realQueueAdapter adapts the downloadqueue.Store to the interfaces the
// reconciler and the Manager consume, so the end-to-end test uses the real
// durable queue throughout.
type realQueueAdapter struct {
	store *downloadqueue.Store
	root  string // the model-weights root, for destination resolution
}

func (a *realQueueAdapter) Enqueue(_ context.Context, source JobSource, destination string) (Job, error) {
	absolute := destination
	if !strings.HasPrefix(destination, "/") {
		absolute = filepath.Join(a.root, destination)
	}
	job, err := a.store.Enqueue(source.persisted(), absolute)
	if err != nil {
		return Job{}, err
	}
	return jobToJob(job), nil
}

func (a *realQueueAdapter) ListByDestination(_ context.Context, destination string) ([]Job, error) {
	absolute := destination
	if !strings.HasPrefix(destination, "/") {
		absolute = filepath.Join(a.root, destination)
	}
	jobs, err := a.store.ListByDestinations(absolute, destination)
	if err != nil {
		return nil, err
	}
	result := make([]Job, len(jobs))
	for i, job := range jobs {
		result[i] = jobToJob(job)
	}
	return result, nil
}

func (a *realQueueAdapter) List(_ context.Context, limit int) ([]Job, error) {
	jobs, err := a.store.List(limit)
	if err != nil {
		return nil, err
	}
	result := make([]Job, len(jobs))
	for i, job := range jobs {
		result[i] = jobToJob(job)
	}
	return result, nil
}

func (a *realQueueAdapter) Get(_ context.Context, jobID string) (Job, error) {
	job, err := a.store.Get(jobID)
	if err != nil {
		return Job{}, err
	}
	return jobToJob(job), nil
}

func (a *realQueueAdapter) Cancel(_ context.Context, jobID string) (Job, error) {
	job, err := a.store.RequestCancel(jobID)
	if err != nil {
		return Job{}, err
	}
	return jobToJob(job), nil
}

func (a *realQueueAdapter) Retry(_ context.Context, jobID string) (Job, error) {
	job, err := a.store.Retry(jobID)
	if err != nil {
		return Job{}, err
	}
	return jobToJob(job), nil
}

func (a *realQueueAdapter) Dismiss(_ context.Context, jobID string) error {
	return a.store.Dismiss(jobID)
}

func (a *realQueueAdapter) SetPaused(_ context.Context, jobID string, paused bool) (Job, error) {
	job, err := a.store.SetPaused(jobID, paused)
	if err != nil {
		return Job{}, err
	}
	return jobToJob(job), nil
}

func (a *realQueueAdapter) AttachErrorReport(_ context.Context, jobID, errorReportID string) (bool, error) {
	return a.store.AttachErrorReport(jobID, errorReportID)
}

// jobToJob is the production boundary conversion: the test adapter reads
// the job exactly as the wired queue does, every column included.
func jobToJob(job downloadqueue.DownloadJob) Job {
	return jobToBoundary(job)
}

func TestEndToEndDownloadThroughTheManager(t *testing.T) {
	ctx := context.Background()

	// The model: one multi-chunk file and one small file.
	fileA := make([]byte, 256*1024) // 4 chunks of 64 KiB
	for i := range fileA {
		fileA[i] = byte(i % 251)
	}
	fileB := []byte(`{"model_type":"test"}`)
	repositoryName := "org--repo--e2e"
	files := map[string][]byte{
		repositoryName + "/model.safetensors": fileA,
		repositoryName + "/config.json":       fileB,
	}
	shaA := fmt.Sprintf("%x", sha256.Sum256(fileA))
	shaB := fmt.Sprintf("%x", sha256.Sum256(fileB))

	origin := newE2EOrigin(t, files)

	root := filepath.Join(t.TempDir(), "model-weights")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	queueStore, err := downloadqueue.Open(filepath.Join(root, ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("queue Open() error = %v", err)
	}
	t.Cleanup(func() { _ = queueStore.Close() })

	stateStore, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state Open() error = %v", err)
	}
	t.Cleanup(func() { _ = stateStore.Close() })
	if _, err := stateStore.Initialize(ctx, "", nil); err != nil {
		t.Fatalf("state Initialize() error = %v", err)
	}

	reconciler := NewReconciler(NewLocation(root), stateStore, nil)
	if err := reconciler.Initialize(ctx); err != nil {
		t.Fatal(err)
	}

	queueAdapter := &realQueueAdapter{store: queueStore, root: root}
	reconciler.SetQueue(queueAdapter)
	StoreAdapter := NewStoreAdapter(queueStore)

	config := DefaultManagerConfig()
	config.ChunkSize = 64 * 1024
	config.PollInterval = 50 * time.Millisecond
	config.LeaseSeconds = 30

	// The snapshot digest: the canonical SHA256SUMS over the files, with
	// entries sorted by relative path (config.json before model.safetensors).
	sums := shaB + "  config.json\n" + shaA + "  model.safetensors\n"
	snapshotDigest := "sha256:" + fmt.Sprintf("%x", sha256.Sum256([]byte(sums)))

	transfer := newTestJobTransfer(t, config, JobTransferDependencies{
		Store: StoreAdapter, HTTPClient: origin.server.Client(), VerifyChecksums: true,
		FetchSnapshot: func(ctx context.Context, repository string, _ *providers.Selection) (*SnapshotData, error) {
			return &SnapshotData{
				Repository:     repository,
				TotalBytes:     int64(len(fileA) + len(fileB)),
				SnapshotSHA256: snapshotDigest,
				Files: []SnapshotFile{
					{ObjectPath: "config.json", RelativePath: "config.json", Size: int64(len(fileB)), SourceID: "e2e-src", SHA256: &shaB},
					{ObjectPath: "model.safetensors", RelativePath: "model.safetensors", Size: int64(len(fileA)), SourceID: "e2e-src", SHA256: &shaA},
				},
			}, nil
		},
		FetchAccess: func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
			key := repository + "/" + objectPath
			content, ok := files[key]
			if !ok {
				return nil, fmt.Errorf("no such file: %s", key)
			}
			return &AccessGrant{
				URL:      origin.server.URL + "/objects/" + key,
				SourceID: "e2e-src",
				Size:     int64(len(content)),
			}, nil
		},
		ReadSmall: func(ctx context.Context, repository, relativePath string) ([]byte, error) {
			if content, ok := files[repository+"/"+relativePath]; ok {
				return content, nil
			}
			return nil, fmt.Errorf("no such file: %s/%s", repository, relativePath)
		},
	})
	Manager := newTestManager(t, config, StoreAdapter, transfer.Execute)

	// Apply a desired state with one model weight.
	desired := &platformv1.DesiredState{
		DesiredStateRevision: 1,
		ModelWeights: []*platformv1.ModelWeightSpec{{
			ModelWeightsCacheKey: repositoryName,
			Source: &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
				OnpremAi: &platformv1.OnpremAiModelSource{Repository: repositoryName},
			}},
		}},
		ModelStorage: &platformv1.ModelStorageSpec{VerifySignatures: false},
	}
	if err := reconciler.Reconcile(ctx, desired); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want one clean enqueue", outcomes)
	}
	records, _ := stateStore.ListModelWeightDirectories(ctx)
	if len(records) != 1 || records[0].ModelWeightsCacheKey != repositoryName {
		t.Fatalf("records = %+v, want one tracked %s", records, repositoryName)
	}

	// Start the Manager: claim, snapshot, download, verify, promote, finish.
	Manager.Start()
	defer Manager.Close()

	var finalJob downloadqueue.DownloadJob
	// The e2e's download runs the real manager's goroutines against the
	// real queue store — no single join owns "the job reached terminal" —
	// so this is the sanctioned deadline-bounded poll in the repo's own
	// helper.
	testwait.Eventually(t, func() bool {
		jobs, err := queueStore.List(10)
		if err == nil && len(jobs) > 0 {
			finalJob = jobs[0]
			return finalJob.State == "completed" || finalJob.State == "failed"
		}
		return false
	}, "the download job to reach a terminal state")
	if finalJob.State != "completed" {
		errorMessage := ""
		if finalJob.ErrorMessage != nil {
			errorMessage = *finalJob.ErrorMessage
		}
		t.Fatalf("job state = %q, want completed (error: %s)", finalJob.State, errorMessage)
	}

	// The promoted directory exists with the right content.
	promotedDir := filepath.Join(root, "onprem-ai", repositoryName)
	for _, name := range []string{"model.safetensors", "config.json"} {
		content, err := os.ReadFile(filepath.Join(promotedDir, name))
		if err != nil {
			t.Fatalf("the promoted file %s is missing: %v", name, err)
		}
		expected := files[repositoryName+"/"+name]
		if len(content) != len(expected) {
			t.Fatalf("the promoted file %s has %d bytes, want %d", name, len(content), len(expected))
		}
		for i := range expected {
			if content[i] != expected[i] {
				t.Fatalf("the promoted file %s differs at byte %d", name, i)
			}
		}
	}

	// SHA256SUMS is present in the promoted directory.
	if _, err := os.Stat(filepath.Join(promotedDir, "SHA256SUMS")); err != nil {
		t.Fatalf("SHA256SUMS is missing from the promoted directory: %v", err)
	}

	// The Observation reports READY with the real size.
	Observation := reconciler.Observe()
	if len(Observation.Directories) != 1 {
		t.Fatalf("directories = %d, want 1", len(Observation.Directories))
	}
	if Observation.Directories[0].Phase != ResourcePhaseReady {
		t.Fatalf("phase = %q, want READY", Observation.Directories[0].Phase)
	}
	// The size includes SHA256SUMS (162 bytes for two files with 64-char digests).
	expectedSize := int64(len(fileA) + len(fileB) + 162)
	if Observation.Directories[0].SizeBytes != expectedSize {
		t.Fatalf("size = %d, want %d (files + SHA256SUMS)", Observation.Directories[0].SizeBytes, expectedSize)
	}

	t.Logf("end-to-end: %s downloaded %d bytes in %d files, promoted to %s, job %s",
		repositoryName, len(fileA)+len(fileB), 2, promotedDir, finalJob.ID)
}

// TestEndToEndDownloadOfAnOnpremAiFileSelection: a desired model weight that
// selects files of a signed model directory downloads only those files,
// through the real snapshot walk, into <repository>--sel-<7 hex>, and
// keeps the repository's published SHA256SUMS and its signature unchanged on
// disk, so the signature still verifies over what is there.
func TestEndToEndDownloadOfAnOnpremAiFileSelection(t *testing.T) {
	runOnpremAiSelectionEndToEnd(t, []string{"model.safetensors", "config.json"},
		"SHA256SUMS,SHA256SUMS.sigstore.json,config.json,model.safetensors")
}

// TestAnExplicitlyEmptySelectionCompletesAsAnEmptyDirectory: `files: []`
// selects no file, and the format says so: the download completes with
// nothing but the published inventory and its signature in the directory.
func TestAnExplicitlyEmptySelectionCompletesAsAnEmptyDirectory(t *testing.T) {
	runOnpremAiSelectionEndToEnd(t, []string{}, "SHA256SUMS,SHA256SUMS.sigstore.json")
}

func runOnpremAiSelectionEndToEnd(t *testing.T, selected []string, wantOnDisk string) {
	t.Helper()
	ctx := context.Background()

	weights := make([]byte, 128*1024)
	for i := range weights {
		weights[i] = byte(i % 241)
	}
	configJSON := []byte(`{"model_type":"test"}`)
	script := []byte("print('nobody reviewed this')\n")
	repositoryName := "org--repo--model"
	digest := func(content []byte) string { return fmt.Sprintf("%x", sha256.Sum256(content)) }
	publishedSums := []byte(digest(configJSON) + "  config.json\n" +
		digest(weights) + "  model.safetensors\n" + digest(script) + "  scripts/run.py\n")
	bundle := []byte(`{"mediaType":"application/vnd.dev.sigstore.bundle+json;version=0.1"}`)
	files := map[string][]byte{
		repositoryName + "/config.json":              configJSON,
		repositoryName + "/model.safetensors":        weights,
		repositoryName + "/scripts/run.py":           script,
		repositoryName + "/SHA256SUMS":               publishedSums,
		repositoryName + "/SHA256SUMS.sigstore.json": bundle,
	}
	origin := newE2EOrigin(t, files)

	root := filepath.Join(t.TempDir(), "model-weights")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	queueStore, err := downloadqueue.Open(filepath.Join(root, ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("queue Open() error = %v", err)
	}
	t.Cleanup(func() { _ = queueStore.Close() })
	stateStore, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state Open() error = %v", err)
	}
	t.Cleanup(func() { _ = stateStore.Close() })
	if _, err := stateStore.Initialize(ctx, "", nil); err != nil {
		t.Fatalf("state Initialize() error = %v", err)
	}
	reconciler := NewReconciler(NewLocation(root), stateStore, nil)
	if err := reconciler.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	reconciler.SetQueue(&realQueueAdapter{store: queueStore, root: root})
	storeAdapter := NewStoreAdapter(queueStore)

	config := DefaultManagerConfig()
	config.ChunkSize = 64 * 1024
	config.PollInterval = 50 * time.Millisecond
	config.LeaseSeconds = 30

	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		if content, ok := files[repository+"/"+relativePath]; ok {
			return content, nil
		}
		return nil, fmt.Errorf("no such file: %s/%s", repository, relativePath)
	}
	fetchAccess := func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
		key := repository + "/" + objectPath
		content, ok := files[key]
		if !ok {
			return nil, fmt.Errorf("no such file: %s", key)
		}
		return &AccessGrant{URL: origin.server.URL + "/objects/" + key, SourceID: "e2e-src", Size: int64(len(content))}, nil
	}
	listAll := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		result := &ListAllResult{}
		for key, content := range files {
			relative := strings.TrimPrefix(key, repository+"/")
			if prefix == "" {
				result.Objects = append(result.Objects, ListedObject{RelativePath: relative, Size: int64(len(content))})
			}
		}
		return result, nil
	}
	identity, issuer := "release@onprem.ai", "https://accounts.google.com"
	var verifiedArtifacts [][]byte
	verifySignature := func(artifact, signature []byte, id, iss string) error {
		if string(signature) != string(bundle) {
			return fmt.Errorf("unexpected bundle")
		}
		verifiedArtifacts = append(verifiedArtifacts, artifact)
		return nil
	}
	transfer := newTestJobTransfer(t, config, JobTransferDependencies{
		Store: storeAdapter, HTTPClient: origin.server.Client(),
		VerifyChecksums: true, VerifySignatures: true,
		SigstoreIdentity: identity, SigstoreIssuer: issuer, VerifySignature: verifySignature,
		FetchSnapshot: func(ctx context.Context, repository string, selection *providers.Selection) (*SnapshotData, error) {
			return SnapshotModel(ctx, listAll, readSmall, fetchAccess, repository, selection,
				true, true, &identity, &issuer, verifySignature)
		},
		FetchAccess: fetchAccess,
		ReadSmall:   readSmall,
	})
	manager := newTestManager(t, config, storeAdapter, transfer.Execute)

	source := &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
		OnpremAi: &platformv1.OnpremAiModelSource{
			Repository: repositoryName, Selection: &platformv1.FileSelection{Files: selected},
		},
	}}
	_, modelWeightsCacheKey, err := providers.FromProtobuf(source)
	if err != nil {
		t.Fatalf("providers.FromProtobuf() error = %v", err)
	}
	desired := &platformv1.DesiredState{
		DesiredStateRevision: 1,
		ModelWeights: []*platformv1.ModelWeightSpec{{
			ModelWeightsCacheKey: modelWeightsCacheKey,
			Source:               source,
		}},
		ModelStorage: &platformv1.ModelStorageSpec{
			VerifySignatures: true, SigstoreIdentity: identity, SigstoreIssuer: issuer,
		},
	}
	if err := reconciler.Reconcile(ctx, desired); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if outcomes := reconciler.SpecOutcomes(); len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want one clean enqueue", outcomes)
	}

	manager.Start()
	defer manager.Close()
	var finalJob downloadqueue.DownloadJob
	// The real manager's goroutines against the real queue store: no single
	// join owns "the job reached terminal", so the sanctioned poll.
	testwait.Eventually(t, func() bool {
		jobs, err := queueStore.List(10)
		if err == nil && len(jobs) > 0 {
			finalJob = jobs[0]
			return finalJob.State == "completed" || finalJob.State == "failed"
		}
		return false
	}, "the download job to reach a terminal state")
	if finalJob.State != "completed" {
		message := ""
		if finalJob.ErrorMessage != nil {
			message = *finalJob.ErrorMessage
		}
		t.Fatalf("job state = %q, want completed (error: %s)", finalJob.State, message)
	}
	if finalJob.Source.Repository != repositoryName || finalJob.Source.Selection == nil ||
		strings.Join(*finalJob.Source.Selection, ",") != strings.Join(selected, ",") {
		t.Fatalf("job = %+v, want the published repository with the file selection", finalJob)
	}

	promoted := filepath.Join(root, "onprem-ai", modelWeightsCacheKey)
	var onDisk []string
	if err := filepath.WalkDir(promoted, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			relative, _ := filepath.Rel(promoted, path)
			onDisk = append(onDisk, filepath.ToSlash(relative))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(onDisk)
	if strings.Join(onDisk, ",") != wantOnDisk {
		t.Fatalf("files on disk = %v, want the selection with the published inventory and its signature", onDisk)
	}
	sums, err := os.ReadFile(filepath.Join(promoted, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	if string(sums) != string(publishedSums) {
		t.Fatalf("SHA256SUMS on disk = %q, want the published one unchanged", sums)
	}
	for _, artifact := range verifiedArtifacts {
		if string(artifact) != string(publishedSums) {
			t.Fatalf("a signature was verified over %q, want the published SHA256SUMS", artifact)
		}
	}
	if len(verifiedArtifacts) < 2 {
		t.Fatalf("signature verifications = %d, want the snapshot's and the download's", len(verifiedArtifacts))
	}
}
