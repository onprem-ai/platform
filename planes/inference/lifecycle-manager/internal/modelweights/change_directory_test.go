package modelweights

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// failingSettingStore refuses to persist, the not-persisted path.
type failingSettingStore struct{}

func (failingSettingStore) SetCachedFileSetDirectory(context.Context, string, *audit.PreparedRecord) error {
	return errors.New("disk I/O error")
}

func requireChangeCode(t *testing.T, err error, code string) *ChangeDirectoryError {
	t.Helper()
	var refusal *ChangeDirectoryError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v (%T), want a ChangeDirectoryError %s", err, err, code)
	}
	if refusal.Code != code {
		t.Fatalf("code = %s (%s), want %s", refusal.Code, refusal.Message, code)
	}
	return refusal
}

func TestChangeDirectorySwitchesPersistsAndDeletesThePreviousDirectory(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	// The node's own download records do not count as held content.
	if err := os.WriteFile(filepath.Join(root, QueueDatabaseName), []byte("records"), 0o600); err != nil {
		t.Fatal(err)
	}
	reconciler.SetAuditRecorder(audit.NewRecorder(store))
	target := filepath.Join(t.TempDir(), "fast-disk", "model-weights")

	result, err := reconciler.ChangeDirectory(context.Background(), store, target)
	if err != nil {
		t.Fatalf("ChangeDirectory() error = %v", err)
	}
	if result.CachedFileSetDirectory != target || result.PreviousDirectory != root || result.PreviousDirectoryRemovalError != "" {
		t.Fatalf("result = %+v", result)
	}
	if reconciler.Location().Root() != target {
		t.Fatalf("location = %s, want %s", reconciler.Location().Root(), target)
	}
	if _, statErr := os.Stat(root); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the previous directory still exists: %v", statErr)
	}
	if info, statErr := os.Stat(target); statErr != nil || !info.IsDir() {
		t.Fatalf("the new directory was not created: %v", statErr)
	}
	// Only the layout note is written into the new directory: the write
	// probe is gone.
	if entries, _ := os.ReadDir(target); len(entries) != 1 || entries[0].Name() != readmeName {
		t.Fatalf("the new directory holds %v, want only %s (the write probe left behind?)", entries, readmeName)
	}
	persisted, err := store.CachedFileSetDirectory(context.Background())
	if err != nil || persisted != target {
		t.Fatalf("persisted = %q, %v; want %q", persisted, err, target)
	}
	records, err := store.ListAuditRecords(context.Background(), audit.ListFilter{Action: audit.ActionCachedFileSetDirectoryChanged})
	if err != nil || len(records) != 1 {
		t.Fatalf("audit records = %v, %v; want one change record", records, err)
	}
	if !strings.Contains(string(records[0].Parameters), root) || !strings.Contains(string(records[0].Parameters), target) {
		t.Fatalf("the audit record does not name both paths: %s", records[0].Parameters)
	}
}

func TestChangeDirectoryAdoptsAnExistingEmptyDirectory(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	target := t.TempDir()
	if _, err := reconciler.ChangeDirectory(context.Background(), store, target); err != nil {
		t.Fatalf("ChangeDirectory() error = %v", err)
	}
	if reconciler.Location().Root() != target {
		t.Fatalf("location = %s", reconciler.Location().Root())
	}
}

func TestChangeDirectoryRefusesATargetThatIsNotEmpty(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "someone-elses-file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := reconciler.ChangeDirectory(context.Background(), store, target)
	refusal := requireChangeCode(t, err, ChangeDirectoryTargetNotEmpty)
	if !strings.Contains(refusal.Message, "someone-elses-file") {
		t.Fatalf("the refusal does not name what it found: %s", refusal.Message)
	}
	assertUnchanged(t, reconciler, store, root)
}

func TestChangeDirectoryRefusesWhileModelWeightsAreHeld(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	if err := os.MkdirAll(filepath.Join(root, onpremAiProvider, "org--model"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "new")
	_, err := reconciler.ChangeDirectory(context.Background(), store, target)
	refusal := requireChangeCode(t, err, ChangeDirectoryNotEmpty)
	if !strings.Contains(refusal.Message, onpremAiProvider) || !strings.Contains(refusal.Message, "Remove the models") {
		t.Fatalf("the refusal must name the content and the next step: %s", refusal.Message)
	}
	if !refusal.Expected() {
		t.Fatal("a held model weight is an expected refusal")
	}
	if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a refused change created the new directory")
	}
	assertUnchanged(t, reconciler, store, root)
}

func TestChangeDirectoryRefusesWhileAModelWeightIsTracked(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	if err := store.UpsertModelWeightDirectory(context.Background(), onpremAiProvider, "org--tracked", "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
		t.Fatal(err)
	}
	_, err := reconciler.ChangeDirectory(context.Background(), store, filepath.Join(t.TempDir(), "new"))
	refusal := requireChangeCode(t, err, ChangeDirectoryNotEmpty)
	if !strings.Contains(refusal.Message, "org--tracked") {
		t.Fatalf("the refusal does not name the tracked weight: %s", refusal.Message)
	}
	assertUnchanged(t, reconciler, store, root)
}

func TestChangeDirectoryRefusesWhileADownloadIsActive(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	reconciler.SetQueue(&fakeQueue{jobs: []Job{
		{ID: "done", Source: onpremAiJobSource("org--done"), State: jobStateCompleted},
		{ID: "busy", Source: onpremAiJobSource("org--busy"), State: jobStateDownloading},
	}})
	_, err := reconciler.ChangeDirectory(context.Background(), store, filepath.Join(t.TempDir(), "new"))
	refusal := requireChangeCode(t, err, ChangeDirectoryDownloadsActive)
	if !strings.Contains(refusal.Message, "org--busy") || strings.Contains(refusal.Message, "org--done") {
		t.Fatalf("the refusal must name only the active download: %s", refusal.Message)
	}
	assertUnchanged(t, reconciler, store, root)
}

func TestChangeDirectoryRefusesInvalidPaths(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	for name, requested := range map[string]string{
		"empty":           "  ",
		"relative":        "models/here",
		"the current one": root + "/",
		"inside current":  filepath.Join(root, "nested"),
		"around current":  filepath.Dir(root),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := reconciler.ChangeDirectory(context.Background(), store, requested)
			_ = requireChangeCode(t, err, ChangeDirectoryInvalid)
		})
	}
	assertUnchanged(t, reconciler, store, root)
}

func TestChangeDirectoryReportsAnUnwritableTargetWithTheSystemReason(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root, and Windows has no POSIX modes")
	}
	reconciler, store, root := newTestReconciler(t)
	readOnlyParent := t.TempDir()
	if err := os.Chmod(readOnlyParent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnlyParent, 0o755) })

	// A directory that does not exist yet and cannot be created.
	_, err := reconciler.ChangeDirectory(context.Background(), store, filepath.Join(readOnlyParent, "new"))
	refusal := requireChangeCode(t, err, ChangeDirectoryNotWritable)
	if !strings.Contains(refusal.Message, "permission denied") ||
		!strings.Contains(refusal.Message, "1. On the inference node, run: sudo mkdir -p '"+filepath.Join(readOnlyParent, "new")+"'") {
		t.Fatalf("the refusal must carry the system's reason and the exact root command: %s", refusal.Message)
	}

	// An existing, empty directory the node cannot write: MkdirAll alone
	// would succeed here, the write probe is what refuses.
	readOnlyTarget := filepath.Join(t.TempDir(), "read-only")
	if err := os.Mkdir(readOnlyTarget, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnlyTarget, 0o755) })
	_, err = reconciler.ChangeDirectory(context.Background(), store, readOnlyTarget)
	_ = requireChangeCode(t, err, ChangeDirectoryNotWritable)
	if _, statErr := os.Stat(readOnlyTarget); statErr != nil {
		t.Fatal("an adopted directory must never be removed on failure")
	}
	assertUnchanged(t, reconciler, store, root)
}

func TestChangeDirectoryThatCannotPersistChangesNothing(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	target := filepath.Join(t.TempDir(), "new")
	_, err := reconciler.ChangeDirectory(context.Background(), failingSettingStore{}, target)
	refusal := requireChangeCode(t, err, ChangeDirectoryNotPersisted)
	if refusal.Expected() {
		t.Fatal("a failed persist is not something an operator fixes; it must be reported as unexpected")
	}
	if !strings.Contains(refusal.Message, "disk I/O error") {
		t.Fatalf("the reason was lost: %s", refusal.Message)
	}
	if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("the directory this attempt created was left behind")
	}
	assertUnchanged(t, reconciler, store, root)
}

func TestChangeDirectoryKeepsTheSwitchWhenThePreviousDirectoryCannotBeDeleted(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root, and Windows has no POSIX modes")
	}
	parent := t.TempDir()
	root := filepath.Join(parent, "model-weights")
	store := openReconcilerState(t)
	reconciler := NewReconciler(NewLocation(root), store, nil)
	if err := reconciler.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	target := filepath.Join(t.TempDir(), "new")

	result, err := reconciler.ChangeDirectory(context.Background(), store, target)
	if err != nil {
		t.Fatalf("ChangeDirectory() error = %v", err)
	}
	if reconciler.Location().Root() != target {
		t.Fatal("a failed deletion must not undo the switch")
	}
	if !strings.Contains(result.PreviousDirectoryRemovalError, root) ||
		!strings.Contains(result.PreviousDirectoryRemovalError, "permission denied") {
		t.Fatalf("removal error = %q, want the path and the reason", result.PreviousDirectoryRemovalError)
	}
}

func TestChangeDirectoryReopensTheQueueUnderTheNewDirectory(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	var openedUnder []string
	reconciler.SetQueueFactory(func(StoragePolicy) (DownloadQueue, error) {
		openedUnder = append(openedUnder, reconciler.location.Root())
		return &lifecycleQueue{}, nil
	})
	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(1)); err != nil {
		t.Fatal(err)
	}
	first, _ := reconcilerQueueForTest(reconciler).(*lifecycleQueue)
	target := filepath.Join(t.TempDir(), "new")
	if _, err := reconciler.ChangeDirectory(context.Background(), store, target); err != nil {
		t.Fatalf("ChangeDirectory() error = %v", err)
	}
	if first == nil || first.closed != 1 {
		t.Fatal("the queue under the previous directory was not closed")
	}
	if len(openedUnder) != 2 || openedUnder[1] != target {
		t.Fatalf("queue openings = %v, want a reopening under %s", openedUnder, target)
	}
}

func TestChangeDirectoryOfflineRefusesAnActiveDownloadInTheRecordsFile(t *testing.T) {
	store := openReconcilerState(t)
	current := filepath.Join(t.TempDir(), "model-weights")
	if err := os.MkdirAll(current, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(current, QueueDatabaseName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	closed := 0
	opener := func(string) (DownloadQueue, func(), error) {
		return &fakeQueue{jobs: []Job{{ID: "j", Source: onpremAiJobSource("org--m"), State: JobStateQueued}}}, func() { closed++ }, nil
	}
	_, err := ChangeDirectoryOffline(context.Background(), current, store, store, nil, opener, nil, "", filepath.Join(t.TempDir(), "new"))
	_ = requireChangeCode(t, err, ChangeDirectoryDownloadsActive)
	if closed != 1 {
		t.Fatalf("the records were closed %d times, want once", closed)
	}
}

func TestChangeDirectoryOfflineSwitches(t *testing.T) {
	store := openReconcilerState(t)
	current := filepath.Join(t.TempDir(), "model-weights")
	if err := os.MkdirAll(current, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(current, QueueDatabaseName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	opener := func(string) (DownloadQueue, func(), error) { return &fakeQueue{}, func() {}, nil }
	target := filepath.Join(t.TempDir(), "new")
	result, err := ChangeDirectoryOffline(context.Background(), current, store, store, audit.NewRecorder(store), opener, nil, "", target)
	if err != nil {
		t.Fatalf("ChangeDirectoryOffline() error = %v", err)
	}
	if result.CachedFileSetDirectory != target {
		t.Fatalf("result = %+v", result)
	}
	if persisted, _ := store.CachedFileSetDirectory(context.Background()); persisted != target {
		t.Fatalf("persisted = %q", persisted)
	}
	if _, statErr := os.Stat(current); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("the previous directory was not deleted")
	}
}

func assertUnchanged(t *testing.T, reconciler *Reconciler, store *state.Store, root string) {
	t.Helper()
	if reconciler.Location().Root() != root {
		t.Fatalf("location = %s, want the unchanged %s", reconciler.Location().Root(), root)
	}
	if persisted, err := store.CachedFileSetDirectory(context.Background()); err != nil || persisted != "" {
		t.Fatalf("persisted = %q, %v; want nothing persisted", persisted, err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("the current directory is gone: %v", err)
	}
}
