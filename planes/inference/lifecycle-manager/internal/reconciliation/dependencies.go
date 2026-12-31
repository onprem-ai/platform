// What an inference service replica waits for before anything is started.
// A replica shares exactly two concepts with the artifact loops: the model
// weight directory
// (`<provider>/<model_weights_cache_key>`, opaque here, never parsed) and the model
// image id. This module cross-checks a validated replica spec against the
// same revision's desired weights and images, turns the sibling
// reconcilers' observations into an ArtifactReadiness map, and runs the
// DEPENDENCIES_LOADING wait. A dependency that failed keeps the replica
// waiting rather than failing it -- the failure already sits on the
// artifact's own resource result -- but the replica's status message repeats
// the complete reason, so an operator reading the replica alone still
// learns why; and while every unready dependency is FAILED the wait reports
// itself blocked, so the replica's phase says the wait is stuck instead of
// showing work that is not happening.

package reconciliation

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
)

// modelImageNotDesiredCode is the not-desired reason code; the
// model-weight counterpart (modelWeightNotDesiredCode) already lives with
// the domain codes.
const modelImageNotDesiredCode = "inference-service-replica-model-image-not-desired"

// resourcePhaseReady is the only phase that counts as ready, and
// resourcePhaseFailed the only one that counts as stuck: no automatic retry
// moves a FAILED artifact (a failed download retries only on a newer
// desired-state revision; a held one resolves only by an operator's or the
// control plane's action), so a wait where every unready dependency is FAILED
// is blocked, not working.
const (
	resourcePhaseReady  = "RESOURCE_PHASE_READY"
	resourcePhaseFailed = "RESOURCE_PHASE_FAILED"
)

// ArtifactReadiness is what the model weight and model image loops report
// right now. Keys are the model weight directory (`<provider>/<directory
// name>`) and the model_image_id; a key absent from a map means the loop
// does not track it at all, which counts as not ready. The error report
// maps name the report a dependency's failure wrote (the download's or the
// pull's), only for a dependency whose failure names one.
type ArtifactReadiness struct {
	ModelWeightDirectories    map[string]string
	ModelWeightMessages       map[string]string
	ModelWeightErrorReportIDs map[string]string
	ModelImages               map[string]string
	ModelImageMessages        map[string]string
	ModelImageErrorReportIDs  map[string]string
}

// ArtifactReadinessSource is the seam the DEPENDENCIES_LOADING wait polls.
type ArtifactReadinessSource func(ctx context.Context) (ArtifactReadiness, error)

// ObservedModelWeightDirectory is the model-weights side of the readiness
// constructor's input: one observed weight directory as the model-weights
// loop reports it. Provider is empty for a top-level directory that is not
// one of the known provider directories; ResourceID is empty for a
// directory this inference node does not track.
type ObservedModelWeightDirectory struct {
	ResourceID    string
	Provider      string
	DirectoryName string
	Phase         string
	Error         *ResourceErrorDetail
	// Paused: an operator paused its download.
	Paused bool
}

// ObservedModelImage is the model-images side of the readiness
// constructor's input: one observed model image as the model-image loop
// reports it (ResourceID is the model_image_id).
type ObservedModelImage struct {
	ResourceID string
	Phase      string
	Error      *ResourceErrorDetail
	// Paused: an operator paused its download.
	Paused bool
}

// PausedDependencyMessage is a dependency's reason while an operator paused its
// download: the replica waits until someone resumes it.
const PausedDependencyMessage = "download paused; resume it under Downloads to continue"

// dependencyMessage is a dependency's reason in the wait line: its error, or
// that its download is paused, or nothing.
func dependencyMessage(err *ResourceErrorDetail, paused bool) string {
	switch {
	case err != nil:
		return err.Message
	case paused:
		return PausedDependencyMessage
	}
	return ""
}

// ArtifactReadinessFromObservations is the sibling reconcilers' observe()
// results as one readiness map. A nil slice means that loop is not wired on
// this node, which leaves its maps empty: every key then counts as not
// ready.
func ArtifactReadinessFromObservations(
	modelWeights []ObservedModelWeightDirectory,
	modelImages []ObservedModelImage,
) ArtifactReadiness {
	readiness := ArtifactReadiness{
		ModelWeightDirectories:    map[string]string{},
		ModelWeightMessages:       map[string]string{},
		ModelWeightErrorReportIDs: map[string]string{},
		ModelImages:               map[string]string{},
		ModelImageMessages:        map[string]string{},
		ModelImageErrorReportIDs:  map[string]string{},
	}
	for _, directory := range modelWeights {
		if directory.Provider == "" || directory.ResourceID == "" {
			continue
		}
		key := directory.Provider + "/" + directory.DirectoryName
		readiness.ModelWeightDirectories[key] = directory.Phase
		readiness.ModelWeightMessages[key] = dependencyMessage(directory.Error, directory.Paused)
		if directory.Error != nil {
			if errorReportID := directory.Error.Context[errorReportIDContextKey]; errorReportID != "" {
				readiness.ModelWeightErrorReportIDs[key] = errorReportID
			}
		}
	}
	for _, image := range modelImages {
		readiness.ModelImages[image.ResourceID] = image.Phase
		readiness.ModelImageMessages[image.ResourceID] = dependencyMessage(image.Error, image.Paused)
		if image.Error != nil {
			if errorReportID := image.Error.Context[errorReportIDContextKey]; errorReportID != "" {
				readiness.ModelImageErrorReportIDs[image.ResourceID] = errorReportID
			}
		}
	}
	return readiness
}

// pinnedImageReferences returns `model_image_id` -> `<reference>@<digest>`
// for every container of the replica, cross-checking the replica against the
// same revision: every model weight directory it names and every image its
// containers name must be desired in this revision too, or the control plane
// sent a replica that can never start. The two refusals are
// *specInvalidError with modelWeightNotDesiredCode / modelImageNotDesiredCode;
// a desired weight or image spec the sibling domain refuses to parse returns
// that parse error wrapped with the replica id and the revision it belongs
// to, for the caller's spec-invalid branch: the sibling's complete reason is
// preserved word for word.
func pinnedImageReferences(spec *ReplicaSpec, desiredState *platformv1.DesiredState) (map[string]string, error) {
	replicaID := spec.InferenceServiceReplicaID
	desiredDirectories := map[string]bool{}
	for _, desired := range modelweights.DesiredCachedFileSets(desiredState) {
		parsed, err := modelweights.SpecFromProtobuf(desired.Spec)
		if err != nil {
			return nil, fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
				"Inference service replica %q cannot use the model weights of desired state revision %d: %w",
				replicaID, desiredState.GetDesiredStateRevision(), err)
		}
		desiredDirectories[parsed.RelativeDestination()] = true
	}
	referenced := referencedWeightDirectories(spec)
	var missing []string
	for _, directory := range referenced {
		if !desiredDirectories[directory] {
			missing = append(missing, directory)
		}
	}
	if len(missing) > 0 {
		return nil, &specInvalidError{
			Code: modelWeightNotDesiredCode,
			Message: fmt.Sprintf(
				"Inference service replica %q references model weight directories %q which "+
					"desired state revision %d does not list; the control plane must desire "+
					"every model weight a replica mounts on the same node and revision",
				replicaID, missing, desiredState.GetDesiredStateRevision()),
		}
	}
	desiredImages := map[string]string{}
	for _, image := range desiredState.GetModelImages() {
		parsed, err := modelimages.SpecFromValues(
			image.GetModelImageId(), image.GetImageReference(), image.GetExpectedDigest(), image.GetRetention().String())
		if err != nil {
			return nil, fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
				"Inference service replica %q cannot use the model images of desired state revision %d: %w",
				replicaID, desiredState.GetDesiredStateRevision(), err)
		}
		// A tag-only image is desired by its identity; the reference it runs
		// with is the digest this node resolved it to, which the container
		// start reads from the model images loop, never from here.
		desiredImages[parsed.ModelImageID] = parsed.PullReference()
	}
	if spec.DeploymentPlan != nil && spec.Containers == nil {
		// The plan is not on this node yet, so its images are not known:
		// every desired image stays a candidate until the transition has
		// read the plan and narrowed them with pinnedFor.
		return desiredImages, nil
	}
	return pinnedFor(spec, desiredImages, desiredState.GetDesiredStateRevision())
}

// pinnedFor narrows the revision's desired images to the replica's
// containers, refusing a container whose image the revision does not desire.
func pinnedFor(spec *ReplicaSpec, desiredImages map[string]string, desiredStateRevision uint64) (map[string]string, error) {
	references := map[string]string{}
	for _, container := range specContainers(spec) {
		pinned, desired := desiredImages[container.ModelImageID]
		if !desired {
			return nil, &specInvalidError{
				Code: modelImageNotDesiredCode,
				Message: fmt.Sprintf(
					"Inference service replica %q container %q uses model image %q which "+
						"desired state revision %d does not list; the control plane must "+
						"desire every image a replica runs on the same node and revision",
					spec.InferenceServiceReplicaID, container.Name, container.ModelImageID, desiredStateRevision),
			}
		}
		references[container.ModelImageID] = pinned
	}
	return references, nil
}

// dependencyStatus is whether every dependency is READY, whether the wait
// is blocked, and the operator-facing line saying what is not.
type dependencyStatus struct {
	Ready bool
	// Blocked: at least one dependency is unready and every unready
	// dependency is FAILED — nothing the node does on its own moves any of
	// them, so the wait is stuck rather than working. A dependency that is
	// queued, transferring, or waiting out a retry backoff is the node's
	// own scheduled work and keeps the wait unblocked.
	Blocked       bool
	StatusMessage string
	// ErrorReportID is the error report a failed dependency's download or
	// pull wrote, the report that holds why the replica waits: the first
	// unready dependency's that names one (weight directories, then
	// images, each sorted). Empty when no unready dependency's failure
	// names a report. The replica's phase change carries it, so the
	// replica's card links the report with the cause.
	ErrorReportID string
}

// evaluateDependencies reports whether every dependency the replica
// references is READY, whether the wait is blocked, and the operator-facing
// line saying what is not.
func evaluateDependencies(spec *ReplicaSpec, readiness ArtifactReadiness) dependencyStatus {
	directories := referencedWeightDirectories(spec)
	images := referencedModelImageIDs(spec)
	var readyDirectories []string
	for _, directory := range directories {
		if readiness.ModelWeightDirectories[directory] == resourcePhaseReady {
			readyDirectories = append(readyDirectories, directory)
		}
	}
	var readyImages []string
	for _, image := range images {
		if readiness.ModelImages[image] == resourcePhaseReady {
			readyImages = append(readyImages, image)
		}
	}
	if len(readyDirectories) == len(directories) && len(readyImages) == len(images) {
		return dependencyStatus{Ready: true, StatusMessage: "Model weights and images are ready"}
	}
	// The blocked verdict: every unready dependency must be FAILED. An
	// unready dependency the loops do not track at all (an absent key) is
	// not FAILED — the wait for it is early, not stuck, so it keeps the
	// wait unblocked.
	blocked := true
	for _, directory := range directories {
		if readiness.ModelWeightDirectories[directory] == resourcePhaseReady {
			continue
		}
		if readiness.ModelWeightDirectories[directory] != resourcePhaseFailed {
			blocked = false
		}
	}
	for _, image := range images {
		if readiness.ModelImages[image] == resourcePhaseReady {
			continue
		}
		if readiness.ModelImages[image] != resourcePhaseFailed {
			blocked = false
		}
	}
	waiting := []string{
		fmt.Sprintf("Waiting for model weights: %d of %d ready", len(readyDirectories), len(directories)),
		fmt.Sprintf("images %d of %d ready", len(readyImages), len(images)),
	}
	var outstanding []string
	errorReportID := ""
	for _, directory := range directories {
		if readiness.ModelWeightDirectories[directory] == resourcePhaseReady {
			continue
		}
		if errorReportID == "" {
			errorReportID = readiness.ModelWeightErrorReportIDs[directory]
		}
		reason := readiness.ModelWeightMessages[directory]
		if reason != "" {
			outstanding = append(outstanding, directory+": "+reason)
		} else {
			outstanding = append(outstanding, directory)
		}
	}
	for _, image := range images {
		if readiness.ModelImages[image] == resourcePhaseReady {
			continue
		}
		if errorReportID == "" {
			errorReportID = readiness.ModelImageErrorReportIDs[image]
		}
		reason := readiness.ModelImageMessages[image]
		if reason != "" {
			outstanding = append(outstanding, image+": "+reason)
		} else {
			outstanding = append(outstanding, image)
		}
	}
	return dependencyStatus{
		Ready:         false,
		Blocked:       blocked,
		StatusMessage: strings.Join(waiting, ", ") + " (" + strings.Join(outstanding, "; ") + ")",
		ErrorReportID: errorReportID,
	}
}

// WaitingReplica is one inference service replica this node runs or
// starts that needs a model weight directory or a model image: the
// replica, its inference service, and its phase now.
type WaitingReplica struct {
	InferenceServiceReplicaID string
	InferenceServiceID        string
	Phase                     string
}

// ReplicasNeedingModelWeightDirectory lists the replicas of the desired
// state this node holds that mount the model weight directory
// (`<provider>/<model weights cache key>`), sorted by replica id: the
// replicas a failed download of it keeps waiting. A replica on its way off
// the node (stopping, stopped) needs nothing any more and is left out.
func (r *ReplicaReconciler) ReplicasNeedingModelWeightDirectory(modelWeightDirectory string) []WaitingReplica {
	return r.replicasNeeding(func(spec *ReplicaSpec) bool {
		return slices.Contains(referencedWeightDirectories(spec), modelWeightDirectory)
	})
}

// ReplicasNeedingModelImage lists the replicas whose containers run the
// model image (its model_image_id), sorted by replica id: the replicas a
// failed pull of it keeps waiting. A replica whose deployment plan is not
// read yet names no image and is not listed.
func (r *ReplicaReconciler) ReplicasNeedingModelImage(modelImageID string) []WaitingReplica {
	return r.replicasNeeding(func(spec *ReplicaSpec) bool {
		return slices.Contains(referencedModelImageIDs(spec), modelImageID)
	})
}

// replicasNeeding lists the tracked replicas, not on their way off the
// node, whose spec needs what needs answers for.
func (r *ReplicaReconciler) replicasNeeding(needs func(spec *ReplicaSpec) bool) []WaitingReplica {
	r.mu.Lock()
	defer r.mu.Unlock()
	var waiting []WaitingReplica
	for replicaID, tracked := range r.trackedReplicas {
		if tracked.spec == nil || tracked.phase == phaseStopping || tracked.phase == phaseStopped {
			continue
		}
		if !needs(tracked.spec) {
			continue
		}
		waiting = append(waiting, WaitingReplica{
			InferenceServiceReplicaID: replicaID,
			InferenceServiceID:        tracked.spec.InferenceServiceID,
			Phase:                     tracked.phase,
		})
	}
	sort.Slice(waiting, func(left, right int) bool {
		return waiting[left].InferenceServiceReplicaID < waiting[right].InferenceServiceReplicaID
	})
	return waiting
}

// waitForDependencies polls the sibling loops until every dependency is
// READY, reporting each poll's whole verdict. checkTimeLimit is the
// caller's phase timer; it fails when the phase has run past its limit, and
// nil never does. Every poll reports its status message so the replica's
// line mirrors both transfers' progress, and the blocked verdict so the
// caller can move the replica between DEPENDENCIES_LOADING and
// DEPENDENCIES_BLOCKED on the change; a report failure fails the wait whole.
func waitForDependencies(
	ctx context.Context,
	spec *ReplicaSpec,
	readinessSource ArtifactReadinessSource,
	clock replicaClock,
	pollIntervalSeconds float64,
	reportVerdict func(dependencyStatus) error,
	checkTimeLimit func() error,
) error {
	if clock == nil {
		clock = systemReplicaClock{}
	}
	for {
		if checkTimeLimit != nil {
			if err := checkTimeLimit(); err != nil {
				return err
			}
		}
		readiness, err := readinessSource(ctx)
		if err != nil {
			return err
		}
		status := evaluateDependencies(spec, readiness)
		if err := reportVerdict(status); err != nil {
			return err
		}
		if status.Ready {
			return nil
		}
		if err := clock.Sleep(ctx, secondsDuration(pollIntervalSeconds)); err != nil {
			return err
		}
	}
}

// specContainers returns the replica's container specs; a direct-process
// replica has none.
func specContainers(spec *ReplicaSpec) []ContainerSpec {
	if spec.Containers == nil {
		return nil
	}
	return spec.Containers.Containers
}

// specEngine is the engine the replica's held deployment plan names, which
// keys its phase time limits; empty for a direct-process replica and for a
// plan not read yet, which get the node defaults.
func specEngine(spec *ReplicaSpec) string {
	if spec.Containers == nil {
		return ""
	}
	return spec.Containers.Engine
}

// referencedWeightDirectories is every weight directory the replica names:
// its own list plus every container mount, sorted.
func referencedWeightDirectories(spec *ReplicaSpec) []string {
	directories := map[string]bool{}
	for _, directory := range spec.ModelWeightDirectories {
		directories[directory] = true
	}
	for _, container := range specContainers(spec) {
		for _, mount := range container.ModelWeightMounts {
			directories[mount.ModelWeightDirectory] = true
		}
	}
	result := make([]string, 0, len(directories))
	for directory := range directories {
		result = append(result, directory)
	}
	sort.Strings(result)
	return result
}

// referencedModelImageIDs is every distinct model image the replica's
// containers name, sorted.
func referencedModelImageIDs(spec *ReplicaSpec) []string {
	images := map[string]bool{}
	for _, container := range specContainers(spec) {
		images[container.ModelImageID] = true
	}
	result := make([]string, 0, len(images))
	for image := range images {
		result = append(result, image)
	}
	sort.Strings(result)
	return result
}
