package modelimages

import (
	"strings"
	"testing"
)

func TestValidateImageReference(t *testing.T) {
	valid := []string{"vllm/vllm-openai:v0.19.1-cu130", "registry.example:5000/ns/image:v1", "busybox"}
	for _, value := range valid {
		if err := validateImageReference(value, "image_reference"); err != nil {
			t.Fatalf("validateImageReference(%q) = %v, want nil", value, err)
		}
	}
	invalid := map[string]string{
		"":               "must not be empty",
		" padded ":       "whitespace",
		"has space":      "whitespace",
		"with\x00nul":    "control characters",
		"ref@sha256:abc": "must not contain '@'",
	}
	for value, wantFragment := range invalid {
		err := validateImageReference(value, "image_reference")
		if err == nil {
			t.Fatalf("validateImageReference(%q) succeeded, want a refusal", value)
		}
		if !strings.Contains(err.Error(), wantFragment) {
			t.Fatalf("validateImageReference(%q) = %v, want it to contain %q", value, err, wantFragment)
		}
	}
}

func TestValidateImageDigest(t *testing.T) {
	valid := "sha256:" + strings.Repeat("a", 64)
	if err := validateImageDigest(valid, "expected_digest"); err != nil {
		t.Fatalf("validateImageDigest(valid) = %v", err)
	}
	invalid := map[string]string{
		"":                                  "must not be empty",
		"sha256:short":                      "64 lowercase hexadecimal",
		"md5:" + strings.Repeat("a", 32):    "sha256:",
		"sha256:" + strings.Repeat("A", 64): "lowercase",
		"sha256:" + strings.Repeat("g", 64): "hexadecimal",
	}
	for value, wantFragment := range invalid {
		err := validateImageDigest(value, "expected_digest")
		if err == nil {
			t.Fatalf("validateImageDigest(%q) succeeded", value)
		}
		if !strings.Contains(err.Error(), wantFragment) {
			t.Fatalf("validateImageDigest(%q) = %v, want %q", value, err, wantFragment)
		}
	}
}

func TestSpecFromValuesRequiresReferenceEqualToID(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	_, err := SpecFromValues("vllm/vllm-openai:v1", "different/reference:v1", digest, "RETENTION_POLICY_RETAIN")
	if err == nil {
		t.Fatal("a mismatched reference was accepted")
	}
	if !strings.Contains(err.Error(), "must equal model_image_id") {
		t.Fatalf("error = %v", err)
	}
	// The matching pair passes.
	spec, err := SpecFromValues("vllm/vllm-openai:v1", "vllm/vllm-openai:v1", digest, "RETENTION_POLICY_RETAIN")
	if err != nil {
		t.Fatalf("matching pair error = %v", err)
	}
	if spec.PinnedReference() != "vllm/vllm-openai:v1@"+digest {
		t.Fatalf("pinned = %q", spec.PinnedReference())
	}
}

func TestImageRepositoryName(t *testing.T) {
	cases := map[string]string{
		"registry.example:5000/ns/image:v1": "registry.example:5000/ns/image",
		"registry.example:5000/ns/image":    "registry.example:5000/ns/image",
		"vllm/vllm-openai:v0.19.1":          "vllm/vllm-openai",
		"busybox":                           "busybox",
		"busybox:latest":                    "busybox",
	}
	for reference, want := range cases {
		if got := imageRepositoryName(reference); got != want {
			t.Fatalf("imageRepositoryName(%q) = %q, want %q", reference, got, want)
		}
	}
}

func TestNormalizedRepositoryName(t *testing.T) {
	cases := map[string]string{
		"docker.io/library/busybox": "busybox",
		"docker.io/vllm/x":          "vllm/x",
		"registry.example/ns/image": "registry.example/ns/image",
		"library/alpine":            "alpine",
	}
	for name, want := range cases {
		if got := normalizedRepositoryName(name); got != want {
			t.Fatalf("normalizedRepositoryName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestProgressTrackerFoldsLayerEvents(t *testing.T) {
	tracker := NewProgressTracker()

	// Two layers: one downloads, one completes.
	tracker.Observe("Pulling fs layer", "layer-1", 0, 0)
	tracker.Observe("Downloading", "layer-1", 500, 1000)
	tracker.Observe("Pulling fs layer", "layer-2", 0, 0)
	tracker.Observe("Pull complete", "layer-2", 0, 2000)

	progress := tracker.Progress()
	if progress.Stage != stagePulling {
		t.Fatalf("stage = %q", progress.Stage)
	}
	if progress.TotalLayers != 2 {
		t.Fatalf("total layers = %d", progress.TotalLayers)
	}
	if progress.CompletedLayers != 1 {
		t.Fatalf("completed layers = %d", progress.CompletedLayers)
	}
	// completedBytes: layer-1's current (500) + layer-2's total (2000).
	if progress.CompletedBytes != 2500 {
		t.Fatalf("completed bytes = %d, want 2500", progress.CompletedBytes)
	}
	if progress.TotalBytes != 3000 {
		t.Fatalf("total bytes = %d, want 3000", progress.TotalBytes)
	}

	// Layer-1 completes: all layers done. The stage is still pulling —
	// the pull has not verified its digest yet — so the line stays the
	// pulling shape.
	tracker.Observe("Pull complete", "layer-1", 1000, 1000)
	progress = tracker.Progress()
	if progress.CompletedLayers != 2 {
		t.Fatalf("completed = %d", progress.CompletedLayers)
	}
	if progress.StatusMessage != "Pulling 2 of 2 layers" {
		t.Fatalf("message = %q, want the pulling line", progress.StatusMessage)
	}
}

// The folding rules: a layer's bytes NEVER go backwards,
// "Download complete" lifts current to the total, the done statuses set a
// STICKY done while keeping the bytes, and "Extracting" reads against the
// layer's known total.
func TestProgressTrackerFoldingRules(t *testing.T) {
	tracker := NewProgressTracker()

	// "Downloading" progress keeps the maximum: a late, smaller report
	// never moves the bytes backwards.
	tracker.Observe("Pulling fs layer", "layer-1", 0, 1000)
	tracker.Observe("Downloading", "layer-1", 700, 1000)
	tracker.Observe("Downloading", "layer-1", 300, 1000)
	if progress := tracker.Progress(); progress.CompletedBytes != 700 {
		t.Fatalf("bytes = %d, want 700: a layer's bytes never go backwards", progress.CompletedBytes)
	}

	// "Extracting" reads against the layer's known total: extraction
	// progress lifts the bytes to the total even without a current.
	tracker.Observe("Extracting", "layer-1", 0, 1000)
	if progress := tracker.Progress(); progress.CompletedBytes != 1000 || progress.ExtractingLayers != 1 {
		t.Fatalf("progress = %+v, want extraction against the known total", progress)
	}

	// "Download complete" lifts current to the total.
	tracker.Observe("Download complete", "layer-1", 0, 1000)
	if progress := tracker.Progress(); progress.CompletedBytes != 1000 {
		t.Fatalf("bytes = %d, want the total on download complete", progress.CompletedBytes)
	}

	// "Pull complete" is sticky done with the bytes kept: a later
	// "Downloading" event for the same layer changes nothing.
	tracker.Observe("Pull complete", "layer-1", 0, 1000)
	tracker.Observe("Downloading", "layer-1", 100, 1000)
	progress := tracker.Progress()
	if progress.CompletedLayers != 1 || progress.CompletedBytes != 1000 {
		t.Fatalf("progress = %+v, want the done layer's bytes kept sticky", progress)
	}

	// "Already exists" is done too — a layer the store already held.
	tracker.Observe("Pulling fs layer", "layer-2", 0, 0)
	tracker.Observe("Already exists", "layer-2", 0, 500)
	progress = tracker.Progress()
	if progress.CompletedLayers != 2 || progress.CompletedBytes != 1500 {
		t.Fatalf("progress = %+v, want already-exists done with its total", progress)
	}

	// An event with no layer id — or a non-layer status — is not folded.
	tracker.Observe("Downloading", "", 999, 999)
	if progress := tracker.Progress(); progress.CompletedBytes != 1500 || progress.TotalLayers != 2 {
		t.Fatalf("progress = %+v, want the layerless event ignored", progress)
	}
}

func TestProgressTrackerIgnoresNonLayerEvents(t *testing.T) {
	tracker := NewProgressTracker()
	// "Pulling from vllm/vllm-openai" and "Digest: sha256:..." are
	// whole-pull events, not layers.
	tracker.Observe("Pulling from vllm/vllm-openai", "vllm-openai", 0, 0)
	tracker.Observe("Digest: sha256:abc", "", 0, 0)
	progress := tracker.Progress()
	if progress.TotalLayers != 0 {
		t.Fatalf("total layers = %d, want 0 (non-layer events ignored)", progress.TotalLayers)
	}
}

func TestVerifyDigest(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	// The docker.io/library normalization.
	if err := verifyDigest(digest, "busybox:latest", []string{"busybox@" + digest}); err != nil {
		t.Fatalf("verifyDigest(normalized) = %v, want nil", err)
	}
	// The matching repository and digest.
	if err := verifyDigest(digest, "vllm/vllm-openai:v1", []string{"vllm/vllm-openai@" + digest}); err != nil {
		t.Fatalf("verifyDigest(matching) = %v, want nil", err)
	}
	// A different digest fails.
	otherDigest := "sha256:" + strings.Repeat("b", 64)
	err := verifyDigest(digest, "vllm/vllm-openai:v1", []string{"vllm/vllm-openai@" + otherDigest})
	if err == nil {
		t.Fatal("a different digest was accepted")
	}
	if !strings.Contains(err.Error(), digest) {
		t.Fatalf("error = %v, want the expected digest named", err)
	}
	// An empty digest list fails.
	if err := verifyDigest(digest, "vllm/vllm-openai:v1", nil); err == nil {
		t.Fatal("an empty digest list was accepted")
	}
}

// The two forms Docker writes into RepoDigests: the classic image store
// "<repository>@<digest>", the containerd image store (the default of a
// fresh Docker Engine 29 install) "<repository>:<tag>@<digest>".
func TestVerifyDigestReadsBothImageStoreForms(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	otherDigest := "sha256:" + strings.Repeat("b", 64)
	accepted := []struct {
		imageReference string
		repoDigest     string
	}{
		{"onpremai/vllm-ds4f:0731-prebaked-v2", "onpremai/vllm-ds4f@" + digest},
		{"onpremai/vllm-ds4f:0731-prebaked-v2", "onpremai/vllm-ds4f:0731-prebaked-v2@" + digest},
		// A registry with a port: the ':' in the host is not a tag.
		{"registry.example:5000/vllm/x:tag", "registry.example:5000/vllm/x@" + digest},
		{"registry.example:5000/vllm/x:tag", "registry.example:5000/vllm/x:tag@" + digest},
		{"registry.example:5000/vllm/x", "registry.example:5000/vllm/x@" + digest},
		// The docker.io/library normalization, in both forms.
		{"busybox:latest", "docker.io/library/busybox:latest@" + digest},
		{"docker.io/library/busybox:latest", "busybox:latest@" + digest},
		{"docker.io/vllm/x:v1", "vllm/x:v1@" + digest},
	}
	for _, c := range accepted {
		if err := verifyDigest(digest, c.imageReference, []string{c.repoDigest}); err != nil {
			t.Errorf("verifyDigest(%q, [%q]) = %v, want nil", c.imageReference, c.repoDigest, err)
		}
		if got := recordedDigestFor(c.imageReference, []string{c.repoDigest}); got != digest {
			t.Errorf("recordedDigestFor(%q, [%q]) = %q, want %q", c.imageReference, c.repoDigest, got, digest)
		}
	}

	// A different digest is still refused in the containerd form, and the
	// refusal names how the node read each entry.
	entry := "onpremai/vllm-ds4f:0731-prebaked-v2@" + otherDigest
	err := verifyDigest(digest, "onpremai/vllm-ds4f:0731-prebaked-v2", []string{entry})
	if err == nil {
		t.Fatal("a different digest in the containerd form was accepted")
	}
	for _, want := range []string{digest, entry, "repository onpremai/vllm-ds4f, digest " + otherDigest} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to name %q", err, want)
		}
	}

	// Another repository's entry never matches, in either form.
	for _, foreign := range []string{"onpremai/other@" + digest, "onpremai/other:0731-prebaked-v2@" + digest} {
		if err := verifyDigest(digest, "onpremai/vllm-ds4f:0731-prebaked-v2", []string{foreign}); err == nil {
			t.Fatalf("verifyDigest accepted another repository's entry %q", foreign)
		}
		if got := recordedDigestFor("onpremai/vllm-ds4f:0731-prebaked-v2", []string{foreign}); got != "" {
			t.Fatalf("recordedDigestFor(%q) = %q, want none", foreign, got)
		}
	}
}

func TestVerifyDigestNamesAnEmptyRecord(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	err := verifyDigest(digest, "vllm/vllm-openai:v1", nil)
	if err == nil || !strings.Contains(err.Error(), "Docker recorded no digests for the image") {
		t.Fatalf("error = %v, want the empty record named", err)
	}
}
