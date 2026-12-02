//go:build gpuhost && linux

// The model-image slice against a real daemon and a real registry: a
// pinned pull by digest, the digest verification against what Docker
// recorded, a no-op second reconcile, and a removal when the revision no
// longer lists the image. The pull runs as a background task, so the test
// waits on the observation the way an operator watches the phase settle.
package gpuhost

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
)

// modelImagePhaseReady is the observation's phase for a present,
// digest-verified image (the contract's ResourcePhase name).
const modelImagePhaseReady = "RESOURCE_PHASE_READY"

func TestModelImagePullVerifyAndRemoveAgainstRealDocker(t *testing.T) {
	requireGPUHost(t)
	client := dialDocker(t)

	// Pre-clean: a leftover tag from an earlier run would keep the final
	// removal assertion from meaning anything.
	_ = client.RemoveImage(context.Background(), helloWorldReference)
	pinned := helloWorldReference + "@" + helloWorldDigest
	_ = client.RemoveImage(context.Background(), pinned)

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	reconciler := modelimages.NewReconciler(modelimages.NewEngineClientAdapter(client), nil, logger)
	defer reconciler.Close()
	spec := modelimages.ImageSpecProto{
		// A model image is identified by its image reference: the id and the
		// reference are the same string, the digest rides separately.
		ModelImageID:   helloWorldReference,
		ImageReference: helloWorldReference,
		ExpectedDigest: helloWorldDigest,
		Retention:      "RETENTION_POLICY_RETAIN",
	}

	// The pull: pinned by digest as a background task, verified against
	// Docker's own record, settling to READY with the digest and size.
	if err := reconciler.Reconcile(context.Background(), 1, []modelimages.ImageSpecProto{spec}); err != nil {
		t.Fatalf("the model-image reconcile failed: %v", err)
	}
	waitUntil(t, "the pulled image to settle READY", 180*time.Second, func() bool {
		observation := reconciler.ObserveDetailed(context.Background())
		return len(observation.ModelImages) == 1 &&
			observation.ModelImages[0].Phase == modelImagePhaseReady
	})
	observation := reconciler.ObserveDetailed(context.Background())
	image := observation.ModelImages[0]
	if image.Digest != helloWorldDigest {
		t.Fatalf("the verified digest = %q, want %q", image.Digest, helloWorldDigest)
	}
	if image.SizeBytes == 0 {
		t.Fatalf("the recorded size = %d, want the daemon's own inspect size", image.SizeBytes)
	}

	// The digest record in the form this daemon's image store writes it:
	// the classic store "hello-world@<digest>", the containerd image store
	// (the default of a fresh Docker Engine 29 install)
	// "hello-world:latest@<digest>". Either form verified above; this pins
	// which one this host produced, so a run on each store is on record.
	assertRepoDigestForm(t, client, pinned)

	// The pinned reference is exactly what a container replica would launch with.
	if got := reconciler.PinnedReferences()[helloWorldReference]; got != pinned {
		t.Fatalf("pinned reference = %q, want %q", got, pinned)
	}

	// A second reconcile at a newer revision is a no-op: the image is
	// present and the digest is verified, so nothing is pulled again.
	if err := reconciler.Reconcile(context.Background(), 2, []modelimages.ImageSpecProto{spec}); err != nil {
		t.Fatalf("the second model-image reconcile failed: %v", err)
	}
	waitUntil(t, "the re-reconciled image to stay READY", 60*time.Second, func() bool {
		observation := reconciler.ObserveDetailed(context.Background())
		return len(observation.ModelImages) == 1 &&
			observation.ModelImages[0].Phase == modelImagePhaseReady
	})

	// The removal: a revision that no longer lists the image removes it.
	if err := reconciler.Reconcile(context.Background(), 3, nil); err != nil {
		t.Fatalf("the removal reconcile failed: %v", err)
	}
	// The removal drops the whole image: the reconciler removes the tag
	// reference the pull created beside the pinned digest, so no manual
	// tag cleanup stands between the reconcile and the assertion (the
	// test once removed the tag itself to make the assertion pass, hiding
	// the leak the reconciler had).
	if _, err := client.InspectImage(context.Background(), pinned); err == nil {
		t.Fatalf("the daemon still holds %s after the removal reconcile", pinned)
	} else if _, notFound := err.(*containers.DockerNotFoundError); !notFound {
		t.Fatalf("inspecting the removed image failed unexpectedly: %v", err)
	}
}

// assertRepoDigestForm checks the real RepoDigests entry against the form
// the daemon's image store writes: GET /info's DriverStatus names the
// containerd snapshotter ("driver-type": "io.containerd.snapshotter.v1")
// on the containerd image store, and the classic graph driver otherwise.
func assertRepoDigestForm(t *testing.T, client *containers.EngineClient, pinned string) {
	t.Helper()
	info, err := client.DaemonFacts(context.Background())
	if err != nil {
		t.Fatalf("GET /info failed: %v", err)
	}
	containerdStore := info.StorageDriverType == "io.containerd.snapshotter.v1"
	inspect, err := client.InspectImage(context.Background(), pinned)
	if err != nil {
		t.Fatalf("inspecting %s failed: %v", pinned, err)
	}
	want := "hello-world@" + helloWorldDigest
	if containerdStore {
		want = "hello-world:latest@" + helloWorldDigest
	}
	repoDigests := inspect.RepoDigests
	for _, entry := range repoDigests {
		if entry == want {
			t.Logf("image store: containerd=%t, RepoDigests entry %q", containerdStore, want)
			return
		}
	}
	t.Fatalf("RepoDigests = %v (containerd image store: %t, Driver %v), want the entry %q",
		repoDigests, containerdStore, info.StorageDriver, want)
}
