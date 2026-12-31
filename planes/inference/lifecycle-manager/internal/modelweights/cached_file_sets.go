// The cached file sets a desired state lists, read the one way every part of
// this node reads them.
//
// A control plane of this release fills DesiredState.cached_file_sets with
// every cached file set the node keeps, of every content kind, and fills
// model_weights with the same sets whose content kind is model weights for an
// inference node of an earlier release of this major version. A control plane
// of an earlier release sends model_weights alone. The node acts on
// cached_file_sets when it is set, and on model_weights otherwise; it never
// mixes the two, so a revision is read the same whoever reads it.

package modelweights

import (
	"fmt"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// DesiredCachedFileSet is one cached file set a desired state lists: its spec
// in the form the downloader takes, and its content kind.
type DesiredCachedFileSet struct {
	Spec        *platformv1.ModelWeightSpec
	ContentKind platformv1.ContentKind
	// Paused: an operator paused the set's download (CachedFileSetSpec.paused);
	// always false for model_weights, which has no pause.
	Paused bool
}

// ListsCachedFileSets reports whether the desired state carries the complete
// list of cached file sets (a control plane of this release or later).
func ListsCachedFileSets(desiredState *platformv1.DesiredState) bool {
	return desiredState.GetCachedFileSets() != nil
}

// DesiredCachedFileSets is every cached file set the desired state lists, in
// its order: cached_file_sets when it is set, else model_weights read as
// cached file sets of content kind model weights.
func DesiredCachedFileSets(desiredState *platformv1.DesiredState) []DesiredCachedFileSet {
	if ListsCachedFileSets(desiredState) {
		specs := desiredState.GetCachedFileSets().GetSpecs()
		listed := make([]DesiredCachedFileSet, 0, len(specs))
		for _, spec := range specs {
			listed = append(listed, DesiredCachedFileSet{
				Spec: &platformv1.ModelWeightSpec{
					ModelWeightsCacheKey: spec.GetCacheKey(),
					Retention:            spec.GetRetention(),
					Source:               spec.GetSource(),
				},
				ContentKind: spec.GetContentKind(),
				Paused:      spec.GetPaused(),
			})
		}
		return listed
	}
	weights := desiredState.GetModelWeights()
	listed := make([]DesiredCachedFileSet, 0, len(weights))
	for _, spec := range weights {
		listed = append(listed, DesiredCachedFileSet{
			Spec:        spec,
			ContentKind: platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS,
		})
	}
	return listed
}

// ReplicaCachedFileSetMounts is the <provider>/<cache_key> of every cached file
// set a replica mounts. A control plane of this release fills
// cached_file_set_mounts and, with the same names, model_weight_directories
// for an inference node of an earlier release; one of an earlier release
// fills only model_weight_directories.
func ReplicaCachedFileSetMounts(replica *platformv1.InferenceServiceReplicaSpec) []string {
	if mounts := replica.GetCachedFileSetMounts(); len(mounts) > 0 {
		return mounts
	}
	return replica.GetModelWeightDirectories()
}

// contentKindName is a desired cached file set's content kind as its record
// keeps it; an unset kind is a control-plane defect, refused on the set.
func contentKindName(kind platformv1.ContentKind) (string, error) {
	switch kind {
	case platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS, platformv1.ContentKind_CONTENT_KIND_BENCHMARKS:
		return kind.String(), nil
	default:
		return "", fmt.Errorf("content_kind %s is not one this node knows (model weights or benchmarks); "+
			"the control plane names what every cached file set is used for", kind)
	}
}
