package huggingface

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// The end-to-end Hugging Face download: the reconciler, the real durable
// queue, the manager and the transfer, against the fake hub. Everything a
// production node runs, except the hub.

// e2eSource is the desired Hugging Face source every test here downloads:
// exactly the files of e2eFiles at testRevision.
func e2eSource() *platformv1.CachedFileSetSource { return e2eSourceOf("org/repo") }

// e2eSourceOf is e2eSource under another repository name.
func e2eSourceOf(repository string) *platformv1.CachedFileSetSource {
	return &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_Huggingface{
		Huggingface: &platformv1.HuggingFaceModelSource{
			Repository: repository, Revision: testRevision,
			Selection: &platformv1.FileSelection{Files: e2eFiles},
		},
	}}
}

// e2eWeightID is the model weights cache key the provider derives for e2eSource:
// <org>--<repo>--commit-<7 hex>--sel-<7 hex>.
func e2eWeightID(t *testing.T) string {
	t.Helper()
	_, id, err := providers.FromProtobuf(e2eSource())
	if err != nil {
		t.Fatalf("providers.FromProtobuf() error = %v", err)
	}
	if !strings.HasPrefix(id, "org--repo--commit-"+testRevision[:7]+"--sel-") {
		t.Fatalf("id = %q, want <org>--<repo>--commit-<7 hex>--sel-<7 hex>", id)
	}
	return id
}

type downloadStack struct {
	root       string
	weightID   string
	queueStore *downloadqueue.Store
	reconciler *modelweights.Reconciler
	queue      *modelweights.Queue
}

func newDownloadStack(t *testing.T, root string, hub *fakeHub, httpClient *http.Client) *downloadStack {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	queueStore, err := downloadqueue.Open(filepath.Join(root, modelweights.QueueDatabaseName))
	if err != nil {
		t.Fatalf("downloadqueue.Open() error = %v", err)
	}
	stateStore, err := state.Open(filepath.Join(filepath.Dir(root), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = stateStore.Close() })
	if _, err := stateStore.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("state Initialize() error = %v", err)
	}
	if httpClient == nil {
		httpClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	// As on a node: the Hugging Face source reads the access token of the
	// desired state in force from the reconciler, at every request.
	reconciler := modelweights.NewReconciler(modelweights.NewLocation(root), stateStore, nil)
	client, err := NewClient(hub.server.URL, httpClient, nil, reconciler.HuggingFaceAccessToken)
	if err != nil {
		t.Fatal(err)
	}
	adapter := modelweights.NewStoreAdapter(queueStore)
	config := modelweights.DefaultManagerConfig()
	config.ChunkSize = 4
	config.PollInterval = 20 * time.Millisecond
	config.InitialBackoff = 0.01
	config.MaxBackoff = 0.05
	transfer, err := modelweights.NewJobTransfer(modelweights.JobTransferConfig{
		ChunkSize: config.ChunkSize, RangeWorkers: 2, RequestRetries: 3,
	}, modelweights.JobTransferDependencies{
		Store: adapter, HTTPClient: httpClient,
		FetchSnapshot: func(context.Context, string, *providers.Selection) (*modelweights.SnapshotData, error) {
			t.Error("the OnPrem AI snapshot was asked for a Hugging Face job")
			return nil, os.ErrInvalid
		},
		FetchAccess: func(context.Context, string, string) (*modelweights.AccessGrant, error) {
			t.Error("the OnPrem AI access was asked for a Hugging Face job")
			return nil, os.ErrInvalid
		},
		VerifyChecksums: true,
		HuggingFace:     client,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := modelweights.NewManager(config, modelweights.ManagerDependencies{
		Store: adapter, ExecuteJob: transfer.Execute, WorkerID: "___probe___hf_worker", Jitter: func() float64 { return 0.5 },
	})
	if err != nil {
		t.Fatal(err)
	}
	queue := modelweights.NewQueue(root, queueStore, manager, nil)
	if err := reconciler.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconciler.SetQueue(queue)
	return &downloadStack{root: root, weightID: e2eWeightID(t), queueStore: queueStore, reconciler: reconciler, queue: queue}
}

func huggingFaceDesiredState(t *testing.T, revision uint64) *platformv1.DesiredState {
	t.Helper()
	return &platformv1.DesiredState{
		DesiredStateRevision: revision,
		ModelStorage:         &platformv1.ModelStorageSpec{VerifySignatures: false},
		ModelWeights: []*platformv1.ModelWeightSpec{{
			ModelWeightsCacheKey: e2eWeightID(t),
			Source:               e2eSource(),
		}},
	}
}

var e2eFiles = []string{
	"config.json", "model-00001-of-00002.safetensors", "model-00002-of-00002.safetensors",
	"adapter_vllm/adapter_model.safetensors",
}

func (s *downloadStack) waitForTerminalJob(t *testing.T) downloadqueue.DownloadJob {
	t.Helper()
	var job downloadqueue.DownloadJob
	// The manager's workers run the job; no join owns "the job settled", so
	// this is the sanctioned deadline-bounded poll.
	testwait.Eventually(t, func() bool {
		jobs, err := s.queueStore.List(10)
		if err != nil || len(jobs) == 0 {
			return false
		}
		job = jobs[0]
		return job.State == "completed" || job.State == "failed"
	}, "the Hugging Face download job to reach a terminal state")
	return job
}

func (s *downloadStack) destination() string {
	return filepath.Join(s.root, "huggingface", s.weightID)
}

func assertDownloaded(t *testing.T, destination string) {
	t.Helper()
	files := jevLikeFiles()
	for _, name := range e2eFiles {
		content, err := os.ReadFile(filepath.Join(destination, name))
		if err != nil {
			t.Fatalf("%s is missing from the destination: %v", name, err)
		}
		if string(content) != string(files[name].content) {
			t.Fatalf("%s = %q, want the hub's bytes", name, content)
		}
	}
	sums, err := os.ReadFile(filepath.Join(destination, "SHA256SUMS"))
	if err != nil {
		t.Fatalf("SHA256SUMS is missing: %v", err)
	}
	if !strings.Contains(string(sums), sha256Hex(files["config.json"].content)+"  config.json\n") {
		t.Fatalf("SHA256SUMS = %q, want the canonical inventory", sums)
	}
	for _, outside := range []string{"vl", "README.md", "model.safetensors.index.json", "adapter_vllm/adapter_config.json"} {
		if _, err := os.Stat(filepath.Join(destination, outside)); !os.IsNotExist(err) {
			t.Fatalf("%s is outside the selection but was downloaded", outside)
		}
	}
}

func TestAHuggingFaceWeightDownloadsThroughTheDurableQueue(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	stack := newDownloadStack(t, filepath.Join(t.TempDir(), "model-weights"), hub, nil)
	if err := stack.reconciler.Reconcile(context.Background(), huggingFaceDesiredState(t, 1)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if outcomes := stack.reconciler.SpecOutcomes(); len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want one clean enqueue", outcomes)
	}
	stack.queue.Start()
	defer stack.queue.Close()

	job := stack.waitForTerminalJob(t)
	if job.State != "completed" {
		t.Fatalf("job = %s (%v), want completed", job.State, job.ErrorMessage)
	}
	if job.Source.Provider != providers.HuggingFace || job.Source.Repository != "org/repo" ||
		job.Source.Revision != testRevision || job.Source.Selection == nil ||
		strings.Join(*job.Source.Selection, ",") != strings.Join(e2eFiles, ",") {
		t.Fatalf("job source = %+v, want the pinned Hugging Face snapshot persisted with the job", job.Source)
	}
	assertDownloaded(t, stack.destination())
	observation := stack.reconciler.Observe()
	if len(observation.Directories) != 1 || observation.Directories[0].Phase != modelweights.ResourcePhaseReady {
		t.Fatalf("observation = %+v, want the directory READY", observation.Directories)
	}
}

// expiringTransport answers the first request to a content network location
// with 403, the way an expired signed location is refused.
type expiringTransport struct {
	expired atomic.Bool
}

func (e *expiringTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasPrefix(request.URL.Path, "/cdn/") && e.expired.CompareAndSwap(false, true) {
		return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody, Header: http.Header{}, Request: request}, nil
	}
	return http.DefaultTransport.RoundTrip(request)
}

func TestAnExpiredContentNetworkLocationIsResolvedAgain(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	transport := &expiringTransport{}
	httpClient := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	stack := newDownloadStack(t, filepath.Join(t.TempDir(), "model-weights"), hub, httpClient)
	if err := stack.reconciler.Reconcile(context.Background(), huggingFaceDesiredState(t, 1)); err != nil {
		t.Fatal(err)
	}
	stack.queue.Start()
	defer stack.queue.Close()
	job := stack.waitForTerminalJob(t)
	if job.State != "completed" || !transport.expired.Load() {
		t.Fatalf("job = %s (%v), expired = %v; want the download to complete after the refusal", job.State, job.ErrorMessage, transport.expired.Load())
	}
	assertDownloaded(t, stack.destination())
}

func TestAFolderPlacedAheadOfTheDownloadIsTakenOverWithoutDownloading(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	root := filepath.Join(t.TempDir(), "model-weights")
	destination := filepath.Join(root, "huggingface", e2eWeightID(t))
	files := jevLikeFiles()
	for _, name := range e2eFiles {
		path := filepath.Join(destination, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, files[name].content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The content network refuses everything: a download would fail.
	refusing := &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if strings.HasPrefix(request.URL.Path, "/cdn/") || strings.HasPrefix(request.URL.Path, "/cache/") && request.Header.Get("Range") != "" {
				t.Errorf("the placed folder was downloaded again: %s", request.URL.Path)
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody, Header: http.Header{}, Request: request}, nil
			}
			return http.DefaultTransport.RoundTrip(request)
		}),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	stack := newDownloadStack(t, root, hub, refusing)
	if err := stack.reconciler.Reconcile(context.Background(), huggingFaceDesiredState(t, 1)); err != nil {
		t.Fatal(err)
	}
	stack.queue.Start()
	defer stack.queue.Close()
	job := stack.waitForTerminalJob(t)
	if job.State != "completed" {
		t.Fatalf("job = %s (%v), want the placed folder taken over", job.State, job.ErrorMessage)
	}
	assertDownloaded(t, destination)
}

// TestAPlacedFolderThatDiffersFromTheSourceIsRepaired: a folder placed by
// hand whose one shard has other bytes is taken over: the matching files
// are reused, only the differing shard is downloaded, and the destination
// ends as the source's snapshot. Nobody is asked to remove the directory.
func TestAPlacedFolderThatDiffersFromTheSourceIsRepaired(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	root := filepath.Join(t.TempDir(), "model-weights")
	destination := filepath.Join(root, "huggingface", e2eWeightID(t))
	if err := os.MkdirAll(filepath.Join(destination, "adapter_vllm"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := jevLikeFiles()
	for name, content := range map[string][]byte{
		"config.json":                            files["config.json"].content,
		"model-00001-of-00002.safetensors":       files["model-00001-of-00002.safetensors"].content,
		"model-00002-of-00002.safetensors":       []byte("second shard bytez"), // same size, other bytes
		"adapter_vllm/adapter_model.safetensors": files["adapter_vllm/adapter_model.safetensors"].content,
	} {
		if err := os.WriteFile(filepath.Join(destination, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The content network serves only the differing shard.
	var downloaded sync.Map
	counting := &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.Header.Get("Range") != "" {
				downloaded.Store(path.Base(request.URL.Path), true)
			}
			return http.DefaultTransport.RoundTrip(request)
		}),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	stack := newDownloadStack(t, root, hub, counting)
	if err := stack.reconciler.Reconcile(context.Background(), huggingFaceDesiredState(t, 1)); err != nil {
		t.Fatal(err)
	}
	stack.queue.Start()
	defer stack.queue.Close()
	job := stack.waitForTerminalJob(t)
	if job.State != "completed" {
		t.Fatalf("job = %s (%v), want the placed folder repaired", job.State, job.ErrorMessage)
	}
	assertDownloaded(t, destination)
	var names []string
	downloaded.Range(func(key, _ any) bool { names = append(names, key.(string)); return true })
	if len(names) != 1 || names[0] != "model-00002-of-00002.safetensors" {
		t.Fatalf("downloaded = %v, want only the differing shard", names)
	}
}

func TestAnInterruptedDownloadResumesAfterARestart(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	root := filepath.Join(t.TempDir(), "model-weights")
	// The first run: the content network stalls the second shard, and the
	// node stops while it is in flight.
	stalled := make(chan struct{})
	release := make(chan struct{})
	var stalledOnce atomic.Bool
	stalling := &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if strings.HasSuffix(request.URL.Path, "model-00002-of-00002.safetensors") && strings.HasPrefix(request.URL.Path, "/cdn/") {
				if stalledOnce.CompareAndSwap(false, true) {
					close(stalled)
				}
				select {
				case <-release:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
			}
			return http.DefaultTransport.RoundTrip(request)
		}),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	first := newDownloadStack(t, root, hub, stalling)
	if err := first.reconciler.Reconcile(context.Background(), huggingFaceDesiredState(t, 1)); err != nil {
		t.Fatal(err)
	}
	first.queue.Start()
	<-stalled
	first.queue.Close() // the node stops mid-download: the job is released, not failed
	close(release)

	second := newDownloadStack(t, root, hub, nil)
	jobs, err := second.queueStore.List(10)
	if err != nil || len(jobs) != 1 || jobs[0].State != "queued" || jobs[0].Source.Provider != providers.HuggingFace {
		t.Fatalf("jobs after the restart = %+v (%v), want the one job queued with its Hugging Face source", jobs, err)
	}
	if err := second.reconciler.Reconcile(context.Background(), huggingFaceDesiredState(t, 1)); err != nil {
		t.Fatal(err)
	}
	second.queue.Start()
	defer second.queue.Close()
	job := second.waitForTerminalJob(t)
	if job.State != "completed" || job.RunCount < 2 {
		t.Fatalf("job = %s after %d runs (%v), want it completed by the second run", job.State, job.RunCount, job.ErrorMessage)
	}
	assertDownloaded(t, second.destination())
}

// TestARenamedRepositoryDownloadsUnderTheCacheKeyItsProfileNames: the deploy
// profile names the repository's old name, the hub answers it with a rename
// to org/repo, and the download completes from the new name into the
// directory of the cache key the old name gives, with the old name kept on
// the job.
func TestARenamedRepositoryDownloadsUnderTheCacheKeyItsProfileNames(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	hub.oldRepository = "org/previous-name"
	stack := newDownloadStack(t, filepath.Join(t.TempDir(), "model-weights"), hub, nil)
	source := e2eSourceOf("org/previous-name")
	_, cacheKey, err := providers.FromProtobuf(source)
	if err != nil {
		t.Fatalf("providers.FromProtobuf() error = %v", err)
	}
	if !strings.HasPrefix(cacheKey, "org--previous-name--commit-") {
		t.Fatalf("cache key = %q, want the one the deploy profile's repository gives", cacheKey)
	}
	desired := &platformv1.DesiredState{
		DesiredStateRevision: 1,
		ModelStorage:         &platformv1.ModelStorageSpec{VerifySignatures: false},
		ModelWeights:         []*platformv1.ModelWeightSpec{{ModelWeightsCacheKey: cacheKey, Source: source}},
	}
	if err := stack.reconciler.Reconcile(context.Background(), desired); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	stack.queue.Start()
	defer stack.queue.Close()

	job := stack.waitForTerminalJob(t)
	if job.State != "completed" {
		t.Fatalf("job = %s (%v), want the download completed through the rename", job.State, job.ErrorMessage)
	}
	if job.Source.Repository != "org/previous-name" || job.Source.Revision != testRevision {
		t.Fatalf("job source = %+v, want the deploy profile's repository and the pinned commit", job.Source)
	}
	assertDownloaded(t, filepath.Join(stack.root, "huggingface", cacheKey))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// gatedDesiredState is huggingFaceDesiredState with the Hugging Face access
// token the control plane sends, empty for none.
func gatedDesiredState(t *testing.T, revision uint64, accessToken string) *platformv1.DesiredState {
	t.Helper()
	desiredState := huggingFaceDesiredState(t, revision)
	if accessToken != "" {
		desiredState.HuggingfaceAccessToken = &accessToken
	}
	return desiredState
}

// TestAGatedRepositoryDownloadsWithTheAccessTokenOfTheDesiredState: the
// token the desired state carries reaches every request to the hub (the
// file list, the resolve answers, the bytes of a file the hub itself
// serves), never the content network on another host, and no file this
// node writes.
func TestAGatedRepositoryDownloadsWithTheAccessTokenOfTheDesiredState(t *testing.T) {
	hub := gatedHub(t)
	network := newContentNetwork(t, hub)
	directory := t.TempDir()
	stack := newDownloadStack(t, filepath.Join(directory, "model-weights"), hub, nil)
	if err := stack.reconciler.Reconcile(context.Background(), gatedDesiredState(t, 1, probeAccessToken)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	stack.queue.Start()
	defer stack.queue.Close()

	job := stack.waitForTerminalJob(t)
	if job.State != "completed" {
		t.Fatalf("job = %s (%v), want the gated repository downloaded with the token", job.State, pointerText(job.ErrorMessage))
	}
	assertDownloaded(t, stack.destination())

	// The hub refuses every request without the token, the ranged reads of
	// config.json (a file it serves itself) included: the completed download
	// is the proof that the grant of such a file carries it.
	assertEveryRequestCarries(t, "the hub", hub.requests(), "Bearer "+probeAccessToken)
	assertEveryRequestCarries(t, "the content network on another host", network.requests(), "")

	// Nothing this node wrote holds the token: not the download's durable
	// rows, not a downloaded file, not a staging file.
	// A file the running queue removes between the listing and the read (a
	// database's journal) is not a file to check.
	err := filepath.WalkDir(directory, func(name string, entry os.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		content, err := os.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.Contains(string(content), probeAccessToken) {
			t.Errorf("%s holds the access token", name)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("could not read the files this node wrote: %v", err)
	}
}

// TestAGatedRepositoryWithoutAnAccessTokenFailsWithWhereToStoreOne: the
// download's stored failure is the operator message with its next steps.
func TestAGatedRepositoryWithoutAnAccessTokenFailsWithWhereToStoreOne(t *testing.T) {
	hub := gatedHub(t)
	stack := newDownloadStack(t, filepath.Join(t.TempDir(), "model-weights"), hub, nil)
	if err := stack.reconciler.Reconcile(context.Background(), gatedDesiredState(t, 1, "")); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	stack.queue.Start()
	defer stack.queue.Close()

	job := stack.waitForTerminalJob(t)
	message := pointerText(job.ErrorMessage)
	if job.State != "failed" {
		t.Fatalf("job = %s (%s), want the gated repository refused without a token", job.State, message)
	}
	if !strings.HasPrefix(message, "Hugging Face refused repository org/repo at commit "+testRevision+".\n") {
		t.Fatalf("the download's failure =\n%s\nwant the refusal's own message, not one set inside another", message)
	}
	for _, want := range []string{
		"\nCause:   HTTP 401 (",
		"This inference node has no Hugging Face access token from the control plane.",
		"On the control plane, enter the token under " + settingLocationText + ".",
		"Retry the download under Downloads.",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("the download's failure =\n%s\nwant it to name %q", message, want)
		}
	}
	assertEveryRequestCarries(t, "the hub", hub.requests(), "")
}

// TestTheReconcilerAnswersTheAccessTokenOfTheNewestDesiredState: the token
// the Hugging Face source reads follows every desired state, a cleared one
// included.
func TestTheReconcilerAnswersTheAccessTokenOfTheNewestDesiredState(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	stack := newDownloadStack(t, filepath.Join(t.TempDir(), "model-weights"), hub, nil)
	stack.queue.Start()
	defer stack.queue.Close()
	if got := stack.reconciler.HuggingFaceAccessToken(); got != "" {
		t.Fatalf("before any desired state the reconciler answers a token of %d characters, want none", len(got))
	}
	const replacement = "hf_probeAnotherNotRealToken9876543210"
	for _, step := range []struct {
		revision    uint64
		accessToken string
	}{
		{1, probeAccessToken}, {2, replacement}, {3, ""}, {4, probeAccessToken},
	} {
		if err := stack.reconciler.Reconcile(context.Background(), gatedDesiredState(t, step.revision, step.accessToken)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if got := stack.reconciler.HuggingFaceAccessToken(); got != step.accessToken {
			t.Fatalf("after revision %d the reconciler answers a token of %d characters, want the desired state's (%d characters)",
				step.revision, len(got), len(step.accessToken))
		}
	}
}

func pointerText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
