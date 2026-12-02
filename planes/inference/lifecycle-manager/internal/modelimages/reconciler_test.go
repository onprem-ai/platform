package modelimages

import (
	"context"
	"errors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A missing image is pulled as a BACKGROUND task: Reconcile returns while
// the pull runs, the task settles through verifying-digest, and the
// observation reports the completed image with its digest and size.
func TestReconcilerPullsAndVerifiesAMissingImage(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullSizes[pinned] = 3000
	reconciler := NewReconciler(client, nil, nil)

	if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ModelImages) != 1 {
		t.Fatalf("model_images = %+v, want the one tracked image", observation.ModelImages)
	}
	image := observation.ModelImages[0]
	if image.Phase != resourcePhaseReady {
		t.Fatalf("phase = %q, want READY", image.Phase)
	}
	if image.Digest != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("digest = %q, want the verified expected digest", image.Digest)
	}
	if image.SizeBytes != 3000 {
		t.Fatalf("size_bytes = %d, want the post-pull inspect's Size", image.SizeBytes)
	}
	if client.pulledCount() != 1 {
		t.Fatalf("pulls = %d, want exactly one pull stream", client.pulledCount())
	}
}

// A present, digest-verified image is only tracked: no pull starts.
func TestReconcilerSkipsAPresentImage(t *testing.T) {
	client := newFakeImageDockerClient()
	digest := "sha256:" + strings.Repeat("a", 64)
	pinned := "vllm/vllm-openai:v1@" + digest
	client.images[pinned] = &containers.ImageRecord{
		RepoDigests: []string{"vllm/vllm-openai@" + digest},
	}
	reconciler := NewReconciler(client, nil, nil)

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
	if client.pulledCount() != 0 {
		t.Fatalf("pulls = %d, want none for a present image", client.pulledCount())
	}
	observation := reconciler.ObserveDetailed(context.Background())
	if observation.ModelImages[0].Phase != resourcePhaseReady {
		t.Fatalf("phase = %q, want READY without a pull", observation.ModelImages[0].Phase)
	}
}

// A failing stream settles the pull failed with the complete reason —
// retryable, because a registry or network condition an operator can fix
// is what it names.
func TestReconcilerFailsAPullError(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullError[pinned] = errors.New("registry unreachable")
	reconciler := NewReconciler(client, nil, nil)

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	observation := reconciler.ObserveDetailed(context.Background())
	image := observation.ModelImages[0]
	if image.Phase != resourcePhaseFailed {
		t.Fatalf("phase = %q, want FAILED", image.Phase)
	}
	if image.Error == nil || image.Error.Code != reasonPullFailed {
		t.Fatalf("error = %+v", image.Error)
	}
	if !image.Error.Retryable {
		t.Fatal("a pull failure should be retryable")
	}
	if !strings.Contains(image.Error.Message, "registry unreachable") {
		t.Fatalf("the complete reason must survive: %q", image.Error.Message)
	}
	transfer := observation.Transfers[0]
	if !strings.HasPrefix(transfer.StatusMessage, "Failed: Image pull failed: ") {
		t.Fatalf("transfer message = %q, want the complete reason on the failed line", transfer.StatusMessage)
	}
}

// A full disk is the node's storage, not the registry: the message says the
// disk is full and points at freeing space under Downloads, never at registry
// access, and keeps the runtime's own words.
func TestReconcilerSaysAFullDiskIsTheNodesStorageNotTheRegistry(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullError[pinned] = errors.New("pull failed: failed to register layer: " +
		"write /var/lib/docker/overlay2/l/abc/usr/lib/libcuda.so: no space left on device")
	reconciler := NewReconciler(client, nil, nil)

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]

	if image.Error == nil || image.Error.Code != reasonPullFailed || !image.Error.Retryable {
		t.Fatalf("error = %+v, want the retryable pull failure", image.Error)
	}
	for _, want := range []string{
		"the disk that holds this inference node's container images is full",
		"Free space under Downloads",
		"no space left on device",
	} {
		if !strings.Contains(image.Error.Message, want) {
			t.Errorf("the message lacks %q: %s", want, image.Error.Message)
		}
	}
	if strings.Contains(image.Error.Message, "registry credentials") {
		t.Errorf("a full disk is not a registry problem: %s", image.Error.Message)
	}
}

// A registry certificate the engine does not trust is fixed by the machine's
// trusted certificate authorities folder: the message names it, keeps the
// engine's own words, and adds the Docker Hub exception for an image from
// Docker Hub only.
func TestReconcilerSaysAnUntrustedRegistryCertificateGoesIntoTheFolder(t *testing.T) {
	cases := map[string]struct {
		image      string
		dockerHub  bool
		engineText string
	}{
		"Docker Hub": {"vllm/vllm-openai:v1", true,
			"Get \"https://registry-1.docker.io/v2/\": tls: failed to verify certificate: x509: certificate signed by unknown authority"},
		"another registry": {"registry.example.com/team/model:v1", false,
			"Get \"https://registry.example.com/v2/\": x509: certificate signed by unknown authority"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			client := newFakeImageDockerClient()
			pinned := test.image + "@sha256:" + strings.Repeat("a", 64)
			client.pullError[pinned] = errors.New(test.engineText)
			reconciler := NewReconciler(client, nil, nil)

			_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto(test.image)})
			waitSettled(t, reconciler, test.image)
			image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]

			if image.Error == nil || image.Error.Code != reasonPullFailed || !image.Error.Retryable {
				t.Fatalf("error = %+v, want the retryable pull failure", image.Error)
			}
			for _, want := range []string{
				"Could not download the container image \"" + pinned + "\".\n",
				"Cause:   ",
				"x509: certificate signed by unknown authority",
				"Fix:     1. Copy the certificate authority of the registry, or of the proxy that inspects TLS, into /etc/onprem-ai/trusted-certificate-authorities/ on this inference node",
				"it is used at the next pull",
				"2. Retry the download under Downloads",
			} {
				if !strings.Contains(image.Error.Message, want) {
					t.Errorf("the message lacks %q:\n%s", want, image.Error.Message)
				}
			}
			mentionsDockerHub := strings.Contains(image.Error.Message, "an image from Docker Hub does not use that folder")
			if mentionsDockerHub != test.dockerHub {
				t.Errorf("Docker Hub step present = %v, want %v:\n%s", mentionsDockerHub, test.dockerHub, image.Error.Message)
			}
			if len(image.Error.Message) > 1000 {
				t.Errorf("the message is %d characters, over the 1000 an operator message fits in", len(image.Error.Message))
			}
		})
	}
}

// A pull that ends failed reaches the error-report recorder once per
// ATTEMPT — the task is terminal by construction, so no coalescing
// bookkeeping exists; a failed attempt is retried only by a NEWER
// revision (the control plane's retry request), whose terminal failure is
// a new one and is reported.
func TestReconcilerRecordsOneErrorReportPerTerminalPullFailure(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullError[pinned] = errors.New("registry refused")
	reconciler := NewReconciler(client, nil, nil)

	type report struct {
		code, message string
		context       map[string]string
	}
	var reports []report
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		reports = append(reports, report{code: code, message: message, context: errorContext})
		return "report-1"
	})

	specs := []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}
	_ = reconciler.Reconcile(context.Background(), 7, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	// The same revision resent (after a reconnect) leaves the failed
	// attempt standing — a resent revision never retries — so still one
	// report.
	_ = reconciler.Reconcile(context.Background(), 7, specs)
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want exactly one for the failed attempt", len(reports))
	}
	if reports[0].code != reasonPullFailed {
		t.Fatalf("code = %q, want %q", reports[0].code, reasonPullFailed)
	}
	if !strings.Contains(reports[0].message, "registry refused") {
		t.Fatalf("message = %q, want the complete reason", reports[0].message)
	}
	if reports[0].context["model_image_id"] != "vllm/vllm-openai:v1" ||
		reports[0].context["image_reference"] != pinned {
		t.Fatalf("context = %v, want the model image identities", reports[0].context)
	}

	// A newer revision is the control plane's retry request; its terminal
	// failure is a new one and is reported.
	_ = reconciler.Reconcile(context.Background(), 8, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want a second report for the newer revision's attempt", len(reports))
	}

	// A pull that succeeds ends the episode: no report for it.
	delete(client.pullError, pinned)
	_ = reconciler.Reconcile(context.Background(), 9, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want no report for the successful pull", len(reports))
	}
	// The image leaves the store and the registry refuses the re-download:
	// a new terminal failure after a success, reported again.
	client.mu.Lock()
	delete(client.images, pinned)
	client.mu.Unlock()
	client.pullError[pinned] = errors.New("registry refused again")
	_ = reconciler.Reconcile(context.Background(), 9, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	if len(reports) != 3 {
		t.Fatalf("reports = %d, want a report for the failure after the success", len(reports))
	}
}

// A held image whose recorded digest does not match the pinned one is
// pulled again — a mismatch reads as "not present", so the addition path
// starts a new pull — and when the pull delivers the pinned content the
// image is READY again.
func TestReconcilerRePullsAHeldImageWithAMismatchedDigest(t *testing.T) {
	client := newFakeImageDockerClient()
	// The image is present but Docker recorded a DIFFERENT digest than the
	// spec expects.
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.images[pinned] = &containers.ImageRecord{
		RepoDigests: []string{"vllm/vllm-openai@sha256:" + strings.Repeat("b", 64)},
	}
	reconciler := NewReconciler(client, nil, nil)

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	if client.pulledCount() != 1 {
		t.Fatalf("pulls = %d, want one re-pull of the pinned reference", client.pulledCount())
	}
	detailed := reconciler.ObserveDetailed(context.Background())
	if len(detailed.ModelImages) != 1 || detailed.ModelImages[0].Phase != resourcePhaseReady {
		t.Fatalf("images = %+v, want READY after the re-pull", detailed.ModelImages)
	}
}

// A digest mismatch that survives the re-pull is terminal for its
// revision: the same revision replayed never re-downloads the image, and
// only a NEWER revision — the control plane's retry request — pulls again.
func TestReconcilerReportsADigestMismatchThatPersistsAfterTheRePull(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullDigestOverride[pinned] = "sha256:" + strings.Repeat("b", 64)
	reconciler := NewReconciler(client, nil, nil)

	specs := []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}
	_ = reconciler.Reconcile(context.Background(), 1, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	observation := reconciler.ObserveDetailed(context.Background())
	if observation.ModelImages[0].Phase != resourcePhaseFailed ||
		observation.ModelImages[0].Error == nil ||
		observation.ModelImages[0].Error.Code != reasonDigestMismatch {
		t.Fatalf("images = %+v, want the digest-mismatch failure", observation.ModelImages)
	}
	if !strings.Contains(observation.ModelImages[0].Error.Message, "this node ended up holding") {
		t.Fatalf("message = %q, want the post-pull mismatch shape", observation.ModelImages[0].Error.Message)
	}

	// The same revision replayed: the failed attempt stands, the failure is
	// reported as it stands, and NO second download starts.
	_ = reconciler.Reconcile(context.Background(), 1, specs)
	if client.pulledCount() != 1 {
		t.Fatalf("pulls = %d for one revision, want exactly one", client.pulledCount())
	}
	observation = reconciler.ObserveDetailed(context.Background())
	if observation.ModelImages[0].Phase != resourcePhaseFailed ||
		observation.ModelImages[0].Error.Code != reasonDigestMismatch {
		t.Fatalf("images = %+v, want the failure to stand on the replay", observation.ModelImages)
	}

	// A newer revision retries the pull.
	_ = reconciler.Reconcile(context.Background(), 2, specs)
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	if client.pulledCount() != 2 {
		t.Fatalf("pulls = %d, want the newer revision to re-pull", client.pulledCount())
	}
}

// A pull whose stream completes but leaves no image in the store is the
// digest-mismatch family — "Docker holds no image … although
// the pull stream completed without an error" — so the code is
// model-image-digest-mismatch and NOT retryable, with the error report
// recorded before the failure becomes observable.
func TestAPullThatCompletesWithoutLandingTheImageIsAMismatchFailure(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullWithholdsImage[pinned] = true
	reconciler := NewReconciler(client, nil, nil)

	var reports int
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		reports++
		return "report-1"
	})

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	observation := reconciler.ObserveDetailed(context.Background())
	image := observation.ModelImages[0]
	if image.Phase != resourcePhaseFailed || image.Error == nil ||
		image.Error.Code != reasonDigestMismatch {
		t.Fatalf("images = %+v, want the digest-mismatch family for the missing image", observation.ModelImages)
	}
	if image.Error.Retryable {
		t.Fatal("the mismatch family is not retryable: no operator action makes the registry deliver other bytes")
	}
	if !strings.Contains(image.Error.Message, "Docker holds no image") {
		t.Fatalf("message = %q, want the no-image evidence", image.Error.Message)
	}
	if reports != 1 {
		t.Fatalf("error reports = %d, want the report recorded before the failure is observable", reports)
	}
	transfer := observation.Transfers[0]
	if transfer.Phase != transferPhaseFailed || transfer.Error == nil ||
		transfer.Error.Code != reasonDigestMismatch {
		t.Fatalf("transfers = %+v, want the failed attempt carrying the mismatch", observation.Transfers)
	}
}

// A model_image_id is an identity: listing it twice in one revision is a
// control-plane defect reported on that resource, never a silent pick of
// one spec — and the image is still wanted, so it is never removed.
func TestReconcilerReportsADuplicateModelImageIDAndRetainsTheImage(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	// Revision 1 pulls the image, so it is tracked.
	pulled := validSpecProto("image-a:v1")
	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{pulled})
	waitSettled(t, reconciler, "image-a:v1")

	// Revision 2 lists the same identity twice.
	_ = reconciler.Reconcile(context.Background(), 5, []ImageSpecProto{pulled, pulled})
	detailed := reconciler.ObserveDetailed(context.Background())
	if len(detailed.ModelImages) != 1 {
		t.Fatalf("model_images = %+v, want the one tracked image", detailed.ModelImages)
	}
	image := detailed.ModelImages[0]
	if image.Phase != resourcePhaseFailed || image.Error == nil ||
		image.Error.Code != reasonSpecInvalid {
		t.Fatalf("image = %+v, want the duplicate-id refusal", image)
	}
	if !strings.Contains(image.Error.Message, "appears 2 times in desired state revision 5") {
		t.Fatalf("message = %q, want the duplicate-id wording", image.Error.Message)
	}
	if client.pulledCount() != 1 {
		t.Fatalf("pulls = %d, want no second pull for a duplicate identity", client.pulledCount())
	}
	if len(client.removedReferences()) != 0 {
		t.Fatalf("removed = %v, want the still-wanted image retained", client.removedReferences())
	}
	if len(detailed.ResourceResults) != 1 || detailed.ResourceResults[0].Phase != resourcePhaseFailed {
		t.Fatalf("resource results = %+v, want one FAILED result for the duplicated id", detailed.ResourceResults)
	}

	// An invalid spec is likewise still wanted: the tracked image is not
	// removed while the revision's spec for it cannot be read.
	bad := ImageSpecProto{
		ModelImageID:   "image-a:v1",
		ImageReference: "different:v1",
		ExpectedDigest: "sha256:" + strings.Repeat("a", 64),
	}
	_ = reconciler.Reconcile(context.Background(), 6, []ImageSpecProto{bad})
	if len(client.removedReferences()) != 0 {
		t.Fatalf("removed = %v, want the undetermined image retained", client.removedReferences())
	}
	detailed = reconciler.ObserveDetailed(context.Background())
	if len(detailed.ModelImages) != 1 || detailed.ModelImages[0].Phase != resourcePhaseFailed {
		t.Fatalf("images = %+v, want the tracked image reported FAILED for its invalid spec", detailed.ModelImages)
	}
}

func TestReconcilerRemovesImagesTheRevisionDrops(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	// Revision 1 wants two images.
	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{
		validSpecProto("image-a:v1"), validSpecProto("image-b:v1"),
	})
	waitSettled(t, reconciler, "image-a:v1", "image-b:v1")

	// Revision 2 drops image-a.
	_ = reconciler.Reconcile(context.Background(), 2, []ImageSpecProto{
		validSpecProto("image-b:v1"),
	})

	removed := client.removedReferences()
	if len(removed) != 2 {
		t.Fatalf("removed = %v, want the dropped image's two references removed: the pinned digest and the tag the pull created beside it (a tag left behind once leaked the image bytes after a successful removal)", removed)
	}
	for _, reference := range removed {
		if !strings.Contains(reference, "image-a:v1") {
			t.Fatalf("removed = %v, want image-a's pinned and tag references", removed)
		}
	}
	// image-b is still tracked.
	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ModelImages) != 1 || observation.ModelImages[0].ResourceID != "image-b:v1" {
		t.Fatalf("model_images = %+v, want only image-b", observation.ModelImages)
	}
}

func TestReconcilerReportsInvalidSpecs(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	// A spec with a mismatched reference.
	bad := ImageSpecProto{
		ModelImageID:   "image-a:v1",
		ImageReference: "different:v1",
		ExpectedDigest: "sha256:" + strings.Repeat("a", 64),
	}
	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{bad})
	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ResourceResults) != 1 ||
		observation.ResourceResults[0].Phase != resourcePhaseFailed ||
		observation.ResourceResults[0].Error == nil ||
		observation.ResourceResults[0].Error.Code != reasonSpecInvalid {
		t.Fatalf("resource results = %+v, want the spec-invalid refusal", observation.ResourceResults)
	}
}

// A removal Docker refuses keeps the row tracked with the complete reason,
// reports RESOURCE_PHASE_REMOVING, and is retried by the next revision that
// still omits the image; a revision that lists the image again withdraws
// the removal.
func TestARefusedRemovalKeepsTheRowReportsRemovingAndRetries(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	// Revision 1 pulls the image, so it is tracked and held.
	imageA := validSpecProto("image-a:v1")
	pinnedA := "image-a:v1@sha256:" + strings.Repeat("a", 64)
	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{imageA})
	waitSettled(t, reconciler, "image-a:v1")

	// Revision 2 drops it, but Docker refuses the removal.
	client.removeError[pinnedA] = errors.New("image is being used by container 71f2")
	_ = reconciler.Reconcile(context.Background(), 2, nil)
	detailed := reconciler.ObserveDetailed(context.Background())
	if len(detailed.ModelImages) != 1 {
		t.Fatalf("images = %+v, want the refused image still tracked", detailed.ModelImages)
	}
	image := detailed.ModelImages[0]
	if image.Phase != resourcePhaseRemoving {
		t.Fatalf("phase = %q, want RESOURCE_PHASE_REMOVING", image.Phase)
	}
	if image.Error == nil || image.Error.Code != reasonRemovalFailed {
		t.Fatalf("error = %+v, want the removal-failed refusal", image.Error)
	}
	if !strings.Contains(image.Error.Message, "Image removal failed: ") ||
		!strings.Contains(image.Error.Message, "image is being used by container 71f2") {
		t.Fatalf("message = %q, want the complete refusal reason kept", image.Error.Message)
	}
	if !image.Error.Retryable {
		t.Fatal("a refused removal is retried, so it must be retryable")
	}
	if len(client.removedReferences()) != 0 {
		t.Fatalf("removed = %v, want nothing removed while Docker refuses", client.removedReferences())
	}
	if references := reconciler.PinnedReferences(); len(references) != 1 {
		t.Fatalf("pinned references = %v, want the refused image still tracked", references)
	}

	// The next revision that still omits the image retries the removal
	// while Docker still refuses, and succeeds once Docker accepts it.
	_ = reconciler.Reconcile(context.Background(), 3, nil)
	if client.removeAttemptCount() != 2 {
		t.Fatalf("removal attempts = %d, want the next revision to retry the refused removal", client.removeAttemptCount())
	}
	delete(client.removeError, pinnedA)
	_ = reconciler.Reconcile(context.Background(), 4, nil)
	removed := client.removedReferences()
	if len(removed) != 2 || removed[0] != pinnedA {
		t.Fatalf("removed = %v, want the retry to remove the pinned image and its tag once Docker accepts it", removed)
	}
	detailed = reconciler.ObserveDetailed(context.Background())
	if len(detailed.ModelImages) != 0 {
		t.Fatalf("images = %+v, want the removed image gone from the observation", detailed.ModelImages)
	}
}

// A refused removal followed by a revision that lists the image again: the
// removal error is withdrawn and the image reports its own state, not the
// stale refusal.
func TestARevisionThatListsARefusedImageAgainWithdrawsTheRemovalError(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	imageA := validSpecProto("image-a:v1")
	pinnedA := "image-a:v1@sha256:" + strings.Repeat("a", 64)
	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{imageA})
	waitSettled(t, reconciler, "image-a:v1")

	// The removal is refused, so the image reports REMOVING.
	client.removeError[pinnedA] = errors.New("image is being used by container 71f2")
	_ = reconciler.Reconcile(context.Background(), 2, nil)
	if detailed := reconciler.ObserveDetailed(context.Background()); detailed.ModelImages[0].Phase != resourcePhaseRemoving {
		t.Fatalf("phase = %q, want RESOURCE_PHASE_REMOVING after the refusal", detailed.ModelImages[0].Phase)
	}

	// A revision that lists the image again withdraws the removal error:
	// the held, verified image is READY, and no removal is attempted.
	_ = reconciler.Reconcile(context.Background(), 3, []ImageSpecProto{imageA})
	if client.removeAttemptCount() != 1 {
		t.Fatalf("removal attempts = %d, want no new attempt for a re-listed image", client.removeAttemptCount())
	}
	detailed := reconciler.ObserveDetailed(context.Background())
	if len(detailed.ModelImages) != 1 || detailed.ModelImages[0].Phase != resourcePhaseReady ||
		detailed.ModelImages[0].Error != nil {
		t.Fatalf("images = %+v, want the re-listed image READY with no removal error", detailed.ModelImages)
	}
}

// The same identity now pins another digest: the previously pinned image is
// removed best effort — a refusal is logged in full and the old image stays,
// while the pull this revision asks for proceeds.
func TestADigestChangeRemovesThePreviouslyPinnedImageBestEffort(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)

	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("c", 64)
	specA := ImageSpecProto{ModelImageID: "image-a:v1", ImageReference: "image-a:v1", ExpectedDigest: digestA, Retention: "RETENTION_POLICY_RETAIN"}
	specB := ImageSpecProto{ModelImageID: "image-a:v1", ImageReference: "image-a:v1", ExpectedDigest: digestB, Retention: "RETENTION_POLICY_RETAIN"}
	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{specA})
	waitSettled(t, reconciler, "image-a:v1")
	pinnedA := "image-a:v1@" + digestA
	pinnedB := "image-a:v1@" + digestB

	// The digest changes and Docker refuses the old image's removal: the
	// refusal is not the resource's outcome — the new pull proceeds.
	client.removeError[pinnedA] = errors.New("image is being used by container 71f2")
	_ = reconciler.Reconcile(context.Background(), 2, []ImageSpecProto{specB})
	waitSettled(t, reconciler, "image-a:v1")
	detailed := reconciler.ObserveDetailed(context.Background())
	if len(detailed.ModelImages) != 1 || detailed.ModelImages[0].Phase != resourcePhaseReady {
		t.Fatalf("images = %+v, want the new digest READY despite the old removal's refusal", detailed.ModelImages)
	}
	if detailed.ModelImages[0].Digest != digestB {
		t.Fatalf("digest = %q, want the new pinned digest", detailed.ModelImages[0].Digest)
	}
	client.mu.Lock()
	_, stillHeld := client.images[pinnedA]
	client.mu.Unlock()
	if !stillHeld {
		t.Fatal("the refused old image must stay in the store, not be silently dropped")
	}

	// Without the refusal, the digest change removes the old pinned image.
	delete(client.removeError, pinnedA)
	specC := ImageSpecProto{ModelImageID: "image-a:v1", ImageReference: "image-a:v1", ExpectedDigest: digestA, Retention: "RETENTION_POLICY_RETAIN"}
	_ = reconciler.Reconcile(context.Background(), 3, []ImageSpecProto{specC})
	waitSettled(t, reconciler, "image-a:v1")
	removed := client.removedReferences()
	if len(removed) != 1 || removed[0] != pinnedB {
		t.Fatalf("removed = %v, want the previously pinned digest-B image removed on the change back", removed)
	}
	detailed = reconciler.ObserveDetailed(context.Background())
	if detailed.ModelImages[0].Phase != resourcePhaseReady || detailed.ModelImages[0].Digest != digestA {
		t.Fatalf("images = %+v, want digest-A READY after the change back", detailed.ModelImages)
	}
}

// THE operator scenario: a 20 GB pull from a slow registry shows its bar
// the whole time. The pull is a background task whose stream trickles only
// as the test releases it, and the observation taken while the bytes are
// mid-flight reports LIVE progress — layer bytes against the total, the
// percent, a bytes-per-second measured over the 1-second window — and the
// settle path afterwards reports the completed bar with the rate zeroed
// (a stage change is not throughput).
func TestAPullReportsLiveProgressWhileTheBytesFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeImageDockerClient()
		reconciler := NewReconciler(client, nil, nil)
		pinned := "big/model:v1@sha256:" + strings.Repeat("a", 64)
		const totalBytes int64 = 20 * 1024 * 1024 * 1024 // 20 GB
		client.pullEvents[pinned] = []pullEvent{
			{"Pulling fs layer", "layer-1", 0, 0},
			{"Downloading", "layer-1", 5 << 30, totalBytes},
			{"Downloading", "layer-1", 10 << 30, totalBytes},
			{"Downloading", "layer-1", totalBytes, totalBytes},
			{"Download complete", "layer-1", 0, totalBytes},
			{"Pull complete", "layer-1", 0, totalBytes},
		}
		client.pullGate = make(chan struct{})
		t.Cleanup(reconciler.Close)

		if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("big/model:v1")}); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		waitForPullStage(t, client, reconciler, "big/model:v1", stagePulling)

		// The stream waits for the test's release before EVERY event. Let the
		// first bytes arrive, over more than the throughput window so the rate
		// is measurable, then observe the pull MID-FLIGHT — parked before the
		// 15 GB event.
		client.pullGate <- struct{}{} // release event 0: the layer appears
		<-client.pullGate             // signal for event 0
		synctest.Sleep(time.Second)
		client.pullGate <- struct{}{} // release event 1: 5 GB downloaded
		<-client.pullGate             // signal for event 1
		synctest.Sleep(time.Second)
		client.pullGate <- struct{}{} // release event 2: 10 GB downloaded
		<-client.pullGate             // signal for event 2: the stream is parked here

		midFlight := reconciler.ObserveDetailed(context.Background())
		if len(midFlight.Transfers) != 1 {
			t.Fatalf("transfers = %+v, want the live pull's transfer", midFlight.Transfers)
		}
		transfer := midFlight.Transfers[0]
		if transfer.Phase != transferPhaseDownloading {
			t.Fatalf("mid-flight phase = %q, want DOWNLOADING while the bytes flow", transfer.Phase)
		}
		if transfer.CompletedBytes != 10<<30 || transfer.TotalBytes != uint64(totalBytes) {
			t.Fatalf("mid-flight bytes = %d/%d, want 10 GiB of the 20 GiB total",
				transfer.CompletedBytes, transfer.TotalBytes)
		}
		if transfer.ProgressPercent != 50 {
			t.Fatalf("mid-flight percent = %d, want 50", transfer.ProgressPercent)
		}
		if transfer.BytesPerSecond == 0 {
			t.Fatal("mid-flight bytes_per_second = 0, want the live rate over the 1-second window")
		}
		// Each virtual one-second window delivers exactly 5 GiB.
		if transfer.BytesPerSecond != 5<<30 {
			t.Fatalf("mid-flight bytes_per_second = %d, want exactly 5 GiB/s", transfer.BytesPerSecond)
		}
		if !strings.HasPrefix(transfer.StatusMessage, "Pulling ") {
			t.Fatalf("mid-flight message = %q, want the pulling line", transfer.StatusMessage)
		}
		if transfer.StartedAt == nil || transfer.UpdatedAt.IsZero() {
			t.Fatalf("mid-flight timestamps = %v/%v, both must be set", transfer.StartedAt, transfer.UpdatedAt)
		}
		// The tracked image's phase is the live pull's stage: IN_PROGRESS,
		// exactly what the panel renders while the bar moves.
		if len(midFlight.ModelImages) != 1 || midFlight.ModelImages[0].Phase != ResourcePhaseInProgress {
			t.Fatalf("model_images = %+v, want IN_PROGRESS while the pull runs", midFlight.ModelImages)
		}

		// Release the rest of the stream (events 3, 4, 5); the pull settles
		// through verifying-digest to completed.
		for remaining := 0; remaining < 3; remaining++ {
			client.pullGate <- struct{}{}
			<-client.pullGate
		}
		waitSettled(t, reconciler, "big/model:v1")
		settled := reconciler.ObserveDetailed(context.Background())
		transfer = settled.Transfers[0]
		if transfer.Phase != transferPhaseCompleted {
			t.Fatalf("settled phase = %q, want COMPLETED", transfer.Phase)
		}
		if transfer.CompletedBytes != uint64(totalBytes) || transfer.TotalBytes != uint64(totalBytes) {
			t.Fatalf("settled bytes = %d/%d, want the full 20 GiB", transfer.CompletedBytes, transfer.TotalBytes)
		}
		if transfer.ProgressPercent != 100 {
			t.Fatalf("settled percent = %d, want a flat 100", transfer.ProgressPercent)
		}
		// The settle zeroes the rate: a stage change is not transfer throughput.
		if transfer.BytesPerSecond != 0 {
			t.Fatalf("settled bytes_per_second = %d, want 0 after the settle", transfer.BytesPerSecond)
		}
		if transfer.StatusMessage != "Pulled" {
			t.Fatalf("settled message = %q, want %q", transfer.StatusMessage, "Pulled")
		}
		if settled.ModelImages[0].Phase != resourcePhaseReady {
			t.Fatalf("settled image phase = %q, want READY", settled.ModelImages[0].Phase)
		}
	})
}

// The pull semaphore (maxConcurrentPulls, default 1): a
// second pull while one runs WAITs for its slot, and a waiting pull is
// observable as a queued transfer — the pull exists before it begins. Both
// streams are gated, so whichever task takes the single slot first is
// parked on its first event and the other is provably still queued.
func TestASecondPullWaitsForTheSinglePullSlotAsQueued(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)
	digest := "sha256:" + strings.Repeat("a", 64)
	stream := func() []pullEvent {
		return []pullEvent{
			{"Pulling fs layer", "layer-1", 0, 1000},
			{"Downloading", "layer-1", 1000, 1000},
			{"Download complete", "layer-1", 0, 1000},
			{"Pull complete", "layer-1", 0, 1000},
		}
	}
	client.pullEvents["image-a:v1@"+digest] = stream()
	client.pullEvents["image-b:v1@"+digest] = stream()
	client.pullGate = make(chan struct{})
	t.Cleanup(reconciler.Close)

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{
		validSpecProto("image-a:v1"), validSpecProto("image-b:v1"),
	})
	waitForAnyPullStage(t, client, reconciler, stagePulling, "image-a:v1", "image-b:v1")

	// One pull holds the slot and is parked on its first event; the other
	// waits for the slot. Which is which is scheduling's choice — the
	// observable shape is not: one image IN_PROGRESS with a DOWNLOADING
	// transfer, one PENDING with a QUEUED transfer that has moved nothing.
	client.pullGate <- struct{}{} // release the holder's first event
	<-client.pullGate
	midFlight := reconciler.ObserveDetailed(context.Background())
	phases := map[string]string{}
	for _, image := range midFlight.ModelImages {
		phases[image.ResourceID] = image.Phase
	}
	inProgress := ""
	queued := ""
	for id, phase := range phases {
		switch phase {
		case ResourcePhaseInProgress:
			inProgress = id
		case ResourcePhasePending:
			queued = id
		default:
			t.Fatalf("image %s phase = %q, want IN_PROGRESS or PENDING mid-flight", id, phase)
		}
	}
	if inProgress == "" || queued == "" || inProgress == queued {
		t.Fatalf("mid-flight phases = %v, want one IN_PROGRESS and one PENDING", phases)
	}
	transfers := map[string]imageTransferObservation{}
	for _, transfer := range midFlight.Transfers {
		transfers[transfer.ResourceID] = transfer
	}
	if transfers[inProgress].Phase != transferPhaseDownloading {
		t.Fatalf("the pulling image's transfer = %+v, want DOWNLOADING", transfers[inProgress])
	}
	if transfers[queued].Phase != transferPhaseQueued {
		t.Fatalf("the waiting image's transfer = %+v, want QUEUED while it waits for the slot", transfers[queued])
	}
	if transfers[queued].StatusMessage != "Queued" {
		t.Fatalf("the waiting image's message = %q, want %q", transfers[queued].StatusMessage, "Queued")
	}
	if transfers[queued].CompletedBytes != 0 {
		t.Fatalf("the waiting image's transfer moved %d bytes before it began", transfers[queued].CompletedBytes)
	}

	// Release the rest: the holder's stream completes and settles, the
	// slot frees, the waiting pull runs its own gated stream to the end.
	for released := 1; released < 8; released++ {
		client.pullGate <- struct{}{}
		<-client.pullGate
	}
	waitSettled(t, reconciler, "image-a:v1", "image-b:v1")
	settled := reconciler.ObserveDetailed(context.Background())
	for _, image := range settled.ModelImages {
		if image.Phase != resourcePhaseReady {
			t.Fatalf("image = %+v, want READY after both pulls settled", image)
		}
	}
}

// A pull cancelled mid-flight (the revision dropped the image) publishes
// NO failure: the cancelled branch re-raises without recording, the
// attempt's record is dropped with the image, and no error report fires.
func TestACancelledMidFlightPullPublishesNoFailure(t *testing.T) {
	client := newFakeImageDockerClient()
	reconciler := NewReconciler(client, nil, nil)
	pinned := "image-a:v1@sha256:" + strings.Repeat("a", 64)
	client.pullEvents[pinned] = []pullEvent{
		{"Pulling fs layer", "layer-1", 0, 1000},
		{"Downloading", "layer-1", 500, 1000},
		{"Download complete", "layer-1", 0, 1000},
		{"Pull complete", "layer-1", 0, 1000},
	}
	client.pullGate = make(chan struct{})
	t.Cleanup(reconciler.Close)

	var reports int
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		reports++
		return "report-1"
	})

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("image-a:v1")})
	// The pull began (its stage is pulling) but its stream is parked
	// before the first event: nothing has been released.
	waitForPullStage(t, client, reconciler, "image-a:v1", stagePulling)

	// The revision drops the image: the pull is cancelled and awaited, the
	// removal attempted (an image that never landed is already gone — that
	// counts as removed), the row deleted.
	_ = reconciler.Reconcile(context.Background(), 2, nil)
	observation := reconciler.ObserveDetailed(context.Background())
	if len(observation.ModelImages) != 0 {
		t.Fatalf("model_images = %+v, want the dropped image gone", observation.ModelImages)
	}
	if len(observation.Transfers) != 0 {
		t.Fatalf("transfers = %+v, want the cancelled attempt's record gone", observation.Transfers)
	}
	if reports != 0 {
		t.Fatalf("error reports = %d, want none for a cancelled pull", reports)
	}
	if client.removeAttemptCount() != 2 {
		t.Fatalf("removal attempts = %d, want the dropped image's two references attempted: the pinned digest and the tag (both count as already gone for an image that never landed)", client.removeAttemptCount())
	}
}

// The throughput window, measured with exact times: a rate is computed
// only over windows of at least THROUGHPUT_SAMPLE_WINDOW_SECONDS, from the
// bytes that arrived in the window, and never goes negative.
func TestTheThroughputWindowMeasuresLiveBytesPerSecond(t *testing.T) {
	pull := &pullAttempt{tracker: NewProgressTracker()}
	start := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	pull.begin(start)
	if pull.bytesPerSecond != 0 {
		t.Fatalf("rate after begin = %d, want 0", pull.bytesPerSecond)
	}

	// Half a window: the bytes fold but no rate is computed yet.
	pull.applyEvent(pullEvent{"Downloading", "layer-1", 500, 1000}, start.Add(500*time.Millisecond))
	if pull.bytesPerSecond != 0 {
		t.Fatalf("rate inside the window = %d, want 0 until a full window", pull.bytesPerSecond)
	}

	// A full window: 1000 bytes arrived over 1.2 seconds.
	pull.applyEvent(pullEvent{"Downloading", "layer-1", 1000, 1000}, start.Add(1200*time.Millisecond))
	if pull.bytesPerSecond != 833 { // int(1000/1.2) = 833
		t.Fatalf("rate over the window = %d, want 833", pull.bytesPerSecond)
	}

	// Bytes that go backwards fold to no negative rate.
	pull.applyEvent(pullEvent{"Downloading", "layer-1", 100, 1000}, start.Add(2300*time.Millisecond))
	if pull.bytesPerSecond != 0 {
		t.Fatalf("rate over a window with no new bytes = %d, want 0", pull.bytesPerSecond)
	}

	// A stage change zeroes the rate: verifying-digest is not throughput.
	pull.setStage(stageVerifyingDigest, start.Add(2400*time.Millisecond))
	if pull.bytesPerSecond != 0 {
		t.Fatalf("rate after the stage change = %d, want 0", pull.bytesPerSecond)
	}
}

// On Docker's containerd image store (the default of a fresh Docker Engine
// 29 install) RepoDigests keeps the tag in the name: a pinned pull still
// verifies and settles READY, and the second reconcile finds the image
// present without pulling again.
func TestReconcilerVerifiesAPinnedPullOnTheContainerdImageStore(t *testing.T) {
	client := newFakeImageDockerClient()
	client.containerdImageStore = true
	reconciler := NewReconciler(client, nil, nil)
	specs := []ImageSpecProto{validSpecProto("onpremai/vllm-ds4f:0731-prebaked-v2")}

	_ = reconciler.Reconcile(context.Background(), 1, specs)
	waitSettled(t, reconciler, "onpremai/vllm-ds4f:0731-prebaked-v2")
	image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]
	if image.Phase != resourcePhaseReady {
		t.Fatalf("image = %+v, want READY on the containerd image store", image)
	}

	_ = reconciler.Reconcile(context.Background(), 2, specs)
	if client.pulledCount() != 1 {
		t.Fatalf("pulls = %d, want the held image found present", client.pulledCount())
	}
}

// The node's maintenance pauses image downloads like weight downloads: a
// running pull stops and waits, queued, saying why, and pulls again when
// maintenance ends.
func TestMaintenancePausesAPullAndItRunsAgainWhenItEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeImageDockerClient()
		pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
		client.pullEvents[pinned] = []pullEvent{
			{Status: "Downloading", LayerID: "l1", Current: 1, Total: 10},
			{Status: "Download complete", LayerID: "l1"},
		}
		client.pullSizes[pinned] = 10
		client.pullGate = make(chan struct{})
		reconciler := NewReconciler(client, nil, nil)
		defer reconciler.Close()
		if err := reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the stream entered and waits for its first event
		reconciler.PauseDownloads()
		synctest.Wait()
		observation := reconciler.ObserveDetailed(context.Background())
		if len(observation.Transfers) != 1 || observation.Transfers[0].StatusMessage != PausedForMaintenanceMessage {
			t.Fatalf("transfers while paused = %+v", observation.Transfers)
		}
		if client.pulledCount() != 1 {
			t.Fatalf("pulls while paused = %d, want the one stopped stream only", client.pulledCount())
		}
		client.pullGate = nil
		reconciler.ResumeDownloads()
		waitSettled(t, reconciler, "vllm/vllm-openai:v1")
		if image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]; image.Phase != resourcePhaseReady {
			t.Fatalf("after maintenance: %q, want READY", image.Phase)
		}
		if client.pulledCount() != 2 {
			t.Fatalf("pulls = %d, want the stopped one and the one after maintenance", client.pulledCount())
		}
	})
}

// A layer that arrived damaged ("unexpected commit digest") is a broken
// transfer: the node pulls once more on its own, and the image lands.
func TestADamagedLayerTransferIsPulledOnceMoreByTheNode(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullError[pinned] = errors.New(`failed commit on ref "layer-sha256:db06": commit failed: ` +
		`unexpected commit digest sha256:6109, expected sha256:db06: failed precondition`)
	client.pullErrorPulls[pinned] = 1
	reconciler := NewReconciler(client, nil, nil)

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]
	if image.Phase != resourcePhaseReady {
		t.Fatalf("phase = %q, error = %+v, want READY after the node's own second pull", image.Phase, image.Error)
	}
	if client.pulledCount() != 2 {
		t.Fatalf("pulls = %d, want 2", client.pulledCount())
	}
}

// A layer that arrives damaged twice fails the pull with the retry as the
// next step, never the registry access, and Docker's own words kept.
func TestADamagedLayerTwiceNamesTheRetryNotTheRegistryAccess(t *testing.T) {
	client := newFakeImageDockerClient()
	pinned := "vllm/vllm-openai:v1@sha256:" + strings.Repeat("a", 64)
	client.pullError[pinned] = errors.New(
		"commit failed: unexpected commit digest sha256:6109, expected sha256:db06: failed precondition")
	reconciler := NewReconciler(client, nil, nil)

	_ = reconciler.Reconcile(context.Background(), 1, []ImageSpecProto{validSpecProto("vllm/vllm-openai:v1")})
	waitSettled(t, reconciler, "vllm/vllm-openai:v1")
	image := reconciler.ObserveDetailed(context.Background()).ModelImages[0]
	if image.Phase != resourcePhaseFailed || image.Error == nil || !image.Error.Retryable {
		t.Fatalf("phase = %q, error = %+v, want a retryable FAILED", image.Phase, image.Error)
	}
	for _, want := range []string{
		"arrived damaged", "unexpected commit digest sha256:6109", "Fix: Retry the download under Downloads",
	} {
		if !strings.Contains(image.Error.Message, want) {
			t.Fatalf("message %q lacks %q", image.Error.Message, want)
		}
	}
	if strings.Contains(image.Error.Message, "registry") {
		t.Fatalf("message names the registry access: %q", image.Error.Message)
	}
	if client.pulledCount() != 2 {
		t.Fatalf("pulls = %d, want 2 (one by the node itself, no more)", client.pulledCount())
	}
}
