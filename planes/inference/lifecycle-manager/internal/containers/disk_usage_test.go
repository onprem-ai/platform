package containers

import (
	"strings"
	"testing"
)

// TestTheEnginesDiskUsageIsTotalledPerType: what nothing uses is the
// reclaimable part of each type; a size the engine did not compute (-1)
// counts as 0; an untagged image carries no "<none>" tag.
func TestTheEnginesDiskUsageIsTotalledPerType(t *testing.T) {
	usage, err := decodeDiskUsage([]byte(`{
		"LayersSize": 1000,
		"Images": [
			{"Id": "sha256:a", "RepoTags": ["registry.example/engine:1"], "RepoDigests": ["registry.example/engine@sha256:d"], "Size": 700, "SharedSize": 100, "Containers": 1},
			{"Id": "sha256:b", "RepoTags": ["<none>:<none>"], "RepoDigests": ["<none>@<none>"], "Size": 400, "SharedSize": 100, "Containers": 0}
		],
		"Containers": [{"SizeRw": 50, "State": "running"}, {"SizeRw": 20, "State": "exited"}, {"SizeRw": -1, "State": "exited"}, {"SizeRw": 4, "State": "paused"}],
		"Volumes": [{"UsageData": {"Size": 30, "RefCount": 1}}, {"UsageData": {"Size": 9, "RefCount": 0}}, {"UsageData": null}],
		"BuildCache": [{"Size": 5, "InUse": false, "Shared": false}, {"Size": 7, "InUse": true, "Shared": false}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][2]EngineStoreUsage{
		"images":      {usage.ImageStore, {SizeBytes: 1000, ReclaimableBytes: 300}},
		"containers":  {usage.Containers, {SizeBytes: 74, ReclaimableBytes: 20}},
		"volumes":     {usage.Volumes, {SizeBytes: 39, ReclaimableBytes: 9}},
		"build cache": {usage.BuildCache, {SizeBytes: 12, ReclaimableBytes: 5}},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %+v, want %+v", name, got[0], got[1])
		}
	}
	if len(usage.Images) != 2 || usage.Images[1].RepoTags != nil || usage.Images[0].UniqueSizeBytes != 600 {
		t.Fatalf("images = %+v", usage.Images)
	}
}

// TestAnEngineWithoutALayerTotalSumsItsImages: the total is then the images'
// own sizes, never less than the store holds.
func TestAnEngineWithoutALayerTotalSumsItsImages(t *testing.T) {
	usage, err := decodeDiskUsage([]byte(`{"Images": [{"Id": "a", "Size": 700, "SharedSize": 100}, {"Id": "b", "Size": 400, "SharedSize": 100}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if usage.ImageStore.SizeBytes != 1100 {
		t.Fatalf("images total = %d, want the sum of the images' sizes 1100", usage.ImageStore.SizeBytes)
	}
}

func TestAMalformedDiskUsageNamesTheCall(t *testing.T) {
	if _, err := decodeDiskUsage([]byte(`not json`)); err == nil || !strings.Contains(err.Error(), "/system/df") || !strings.Contains(err.Error(), "not json") {
		t.Fatalf("error = %v, want the call and the answer named", err)
	}
}

// TestAnImageListedOncePerTagCountsOnce: Podman lists one row per tag.
func TestAnImageListedOncePerTagCountsOnce(t *testing.T) {
	usage, err := decodeDiskUsage([]byte(`{"Images": [
		{"Id": "a", "RepoTags": ["registry.example/x:1"], "Size": 700},
		{"Id": "a", "RepoTags": ["registry.example/x:latest"], "Size": 700}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Images) != 1 || usage.ImageStore.SizeBytes != 700 || usage.ImageStore.ReclaimableBytes != 700 {
		t.Fatalf("usage = %+v, want the image once", usage)
	}
}

// TestAMalformedAnswerIsCroppedInItsError: a broken answer of a large store
// must not ride every snapshot whole.
func TestAMalformedAnswerIsCroppedInItsError(t *testing.T) {
	_, err := decodeDiskUsage([]byte("{" + strings.Repeat("x", 100_000)))
	if err == nil || len(err.Error()) > 10_000 {
		t.Fatalf("error of %d characters, want it cropped", len(err.Error()))
	}
}
