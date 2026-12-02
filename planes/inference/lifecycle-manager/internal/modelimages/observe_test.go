package modelimages

import (
	"context"
	"errors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// The stage→TransferPhase mapping.
func TestTransferPhaseForStage(t *testing.T) {
	cases := []struct {
		stage            string
		layersExtracting bool
		want             string
	}{
		{stageQueued, false, transferPhaseQueued},
		{stageQueued, true, transferPhaseQueued},
		{stagePulling, false, transferPhaseDownloading},
		{stagePulling, true, transferPhaseVerifying}, // extraction is part of the pull
		{stageVerifyingDigest, false, transferPhaseVerifying},
		{stageVerifyingDigest, true, transferPhaseVerifying},
		{StageCompleted, false, transferPhaseCompleted},
		{stageFailed, false, transferPhaseFailed},
	}
	for _, testCase := range cases {
		got, err := transferPhaseForStage(testCase.stage, testCase.layersExtracting)
		if err != nil {
			t.Fatalf("transferPhaseForStage(%q, %v) error = %v", testCase.stage, testCase.layersExtracting, err)
		}
		if got != testCase.want {
			t.Errorf("transferPhaseForStage(%q, %v) = %q, want %q",
				testCase.stage, testCase.layersExtracting, got, testCase.want)
		}
	}
	if _, err := transferPhaseForStage("not-a-stage", false); err == nil || !strings.Contains(err.Error(), "not-a-stage") {
		t.Fatalf("unknown stage error = %v, want a loud error naming the stage", err)
	}
}

// The stage's operator-facing line.
func TestPullStageStatusMessage(t *testing.T) {
	cases := []struct {
		stage            string
		layersSeen       int
		layersDone       int
		layersExtracting int
		want             string
	}{
		{stageQueued, 0, 0, 0, "Queued"},
		{stagePulling, 3, 1, 1, "Extracting 2 of 3 layers"},
		{stagePulling, 0, 0, 0, "Pulling image"},
		{stagePulling, 3, 1, 0, "Pulling 1 of 3 layers"},
		{stageVerifyingDigest, 0, 0, 0, "Verifying image digest"},
		{StageCompleted, 0, 0, 0, "Pulled"},
		{stageFailed, 0, 0, 0, "Failed"},
	}
	for _, testCase := range cases {
		got, err := PullStageStatusMessage(testCase.stage, testCase.layersSeen, testCase.layersDone, testCase.layersExtracting)
		if err != nil {
			t.Fatalf("PullStageStatusMessage(%q, ...) error = %v", testCase.stage, err)
		}
		if got != testCase.want {
			t.Errorf("PullStageStatusMessage(%q, %d, %d, %d) = %q, want %q",
				testCase.stage, testCase.layersSeen, testCase.layersDone, testCase.layersExtracting, got, testCase.want)
		}
	}
	if _, err := PullStageStatusMessage("not-a-stage", 0, 0, 0); err == nil || !strings.Contains(err.Error(), "not-a-stage") {
		t.Fatalf("unknown stage error = %v, want a loud error naming the stage", err)
	}
}

func TestTransferProgressPercent(t *testing.T) {
	cases := []struct {
		stage          string
		completedBytes uint64
		totalBytes     uint64
		want           uint32
	}{
		{StageCompleted, 0, 0, 100},
		{StageCompleted, 50, 200, 100},
		{stagePulling, 0, 0, 0},
		{stagePulling, 50, 200, 25},
		{stagePulling, 300, 200, 100}, // capped, never over 100
	}
	for _, testCase := range cases {
		if got := transferProgressPercent(testCase.stage, testCase.completedBytes, testCase.totalBytes); got != testCase.want {
			t.Errorf("transferProgressPercent(%q, %d, %d) = %d, want %d",
				testCase.stage, testCase.completedBytes, testCase.totalBytes, got, testCase.want)
		}
	}
}

// A present, digest-verified image reports READY with the digest Docker
// recorded (the verified expected digest) and the size from the inspect; no
// pull happened, so no transfer.
func TestReconcilerObservesAPresentImageWithDigestAndSize(t *testing.T) {
	client := newFakeImageDockerClient()
	digest := "sha256:" + strings.Repeat("a", 64)
	pinned := "vllm/vllm-openai:v1@" + digest
	client.images[pinned] = &containers.ImageRecord{
		RepoDigests: []string{"vllm/vllm-openai@" + digest},
		SizeBytes:   987654321,
	}
	reconciler := NewReconciler(client, nil, nil)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	observation := reconciler.ObserveDetailed(context.Background())
	if observation.DesiredStateRevision != 1 {
		t.Fatalf("desired_state_revision = %d, want 1", observation.DesiredStateRevision)
	}
	if len(observation.ModelImages) != 1 {
		t.Fatalf("model_images = %+v, want the one tracked image", observation.ModelImages)
	}
	image := observation.ModelImages[0]
	if image.ResourceID != "vllm/vllm-openai:v1" || image.ImageReference != "vllm/vllm-openai:v1" {
		t.Fatalf("image identity = %+v", image)
	}
	if image.Phase != resourcePhaseReady {
		t.Fatalf("phase = %q, want READY", image.Phase)
	}
	if image.Digest != digest {
		t.Fatalf("digest = %q, want the digest Docker recorded (the verified expected digest)", image.Digest)
	}
	if image.SizeBytes != 987654321 {
		t.Fatalf("size_bytes = %d, want the inspect's Size", image.SizeBytes)
	}
	if image.Error != nil {
		t.Fatalf("error = %+v, want none", image.Error)
	}
	if len(observation.Transfers) != 0 {
		t.Fatalf("transfers = %+v, want none (nothing was pulled)", observation.Transfers)
	}
	if len(observation.ResourceResults) != 1 {
		t.Fatalf("resource_results = %+v", observation.ResourceResults)
	}
	result := observation.ResourceResults[0]
	if result.ResourceID != "vllm/vllm-openai:v1" || result.ResourceKind != resourceKindModelImage {
		t.Fatalf("result = %+v", result)
	}
	if result.Phase != resourcePhaseReady || result.Error != nil {
		t.Fatalf("result = %+v, want READY without an error", result)
	}
}

// A pulled image reports READY with the digest, the size from the
// post-pull inspect, and one completed transfer carrying the folded layer
// bytes — the rate zeroed by the settle.
func TestReconcilerObservesAPulledImageWithDigestSizeAndTransfer(t *testing.T) {
	client := newFakeImageDockerClient()
	digest := "sha256:" + strings.Repeat("a", 64)
	pinned := "vllm/vllm-openai:v1@" + digest
	client.pullEvents[pinned] = []pullEvent{
		{"Pulling fs layer", "layer-1", 0, 0},
		{"Downloading", "layer-1", 500, 1000},
		{"Pulling fs layer", "layer-2", 0, 0},
		{"Pull complete", "layer-2", 0, 2000},
		{"Pull complete", "layer-1", 1000, 1000},
	}
	client.pullSizes[pinned] = 3000
	reconciler := NewReconciler(client, nil, nil)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	observation := reconciler.ObserveDetailed(context.Background())
	image := observation.ModelImages[0]
	if image.Phase != resourcePhaseReady {
		t.Fatalf("phase = %q, want READY", image.Phase)
	}
	if image.Digest != digest {
		t.Fatalf("digest = %q, want %q", image.Digest, digest)
	}
	if image.SizeBytes != 3000 {
		t.Fatalf("size_bytes = %d, want the post-pull inspect's Size", image.SizeBytes)
	}
	if len(observation.Transfers) != 1 {
		t.Fatalf("transfers = %+v, want the pull's transfer", observation.Transfers)
	}
	transfer := observation.Transfers[0]
	if transfer.TransferID == "" {
		t.Fatal("transfer_id is empty")
	}
	if transfer.ResourceID != "vllm/vllm-openai:v1" || transfer.ResourceKind != resourceKindModelImage {
		t.Fatalf("transfer identity = %+v", transfer)
	}
	if transfer.Phase != transferPhaseCompleted {
		t.Fatalf("transfer phase = %q, want COMPLETED", transfer.Phase)
	}
	if transfer.CompletedBytes != 3000 || transfer.TotalBytes != 3000 {
		t.Fatalf("transfer bytes = %d/%d, want the folded layer bytes 3000/3000",
			transfer.CompletedBytes, transfer.TotalBytes)
	}
	if transfer.ProgressPercent != 100 {
		t.Fatalf("transfer percent = %d, want 100", transfer.ProgressPercent)
	}
	if transfer.StatusMessage != "Pulled" {
		t.Fatalf("transfer message = %q, want %q", transfer.StatusMessage, "Pulled")
	}
	if transfer.StartedAt == nil || transfer.UpdatedAt.IsZero() {
		t.Fatalf("transfer timestamps = %v/%v, both must be set", transfer.StartedAt, transfer.UpdatedAt)
	}
	if transfer.Error != nil {
		t.Fatalf("transfer error = %+v, want none", transfer.Error)
	}
	if transfer.BytesPerSecond != 0 {
		t.Fatalf("bytes_per_second = %d, want 0 after the settle zeroed it", transfer.BytesPerSecond)
	}
}

// A failed pull reports the image FAILED — no digest, no size, the
// complete reason with its context — and one failed transfer whose line
// carries the reason.
func TestReconcilerObservesAFailedPullAsFailedWithTransfer(t *testing.T) {
	client := newFakeImageDockerClient()
	digest := "sha256:" + strings.Repeat("a", 64)
	pinned := "vllm/vllm-openai:v1@" + digest
	client.pullError[pinned] = errNotFoundForTest("registry unreachable")
	reconciler := NewReconciler(client, nil, nil)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	observation := reconciler.ObserveDetailed(context.Background())
	image := observation.ModelImages[0]
	if image.Phase != resourcePhaseFailed {
		t.Fatalf("phase = %q, want FAILED", image.Phase)
	}
	if image.Digest != "" {
		t.Fatalf("digest = %q, want empty until READY", image.Digest)
	}
	if image.SizeBytes != 0 {
		t.Fatalf("size_bytes = %d, want 0", image.SizeBytes)
	}
	if image.Error == nil || image.Error.Code != reasonPullFailed {
		t.Fatalf("error = %+v, want a pull failure", image.Error)
	}
	if !image.Error.Retryable {
		t.Fatal("a pull failure is retryable")
	}
	if image.Error.Context["model_image_id"] != "vllm/vllm-openai:v1" ||
		image.Error.Context["image_reference"] != "vllm/vllm-openai:v1" ||
		image.Error.Context["expected_digest"] != digest {
		t.Fatalf("error context = %v, want the model-image identities", image.Error.Context)
	}
	transfer := observation.Transfers[0]
	if transfer.Phase != transferPhaseFailed {
		t.Fatalf("transfer phase = %q, want FAILED", transfer.Phase)
	}
	if !strings.HasPrefix(transfer.StatusMessage, "Failed: Image pull failed: ") {
		t.Fatalf("transfer message = %q, want the complete reason on the failed line", transfer.StatusMessage)
	}
	if transfer.Error == nil || transfer.Error.Code != reasonPullFailed {
		t.Fatalf("transfer error = %+v", transfer.Error)
	}
	if transfer.StartedAt == nil {
		t.Fatal("the attempt began, so started_at must be set even though it failed")
	}
	result := observation.ResourceResults[0]
	if result.Phase != resourcePhaseFailed || result.Error != image.Error {
		t.Fatalf("result = %+v, want FAILED carrying the same reason", result)
	}
}

// A digest mismatch that survives the pull reports FAILED with the
// digest-mismatch reason, and the failed attempt's transfer carries the
// same reason (a held-but-mismatched image is re-pulled first — the
// converge behavior — so the mismatch the observation reports
// is one a pull could not fix).
func TestReconcilerObservesADigestMismatchAsFailed(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	// The image is present with a mismatched digest, and the registry
	// delivers that same mismatched content on the re-pull.
	client.images[pinned] = &containers.ImageRecord{
		RepoDigests: []string{"vllm/vllm-openai@sha256:" + strings.Repeat("b", 64)},
		SizeBytes:   500,
	}
	client.pullDigestOverride[pinned] = "sha256:" + strings.Repeat("b", 64)
	reconciler := NewReconciler(client, nil, nil)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	observation := reconciler.ObserveDetailed(context.Background())
	image := observation.ModelImages[0]
	if image.Phase != resourcePhaseFailed {
		t.Fatalf("phase = %q, want FAILED", image.Phase)
	}
	if image.Error == nil || image.Error.Code != reasonDigestMismatch {
		t.Fatalf("error = %+v, want a digest mismatch", image.Error)
	}
	if image.Digest != "" || image.SizeBytes != 0 {
		t.Fatalf("digest/size = %q/%d, want empty and 0 until READY", image.Digest, image.SizeBytes)
	}
	if len(observation.Transfers) != 1 ||
		observation.Transfers[0].Phase != transferPhaseFailed ||
		observation.Transfers[0].Error == nil ||
		observation.Transfers[0].Error.Code != reasonDigestMismatch {
		t.Fatalf("transfers = %+v, want the failed re-pull attempt carrying the mismatch", observation.Transfers)
	}
	if observation.ResourceResults[0].Phase != resourcePhaseFailed {
		t.Fatalf("result phase = %q", observation.ResourceResults[0].Phase)
	}
}

// An invalid spec is never tracked: it reports as one FAILED resource
// result with the spec-invalid reason, not as an observed image.
func TestReconcilerReportsInvalidSpecsAsFailedResourceResults(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	bad := ImageSpecProto{
		ModelImageID:   "image-a:v1",
		ImageReference: "different:v1",
		ExpectedDigest: "sha256:" + strings.Repeat("a", 64),
	}
	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{bad}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ModelImages) != 0 {
		t.Fatalf("model_images = %+v, want none (the spec was refused)", observation.ModelImages)
	}
	if len(observation.ResourceResults) != 1 {
		t.Fatalf("resource_results = %+v, want the refused spec's result", observation.ResourceResults)
	}
	result := observation.ResourceResults[0]
	if result.ResourceID != "image-a:v1" || result.Phase != resourcePhaseFailed {
		t.Fatalf("result = %+v", result)
	}
	if result.Error == nil || result.Error.Code != reasonSpecInvalid {
		t.Fatalf("error = %+v, want a spec-invalid refusal", result.Error)
	}
	if result.Error.Context["model_image_id"] != "image-a:v1" {
		t.Fatalf("context = %v, want the model_image_id", result.Error.Context)
	}
}

// A spec whose id is empty falls back to its position in the revision, so
// the refusal is still attributable.
func TestReconcilerKeysAnEmptySpecIDByItsPosition(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	bad := ImageSpecProto{ExpectedDigest: "sha256:" + strings.Repeat("a", 64)}
	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{bad}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ResourceResults) != 1 || observation.ResourceResults[0].ResourceID != "model-image-0" {
		t.Fatalf("resource_results = %+v, want the positional fallback id", observation.ResourceResults)
	}
}

// The last pull's transfer stays reported across reconciles that pull
// nothing.
func TestObserveDetailedKeepsTheLastPullTransferAcrossReconciles(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullSizes[pinned] = 3000
	reconciler := NewReconciler(client, nil, nil)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
		t.Fatalf("the first reconcile failed: %v", err)
	}
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	// The second reconcile finds the image present and pulls nothing.
	if err := reconciler.Reconcile(context.Background(), 2, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
		t.Fatalf("the second reconcile failed: %v", err)
	}
	observation := reconciler.ObserveDetailed(context.Background())
	if observation.DesiredStateRevision != 2 {
		t.Fatalf("desired_state_revision = %d, want the newest revision", observation.DesiredStateRevision)
	}
	if len(observation.Transfers) != 1 || observation.Transfers[0].Phase != transferPhaseCompleted {
		t.Fatalf("transfers = %+v, want the first pull's completed transfer to stay", observation.Transfers)
	}
	if observation.ModelImages[0].Phase != resourcePhaseReady || observation.ModelImages[0].SizeBytes != 3000 {
		t.Fatalf("image = %+v, want READY with the size re-read from the inspect", observation.ModelImages[0])
	}
}

// A revision that drops an image drops its observation too: no image, no
// transfer, no resource result.
func TestReconcilerDropsObservationsForRemovedImages(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{
		validSpecProto("image-a:v1"), validSpecProto("image-b:v1"),
	}); err != nil {
		t.Fatalf("the first reconcile failed: %v", err)
	}
	waitSettled(t, reconciler, "image-a:v1", "image-b:v1")
	if len(reconciler.ObserveDetailed(context.Background()).Transfers) != 2 {
		t.Fatalf("transfers = %+v, want one per pulled image",
			reconciler.ObserveDetailed(context.Background()).Transfers)
	}
	if err := reconciler.Reconcile(context.Background(), 2, []ImageSpecProto{validSpecProto("image-b:v1")}); err != nil {
		t.Fatalf("the second reconcile failed: %v", err)
	}
	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ModelImages) != 1 || observation.ModelImages[0].ResourceID != "image-b:v1" {
		t.Fatalf("model_images = %+v, want only image-b", observation.ModelImages)
	}
	if len(observation.Transfers) != 1 || observation.Transfers[0].ResourceID != "image-b:v1" {
		t.Fatalf("transfers = %+v, want only image-b's", observation.Transfers)
	}
	if len(observation.ResourceResults) != 1 || observation.ResourceResults[0].ResourceID != "image-b:v1" {
		t.Fatalf("resource_results = %+v, want only image-b's", observation.ResourceResults)
	}
}

// The observation is sorted by resource id, so the reported order is
// deterministic whatever order the reconcile pass visited the specs in.
func TestObserveDetailedIsSortedByResourceID(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{
		validSpecProto("image-b:v1"), validSpecProto("image-a:v1"),
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	waitSettled(t, reconciler, "image-a:v1", "image-b:v1")
	observation := reconciler.ObserveDetailed(context.Background())
	if observation.ModelImages[0].ResourceID != "image-a:v1" || observation.ModelImages[1].ResourceID != "image-b:v1" {
		t.Fatalf("model_images order = [%s, %s], want sorted by resource id",
			observation.ModelImages[0].ResourceID, observation.ModelImages[1].ResourceID)
	}
	if observation.Transfers[0].ResourceID != "image-a:v1" {
		t.Fatalf("transfers order = %s first, want sorted by resource id", observation.Transfers[0].ResourceID)
	}
}

// A tracked row nothing has looked at yet — a row a previous process
// wrote, observed before any reconcile inspected it — is inspected ONCE:
// the first observation asks Docker and caches the answer, the second
// answers from the cache.
func TestATrackedImageNothingLookedAtIsInspectedOnce(t *testing.T) {
	client := newFakeImageDockerClient()
	digest := "sha256:" + strings.Repeat("a", 64)
	pinned := "vllm/vllm-openai:v1@" + digest
	client.images[pinned] = &containers.ImageRecord{
		RepoDigests: []string{"vllm/vllm-openai@" + digest},
		SizeBytes:   4321,
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("could not open the store: %v", err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:18451"}); err != nil {
		t.Fatalf("could not initialize the store: %v", err)
	}
	adapter := NewStoreAdapter(store)
	if err := adapter.UpsertModelImage(context.Background(), StateRecord{
		ModelImageID:         "vllm/vllm-openai:v1",
		ImageReference:       "vllm/vllm-openai:v1",
		ExpectedDigest:       digest,
		DesiredStateRevision: 4,
	}); err != nil {
		t.Fatalf("could not seed the tracked row: %v", err)
	}
	reconciler := NewReconciler(client, adapter, nil)

	first := reconciler.ObserveDetailed(context.Background())
	if len(first.ModelImages) != 1 || first.ModelImages[0].Phase != resourcePhaseReady {
		t.Fatalf("model_images = %+v, want READY from the one-shot inspect", first.ModelImages)
	}
	if first.ModelImages[0].SizeBytes != 4321 {
		t.Fatalf("size_bytes = %d, want the inspect's Size", first.ModelImages[0].SizeBytes)
	}
	if first.ModelImages[0].Digest != digest {
		t.Fatalf("digest = %q, want the verified expected digest", first.ModelImages[0].Digest)
	}
	// The observation's revision is the loop's own — the highest revision
	// a reconcile applied in this process (0 until one does), not the
	// tracked row's.
	if first.DesiredStateRevision != 0 {
		t.Fatalf("desired_state_revision = %d, want the loop's revision before any reconcile", first.DesiredStateRevision)
	}
	if client.inspectCallCount(pinned) != 1 {
		t.Fatalf("inspects = %d, want exactly one for an image nothing looked at", client.inspectCallCount(pinned))
	}

	// The second observation answers from the cache: no new inspect.
	second := reconciler.ObserveDetailed(context.Background())
	if second.ModelImages[0].Phase != resourcePhaseReady || second.ModelImages[0].SizeBytes != 4321 {
		t.Fatalf("model_images = %+v, want the cached READY answer", second.ModelImages)
	}
	if client.inspectCallCount(pinned) != 1 {
		t.Fatalf("inspects = %d, want the cache to answer the second observation", client.inspectCallCount(pinned))
	}
}

// The one-shot inspect failing is reported on the resource with the
// complete reason, retryable.
func TestAFailingOneShotInspectReportsTheCompleteReason(t *testing.T) {
	client := newFakeImageDockerClient()
	digest := "sha256:" + strings.Repeat("a", 64)
	pinned := "vllm/vllm-openai:v1@" + digest
	client.inspectError[pinned] = errNotFoundForTest("dial unix /var/run/docker.sock: connect: connection refused")
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("could not open the store: %v", err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:18451"}); err != nil {
		t.Fatalf("could not initialize the store: %v", err)
	}
	adapter := NewStoreAdapter(store)
	if err := adapter.UpsertModelImage(context.Background(), StateRecord{
		ModelImageID:         "vllm/vllm-openai:v1",
		ImageReference:       "vllm/vllm-openai:v1",
		ExpectedDigest:       digest,
		DesiredStateRevision: 4,
	}); err != nil {
		t.Fatalf("could not seed the tracked row: %v", err)
	}
	reconciler := NewReconciler(client, adapter, nil)

	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ModelImages) != 1 || observation.ModelImages[0].Phase != resourcePhaseFailed {
		t.Fatalf("model_images = %+v, want FAILED for the failing inspect", observation.ModelImages)
	}
	failure := observation.ModelImages[0].Error
	if failure == nil || failure.Code != ReasonDockerCallFailed {
		t.Fatalf("error = %+v, want a Docker-call-failed refusal", failure)
	}
	if !failure.Retryable {
		t.Fatal("a Docker call failure is retried while the control plane keeps listing the image")
	}
	if !strings.Contains(failure.Message, "connection refused") {
		t.Fatalf("message = %q, want the complete reason kept", failure.Message)
	}
}

// A direct-process inference node: no Docker call at all, every desired
// image reports model-images-unsupported-on-direct-process-node, a tracked
// row from a previous process reports it too, and the storage inventory is
// absent entirely.
func TestADirectProcessNodeObservesUnsupportedImagesAndNoInventory(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("could not open the store: %v", err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(context.Background(), "", []string{"127.0.0.1:18451"}); err != nil {
		t.Fatalf("could not initialize the store: %v", err)
	}
	adapter := NewStoreAdapter(store)
	if err := adapter.UpsertModelImage(context.Background(), StateRecord{
		ModelImageID:         "image-a:v1",
		ImageReference:       "image-a:v1",
		ExpectedDigest:       "sha256:" + strings.Repeat("a", 64),
		DesiredStateRevision: 3,
	}); err != nil {
		t.Fatalf("could not seed the tracked row: %v", err)
	}
	reconciler := NewDirectProcessReconciler(adapter, nil)

	// The desired image says so.
	if err := reconciler.Reconcile(context.Background(), 5, []ImageSpecProto{validSpecProto("image-b:v1")}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	observation := reconciler.ObserveDetailed(context.Background())
	if observation.Storage != nil {
		t.Fatalf("storage = %+v, want no inventory on a direct-process node", observation.Storage)
	}
	// The tracked row reports the refusal as an observed image; the
	// desired image nothing tracked reports it as a FAILED resource
	// result.
	if len(observation.ModelImages) != 1 || observation.ModelImages[0].ResourceID != "image-a:v1" {
		t.Fatalf("model_images = %+v, want the one tracked row", observation.ModelImages)
	}
	image := observation.ModelImages[0]
	if image.Phase != resourcePhaseFailed {
		t.Fatalf("phase = %q, want FAILED", image.Phase)
	}
	if image.Error == nil || image.Error.Code != reasonUnsupportedOnDirectProcess {
		t.Fatalf("error = %+v, want the unsupported refusal", image.Error)
	}
	if image.Error.Retryable {
		t.Fatal("the refusal must not be retryable")
	}
	if image.Error.Message != unsupportedOnDirectProcessMessage {
		t.Fatalf("message = %q, want the exact refusal line", image.Error.Message)
	}
	if len(observation.ResourceResults) != 2 {
		t.Fatalf("resource_results = %+v, want one per tracked row and one per spec error", observation.ResourceResults)
	}
	for _, result := range observation.ResourceResults {
		if result.Phase != resourcePhaseFailed || result.Error == nil ||
			result.Error.Code != reasonUnsupportedOnDirectProcess {
			t.Fatalf("result = %+v, want the unsupported refusal", result)
		}
	}
}

// A stale revision — older than the tracked row's — leaves the image
// untouched: no removal error withdrawn, no pull cancelled, nothing
// re-decided, and the reported revision is the
// HIGHEST applied, never lowered by the stale delivery.
func TestAStaleRevisionLeavesATrackedImageUntouched(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("c", 64)

	// Revision 1 pulls digest A; revision 5 moves the identity to digest B.
	specA := ImageSpecProto{ModelImageID: "image-a:v1", ImageReference: "image-a:v1", ExpectedDigest: digestA, Retention: "RETENTION_POLICY_RETAIN"}
	specB := ImageSpecProto{ModelImageID: "image-a:v1", ImageReference: "image-a:v1", ExpectedDigest: digestB, Retention: "RETENTION_POLICY_RETAIN"}
	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{specA})
	waitSettled(t, reconciler, "image-a:v1")
	_ = reconciler.Reconcile(context.Background(), 5, []ImageSpecProto{specB})
	waitSettled(t, reconciler, "image-a:v1")
	pulledAtRev5 := client.pulledCount()
	removalsAtRev5 := client.removeAttemptCount()

	// A stale revision 3 re-lists digest A: untouched.
	_ = reconciler.Reconcile(context.Background(), 3, []ImageSpecProto{specA})
	if client.pulledCount() != pulledAtRev5 {
		t.Fatalf("pulls = %d, want no new pull for a stale revision", client.pulledCount())
	}
	if client.removeAttemptCount() != removalsAtRev5 {
		t.Fatalf("removal attempts = %d, want no new removal for a stale revision", client.removeAttemptCount())
	}
	observation := reconciler.ObserveDetailed(context.Background())
	if observation.DesiredStateRevision != 5 {
		t.Fatalf("desired_state_revision = %d, want the highest applied revision 5", observation.DesiredStateRevision)
	}
	if len(observation.ModelImages) != 1 || observation.ModelImages[0].Digest != digestB {
		t.Fatalf("model_images = %+v, want digest B still tracked", observation.ModelImages)
	}
}

// errNotFoundForTest is a plain distinct error type for the fakes' failure
// injections (the fake's absence answers use errImageNotPresent, so the
// injections must be distinguishable from it).
type notFoundTestError struct{ what string }

func (e *notFoundTestError) Error() string { return e.what + " not found" }

func errNotFoundForTest(what string) error { return &notFoundTestError{what: what} }

// refusingListStore is a stateStore whose list fails once with a complete
// reason: the observation's failure shape for a store that cannot be read.
type refusingListStore struct {
	err error
}

func (s *refusingListStore) UpsertModelImage(ctx context.Context, record StateRecord) error {
	return nil
}

func (s *refusingListStore) ListModelImages(ctx context.Context) ([]StateRecord, error) {
	return nil, s.err
}

func (s *refusingListStore) DeleteModelImage(ctx context.Context, modelImageID string) error {
	return nil
}

// TestAFailedTrackedListIsAFailedResourceNeverAnEmptyObservation pins the
// defect this change fixes: a failed tracked-row list became an empty,
// success-shaped observation, the management stream's all-ready
// aggregation answered APPLY_STATE_APPLIED vacuously while the image loop
// was blind, and the snapshot's image list emptied — images vanished from
// the control plane. The failure is one FAILED resource result now, so
// all-ready can never answer over it.
func TestAFailedTrackedListIsAFailedResourceNeverAnEmptyObservation(t *testing.T) {
	client := newFakeImageDockerClient()
	store := &refusingListStore{err: errors.New("disk I/O error reading the model images table")}
	reconciler := NewReconciler(client, store, nil)

	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ModelImages) != 0 || len(observation.Transfers) != 0 {
		t.Fatalf("the observation carries images/transfers = %d/%d despite the failed list; it must carry neither", len(observation.ModelImages), len(observation.Transfers))
	}
	if len(observation.ResourceResults) != 1 {
		t.Fatalf("the resource results = %d, want exactly the failure's one FAILED result", len(observation.ResourceResults))
	}
	result := observation.ResourceResults[0]
	if result.Phase != resourcePhaseFailed || result.Error == nil {
		t.Fatalf("the result = %+v, want FAILED with its error", result)
	}
	if result.Error.Code != ReasonDockerCallFailed {
		t.Fatalf("the failure's code = %q, want %q", result.Error.Code, ReasonDockerCallFailed)
	}
	if !strings.Contains(result.Error.Message, "could not read its list of tracked container images") ||
		!strings.Contains(result.Error.Message, "disk I/O error") {
		t.Fatalf("the failure's message = %q, want the complete reason preserved", result.Error.Message)
	}
	if !result.Error.Retryable {
		t.Fatal("the failure must be retryable: a transient store read is not a terminal image state")
	}
}
