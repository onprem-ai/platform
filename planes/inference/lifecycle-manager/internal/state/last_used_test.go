package state_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// TestALastUseIsKeptAcrossTheNextUpsert: a released replica stamps the
// filesets and images it used, and the reconcilers' next upsert of the same
// rows (a new desired state revision) keeps the stamp.
func TestALastUseIsKeptAcrossTheNextUpsert(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	if _, err := store.Initialize(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if err := store.UpsertModelWeightDirectory(ctx, "onprem-ai", "used", "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertModelWeightDirectory(ctx, "onprem-ai", "never-used", "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
		t.Fatal(err)
	}
	image := state.ModelImageRow{ModelImageID: "image-1", ImageReference: "registry.example/engine:1", DesiredStateRevision: 1, CreatedAt: created, UpdatedAt: created}
	if err := store.UpsertModelImage(ctx, image); err != nil {
		t.Fatal(err)
	}

	usedAt := time.Date(2026, 12, 30, 9, 14, 2, 0, time.UTC)
	if err := store.RecordLastUsed(ctx,
		[]state.CachedFilesetKey{{Provider: "onprem-ai", ModelWeightsCacheKey: "used"}, {Provider: "onprem-ai", ModelWeightsCacheKey: "gone"}},
		[]string{"image-1", "image-gone"}, usedAt); err != nil {
		t.Fatalf("RecordLastUsed() = %v; a fileset or image no longer tracked is skipped", err)
	}
	if err := store.UpsertModelWeightDirectory(ctx, "onprem-ai", "used", "CONTENT_KIND_MODEL_WEIGHTS", nil, 2, nil); err != nil {
		t.Fatal(err)
	}
	image.DesiredStateRevision = 2
	if err := store.UpsertModelImage(ctx, image); err != nil {
		t.Fatal(err)
	}

	directories, err := store.ListModelWeightDirectories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range directories {
		switch directory.ModelWeightsCacheKey {
		case "used":
			if directory.LastUsedAt == nil || !directory.LastUsedAt.Equal(usedAt) {
				t.Fatalf("the used fileset's last use = %v, want %s", directory.LastUsedAt, usedAt)
			}
		case "never-used":
			if directory.LastUsedAt != nil {
				t.Fatalf("a fileset no replica used has the last use %s, want none", directory.LastUsedAt)
			}
		}
	}
	images, err := store.ListModelImages(ctx)
	if err != nil || len(images) != 1 {
		t.Fatalf("ListModelImages() = %v, %v", images, err)
	}
	if images[0].LastUsedAt == nil || !images[0].LastUsedAt.Equal(usedAt) {
		t.Fatalf("the image's last use = %v, want %s", images[0].LastUsedAt, usedAt)
	}
}
