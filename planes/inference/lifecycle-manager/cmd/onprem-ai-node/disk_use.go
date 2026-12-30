package main

import (
	"strings"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

// imagesNotPulledAsModelImages are the engine's images no tracked model image
// names, by digest or by tag: images of replica jobs, of earlier releases, or
// of anything else on the engine. Each is reported as a model image without a
// resource id, so an operator sees what takes the space; the node never
// removes one on its own.
func imagesNotPulledAsModelImages(images []containers.EngineImageUsage, tracked []*platformv1.ModelImage) []*platformv1.ModelImage {
	trackedNames := map[string]bool{}
	for _, image := range tracked {
		if image.GetResourceId() == "" {
			continue
		}
		trackedNames[image.GetImageReference()] = true
		if image.GetDigest() != "" {
			trackedNames[image.GetDigest()] = true
		}
	}
	var untracked []*platformv1.ModelImage
	for _, image := range images {
		if namedByTracked(image, trackedNames) {
			continue
		}
		reference := image.ImageID
		switch {
		case len(image.RepoTags) > 0:
			reference = image.RepoTags[0]
		case len(image.RepoDigests) > 0:
			reference = image.RepoDigests[0]
		}
		digest := ""
		if len(image.RepoDigests) > 0 {
			_, digest, _ = strings.Cut(image.RepoDigests[0], "@")
		}
		untracked = append(untracked, &platformv1.ModelImage{
			ImageReference: reference,
			Digest:         digest,
			SizeBytes:      uint64(image.SizeBytes), //nolint:gosec // non-negative: the engine's -1 counts as 0
			Phase:          platformv1.ResourcePhase_RESOURCE_PHASE_READY,
		})
	}
	return untracked
}

func namedByTracked(image containers.EngineImageUsage, trackedNames map[string]bool) bool {
	for _, tag := range image.RepoTags {
		if trackedNames[tag] {
			return true
		}
	}
	for _, repoDigest := range image.RepoDigests {
		if _, digest, found := strings.Cut(repoDigest, "@"); found && trackedNames[digest] {
			return true
		}
	}
	return false
}
