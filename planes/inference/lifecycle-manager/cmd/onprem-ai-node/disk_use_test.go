package main

import (
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

// TestImagesNotPulledAsModelImagesAreReported: an image a tracked model image
// names by tag or by digest is left out; every other one is reported without
// a resource id, by its tag, else its digest, else its id.
func TestImagesNotPulledAsModelImagesAreReported(t *testing.T) {
	tracked := []*platformv1.ModelImage{
		{ResourceId: "engine:1", ImageReference: "registry.example/engine:1", Digest: "sha256:aa"},
		{ResourceId: "engine:2", ImageReference: "registry.example/engine:2"},
	}
	images := []containers.EngineImageUsage{
		{ImageID: "sha256:1", RepoDigests: []string{"registry.example/engine@sha256:aa"}, SizeBytes: 10},
		{ImageID: "sha256:2", RepoTags: []string{"registry.example/engine:2"}, SizeBytes: 20},
		{ImageID: "sha256:3", RepoTags: []string{"registry.example/loadgen:3"}, RepoDigests: []string{"registry.example/loadgen@sha256:cc"}, SizeBytes: 30},
		{ImageID: "sha256:4", SizeBytes: 40},
	}
	untracked := imagesNotPulledAsModelImages(images, tracked)
	if len(untracked) != 2 {
		t.Fatalf("untracked = %v, want the load generator and the untagged image", untracked)
	}
	if got := untracked[0]; got.GetResourceId() != "" || got.GetImageReference() != "registry.example/loadgen:3" ||
		got.GetDigest() != "sha256:cc" || got.GetSizeBytes() != 30 || got.GetPhase() != platformv1.ResourcePhase_RESOURCE_PHASE_READY {
		t.Fatalf("load generator = %v", got)
	}
	if got := untracked[1]; got.GetImageReference() != "sha256:4" || got.GetDigest() != "" {
		t.Fatalf("untagged = %v, want named by its id", got)
	}
}
