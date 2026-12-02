package modelimages

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

func validDigest() string { return "sha256:" + strings.Repeat("a", 64) }

func TestPinnedReferencesAfterAReconcile(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)
	// A model image is identified by its image reference (with a tag, never
	// a digest): model_image_id and image_reference are the same string.
	const imageReference = "registry.example.com/app:1.0"
	specs := []ImageSpecProto{{
		ModelImageID:   imageReference,
		ImageReference: imageReference,
		ExpectedDigest: validDigest(),
		Retention:      "RETENTION_POLICY_RETAIN",
	}}
	if err := reconciler.Reconcile(context.Background(), 7, specs); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	pinned := reconciler.PinnedReferences()
	want := imageReference + "@" + validDigest()
	if pinned[imageReference] != want {
		t.Fatalf("pinned = %q, want %q", pinned[imageReference], want)
	}
	if len(pinned) != 1 {
		t.Fatalf("pinned = %v, want exactly the tracked image", pinned)
	}
}

func TestStoreAdapterPersistsModelImageRows(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("could not open the store: %v", err)
	}
	// Nothing actionable remains: the temp store is discarded with the test.
	defer func() { _ = store.Close() }()
	// The schema (including model_images) is created by Initialize.
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:18451"}); err != nil {
		t.Fatalf("could not initialize the store: %v", err)
	}

	adapter := NewStoreAdapter(store)
	record := StateRecord{
		ModelImageID:         "registry.example.com/app:1.0",
		ImageReference:       "registry.example.com/app:1.0",
		ExpectedDigest:       validDigest(),
		DesiredStateRevision: 7,
	}
	if err := adapter.UpsertModelImage(context.Background(), record); err != nil {
		t.Fatalf("UpsertModelImage() error = %v", err)
	}
	// An update moves the revision without duplicating the row.
	record.DesiredStateRevision = 8
	if err := adapter.UpsertModelImage(context.Background(), record); err != nil {
		t.Fatalf("UpsertModelImage() update error = %v", err)
	}
	rows, err := adapter.ListModelImages(context.Background())
	if err != nil {
		t.Fatalf("ListModelImages() error = %v", err)
	}
	if len(rows) != 1 || rows[0].DesiredStateRevision != 8 {
		t.Fatalf("rows = %+v, want one row at revision 8", rows)
	}
	if err := adapter.DeleteModelImage(context.Background(), "registry.example.com/app:1.0"); err != nil {
		t.Fatalf("DeleteModelImage() error = %v", err)
	}
	rows, err = adapter.ListModelImages(context.Background())
	if err != nil {
		t.Fatalf("ListModelImages() error = %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows = %+v, want empty after the delete", rows)
	}
}
