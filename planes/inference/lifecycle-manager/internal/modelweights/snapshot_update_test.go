// The model weight snapshot updates, scenario by scenario
// (docs/architecture/model-weight-providers.md, "A changed snapshot: the update"): every pull runs the
// real PullJob against the real durable queue and a real HTTP origin that
// counts what it serves, so each test asserts what was downloaded, what was
// reused, and what is on disk.

package modelweights

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// snapshotOrigin serves one published snapshot at a time and counts the
// bytes it serves per file.
type snapshotOrigin struct {
	server *httptest.Server
	mu     sync.Mutex
	files  map[string][]byte
	served map[string]int64
}

func newSnapshotOrigin(t *testing.T) *snapshotOrigin {
	t.Helper()
	origin := &snapshotOrigin{files: map[string][]byte{}, served: map[string]int64{}}
	origin.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relative := strings.TrimPrefix(r.URL.Path, "/objects/")
		origin.mu.Lock()
		content, ok := origin.files[relative]
		origin.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		var start, end int64 = 0, int64(len(content)) - 1
		if header := r.Header.Get("Range"); header != "" {
			if _, err := fmt.Sscanf(header, "bytes=%d-%d", &start, &end); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		if len(content) == 0 {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		origin.mu.Lock()
		origin.served[relative] += end - start + 1
		origin.mu.Unlock()
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[start : end+1])
	}))
	t.Cleanup(origin.server.Close)
	return origin
}

// publish replaces what the origin serves.
func (o *snapshotOrigin) publish(files map[string][]byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.files = map[string][]byte{}
	for path, content := range files {
		o.files[path] = content
	}
}

// servedAndReset returns the bytes served per file since the last call.
func (o *snapshotOrigin) servedAndReset() map[string]int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	served := o.served
	o.served = map[string]int64{}
	return served
}

// updateHarness is one cached file set directory with its durable queue.
type updateHarness struct {
	t           *testing.T
	root        string
	destination string
	queue       *downloadqueue.Store
	adapter     *StoreAdapter
	origin      *snapshotOrigin
	location    *Location
	shouldStop  func() bool
	withBlobs   bool
}

func newUpdateHarness(t *testing.T) *updateHarness {
	t.Helper()
	root := filepath.Join(t.TempDir(), "model-weights")
	if err := os.MkdirAll(filepath.Join(root, "onprem-ai"), 0o755); err != nil {
		t.Fatal(err)
	}
	queue, err := downloadqueue.Open(filepath.Join(root, QueueDatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queue.Close() })
	return &updateHarness{
		t: t, root: root, destination: filepath.Join(root, "onprem-ai", "model"),
		queue: queue, adapter: NewStoreAdapter(queue), origin: newSnapshotOrigin(t),
		location: NewLocation(root), shouldStop: func() bool { return false }, withBlobs: true,
	}
}

// snapshotOf is the immutable snapshot of a file set, as the snapshot walk
// builds it.
func snapshotOf(files map[string][]byte) *SnapshotData {
	var snapshotFiles []SnapshotFile
	for path, content := range files {
		digest := fmt.Sprintf("%x", sha256.Sum256(content))
		snapshotFiles = append(snapshotFiles, SnapshotFile{
			ObjectPath: path, RelativePath: path, Size: int64(len(content)), SourceID: "src", SHA256: &digest,
		})
	}
	return NewSnapshot("model", snapshotFiles)
}

// pull publishes files, enqueues and claims a job for the destination,
// saves its snapshot, and runs PullJob once.
func (h *updateHarness) pull(files map[string][]byte) (downloadqueue.DownloadJob, error) {
	h.t.Helper()
	h.origin.publish(files)
	job, token := h.claimNewJob(files)
	err := h.run(job.ID, token)
	current, getErr := h.queue.Get(job.ID)
	if getErr != nil {
		h.t.Fatal(getErr)
	}
	return current, err
}

// claimNewJob enqueues a job for the destination (dismissing a terminal
// predecessor the way the reconciler's check does), claims it and saves the
// snapshot of files.
func (h *updateHarness) claimNewJob(files map[string][]byte) (downloadqueue.DownloadJob, string) {
	h.t.Helper()
	if previous, err := h.queue.ListByDestinations(h.destination); err == nil {
		for _, job := range previous {
			if isTerminalJobState(job.State) {
				if err := h.queue.Dismiss(job.ID); err != nil {
					h.t.Fatal(err)
				}
			}
		}
	}
	job, err := h.queue.Enqueue(onpremAiQueueSource("model"), h.destination)
	if err != nil {
		h.t.Fatal(err)
	}
	claimed, token, err := h.queue.Claim("___probe___worker", 120)
	if err != nil || claimed.ID != job.ID {
		h.t.Fatalf("Claim() = %v, %v", claimed.ID, err)
	}
	snapshot := snapshotOf(files)
	if err := h.adapter.SaveSnapshot(job.ID, token, *snapshot); err != nil {
		h.t.Fatal(err)
	}
	return claimed, token
}

// run executes PullJob for one claimed job.
func (h *updateHarness) run(jobID, token string) error {
	h.t.Helper()
	fetchAccess := func(_ context.Context, _, objectPath string) (*AccessGrant, error) {
		h.origin.mu.Lock()
		content, ok := h.origin.files[objectPath]
		h.origin.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("no such object %s", objectPath)
		}
		return &AccessGrant{URL: h.origin.server.URL + "/objects/" + objectPath, SourceID: "src", Size: int64(len(content))}, nil
	}
	options := PullOptions{Location: h.location}
	if h.withBlobs {
		options.Blobs = newBlobStore(h.root)
	}
	return PullJob(context.Background(), h.origin.server.Client(), h.adapter, jobID, token, h.destination,
		fetchAccess, nil, true, false, nil, nil, nil, 64*1024, 2, 2, h.shouldStop, options)
}

// finish completes a job the way the manager does after a successful pull.
func (h *updateHarness) finish(job downloadqueue.DownloadJob) {
	h.t.Helper()
	if job.ClaimToken == nil {
		h.t.Fatalf("job %s holds no claim", job.ID)
	}
	if err := h.queue.Finish(job.ID, *job.ClaimToken, "completed", nil, nil); err != nil {
		h.t.Fatal(err)
	}
}

// mustPull pulls and finishes a job that must succeed.
func (h *updateHarness) mustPull(files map[string][]byte) downloadqueue.DownloadJob {
	h.t.Helper()
	job, err := h.pull(files)
	if err != nil {
		h.t.Fatalf("PullJob() error = %v", err)
	}
	h.finish(job)
	return job
}

// assertOnDisk checks that the destination holds exactly files (plus
// SHA256SUMS) with their content.
func (h *updateHarness) assertOnDisk(files map[string][]byte) {
	h.t.Helper()
	var onDisk []string
	err := filepath.WalkDir(h.destination, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			h.t.Fatalf("%s is a symbolic link; a model weight directory holds ordinary files", path)
		}
		if !entry.IsDir() {
			relative, _ := filepath.Rel(h.destination, path)
			onDisk = append(onDisk, filepath.ToSlash(relative))
		}
		return nil
	})
	if err != nil {
		h.t.Fatal(err)
	}
	var want []string
	for path := range files {
		want = append(want, path)
	}
	want = append(want, "SHA256SUMS")
	slices.Sort(onDisk)
	slices.Sort(want)
	if !slices.Equal(onDisk, want) {
		h.t.Fatalf("files on disk = %v, want %v", onDisk, want)
	}
	for path, content := range files {
		got, err := os.ReadFile(filepath.Join(h.destination, path))
		if err != nil || string(got) != string(content) {
			h.t.Fatalf("%s on disk = %q (%v), want %q", path, got, err, content)
		}
	}
}

// replacedDirectories lists the replaced directories beside the destination.
func (h *updateHarness) replacedDirectories() []string {
	h.t.Helper()
	entries, err := os.ReadDir(filepath.Dir(h.destination))
	if err != nil {
		h.t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if _, _, ok := parseReplacedName(entry.Name()); ok {
			names = append(names, entry.Name())
		}
	}
	return names
}

func bytesOf(size int, seed byte) []byte {
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i%251) ^ seed
	}
	return content
}

func copyFiles(files map[string][]byte) map[string][]byte {
	result := map[string][]byte{}
	for path, content := range files {
		result[path] = content
	}
	return result
}

// baseSnapshot is a model of two large files and a config.
func baseSnapshot() map[string][]byte {
	return map[string][]byte{
		"model-00001-of-00002.safetensors": bytesOf(200*1024, 1),
		"model-00002-of-00002.safetensors": bytesOf(150*1024, 2),
		"config.json":                      []byte(`{"model_type":"test"}`),
	}
}

// TestUpdateA1TheSameSnapshotCompletesWithoutDownloading: a pull of the
// snapshot the directory holds downloads nothing and leaves no staging.
func TestUpdateA1TheSameSnapshotCompletesWithoutDownloading(t *testing.T) {
	h := newUpdateHarness(t)
	files := baseSnapshot()
	h.mustPull(files)
	h.origin.servedAndReset()

	h.mustPull(files)
	if served := h.origin.servedAndReset(); len(served) != 0 {
		t.Fatalf("served = %v, want nothing downloaded for the same snapshot", served)
	}
	h.assertOnDisk(files)
	if replaced := h.replacedDirectories(); len(replaced) != 0 {
		t.Fatalf("replaced directories = %v, want none for the same snapshot", replaced)
	}
}

// TestUpdateA2A3A4A5TheChangedSnapshotDownloadsOnlyWhatChanged: a file
// added (README.md), a file renamed (.source.json -> .provenance.json is
// spelled here as source.json -> provenance.json, hidden paths being
// refused by the snapshot's own validation), a file removed, and a file
// replaced: only the added and the replaced file are downloaded, and the
// directory holds exactly the new snapshot.
func TestUpdateA2A3A4A5TheChangedSnapshotDownloadsOnlyWhatChanged(t *testing.T) {
	h := newUpdateHarness(t)
	old := baseSnapshot()
	old["source.json"] = []byte(`{"source":"x"}`)
	old["tokenizer.json"] = bytesOf(30*1024, 3)
	h.mustPull(old)
	h.origin.servedAndReset()

	updated := copyFiles(old)
	updated["README.md"] = []byte("# the model\n")                // A2 added
	updated["provenance.json"] = updated["source.json"]           // A3 renamed
	delete(updated, "source.json")                                //
	delete(updated, "tokenizer.json")                             // A4 removed
	updated["config.json"] = []byte(`{"model_type":"corrected"}`) // A5 replaced
	h.mustPull(updated)

	served := h.origin.servedAndReset()
	var downloaded []string
	for path := range served {
		downloaded = append(downloaded, path)
	}
	slices.Sort(downloaded)
	if strings.Join(downloaded, ",") != "README.md,config.json" {
		t.Fatalf("downloaded = %v, want only the added README.md and the replaced config.json", downloaded)
	}
	h.assertOnDisk(updated)
}

// TestUpdateA6EveryFileReplacedIsAFullDownloadBesideTheOld: a new model
// under the same id downloads everything, and the old directory is kept as
// the replaced directory until the cleanup removes it.
func TestUpdateA6EveryFileReplacedIsAFullDownloadBesideTheOld(t *testing.T) {
	h := newUpdateHarness(t)
	h.mustPull(baseSnapshot())
	h.origin.servedAndReset()

	replacement := map[string][]byte{"weights.safetensors": bytesOf(100*1024, 9)}
	h.mustPull(replacement)
	if served := h.origin.servedAndReset(); served["weights.safetensors"] != 100*1024 {
		t.Fatalf("served = %v, want the whole new file", served)
	}
	h.assertOnDisk(replacement)
	if replaced := h.replacedDirectories(); len(replaced) != 1 {
		t.Fatalf("replaced directories = %v, want the previous directory kept for the cleanup", replaced)
	}
}

// TestUpdateA7A8IdenticalContentIsStoredOnce: two files with the same
// content in one snapshot are one file on disk, and a file another model
// already holds is linked, not downloaded.
func TestUpdateA7A8IdenticalContentIsStoredOnce(t *testing.T) {
	h := newUpdateHarness(t)
	shared := bytesOf(80*1024, 5)
	first := map[string][]byte{"a/tokenizer.json": shared, "b/tokenizer.json": shared, "config.json": []byte("{}")}
	h.mustPull(first)
	h.origin.servedAndReset()
	a, _ := os.Stat(filepath.Join(h.destination, "a", "tokenizer.json"))
	b, _ := os.Stat(filepath.Join(h.destination, "b", "tokenizer.json"))
	if !os.SameFile(a, b) {
		t.Fatal("two files with one content are two files on disk; want one (A7)")
	}

	// A second model holding the same tokenizer: linked from the store.
	other := filepath.Join(h.root, "onprem-ai", "other")
	h.destination = other
	second := map[string][]byte{"tokenizer.json": shared, "weights.bin": bytesOf(10*1024, 6)}
	h.mustPull(second)
	served := h.origin.servedAndReset()
	if served["tokenizer.json"] != 0 || served["weights.bin"] != 10*1024 {
		t.Fatalf("served = %v, want the shared tokenizer linked and only weights.bin downloaded (A8)", served)
	}
	c, _ := os.Stat(filepath.Join(other, "tokenizer.json"))
	if !os.SameFile(a, c) {
		t.Fatal("the shared tokenizer of the second model is another file on disk; want the stored one")
	}
}

// TestUpdateA9A10EmptyFilesAndNestedPaths: a 0-byte file and nested paths
// update like any other file.
func TestUpdateA9A10EmptyFilesAndNestedPaths(t *testing.T) {
	h := newUpdateHarness(t)
	old := map[string][]byte{"transformer/model.safetensors": bytesOf(70*1024, 7), "empty.txt": {}}
	h.mustPull(old)
	h.origin.servedAndReset()
	updated := copyFiles(old)
	updated["transformer/extra/empty.json"] = []byte{}
	updated["vae/model.safetensors"] = bytesOf(20*1024, 8)
	h.mustPull(updated)
	if served := h.origin.servedAndReset(); served["transformer/model.safetensors"] != 0 {
		t.Fatalf("served = %v, want the unchanged nested file reused", served)
	}
	h.assertOnDisk(updated)
}

// TestUpdateB1AnInterruptedUpdateResumesFromWhatItHas: an update stopped
// after it linked the held files resumes and downloads only the rest.
func TestUpdateB1AnInterruptedUpdateResumesFromWhatItHas(t *testing.T) {
	h := newUpdateHarness(t)
	old := baseSnapshot()
	h.mustPull(old)
	h.origin.servedAndReset()

	updated := copyFiles(old)
	updated["added.bin"] = bytesOf(120*1024, 11)
	h.origin.publish(updated)
	job, token := h.claimNewJob(updated)
	calls := 0
	h.shouldStop = func() bool { calls++; return calls > 4 } // stop during the downloads
	if err := h.run(job.ID, token); err == nil {
		t.Fatal("the stopped update reported success")
	}
	h.assertOnDisk(old) // the current directory is untouched
	h.shouldStop = func() bool { return false }
	if err := h.run(job.ID, token); err != nil {
		t.Fatalf("the resumed update: %v", err)
	}
	h.assertOnDisk(updated)
	if served := h.origin.servedAndReset(); served["model-00001-of-00002.safetensors"] != 0 {
		t.Fatalf("served = %v, want the held files never downloaded", served)
	}
}

// TestUpdateB4B5ACrashBetweenTheRenamesIsFinishedAtStart: a crash after the
// current directory moved aside and before the staged one moved in leaves
// no directory at the path; the start's recovery puts the staged snapshot
// there. Without a staged directory it puts the previous one back.
func TestUpdateB4B5ACrashBetweenTheRenamesIsFinishedAtStart(t *testing.T) {
	for _, stagedComplete := range []bool{true, false} {
		t.Run(fmt.Sprintf("staged=%v", stagedComplete), func(t *testing.T) {
			h := newUpdateHarness(t)
			old := baseSnapshot()
			h.mustPull(old)
			updated := copyFiles(old)
			updated["README.md"] = []byte("new")

			// Stage the update fully, then crash between the renames.
			h.origin.publish(updated)
			job, token := h.claimNewJob(updated)
			staging := stagingDirectory(h.destination, job.ID)
			replaced := replacedDirectory(h.destination, job.ID)
			// Run the pull up to the swap by holding the swap's lock: the
			// staged directory is complete when PullJob blocks on it.
			release := h.location.HoldDirectories()
			done := make(chan error, 1)
			go func() { done <- h.run(job.ID, token) }()
			waitForFile(t, filepath.Join(staging, "SHA256SUMS"))
			// The process dies here: emulate the first rename only.
			if err := os.Rename(h.destination, replaced); err != nil {
				t.Fatal(err)
			}
			if !stagedComplete {
				if err := os.RemoveAll(staging); err != nil {
					t.Fatal(err)
				}
			}
			// The goroutine is abandoned with the crashed process; unblock
			// it so it ends (its own renames now fail, which is fine).
			release()
			<-done

			if err := RecoverInterruptedSwaps(h.root); err != nil {
				t.Fatalf("RecoverInterruptedSwaps() error = %v", err)
			}
			if stagedComplete {
				h.assertOnDisk(updated)
			} else {
				h.assertOnDisk(old)
			}
		})
	}
}

// waitForFile waits for a file the pull writes on another goroutine: the
// pull has no join before the swap's lock, so this is the sanctioned
// deadline-bounded poll.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	testwait.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, "the staged "+filepath.Base(path)+" to be written")
}

// TestUpdateC1C2AReplicaStartHoldsTheSwap: a swap waits while a replica
// start holds the directories, and a running replica's directory (the
// bind mount holds the directory, not the path) is the replaced one after
// the swap, complete.
func TestUpdateC1C2AReplicaStartHoldsTheSwap(t *testing.T) {
	h := newUpdateHarness(t)
	old := baseSnapshot()
	h.mustPull(old)
	// The running replica's open directory: the inode the mount holds.
	mounted, err := os.Open(h.destination)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mounted.Close() }()

	updated := copyFiles(old)
	updated["README.md"] = []byte("new")
	h.origin.publish(updated)
	job, token := h.claimNewJob(updated)
	release := h.location.HoldDirectories()
	done := make(chan error, 1)
	go func() { done <- h.run(job.ID, token) }()
	waitForFile(t, filepath.Join(stagingDirectory(h.destination, job.ID), "SHA256SUMS"))
	select {
	case err := <-done:
		t.Fatalf("the swap ran while a replica start held the directories: %v", err)
	default:
	}
	h.assertOnDisk(old) // C2: a start during staging sees the current snapshot
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.assertOnDisk(updated) // C3: a start after the swap sees the new one
	// C1: the directory the replica holds is complete and unchanged.
	names, err := mounted.Readdirnames(-1)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "SHA256SUMS,config.json,model-00001-of-00002.safetensors,model-00002-of-00002.safetensors" {
		t.Fatalf("the running replica's directory holds %v, want the old snapshot unchanged", names)
	}
}

// TestUpdateC5C6TheReplacedDirectoryGoesOnceNoReplicaUsesIt: the cleanup
// keeps a replaced directory while a replica that resolved it before the
// swap runs, and removes it once that replica is gone; a replica started
// after the swap does not hold it.
func TestUpdateC5C6TheReplacedDirectoryGoesOnceNoReplicaUsesIt(t *testing.T) {
	h := newUpdateHarness(t)
	h.mustPull(baseSnapshot())
	before := time.Now().Add(-time.Minute)
	uses := []DirectoryUse{{ModelWeightDirectory: "onprem-ai/model", StartedAt: &before}}
	var mu sync.Mutex
	h.location.SetDirectoryUsers(func() []DirectoryUse { mu.Lock(); defer mu.Unlock(); return slices.Clone(uses) })
	reconciler := NewReconciler(h.location, openReconcilerState(t), nil)

	updated := baseSnapshot()
	updated["README.md"] = []byte("new")
	h.mustPull(updated)
	result, err := reconciler.CleanUp()
	if err != nil || len(result.KeptDirectories) != 1 || len(result.RemovedDirectories) != 0 {
		t.Fatalf("CleanUp() = %+v, %v; want the replaced directory kept for the running replica", result, err)
	}

	// The replica restarts after the swap: it holds the new directory.
	after := time.Now().Add(time.Second)
	mu.Lock()
	uses = []DirectoryUse{{ModelWeightDirectory: "onprem-ai/model", StartedAt: &after}}
	mu.Unlock()
	result, err = reconciler.CleanUp()
	if err != nil || len(result.RemovedDirectories) != 1 {
		t.Fatalf("CleanUp() = %+v, %v; want the replaced directory removed", result, err)
	}
	if replaced := h.replacedDirectories(); len(replaced) != 0 {
		t.Fatalf("replaced directories = %v, want none left", replaced)
	}
	// Without a source of uses, nothing is removed (the CLI's case).
	h.location.SetDirectoryUsers(nil)
	h.mustPull(baseSnapshot())
	result, _ = reconciler.CleanUp()
	if len(result.RemovedDirectories) != 0 {
		t.Fatalf("CleanUp() removed %v without knowing which replicas run", result.RemovedDirectories)
	}
}

// TestUpdateC8AnEngineProcessHoldsTheSwapBack: an engine process on the
// host reads its files by path, so the update stays staged and the swap
// waits until it stops.
func TestUpdateC8AnEngineProcessHoldsTheSwapBack(t *testing.T) {
	h := newUpdateHarness(t)
	old := baseSnapshot()
	h.mustPull(old)
	h.location.SetDirectoryUsers(func() []DirectoryUse {
		return []DirectoryUse{{ModelWeightDirectory: "onprem-ai/model", DirectProcess: true}}
	})
	updated := copyFiles(old)
	updated["README.md"] = []byte("new")
	job, err := h.pull(updated)
	var transfer *transferError
	if !errors.As(err, &transfer) || !transfer.Retryable || !strings.Contains(err.Error(), "switches to the new snapshot on its own") {
		t.Fatalf("error = %v, want the retryable hold naming the engine", err)
	}
	h.assertOnDisk(old)
	// The engine stops: the next attempt (a new claim, as the manager's
	// retry makes) swaps, downloading nothing.
	h.location.SetDirectoryUsers(func() []DirectoryUse { return nil })
	h.origin.servedAndReset()
	if err := h.queue.ScheduleRetry(job.ID, *job.ClaimToken, 0, "download-failed", err.Error()); err != nil {
		t.Fatal(err)
	}
	reclaimed, token, err := h.queue.Claim("___probe___worker", 120)
	if err != nil || reclaimed.ID != job.ID {
		t.Fatalf("Claim() = %v, %v", reclaimed.ID, err)
	}
	if err := h.run(job.ID, token); err != nil {
		t.Fatalf("the swap after the engine stopped: %v", err)
	}
	h.assertOnDisk(updated)
	if served := h.origin.servedAndReset(); len(served) != 0 {
		t.Fatalf("served = %v, want the staged update reused", served)
	}
}

// TestUpdateD1D7D8TheContentStore: the cleanup removes a blob no model
// weight directory names, never one that is named; deleting the whole store
// by hand loses nothing and the next pull fills it again.
func TestUpdateD1D7D8TheContentStore(t *testing.T) {
	h := newUpdateHarness(t)
	h.location.SetDirectoryUsers(func() []DirectoryUse { return nil })
	reconciler := NewReconciler(h.location, openReconcilerState(t), nil)
	files := baseSnapshot()
	h.mustPull(files)
	blobs := newBlobStore(h.root)
	configDigest := fmt.Sprintf("%x", sha256.Sum256(files["config.json"]))
	if _, ok := blobs.lookup(configDigest, int64(len(files["config.json"]))); !ok {
		t.Fatal("the verified config.json is not in the content store")
	}

	// D7: the store deleted by hand; the model is unchanged and the next
	// pull refills the store without downloading.
	if err := os.RemoveAll(filepath.Join(h.root, blobDirectoryName)); err != nil {
		t.Fatal(err)
	}
	h.assertOnDisk(files)
	h.origin.servedAndReset()
	h.mustPull(files)
	if served := h.origin.servedAndReset(); len(served) != 0 {
		t.Fatalf("served = %v, want nothing downloaded after the store was deleted", served)
	}
	if _, ok := blobs.lookup(configDigest, int64(len(files["config.json"]))); !ok {
		t.Fatal("the pull did not refill the content store")
	}

	// D8: a replaced config's blob goes once no directory names it.
	updated := copyFiles(files)
	updated["config.json"] = []byte(`{"model_type":"v2"}`)
	h.mustPull(updated)
	if _, err := reconciler.CleanUp(); err != nil {
		t.Fatal(err)
	}
	if _, ok := blobs.lookup(configDigest, int64(len(files["config.json"]))); ok {
		t.Fatal("the blob of the replaced config.json survived the cleanup")
	}
	weightsDigest := fmt.Sprintf("%x", sha256.Sum256(files["model-00001-of-00002.safetensors"]))
	if _, ok := blobs.lookup(weightsDigest, 200*1024); !ok {
		t.Fatal("the cleanup removed a blob the model still names")
	}
}

// TestUpdateD3AShortageOfSpaceWaitsWithTheAmount: an update whose downloads
// do not fit fails retryable with the amount, and the current directory is
// untouched. The check counts only the bytes to download.
func TestUpdateD3AShortageOfSpaceWaitsWithTheAmount(t *testing.T) {
	staging := t.TempDir()
	available, known := availableBytes(staging)
	if !known {
		t.Skip("this platform reports no free space")
	}
	pending := []File{{RelativePath: "huge.bin", ExpectedSize: available + 1}}
	err := ensureSpaceFor(nil, staging, pending)
	var transfer *transferError
	if !errors.As(err, &transfer) || !transfer.Retryable || !strings.Contains(err.Error(), "continues on its own") {
		t.Fatalf("error = %v, want the retryable shortage with the next step", err)
	}
	if err := ensureSpaceFor(nil, staging, []File{{RelativePath: "small.bin", ExpectedSize: 1}}); err != nil {
		t.Fatalf("a small download was refused: %v", err)
	}
	if err := ensureSpaceFor(nil, staging, nil); err != nil {
		t.Fatalf("an update that downloads nothing was refused: %v", err)
	}
}

// TestUpdateD6E2E6LocalDamageIsRepaired: a file edited, truncated, or
// replaced on disk (and the store's blob damaged) is never trusted: the
// next pull downloads it again, the job's history says what was repaired,
// and the result is the snapshot.
func TestUpdateD6E2E6LocalDamageIsRepaired(t *testing.T) {
	h := newUpdateHarness(t)
	files := baseSnapshot()
	h.mustPull(files)
	// The file and its blob are one file: damage it in place.
	damaged := filepath.Join(h.destination, "model-00002-of-00002.safetensors")
	handle, err := os.OpenFile(damaged, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.WriteAt([]byte("bit rot"), 1000); err != nil {
		t.Fatal(err)
	}
	_ = handle.Close()
	// And truncate another.
	if err := os.Truncate(filepath.Join(h.destination, "config.json"), 3); err != nil {
		t.Fatal(err)
	}
	h.origin.servedAndReset()
	job := h.mustPull(files)
	served := h.origin.servedAndReset()
	if served["model-00002-of-00002.safetensors"] != 150*1024 || served["config.json"] == 0 || served["model-00001-of-00002.safetensors"] != 0 {
		t.Fatalf("served = %v, want exactly the damaged files downloaded again", served)
	}
	h.assertOnDisk(files)
	history, err := h.queue.Errors(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var repaired string
	for _, entry := range history {
		if entry.ErrorType == "LocalFileRepaired" {
			repaired = entry.Message
		}
	}
	if !strings.Contains(repaired, "model-00002-of-00002.safetensors") {
		t.Fatalf("history = %+v, want the repair recorded with the file", history)
	}
}

// TestUpdateE5ADirectoryPlacedByHandIsTakenOver: a directory without
// SHA256SUMS whose files partly match: the matching files are reused, the
// rest downloaded, an extra file is not carried over, and the directory is
// the snapshot afterwards.
func TestUpdateE5ADirectoryPlacedByHandIsTakenOver(t *testing.T) {
	h := newUpdateHarness(t)
	files := baseSnapshot()
	if err := os.MkdirAll(h.destination, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string][]byte{
		"model-00001-of-00002.safetensors": files["model-00001-of-00002.safetensors"],
		"notes.txt":                        []byte("a developer's note"),
	} {
		if err := os.WriteFile(filepath.Join(h.destination, path), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h.mustPull(files)
	if served := h.origin.servedAndReset(); served["model-00001-of-00002.safetensors"] != 0 {
		t.Fatalf("served = %v, want the matching placed file reused", served)
	}
	h.assertOnDisk(files)
	replaced := h.replacedDirectories()
	if len(replaced) != 1 {
		t.Fatalf("replaced directories = %v, want the placed directory kept aside", replaced)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.destination), replaced[0], "notes.txt")); err != nil {
		t.Fatalf("the extra placed file was deleted instead of set aside: %v", err)
	}
}

// TestUpdateE1ASourceThatServesWrongBytesStopsAndKeepsTheCurrentFiles: a
// changed file the source serves with other bytes than its checksum fails
// the update; the current directory is untouched.
func TestUpdateE1ASourceThatServesWrongBytesStopsAndKeepsTheCurrentFiles(t *testing.T) {
	h := newUpdateHarness(t)
	old := baseSnapshot()
	h.mustPull(old)
	updated := copyFiles(old)
	updated["README.md"] = []byte("published")
	h.origin.publish(updated)
	job, token := h.claimNewJob(updated)
	h.origin.mu.Lock()
	h.origin.files["README.md"] = []byte("tampered!")
	h.origin.mu.Unlock()
	if err := h.run(job.ID, token); err == nil {
		t.Fatal("bytes that do not match the checksum were accepted")
	}
	h.assertOnDisk(old)
}

// TestUpdateF4WithoutHardLinksTheUpdateCopies: where a hard link cannot be
// made the update copies what the node holds; without the content store the
// result is the same snapshot.
func TestUpdateF4WithoutHardLinksTheUpdateCopies(t *testing.T) {
	h := newUpdateHarness(t)
	h.withBlobs = false
	old := baseSnapshot()
	h.mustPull(old)
	h.origin.servedAndReset()
	updated := copyFiles(old)
	updated["README.md"] = []byte("x")
	h.mustPull(updated)
	if served := h.origin.servedAndReset(); len(served) != 1 {
		t.Fatalf("served = %v, want only README.md", served)
	}
	h.assertOnDisk(updated)
	if _, err := os.Stat(filepath.Join(h.root, blobDirectoryName)); !os.IsNotExist(err) {
		t.Fatalf("the content store exists without its use: %v", err)
	}
}

// TestCopyFileReplacesThroughATemporaryName pins the copy used where hard
// links fail: the target appears complete, never partly written.
func TestCopyFileReplacesThroughATemporaryName(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "source")
	target := filepath.Join(directory, "target")
	if err := os.WriteFile(source, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(source, target); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "content" {
		t.Fatalf("target = %q", got)
	}
	if _, err := os.Stat(target + ".copying"); !os.IsNotExist(err) {
		t.Fatalf("the temporary name was left behind: %v", err)
	}
	a, _ := os.Stat(source)
	b, _ := os.Stat(target)
	if os.SameFile(a, b) {
		t.Fatal("copyFile linked instead of copying")
	}
}

// TestNodeEntriesOfNamesOnlyTheNodesOwn: the uninstall of a chosen model
// weights directory removes the content store, the note, and the hidden
// leftovers of tracked directories, nothing an operator placed.
func TestNodeEntriesOfNamesOnlyTheNodesOwn(t *testing.T) {
	names := []string{
		".blobs", "README.txt", "my-backups", ".downloads.sqlite",
		"onprem-ai/model", "onprem-ai/.model.replaced.job-1", "onprem-ai/.model.job-2.partial",
		"onprem-ai/.other.replaced.job-3", "onprem-ai/.hidden-by-operator",
	}
	got := NodeEntriesOf([]string{"onprem-ai/model"}, names)
	want := []string{".blobs", "README.txt", "onprem-ai/.model.replaced.job-1", "onprem-ai/.model.job-2.partial"}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("NodeEntriesOf() = %v, want %v", got, want)
	}
}

// TestUpdateThroughTheReconcilerAndTheManager is the issue's scenario end
// to end: a node holds a model; the publisher adds a README and renames a
// file; a newer revision more than an hour later checks the source; the
// real manager runs the update through the real queue; only the README is
// downloaded; the weight is READY before, during and after; the directory
// is the new snapshot; nothing asks an operator to delete anything.
func TestUpdateThroughTheReconcilerAndTheManager(t *testing.T) {
	ctx := context.Background()
	h := newUpdateHarness(t)
	stateStore := openReconcilerState(t)
	reconciler := NewReconciler(h.location, stateStore, nil)
	if err := reconciler.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	h.location.SetDirectoryUsers(func() []DirectoryUse { return nil })
	reconciler.SetQueue(&realQueueAdapter{store: h.queue, root: h.root})

	published := baseSnapshot()
	published["source.json"] = []byte(`{"source":"x"}`)
	h.origin.publish(published)
	config := DefaultManagerConfig()
	config.ChunkSize = 64 * 1024
	config.PollInterval = 20 * time.Millisecond
	fetchAccess := func(_ context.Context, _, objectPath string) (*AccessGrant, error) {
		h.origin.mu.Lock()
		content, ok := h.origin.files[objectPath]
		h.origin.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("no such object %s", objectPath)
		}
		return &AccessGrant{URL: h.origin.server.URL + "/objects/" + objectPath, SourceID: "src", Size: int64(len(content))}, nil
	}
	transfer := newTestJobTransfer(t, config, JobTransferDependencies{
		Store: h.adapter, HTTPClient: h.origin.server.Client(), VerifyChecksums: true,
		FetchSnapshot: func(context.Context, string, *providers.Selection) (*SnapshotData, error) {
			h.origin.mu.Lock()
			defer h.origin.mu.Unlock()
			return snapshotOf(h.origin.files), nil
		},
		FetchAccess: fetchAccess,
		Location:    h.location,
	})
	manager := newTestManager(t, config, h.adapter, transfer.Execute)
	manager.Start()

	now := time.Now()
	reconciler.now = func() time.Time { return now }
	desired := func(revision uint64) error {
		return reconciler.Reconcile(ctx, desiredStateWithWeights(revision, onpremWeightSpec("model")))
	}
	if err := desired(1); err != nil {
		t.Fatal(err)
	}
	waitForState := func(want string) downloadqueue.DownloadJob {
		var latest downloadqueue.DownloadJob
		testwait.Eventually(t, func() bool {
			jobs, err := h.queue.ListByDestinations(h.destination)
			if err != nil || len(jobs) == 0 {
				return false
			}
			latest = jobs[0]
			return latest.State == want || latest.State == "failed"
		}, "the model weight's download to be "+want)
		if latest.State != want {
			t.Fatalf("download state = %s (%v), want %s", latest.State, latest.ErrorMessage, want)
		}
		return latest
	}
	waitForState("completed")
	h.assertOnDisk(published)
	h.origin.servedAndReset()

	// The publisher corrects the model.
	updated := copyFiles(published)
	updated["README.md"] = []byte("# the model\n")
	updated["provenance.json"] = updated["source.json"]
	delete(updated, "source.json")
	h.origin.publish(updated)

	// A newer revision two hours later checks the source and updates.
	now = now.Add(2 * time.Hour)
	if err := desired(2); err != nil {
		t.Fatal(err)
	}
	if outcomes := reconciler.SpecOutcomes(); len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want the check to start cleanly", outcomes)
	}
	observation := reconciler.Observe()
	if len(observation.Directories) != 1 || observation.Directories[0].Phase != ResourcePhaseReady {
		t.Fatalf("directories = %+v, want the held model READY while its update runs", observation.Directories)
	}
	finished := waitForState("completed")
	h.assertOnDisk(updated)
	if served := h.origin.servedAndReset(); len(served) != 1 || served["README.md"] == 0 {
		t.Fatalf("served = %v, want only README.md downloaded", served)
	}
	reconciler.diskScanResult = nil
	observation = reconciler.Observe()
	if observation.Directories[0].Phase != ResourcePhaseReady {
		t.Fatalf("phase = %s, want READY after the update", observation.Directories[0].Phase)
	}
	for _, transfer := range observation.Transfers {
		if transfer.TransferID == finished.ID && transfer.StatusMessage != "Up to date" {
			t.Fatalf("status = %q, want the update reported up to date", transfer.StatusMessage)
		}
	}
	manager.Close()
}
