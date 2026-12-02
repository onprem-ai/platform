package modelimages

import (
	"context"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// A model image the control plane names by tag only: the node resolves the
// tag at its first pull and keeps the digest it got, apart from what was
// asked for (#187). Expected and resolved digests are two facts in two
// fields, never one overwriting the other.

const tagOnlyImage = "registry.example/___probe___/engine:latest"

func tagOnlySpecProto() ImageSpecProto {
	return ImageSpecProto{
		ModelImageID:   tagOnlyImage,
		ImageReference: tagOnlyImage,
		ExpectedDigest: "",
		Retention:      "RETENTION_POLICY_RETAIN",
	}
}

func digestOf(character string) string {
	return "sha256:" + strings.Repeat(character, 64)
}

func tagOnlyStore(t *testing.T) (*state.Store, *StoreAdapter) {
	t.Helper()
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, NewStoreAdapter(store)
}

func TestATagOnlyImageIsPulledByItsTagAndKeepsTheDigestItResolvedTo(t *testing.T) {
	ctx := context.Background()
	client := newFakeImageDockerClient()
	client.tagDigests[tagOnlyImage] = digestOf("b")
	_, adapter := tagOnlyStore(t)
	reconciler := NewReconciler(client, adapter, nil)

	if err := reconciler.Reconcile(ctx, 1, []ImageSpecProto{tagOnlySpecProto()}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	waitSettled(t, reconciler, tagOnlyImage)

	if got := client.pulledReferences(); len(got) != 1 || got[0] != tagOnlyImage {
		t.Fatalf("pulled = %v, want one pull of the tag itself", got)
	}
	image := reconciler.ObserveDetailed(ctx).ModelImages[0]
	if image.Phase != resourcePhaseReady || image.Digest != digestOf("b") {
		t.Fatalf("observed = %+v, want READY with the digest the tag resolved to", image)
	}
	rows, err := adapter.ListModelImages(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v (%v)", rows, err)
	}
	if rows[0].ExpectedDigest != "" || rows[0].ResolvedDigest != digestOf("b") {
		t.Fatalf("row = %+v, want expected digest empty (what was asked) and resolved digest set (what was pulled)", rows[0])
	}
	if got := reconciler.PinnedReferences()[tagOnlyImage]; got != tagOnlyImage+"@"+digestOf("b") {
		t.Fatalf("containers launch with %q, want the resolved digest", got)
	}
}

func TestAResolvedDigestSticksWhenTheTagMovesAndAcrossARestart(t *testing.T) {
	ctx := context.Background()
	client := newFakeImageDockerClient()
	client.tagDigests[tagOnlyImage] = digestOf("b")
	_, adapter := tagOnlyStore(t)
	reconciler := NewReconciler(client, adapter, nil)
	_ = reconciler.Reconcile(ctx, 1, []ImageSpecProto{tagOnlySpecProto()})
	waitSettled(t, reconciler, tagOnlyImage)

	// The registry's tag now points at another image; a later revision, and
	// a new node process over the same database, keep the first digest.
	client.tagDigests[tagOnlyImage] = digestOf("c")
	_ = reconciler.Reconcile(ctx, 2, []ImageSpecProto{tagOnlySpecProto()})
	restarted := NewReconciler(client, adapter, nil)
	if err := restarted.Reconcile(ctx, 3, []ImageSpecProto{tagOnlySpecProto()}); err != nil {
		t.Fatalf("Reconcile() after the restart error = %v", err)
	}

	if got := client.pulledCount(); got != 1 {
		t.Fatalf("pulls = %d, want the one first pull: a resolved tag is never looked up again", got)
	}
	if image := restarted.ObserveDetailed(ctx).ModelImages[0]; image.Digest != digestOf("b") {
		t.Fatalf("digest after the restart = %q, want the first resolution", image.Digest)
	}
	if removed := client.removedReferences(); len(removed) != 0 {
		t.Fatalf("removed = %v, want nothing: the same tag-only image is still asked for", removed)
	}
}

func TestRemovingATagOnlyImageForgetsItsDigestSoTheNextDesireResolvesAgain(t *testing.T) {
	ctx := context.Background()
	client := newFakeImageDockerClient()
	client.tagDigests[tagOnlyImage] = digestOf("b")
	_, adapter := tagOnlyStore(t)
	reconciler := NewReconciler(client, adapter, nil)
	_ = reconciler.Reconcile(ctx, 1, []ImageSpecProto{tagOnlySpecProto()})
	waitSettled(t, reconciler, tagOnlyImage)

	_ = reconciler.Reconcile(ctx, 2, nil)
	removed := client.removedReferences()
	if len(removed) == 0 || removed[0] != tagOnlyImage+"@"+digestOf("b") {
		t.Fatalf("removed = %v, want the resolved digest removed first", removed)
	}
	if rows, _ := adapter.ListModelImages(ctx); len(rows) != 0 {
		t.Fatalf("rows = %+v, want the row and its resolved digest gone", rows)
	}

	client.tagDigests[tagOnlyImage] = digestOf("c")
	_ = reconciler.Reconcile(ctx, 3, []ImageSpecProto{tagOnlySpecProto()})
	waitSettled(t, reconciler, tagOnlyImage)
	if image := reconciler.ObserveDetailed(ctx).ModelImages[0]; image.Digest != digestOf("c") {
		t.Fatalf("digest = %q, want the tag resolved afresh", image.Digest)
	}
}

func TestATagTheNodeAlreadyHoldsIsAdoptedWithoutAPull(t *testing.T) {
	ctx := context.Background()
	client := newFakeImageDockerClient()
	client.images[tagOnlyImage] = &containers.ImageRecord{
		RepoDigests: []string{"registry.example/___probe___/engine@" + digestOf("d")},
		SizeBytes:   42,
	}
	_, adapter := tagOnlyStore(t)
	reconciler := NewReconciler(client, adapter, nil)

	if err := reconciler.Reconcile(ctx, 1, []ImageSpecProto{tagOnlySpecProto()}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if got := client.pulledCount(); got != 0 {
		t.Fatalf("pulls = %d, want none for a tag already on the node", got)
	}
	rows, _ := adapter.ListModelImages(ctx)
	if len(rows) != 1 || rows[0].ResolvedDigest != digestOf("d") {
		t.Fatalf("rows = %+v, want the held image's digest recorded as resolved", rows)
	}
}

func TestATagOnlyPullThatRecordsNoDigestFailsWithAReport(t *testing.T) {
	ctx := context.Background()
	client := newFakeImageDockerClient()
	// No tagDigests entry: the fake lands the image without a repo digest.
	var reported []string
	reconciler := NewReconciler(client, nil, nil)
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, context map[string]string) string {
		reported = append(reported, code)
		return "___probe___-report"
	})
	_ = reconciler.Reconcile(ctx, 1, []ImageSpecProto{tagOnlySpecProto()})
	waitSettled(t, reconciler, tagOnlyImage)

	image := reconciler.ObserveDetailed(ctx).ModelImages[0]
	if image.Phase != resourcePhaseFailed || image.Error == nil || !strings.Contains(image.Error.Message, "recorded no digest") {
		t.Fatalf("observed = %+v, want FAILED naming the missing digest", image)
	}
	if len(reported) != 1 {
		t.Fatalf("error reports = %v, want one", reported)
	}
	if _, launches := reconciler.PinnedReferences()[tagOnlyImage]; launches {
		t.Fatalf("an unresolved image must give containers nothing to launch with")
	}
}

func TestAPinnedSpecForAnIdentityResolvedFromItsTagReplacesTheResolvedImage(t *testing.T) {
	ctx := context.Background()
	client := newFakeImageDockerClient()
	client.tagDigests[tagOnlyImage] = digestOf("b")
	_, adapter := tagOnlyStore(t)
	reconciler := NewReconciler(client, adapter, nil)
	_ = reconciler.Reconcile(ctx, 1, []ImageSpecProto{tagOnlySpecProto()})
	waitSettled(t, reconciler, tagOnlyImage)

	pinned := tagOnlySpecProto()
	pinned.ExpectedDigest = digestOf("e")
	_ = reconciler.Reconcile(ctx, 2, []ImageSpecProto{pinned})
	waitSettled(t, reconciler, tagOnlyImage)

	rows, _ := adapter.ListModelImages(ctx)
	if len(rows) != 1 || rows[0].ExpectedDigest != digestOf("e") || rows[0].ResolvedDigest != "" {
		t.Fatalf("rows = %+v, want the pinned digest asked for and no resolved one", rows)
	}
	removed := client.removedReferences()
	if len(removed) == 0 || removed[0] != tagOnlyImage+"@"+digestOf("b") {
		t.Fatalf("removed = %v, want the resolved image retired", removed)
	}
}

// On Docker's containerd image store RepoDigests keeps the tag in the name:
// a tag-only pull still finds the digest the tag resolved to.
func TestATagOnlyPullResolvesItsDigestOnTheContainerdImageStore(t *testing.T) {
	ctx := context.Background()
	client := newFakeImageDockerClient()
	client.containerdImageStore = true
	client.tagDigests[tagOnlyImage] = digestOf("b")
	_, adapter := tagOnlyStore(t)
	reconciler := NewReconciler(client, adapter, nil)

	if err := reconciler.Reconcile(ctx, 1, []ImageSpecProto{tagOnlySpecProto()}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	waitSettled(t, reconciler, tagOnlyImage)
	image := reconciler.ObserveDetailed(ctx).ModelImages[0]
	if image.Phase != resourcePhaseReady || image.Digest != digestOf("b") {
		t.Fatalf("image = %+v, want READY with the digest the tag resolved to", image)
	}
}
