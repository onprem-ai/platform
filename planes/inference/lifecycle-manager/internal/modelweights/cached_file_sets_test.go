package modelweights

import (
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

func onpremAiSource(repository string) *platformv1.CachedFileSetSource {
	return &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
		OnpremAi: &platformv1.OnpremAiModelSource{Repository: repository},
	}}
}

func TestADesiredStateWithCachedFileSetsIsReadFromThemAlone(t *testing.T) {
	desired := &platformv1.DesiredState{
		// A list an earlier release reads, which this release ignores when the
		// complete list is set.
		ModelWeights: []*platformv1.ModelWeightSpec{
			{ModelWeightsCacheKey: "___probe___-ignored", Source: onpremAiSource("___probe___-ignored")},
		},
		CachedFileSets: &platformv1.CachedFileSets{Specs: []*platformv1.CachedFileSetSpec{
			{CacheKey: "org--model-a", ContentKind: platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS, Source: onpremAiSource("org--model-a")},
			{CacheKey: "___probe___-pages", ContentKind: platformv1.ContentKind_CONTENT_KIND_BENCHMARKS, Source: onpremAiSource("___probe___-pages")},
		}},
	}
	listed := DesiredCachedFileSets(desired)
	if len(listed) != 2 || listed[0].Spec.GetModelWeightsCacheKey() != "org--model-a" ||
		listed[1].ContentKind != platformv1.ContentKind_CONTENT_KIND_BENCHMARKS {
		t.Fatalf("listed = %+v, want the two cached file sets and nothing of model_weights", listed)
	}
}

func TestAnEmptyCompleteListKeepsNothingAndAnUnsetOneFallsBackToModelWeights(t *testing.T) {
	empty := &platformv1.DesiredState{
		ModelWeights:   []*platformv1.ModelWeightSpec{{ModelWeightsCacheKey: "org--model-a", Source: onpremAiSource("org--model-a")}},
		CachedFileSets: &platformv1.CachedFileSets{},
	}
	if listed := DesiredCachedFileSets(empty); len(listed) != 0 {
		t.Fatalf("a set but empty list read as %+v, want nothing", listed)
	}
	earlier := &platformv1.DesiredState{
		ModelWeights: []*platformv1.ModelWeightSpec{{ModelWeightsCacheKey: "org--model-a", Source: onpremAiSource("org--model-a")}},
	}
	listed := DesiredCachedFileSets(earlier)
	if len(listed) != 1 || listed[0].ContentKind != platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS {
		t.Fatalf("a control plane of an earlier release read as %+v, want its model weights", listed)
	}
}

func TestAReplicaMountsItsCachedFileSetsElseItsModelWeightDirectories(t *testing.T) {
	both := &platformv1.InferenceServiceReplicaSpec{
		ModelWeightDirectories: []string{"onprem-ai/org--model-a"},
		CachedFileSetMounts:    []string{"onprem-ai/org--model-a"},
	}
	if got := ReplicaCachedFileSetMounts(both); len(got) != 1 || got[0] != "onprem-ai/org--model-a" {
		t.Fatalf("mounts = %v", got)
	}
	earlier := &platformv1.InferenceServiceReplicaSpec{ModelWeightDirectories: []string{"onprem-ai/org--model-b"}}
	if got := ReplicaCachedFileSetMounts(earlier); len(got) != 1 || got[0] != "onprem-ai/org--model-b" {
		t.Fatalf("mounts of a spec from an earlier release = %v", got)
	}
}

func TestAnUnknownContentKindIsRefusedOnTheSet(t *testing.T) {
	if _, err := contentKindName(platformv1.ContentKind_CONTENT_KIND_UNSPECIFIED); err == nil {
		t.Fatal("an unspecified content kind was accepted")
	}
	if name, err := contentKindName(platformv1.ContentKind_CONTENT_KIND_BENCHMARKS); err != nil || name != "CONTENT_KIND_BENCHMARKS" {
		t.Fatalf("benchmarks = %q, %v", name, err)
	}
}

func TestABenchmarkFileSetIsNeverReportedAsModelWeights(t *testing.T) {
	cases := map[string]bool{
		"":                           true, // a directory the node did not make
		"CONTENT_KIND_MODEL_WEIGHTS": true,
		"CONTENT_KIND_BENCHMARKS":    false,
	}
	for kind, want := range cases {
		if got := IsModelWeights(directoryObservation{ContentKind: kind}); got != want {
			t.Errorf("IsModelWeights(%q) = %v, want %v", kind, got, want)
		}
	}
	set, err := ToProtobufCachedFileSet(directoryObservation{
		ResourceID: "___probe___-pages", Provider: "onprem-ai", DirectoryName: "___probe___-pages",
		ContentKind: "CONTENT_KIND_BENCHMARKS", SizeBytes: 9, Phase: ResourcePhaseReady,
	})
	if err != nil || set.GetContentKind() != platformv1.ContentKind_CONTENT_KIND_BENCHMARKS || set.GetCacheKey() != "___probe___-pages" {
		t.Fatalf("set = %+v, err = %v", set, err)
	}
	if _, err := ToProtobufCachedFileSet(directoryObservation{ContentKind: "___probe___", Phase: ResourcePhaseReady}); err == nil {
		t.Fatal("an unknown content kind was mapped")
	}
}
