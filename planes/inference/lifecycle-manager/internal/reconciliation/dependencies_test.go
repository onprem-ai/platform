package reconciliation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// containerTestSpec is a validated container replica: one own weight
// directory, one mount of a second, two containers sharing one image.
func containerTestSpec() *ReplicaSpec {
	return &ReplicaSpec{
		InferenceServiceID:        "service-1",
		InferenceServiceReplicaID: "replica-1",
		ModelWeightDirectories:    []string{"onprem-ai/model-a"},
		Containers: &containerExecution{Containers: []ContainerSpec{
			{
				Name:         "engine",
				ModelImageID: "registry.example.com/app:1.0",
				ModelWeightMounts: []ModelWeightMount{
					{ModelWeightDirectory: "onprem-ai/model-b", ContainerPath: "/weights/b"},
				},
			},
			{
				Name:         "router",
				ModelImageID: "registry.example.com/app:1.0",
			},
		}},
	}
}

func TestArtifactReadinessFromObservations(t *testing.T) {
	weights := []ObservedModelWeightDirectory{
		{ResourceID: "model-a", Provider: "onprem-ai", DirectoryName: "model-a", Phase: "RESOURCE_PHASE_READY"},
		{
			ResourceID: "model-f", Provider: "onprem-ai", DirectoryName: "model-f",
			Phase: "RESOURCE_PHASE_FAILED",
			Error: &ResourceErrorDetail{Code: "model-weight-download-failed", Message: "the download failed"},
		},
		// An empty provider or resource id is skipped: the loop does not
		// track that directory.
		{ResourceID: "", Provider: "onprem-ai", DirectoryName: "loose", Phase: "RESOURCE_PHASE_READY"},
		{ResourceID: "model-x", Provider: "", DirectoryName: "model-x", Phase: "RESOURCE_PHASE_READY"},
	}
	images := []ObservedModelImage{
		{ResourceID: "registry.example.com/app:1.0", Phase: "RESOURCE_PHASE_IN_PROGRESS"},
		{
			ResourceID: "registry.example.com/other:2.0", Phase: "RESOURCE_PHASE_FAILED",
			Error: &ResourceErrorDetail{Code: "model-image-pull-failed", Message: "the pull failed"},
		},
	}
	readiness := ArtifactReadinessFromObservations(weights, images)
	if len(readiness.ModelWeightDirectories) != 2 || readiness.ModelWeightDirectories["onprem-ai/model-a"] != "RESOURCE_PHASE_READY" {
		t.Fatalf("weight directories = %v", readiness.ModelWeightDirectories)
	}
	if readiness.ModelWeightMessages["onprem-ai/model-a"] != "" {
		t.Fatalf("weight message without an error = %q, want empty", readiness.ModelWeightMessages["onprem-ai/model-a"])
	}
	if readiness.ModelWeightMessages["onprem-ai/model-f"] != "the download failed" {
		t.Fatalf("weight message = %q, want the artifact's own reason", readiness.ModelWeightMessages["onprem-ai/model-f"])
	}
	if len(readiness.ModelImages) != 2 || readiness.ModelImages["registry.example.com/app:1.0"] != "RESOURCE_PHASE_IN_PROGRESS" {
		t.Fatalf("images = %v", readiness.ModelImages)
	}
	if readiness.ModelImageMessages["registry.example.com/app:1.0"] != "" {
		t.Fatalf("image message without an error = %q, want empty", readiness.ModelImageMessages["registry.example.com/app:1.0"])
	}
	if readiness.ModelImageMessages["registry.example.com/other:2.0"] != "the pull failed" {
		t.Fatalf("image message = %q, want the artifact's own reason", readiness.ModelImageMessages["registry.example.com/other:2.0"])
	}
}

func TestArtifactReadinessFromObservationsNilLoops(t *testing.T) {
	// A nil slice is a loop not wired on this node: empty maps, so every
	// key the replica references counts as not ready.
	readiness := ArtifactReadinessFromObservations(nil, nil)
	if len(readiness.ModelWeightDirectories) != 0 || len(readiness.ModelWeightMessages) != 0 ||
		len(readiness.ModelImages) != 0 || len(readiness.ModelImageMessages) != 0 {
		t.Fatalf("readiness = %+v, want empty maps", readiness)
	}
}

func TestEvaluateDependenciesReady(t *testing.T) {
	readiness := ArtifactReadiness{
		ModelWeightDirectories: map[string]string{
			"onprem-ai/model-a": "RESOURCE_PHASE_READY",
			"onprem-ai/model-b": "RESOURCE_PHASE_READY",
		},
		ModelImages: map[string]string{"registry.example.com/app:1.0": "RESOURCE_PHASE_READY"},
	}
	status := evaluateDependencies(containerTestSpec(), readiness)
	if !status.Ready {
		t.Fatalf("status = %+v, want ready", status)
	}
	if status.StatusMessage != "Model weights and images are ready" {
		t.Fatalf("message = %q, want the ready line verbatim", status.StatusMessage)
	}
}

func TestEvaluateDependenciesWaitingLine(t *testing.T) {
	// One of two directories ready (the unready one carries the artifact's
	// own reason), the image not ready and untracked (no reason at all).
	readiness := ArtifactReadiness{
		ModelWeightDirectories: map[string]string{"onprem-ai/model-a": "RESOURCE_PHASE_READY"},
		ModelWeightMessages:    map[string]string{"onprem-ai/model-b": "downloading, 40%"},
	}
	status := evaluateDependencies(containerTestSpec(), readiness)
	if status.Ready {
		t.Fatalf("status = %+v, want waiting", status)
	}
	if status.Blocked {
		t.Fatal("an untracked (absent) dependency counted as blocked; the wait for it is early, not stuck")
	}
	want := "Waiting for model weights: 1 of 2 ready, images 0 of 1 ready " +
		"(onprem-ai/model-b: downloading, 40%; registry.example.com/app:1.0)"
	if status.StatusMessage != want {
		t.Fatalf("message = %q, want %q", status.StatusMessage, want)
	}
}

// The blocked verdict: every unready dependency FAILED means nothing the
// node does on its own moves any of them, so the wait is stuck rather than
// working and the phase must say so.
func TestEvaluateDependenciesBlockedWhenEveryUnreadyDependencyIsFailed(t *testing.T) {
	readiness := ArtifactReadiness{
		ModelWeightDirectories: map[string]string{
			"onprem-ai/model-a": "RESOURCE_PHASE_FAILED",
			"onprem-ai/model-b": "RESOURCE_PHASE_FAILED",
		},
		ModelWeightMessages: map[string]string{"onprem-ai/model-a": "Model downloads are on hold"},
		ModelImages:         map[string]string{"registry.example.com/app:1.0": "RESOURCE_PHASE_FAILED"},
		ModelImageMessages:  map[string]string{"registry.example.com/app:1.0": "Could not download the container image"},
	}
	status := evaluateDependencies(containerTestSpec(), readiness)
	if status.Ready {
		t.Fatalf("status = %+v, want waiting", status)
	}
	if !status.Blocked {
		t.Fatal("every unready dependency is FAILED, want the wait blocked")
	}
	if !strings.Contains(status.StatusMessage, "onprem-ai/model-a: Model downloads are on hold") {
		t.Fatalf("message = %q, want the failed dependency's complete reason", status.StatusMessage)
	}
}

// One dependency still moving keeps the wait unblocked: the node's own
// scheduled work is in flight, so the wait is working, not stuck.
func TestEvaluateDependenciesUnblockedWhileAnyDependencyMoves(t *testing.T) {
	for name, phase := range map[string]string{
		"queued":       "RESOURCE_PHASE_PENDING",
		"transferring": "RESOURCE_PHASE_IN_PROGRESS",
		"untracked":    "",
	} {
		readiness := ArtifactReadiness{
			ModelWeightDirectories: map[string]string{"onprem-ai/model-a": "RESOURCE_PHASE_FAILED"},
			ModelImages:            map[string]string{"registry.example.com/app:1.0": phase},
		}
		status := evaluateDependencies(containerTestSpec(), readiness)
		if status.Blocked {
			t.Fatalf("%s: the wait is blocked although the image is %q", name, phase)
		}
	}
}

func TestEvaluateDependenciesAbsentKeyCountsAsNotReady(t *testing.T) {
	status := evaluateDependencies(containerTestSpec(), ArtifactReadiness{})
	if status.Ready {
		t.Fatal("an untracked dependency counted as ready")
	}
	if !strings.Contains(status.StatusMessage, "Waiting for model weights: 0 of 2 ready, images 0 of 1 ready") {
		t.Fatalf("message = %q, want the zero counts", status.StatusMessage)
	}
}

func TestEvaluateDependenciesNoDependenciesIsReady(t *testing.T) {
	spec := &ReplicaSpec{
		InferenceServiceID:        "service-1",
		InferenceServiceReplicaID: "replica-1",
		Containers: &containerExecution{Containers: []ContainerSpec{{
			Name: "idle", ModelImageID: "registry.example.com/app:1.0",
		}}},
	}
	readiness := ArtifactReadiness{
		ModelImages: map[string]string{"registry.example.com/app:1.0": "RESOURCE_PHASE_READY"},
	}
	status := evaluateDependencies(spec, readiness)
	if !status.Ready || status.StatusMessage != "Model weights and images are ready" {
		t.Fatalf("status = %+v, want ready with nothing to wait for", status)
	}
}

// scriptedReadinessSource answers one readiness round per call, in order,
// parking on the last round once they are exhausted. Mutex-guarded: the
// transition polls it from its own goroutine while the test asserts.
type scriptedReadinessSource struct {
	mu     sync.Mutex
	rounds []ArtifactReadiness
	calls  int
}

func (s *scriptedReadinessSource) readiness(ctx context.Context) (ArtifactReadiness, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index := s.calls
	if index >= len(s.rounds) {
		index = len(s.rounds) - 1
	}
	s.calls++
	return s.rounds[index], nil
}

func TestWaitForDependenciesPollsUntilReady(t *testing.T) {
	spec := containerTestSpec()
	observations := []ArtifactReadiness{
		{}, // nothing tracked yet
		{
			ModelWeightDirectories: map[string]string{"onprem-ai/model-a": "RESOURCE_PHASE_READY"},
		},
		{
			ModelWeightDirectories: map[string]string{
				"onprem-ai/model-a": "RESOURCE_PHASE_READY",
				"onprem-ai/model-b": "RESOURCE_PHASE_READY",
			},
			ModelImages: map[string]string{"registry.example.com/app:1.0": "RESOURCE_PHASE_READY"},
		},
	}
	calls := 0
	source := ArtifactReadinessSource(func(ctx context.Context) (ArtifactReadiness, error) {
		readiness := observations[calls]
		calls++
		return readiness, nil
	})
	var reported []dependencyStatus
	clock := &scriptedReplicaClock{}
	if err := waitForDependencies(context.Background(), spec, source, clock, 2.0,
		func(status dependencyStatus) error {
			reported = append(reported, status)
			return nil
		}, nil); err != nil {
		t.Fatalf("waitForDependencies() = %v, want nil", err)
	}
	if calls != 3 {
		t.Fatalf("source calls = %d, want 3", calls)
	}
	if len(reported) != 3 || reported[2].StatusMessage != "Model weights and images are ready" {
		t.Fatalf("reported = %v, want the last report to be the ready line", reported)
	}
	if len(clock.sleeps) != 2 || clock.sleeps[0] != 2.0 {
		t.Fatalf("sleeps = %v, want one poll interval per unready round", clock.sleeps)
	}
}

// The blocked verdict rides every report, so the caller can move the
// replica between DEPENDENCIES_LOADING and DEPENDENCIES_BLOCKED on the
// change, and a report failure fails the wait whole. The fixture names two
// weight directories and one image, so a blocked round must fail all three
// and a moving round must move at least one.
func TestWaitForDependenciesReportsTheBlockedVerdict(t *testing.T) {
	spec := containerTestSpec()
	observations := []ArtifactReadiness{
		{ // Every dependency FAILED: blocked.
			ModelWeightDirectories: map[string]string{
				"onprem-ai/model-a": "RESOURCE_PHASE_FAILED",
				"onprem-ai/model-b": "RESOURCE_PHASE_FAILED",
			},
			ModelImages: map[string]string{"registry.example.com/app:1.0": "RESOURCE_PHASE_FAILED"},
		},
		{ // One dependency moves again: unblocked.
			ModelWeightDirectories: map[string]string{
				"onprem-ai/model-a": "RESOURCE_PHASE_IN_PROGRESS",
				"onprem-ai/model-b": "RESOURCE_PHASE_FAILED",
			},
			ModelImages: map[string]string{"registry.example.com/app:1.0": "RESOURCE_PHASE_FAILED"},
		},
		{ // Everything ready.
			ModelWeightDirectories: map[string]string{
				"onprem-ai/model-a": "RESOURCE_PHASE_READY",
				"onprem-ai/model-b": "RESOURCE_PHASE_READY",
			},
			ModelImages: map[string]string{"registry.example.com/app:1.0": "RESOURCE_PHASE_READY"},
		},
	}
	calls := 0
	source := ArtifactReadinessSource(func(ctx context.Context) (ArtifactReadiness, error) {
		readiness := observations[calls]
		calls++
		return readiness, nil
	})
	var verdicts []bool
	clock := &scriptedReplicaClock{}
	if err := waitForDependencies(context.Background(), spec, source, clock, 2.0,
		func(status dependencyStatus) error {
			verdicts = append(verdicts, status.Blocked)
			return nil
		}, nil); err != nil {
		t.Fatalf("waitForDependencies() = %v, want nil", err)
	}
	want := []bool{true, false, false}
	if !slices.Equal(verdicts, want) {
		t.Fatalf("verdicts = %v, want %v (blocked while every dependency is FAILED, unblocked once one moves)", verdicts, want)
	}
}

func TestWaitForDependenciesFailsWholeOnAReportFailure(t *testing.T) {
	spec := containerTestSpec()
	source := ArtifactReadinessSource(func(ctx context.Context) (ArtifactReadiness, error) {
		return ArtifactReadiness{}, nil
	})
	reportFailure := errors.New("could not record the replica's phase")
	err := waitForDependencies(context.Background(), spec, source,
		&scriptedReplicaClock{}, 2.0,
		func(status dependencyStatus) error { return reportFailure }, nil)
	if !errors.Is(err, reportFailure) {
		t.Fatalf("waitForDependencies() = %v, want the report error unchanged", err)
	}
}

func TestWaitForDependenciesChecksThePhaseLimitEveryRound(t *testing.T) {
	spec := containerTestSpec()
	source := ArtifactReadinessSource(func(ctx context.Context) (ArtifactReadiness, error) {
		return ArtifactReadiness{}, nil
	})
	limitErr := errors.New("phase time limit exceeded")
	rounds := 0
	check := func() error {
		rounds++
		if rounds > 2 {
			return limitErr
		}
		return nil
	}
	clock := &scriptedReplicaClock{}
	err := waitForDependencies(context.Background(), spec, source, clock, 2.0,
		func(status dependencyStatus) error { return nil }, check)
	if !errors.Is(err, limitErr) {
		t.Fatalf("waitForDependencies() = %v, want the phase-limit error", err)
	}
	if rounds != 3 {
		t.Fatalf("limit checks = %d, want one per round including the first", rounds)
	}
}

func TestWaitForDependenciesPropagatesTheSourceError(t *testing.T) {
	source := ArtifactReadinessSource(func(ctx context.Context) (ArtifactReadiness, error) {
		return ArtifactReadiness{}, errors.New("the model-weights observation failed")
	})
	err := waitForDependencies(context.Background(), containerTestSpec(), source,
		&scriptedReplicaClock{}, 2.0, func(status dependencyStatus) error { return nil }, nil)
	if err == nil || !strings.Contains(err.Error(), "the model-weights observation failed") {
		t.Fatalf("waitForDependencies() = %v, want the source error unchanged", err)
	}
}

func TestPinnedImageReferencesResolvesReferences(t *testing.T) {
	spec := containerTestSpec()
	desiredState := &platformv1.DesiredState{
		DesiredStateRevision: 7,
		ModelWeights: []*platformv1.ModelWeightSpec{
			desiredTestWeight("model-a"),
			desiredTestWeight("model-b"),
		},
		ModelImages: []*platformv1.ModelImageSpec{desiredTestImage()},
	}
	references, err := pinnedImageReferences(spec, desiredState)
	if err != nil {
		t.Fatalf("pinnedImageReferences() = %v, want nil", err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	if len(references) != 1 || references["registry.example.com/app:1.0"] != "registry.example.com/app:1.0@"+digest {
		t.Fatalf("references = %v, want the pinned <reference>@<digest>", references)
	}
}

func TestPinnedImageReferencesRefusesUndesiredWeightDirectory(t *testing.T) {
	spec := containerTestSpec()
	// The revision lists model-a but not model-b, which the engine mounts.
	desiredState := &platformv1.DesiredState{
		DesiredStateRevision: 7,
		ModelWeights: []*platformv1.ModelWeightSpec{{
			ModelWeightsCacheKey: "model-a",
			Source: &platformv1.CachedFileSetSource{
				Provider: &platformv1.CachedFileSetSource_OnpremAi{
					OnpremAi: &platformv1.OnpremAiModelSource{Repository: "model-a"},
				},
			},
		}},
		ModelImages: []*platformv1.ModelImageSpec{desiredTestImage()},
	}
	_, err := pinnedImageReferences(spec, desiredState)
	if err == nil {
		t.Fatal("an undesired weight directory was accepted")
	}
	var invalid *specInvalidError
	ok := errors.As(err, &invalid)
	if !ok || invalid.Code != modelWeightNotDesiredCode {
		t.Fatalf("error = %+v, want the model-weight-not-desired code", err)
	}
	want := `Inference service replica "replica-1" references model weight directories ` +
		`["onprem-ai/model-b"] which desired state revision 7 does not list; the control plane ` +
		`must desire every model weight a replica mounts on the same node and revision`
	if invalid.Message != want {
		t.Fatalf("message = %q, want %q", invalid.Message, want)
	}
}

func TestPinnedImageReferencesRefusesUndesiredImage(t *testing.T) {
	spec := containerTestSpec()
	desiredState := &platformv1.DesiredState{
		DesiredStateRevision: 7,
		ModelWeights: []*platformv1.ModelWeightSpec{
			desiredTestWeight("model-a"),
			desiredTestWeight("model-b"),
		},
		// No model images at all.
	}
	_, err := pinnedImageReferences(spec, desiredState)
	if err == nil {
		t.Fatal("an undesired image was accepted")
	}
	var invalid *specInvalidError
	ok := errors.As(err, &invalid)
	if !ok || invalid.Code != modelImageNotDesiredCode {
		t.Fatalf("error = %+v, want the model-image-not-desired code", err)
	}
	want := `Inference service replica "replica-1" container "engine" uses model image ` +
		`"registry.example.com/app:1.0" which desired state revision 7 does not list; the ` +
		`control plane must desire every image a replica runs on the same node and revision`
	if invalid.Message != want {
		t.Fatalf("message = %q, want %q", invalid.Message, want)
	}
}

func TestPinnedImageReferencesPropagatesTheSiblingParseError(t *testing.T) {
	spec := containerTestSpec()
	// A weight spec with no source is a malformed desired artifact: the
	// sibling domain's parse error propagates for the caller's spec-invalid
	// branch, never a revision abort.
	desiredState := &platformv1.DesiredState{
		DesiredStateRevision: 7,
		ModelWeights:         []*platformv1.ModelWeightSpec{{ModelWeightsCacheKey: "model-a"}},
		ModelImages:          []*platformv1.ModelImageSpec{desiredTestImage()},
	}
	_, err := pinnedImageReferences(spec, desiredState)
	if err == nil {
		t.Fatal("a malformed desired weight spec was accepted")
	}
	if errors.As(err, new(*specInvalidError)) {
		t.Fatalf("error = %+v, want the sibling domain's parse error, not a replica refusal", err)
	}
	// The parse failure carries the replica id and the revision it belongs
	// to, with the sibling's complete reason preserved word for word.
	for _, want := range []string{"replica-1", "revision 7", "provider"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to name %q (the replica, the revision, the sibling's reason)", err, want)
		}
	}
}

func TestPinnedImageReferencesWrapsTheSiblingImageParseErrorWithReplicaAndRevision(t *testing.T) {
	spec := containerTestSpec()
	// An image spec with no reference is a malformed desired artifact.
	desiredState := &platformv1.DesiredState{
		DesiredStateRevision: 7,
		ModelWeights: []*platformv1.ModelWeightSpec{
			desiredTestWeight("model-a"),
			desiredTestWeight("model-b"),
		},
		ModelImages: []*platformv1.ModelImageSpec{{
			ModelImageId:   "registry.example.com/app",
			ExpectedDigest: "sha256:" + strings.Repeat("a", 64),
		}},
	}
	_, err := pinnedImageReferences(spec, desiredState)
	if err == nil {
		t.Fatal("a malformed desired image spec was accepted")
	}
	if errors.As(err, new(*specInvalidError)) {
		t.Fatalf("error = %+v, want the sibling domain's parse error, not a replica refusal", err)
	}
	for _, want := range []string{"replica-1", "revision 7"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to name %q (the replica, the revision)", err, want)
		}
	}
}

func TestModelImageNotDesiredCodeIsVerbatim(t *testing.T) {
	if modelImageNotDesiredCode != "inference-service-replica-model-image-not-desired" {
		t.Fatalf("code = %q", modelImageNotDesiredCode)
	}
}

func desiredTestWeight(modelWeightsCacheKey string) *platformv1.ModelWeightSpec {
	return &platformv1.ModelWeightSpec{
		ModelWeightsCacheKey: modelWeightsCacheKey,
		Source: &platformv1.CachedFileSetSource{
			Provider: &platformv1.CachedFileSetSource_OnpremAi{
				OnpremAi: &platformv1.OnpremAiModelSource{Repository: modelWeightsCacheKey},
			},
		},
	}
}

func desiredTestImage() *platformv1.ModelImageSpec {
	return &platformv1.ModelImageSpec{
		ModelImageId:   "registry.example.com/app:1.0",
		ImageReference: "registry.example.com/app:1.0",
		ExpectedDigest: "sha256:" + strings.Repeat("a", 64),
		Retention:      platformv1.RetentionPolicy_RETENTION_POLICY_RETAIN,
	}
}

// A dependency an operator paused says so in the replica's wait line, with
// the next step; an error it carries is said first.
func TestAPausedDependencyNamesTheResumeInTheWaitLine(t *testing.T) {
	readiness := ArtifactReadinessFromObservations(
		[]ObservedModelWeightDirectory{{
			ResourceID: "org--paused", Provider: "onprem-ai", DirectoryName: "org--paused",
			Phase: "RESOURCE_PHASE_PENDING", Paused: true,
		}},
		[]ObservedModelImage{{ResourceID: "vllm/vllm-openai:v1", Phase: "RESOURCE_PHASE_PENDING", Paused: true}},
	)
	if got := readiness.ModelWeightMessages["onprem-ai/org--paused"]; got != PausedDependencyMessage {
		t.Fatalf("weight message = %q, want %q", got, PausedDependencyMessage)
	}
	if got := readiness.ModelImageMessages["vllm/vllm-openai:v1"]; got != PausedDependencyMessage {
		t.Fatalf("image message = %q, want %q", got, PausedDependencyMessage)
	}
	failed := ArtifactReadinessFromObservations([]ObservedModelWeightDirectory{{
		ResourceID: "org--paused", Provider: "onprem-ai", DirectoryName: "org--paused",
		Phase: "RESOURCE_PHASE_FAILED", Paused: true, Error: &ResourceErrorDetail{Message: "the disk is full"},
	}}, nil)
	if got := failed.ModelWeightMessages["onprem-ai/org--paused"]; got != "the disk is full" {
		t.Fatalf("message of a paused download that failed = %q, want its error", got)
	}
}
