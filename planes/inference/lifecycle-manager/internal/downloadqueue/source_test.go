package downloadqueue

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// onpremAiSource is a whole OnPrem AI repository, the source most store
// tests enqueue.
func onpremAiSource(repository string) Source {
	return Source{Provider: providerOnpremAi, Repository: repository}
}

func selected(files ...string) *[]string { return &files }

func testHuggingFaceSource(revision string) Source {
	return Source{
		Provider: providerHuggingFace, Repository: "org/repo", Revision: revision,
		Selection: selected("config.json", "model-00001-of-00002.safetensors"),
	}
}

const (
	firstRevision  = "0123456789abcdef0123456789abcdef01234567"
	secondRevision = "89abcdef0123456789abcdef0123456789abcdef"
)

func TestAHuggingFaceJobKeepsItsSourceAcrossReads(t *testing.T) {
	store := openTestStore(t)
	enqueued, err := store.Enqueue(testHuggingFaceSource(firstRevision), "/weights/huggingface/org--repo--commit-0123456--sel-1")
	if err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	read, err := store.Get(enqueued.ID)
	if err != nil {
		t.Fatal(err)
	}
	source := read.Source
	if source.Provider != providerHuggingFace || source.Repository != "org/repo" || source.Revision != firstRevision ||
		source.Selection == nil || strings.Join(*source.Selection, ",") != "config.json,model-00001-of-00002.safetensors" {
		t.Fatalf("source = %+v, want the enqueued Hugging Face snapshot", source)
	}
	listed, err := store.ListByDestinations("/weights/huggingface/org--repo--commit-0123456--sel-1")
	if err != nil || len(listed) != 1 || listed[0].Source.Revision != firstRevision {
		t.Fatalf("listed = %+v (%v), want the source in a listing too", listed, err)
	}
}

func TestARepinnedCommitIsANewJobNotTheActiveOne(t *testing.T) {
	store := openTestStore(t)
	destination := "/weights/huggingface/org--repo--commit-0123456"
	first, err := store.Enqueue(testHuggingFaceSource(firstRevision), destination)
	if err != nil {
		t.Fatal(err)
	}
	again, err := store.Enqueue(testHuggingFaceSource(firstRevision), destination)
	if err != nil || again.ID != first.ID {
		t.Fatalf("the same source again = %+v (%v), want the active job %s", again, err, first.ID)
	}
	if _, err := store.Enqueue(testHuggingFaceSource(secondRevision), destination); err == nil ||
		!strings.Contains(err.Error(), "an active download already targets this destination") {
		t.Fatalf("another commit while the first is active = %v, want the active-destination conflict", err)
	}
}

// TestASelectionKeepsNoneEmptyAndListApart: a whole repository, an empty
// selection and a list are three different sources, each read back as
// enqueued.
func TestASelectionKeepsNoneEmptyAndListApart(t *testing.T) {
	store := openTestStore(t)
	cases := map[string]*[]string{
		"/weights/onprem-ai/whole": nil,
		"/weights/onprem-ai/empty": selected(),
		"/weights/onprem-ai/list":  selected("config.json", "model.safetensors"),
	}
	for destination, selection := range cases {
		source := Source{Provider: providerOnpremAi, Repository: "org--repo--model", Selection: selection}
		job, err := store.Enqueue(source, destination)
		if err != nil {
			t.Fatal(err)
		}
		read, err := store.Get(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !equalSources(read.Source, source) {
			t.Fatalf("%s: read %+v, want %+v", destination, read.Source, source)
		}
	}
	if equalSources(Source{Provider: providerOnpremAi, Repository: "r"},
		Source{Provider: providerOnpremAi, Repository: "r", Selection: selected()}) {
		t.Fatal("a whole repository and an empty selection compare equal")
	}
}

func TestAJobNamesAKnownProvider(t *testing.T) {
	store := openTestStore(t)
	_, err := store.Enqueue(Source{Provider: "oci", Repository: "r"}, "/weights/oci/r")
	if err == nil || !strings.Contains(err.Error(), `"oci"`) {
		t.Fatalf("Enqueue() with an unknown provider error = %v, want the refusal naming it", err)
	}
}

// TestADatabaseOfAnEarlierReleaseIsReplaced: a queue database in the shape
// before this release (model_dir_name) is removed with its companion files
// and created anew, empty.
func TestADatabaseOfAnEarlierReleaseIsReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".downloads.sqlite")
	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.ExecContext(context.Background(), `CREATE TABLE download_jobs (id TEXT PRIMARY KEY, model_dir_name TEXT NOT NULL);
		INSERT INTO download_jobs VALUES ('___probe___old-job', '___probe___model')`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer func() { _ = store.Close() }()
	jobs, err := store.List(10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs = %+v (%v), want an empty queue", jobs, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the new database is missing: %v", err)
	}
	if _, err := store.Enqueue(onpremAiSource("org--repo"), "/weights/onprem-ai/org--repo"); err != nil {
		t.Fatalf("the new database refuses a job: %v", err)
	}
}
