// The observation layer: what the model-image reconciler reports about the
// images it tracks — each image's resource phase, digest, and size, the
// LIVE transfer progress of every pull attempt (layers, bytes, percent,
// speed, mid-flight), the resource results the revision's
// DesiredStateResult aggregates, and the container image store's storage
// inventory. The phase vocabulary is the contract's RESOURCE_PHASE_* /
// TRANSFER_PHASE_* names: the Stage* strings stay the reconciler's internal
// pull-stage vocabulary and the observation maps them — THE LIVE PULL'S
// STAGE IS THE RESOURCE'S PHASE.

package modelimages

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// listStreakKey is the failure streak of reading the tracked model images.
const listStreakKey = "list"

// Resource phase names, the contract's vocabulary.
const (
	ResourcePhaseUnspecified = "RESOURCE_PHASE_UNSPECIFIED"
	ResourcePhasePending     = "RESOURCE_PHASE_PENDING"
	ResourcePhaseInProgress  = "RESOURCE_PHASE_IN_PROGRESS"
	resourcePhaseReady       = "RESOURCE_PHASE_READY"
	resourcePhaseRemoving    = "RESOURCE_PHASE_REMOVING"
	resourcePhaseFailed      = "RESOURCE_PHASE_FAILED"
)

// Transfer phase names, the contract's vocabulary for one download or pull.
const (
	TransferPhaseUnspecified     = "TRANSFER_PHASE_UNSPECIFIED"
	transferPhaseQueued          = "TRANSFER_PHASE_QUEUED"
	transferPhaseDownloading     = "TRANSFER_PHASE_DOWNLOADING"
	transferPhaseVerifying       = "TRANSFER_PHASE_VERIFYING"
	transferPhaseCompleted       = "TRANSFER_PHASE_COMPLETED"
	TransferPhaseCancelRequested = "TRANSFER_PHASE_CANCEL_REQUESTED"
	TransferPhaseCancelled       = "TRANSFER_PHASE_CANCELLED"
	transferPhaseFailed          = "TRANSFER_PHASE_FAILED"
	TransferPhasePaused          = "TRANSFER_PHASE_PAUSED"
)

// resourceKindModelImage is the resource kind this loop reports.
const resourceKindModelImage = "RESOURCE_KIND_MODEL_IMAGE"

// storageKindModelRegistry is the image store's inventory kind.
const storageKindModelRegistry = "STORAGE_KIND_MODEL_REGISTRY"

// transferPhaseForStage maps a pull stage onto the contract's TransferPhase
// name: a pulling stage whose layers are
// extracting is VERIFYING (extraction is part of the pull), otherwise
// DOWNLOADING.
func transferPhaseForStage(stage string, layersExtracting bool) (string, error) {
	switch stage {
	case stageQueued:
		return transferPhaseQueued, nil
	case stagePulling:
		if layersExtracting {
			return transferPhaseVerifying, nil
		}
		return transferPhaseDownloading, nil
	case stageVerifyingDigest:
		return transferPhaseVerifying, nil
	case StageCompleted:
		return transferPhaseCompleted, nil
	case stageFailed:
		return transferPhaseFailed, nil
	}
	return "", fmt.Errorf("unknown model image pull stage %q", stage)
}

// PausedMessage is the status line of an image download an operator
// paused: the layers it finished stay, and it continues from them.
const PausedMessage = "Paused; it keeps the layers it finished and continues when it is resumed"

// PausedForMaintenanceMessage is the status line of a download the node's
// maintenance holds: it waits, queued, and runs when maintenance ends.
const PausedForMaintenanceMessage = "Paused for the inference node's maintenance; it continues when maintenance ends"

// PullStageStatusMessage is the operator-facing line for every stage but
// failed, whose line carries the error and is composed by the caller.
func PullStageStatusMessage(stage string, layersSeen, layersDone, layersExtracting int) (string, error) {
	switch stage {
	case stageQueued:
		return "Queued", nil
	case stagePulling:
		if layersExtracting > 0 {
			return fmt.Sprintf("Extracting %d of %d layers", layersDone+layersExtracting, layersSeen), nil
		}
		if layersSeen == 0 {
			return "Pulling image", nil
		}
		return fmt.Sprintf("Pulling %d of %d layers", layersDone, layersSeen), nil
	case stageVerifyingDigest:
		return "Verifying image digest", nil
	case StageCompleted:
		return "Pulled", nil
	case stageFailed:
		return "Failed", nil
	}
	return "", fmt.Errorf("unknown model image pull stage %q", stage)
}

// observedImage is one tracked image's observed state, the observed
// counterpart of the contract's ModelImage message: the resource id (the
// model_image_id), the image reference, the digest Docker recorded for the
// pinned reference — verified to be the spec's expected digest, and empty
// until the image is READY —, the size from the Docker inspect, the
// contract's ResourcePhase name, and the complete reason for a failure.
type observedImage struct {
	ResourceID     string
	ImageReference string
	Digest         string
	SizeBytes      uint64
	Phase          string // ResourcePhase name (RESOURCE_PHASE_*)
	Error          *ResourceError
	// LastUsedAt is when a replica that ran it was last released; nil for
	// none.
	LastUsedAt *time.Time
}

// imageTransferObservation is one pull attempt's LIVE progress, the
// observed counterpart of the contract's TransferProgress message: the
// folded layer bytes and percent while the pull runs, the
// throughput window's bytes-per-second reported only while DOWNLOADING,
// and the settle path's verifying-digest → completed/failed stages.
type imageTransferObservation struct {
	TransferID      string
	ResourceID      string
	ResourceKind    string
	Phase           string // TransferPhase name (TRANSFER_PHASE_*)
	CompletedBytes  uint64
	TotalBytes      uint64
	ProgressPercent uint32
	BytesPerSecond  uint64
	StatusMessage   string
	StartedAt       *time.Time
	UpdatedAt       time.Time
	Error           *ResourceError
}

// resourceResultObservation is one image's phase for the revision's
// DesiredStateResult.
type resourceResultObservation struct {
	ResourceID   string
	ResourceKind string
	Phase        string
	Error        *ResourceError
}

// ModelImageObservation is one full observation pass: everything the
// model-image reconciler reports for the current desired-state revision.
// Storage is nil on an inference node without a container runtime.
type ModelImageObservation struct {
	DesiredStateRevision uint64
	ModelImages          []observedImage
	Transfers            []imageTransferObservation
	ResourceResults      []resourceResultObservation
	Storage              *StorageObservation
}

// transferProgressPercent is the progress percent: 100 when completed,
// else completed*100/total, 0 without a total, capped at 100.
func transferProgressPercent(stage string, completedBytes, totalBytes uint64) uint32 {
	if stage == StageCompleted {
		return 100
	}
	if totalBytes <= 0 {
		return 0
	}
	percent := completedBytes * 100 / totalBytes
	if percent > 100 {
		percent = 100
	}
	return uint32(percent)
}

// pullTransferObservation builds one pull attempt's live transfer
// observation. Reads the pull under the caller's state mutex.
func pullTransferObservation(pull *pullAttempt) (imageTransferObservation, error) {
	progress := pull.tracker.Progress()
	phase, err := transferPhaseForStage(progress.Stage, progress.ExtractingLayers > 0)
	if err != nil {
		return imageTransferObservation{}, err
	}
	message, err := PullStageStatusMessage(progress.Stage, progress.TotalLayers, progress.CompletedLayers, progress.ExtractingLayers)
	if err != nil {
		return imageTransferObservation{}, err
	}
	if progress.Stage == stageFailed && pull.err != nil {
		message = "Failed: " + pull.err.Message
	}
	if progress.Stage == stageQueued && pull.pausedForMaintenance {
		message = PausedForMaintenanceMessage
	}
	if pull.pausedByOperator && !pull.settled() {
		phase, message = TransferPhasePaused, PausedMessage
	}
	bytesPerSecond := uint64(0)
	if phase == transferPhaseDownloading {
		bytesPerSecond = pull.bytesPerSecond
	}
	return imageTransferObservation{
		TransferID:      pull.transferID,
		ResourceID:      pull.spec.ModelImageID,
		ResourceKind:    resourceKindModelImage,
		Phase:           phase,
		CompletedBytes:  uint64(progress.CompletedBytes),                                                                       //nolint:gosec // the tracker accumulates only non-negative layer byte counts, so the sum fits the uint64 field
		TotalBytes:      uint64(progress.TotalBytes),                                                                           //nolint:gosec // the tracker accumulates only non-negative layer byte counts, so the sum fits the uint64 field
		ProgressPercent: transferProgressPercent(progress.Stage, uint64(progress.CompletedBytes), uint64(progress.TotalBytes)), //nolint:gosec // both arguments are the non-negative layer byte counts above, which fit the uint64 parameters
		BytesPerSecond:  bytesPerSecond,
		StatusMessage:   message,
		StartedAt:       pull.startedAt,
		UpdatedAt:       pull.updatedAt,
		Error:           pull.err,
	}, nil
}

// ObserveDetailed returns the full model-image observation for the current
// desired-state revision: every tracked image's phase, digest, and size
// through the tracked-state ladder; one LIVE transfer observation per
// pull attempt, sorted by model image id; the resource results; and the
// image-store storage inventory. The tracked rows come from the state
// store (rows a previous process wrote included); an image nothing has
// looked at yet is inspected once, and a Docker failure there is reported
// on that resource with the complete reason.
func (r *Reconciler) ObserveDetailed(ctx context.Context) ModelImageObservation {
	// The tracked records — the store is authoritative, so a restart
	// neither leaks images nor forgets them. A list
	// that fails is NOT an empty observation: an empty result once let the
	// management stream's all-ready aggregation answer APPLY_STATE_APPLIED
	// vacuously while the image loop was blind, and the snapshot's image
	// list emptied — images vanished from the control plane. The failure
	// becomes one FAILED resource result carrying the complete reason, so
	// the aggregation can never answer all-ready over it.
	tracked, listErr := r.listTracked(ctx)
	if listErr != nil {
		cause := "this inference node could not read its list of tracked container images from its database: " +
			listErr.Error()
		failure := &ResourceError{
			Code: ReasonDockerCallFailed,
			Message: redaction.RedactSensitiveText(
				"Image list unreadable.\nCause: "+cause, redaction.DefaultTextLimit),
			Retryable: true,
		}
		r.reportFailure(listStreakKey, "could not list the tracked model images for the observation",
			failure, cause, map[string]string{
				errorTextContextKey: redaction.RedactSensitiveText(listErr.Error(), redaction.DefaultTextLimit),
			})
		r.mu.Lock()
		revision := r.revision
		r.mu.Unlock()
		observation := ModelImageObservation{DesiredStateRevision: revision}
		observation.ResourceResults = append(observation.ResourceResults, resourceResultObservation{
			ResourceID:   "model-images",
			ResourceKind: resourceKindModelImage,
			Phase:        resourcePhaseFailed,
			Error:        failure,
		})
		return observation
	}
	r.endStreak(listStreakKey)

	// The storage inventory (nil on a direct-process node).
	storage := r.storageInventory(ctx)

	images := make([]observedImage, 0, len(tracked))
	results := make([]resourceResultObservation, 0, len(tracked))
	// A digest change's refused best-effort removal surfaces here: the old
	// pinned reference's bytes stay on this node with no tracked row
	// naming them, so the strand is its own resource result — REMOVING
	// with its error and next step — until the daemon no longer holds the
	// reference.
	for _, reference := range sortedStrandReferences(r.strandErrors) {
		results = append(results, resourceResultObservation{
			ResourceID:   reference,
			ResourceKind: resourceKindModelImage,
			Phase:        resourcePhaseRemoving,
			Error:        r.strandErrors[reference],
		})
	}
	reportedIDs := make(map[string]bool, len(tracked))
	for _, record := range sortedTracked(tracked) {
		image := r.trackedImageObservation(ctx, record)
		image.LastUsedAt = record.LastUsedAt
		images = append(images, image)
		results = append(results, resourceResultObservation{
			ResourceID:   image.ResourceID,
			ResourceKind: resourceKindModelImage,
			Phase:        image.Phase,
			Error:        image.Error,
		})
		reportedIDs[image.ResourceID] = true
	}

	// The revision's per-spec failures for images that were never tracked:
	// one FAILED resource result each.
	r.mu.Lock()
	specErrors := r.specErrors
	revision := r.revision
	r.mu.Unlock()
	errorIDs := make([]string, 0, len(specErrors))
	for id := range specErrors {
		if !reportedIDs[id] {
			errorIDs = append(errorIDs, id)
		}
	}
	sort.Strings(errorIDs)
	for _, id := range errorIDs {
		results = append(results, resourceResultObservation{
			ResourceID:   id,
			ResourceKind: resourceKindModelImage,
			Phase:        resourcePhaseFailed,
			Error:        specErrors[id],
		})
	}

	// One transfer observation per pull attempt, sorted by model image id
	// — the LIVE progress of every pull this process started, settled
	// attempts included until a later revision drops them.
	r.mu.Lock()
	pullIDs := make([]string, 0, len(r.pulls))
	for id := range r.pulls {
		pullIDs = append(pullIDs, id)
	}
	sort.Strings(pullIDs)
	transfers := make([]imageTransferObservation, 0, len(pullIDs))
	var transferErrors []error
	for _, id := range pullIDs {
		transfer, err := pullTransferObservation(r.pulls[id])
		if err != nil {
			transferErrors = append(transferErrors, fmt.Errorf("the pull for model image %q: %w", id, err))
			continue
		}
		transfers = append(transfers, transfer)
	}
	r.mu.Unlock()
	for _, transferErr := range transferErrors {
		r.logger.Error("could not build a model image transfer observation", "error", transferErr.Error())
	}

	return ModelImageObservation{
		DesiredStateRevision: revision,
		ModelImages:          images,
		Transfers:            transfers,
		ResourceResults:      results,
		Storage:              storage,
	}
}

// trackedImageObservation resolves one tracked image's observed state
// through the tracked-state ladder: a
// removal Docker refused reports REMOVING with the recorded reason; the
// revision's spec failure reports FAILED; a direct-process node reports
// the unsupported refusal; a live pull's stage IS the resource's phase; a
// cached inspect answers from memory; an image nothing has looked at yet
// is inspected once.
func (r *Reconciler) trackedImageObservation(ctx context.Context, record StateRecord) observedImage {
	// A tag-only image is the digest its tag resolved to on this node; one
	// not resolved yet has no pinned reference until its pull completes.
	pinned := record.PinnedReference()
	r.mu.Lock()
	if failure, hasFailure := r.removalErrors[record.ModelImageID]; hasFailure {
		r.mu.Unlock()
		return observedImage{
			ResourceID:     record.ModelImageID,
			ImageReference: record.ImageReference,
			Phase:          resourcePhaseRemoving,
			Error:          failure,
		}
	}
	if failure, hasFailure := r.specErrors[record.ModelImageID]; hasFailure {
		r.mu.Unlock()
		return observedImage{
			ResourceID:     record.ModelImageID,
			ImageReference: record.ImageReference,
			Phase:          resourcePhaseFailed,
			Error:          failure,
		}
	}
	directProcess := r.directProcess
	pull, hasPull := r.pulls[record.ModelImageID]
	pullMatchesRecord := hasPull && (pull.spec.ExpectedDigest == record.Digest() || (pull.spec.TagOnly() && record.ExpectedDigest == ""))
	var cachedSize *uint64
	if !pullMatchesRecord {
		cachedSize = r.presentImages[pinned]
	}
	r.mu.Unlock()

	// A direct-process node: no Docker call at all — the tracked image
	// reports the unsupported refusal.
	if directProcess {
		return observedImage{
			ResourceID:     record.ModelImageID,
			ImageReference: record.ImageReference,
			Phase:          resourcePhaseFailed,
			Error: &ResourceError{
				Code:      reasonUnsupportedOnDirectProcess,
				Message:   unsupportedOnDirectProcessMessage,
				Retryable: false,
				Context:   recordContext(record),
			},
		}
	}

	// A live pull for the id with the record's digest: THE PULL'S STAGE IS
	// THE RESOURCE'S PHASE.
	if pullMatchesRecord {
		r.mu.Lock()
		stage := pull.tracker.stage
		sizeBytes := pull.sizeBytes
		pullErr := pull.err
		pullResolvedDigest := pull.resolvedDigest
		r.mu.Unlock()
		switch stage {
		case stageQueued:
			return observedImage{ResourceID: record.ModelImageID, ImageReference: record.ImageReference, Phase: ResourcePhasePending}
		case stagePulling, stageVerifyingDigest:
			return observedImage{ResourceID: record.ModelImageID, ImageReference: record.ImageReference, Phase: ResourcePhaseInProgress}
		case StageCompleted:
			digest := record.Digest()
			if digest == "" {
				digest = pullResolvedDigest
			}
			return observedImage{
				ResourceID:     record.ModelImageID,
				ImageReference: record.ImageReference,
				Digest:         digest,
				SizeBytes:      sizeBytes,
				Phase:          resourcePhaseReady,
			}
		case stageFailed:
			return observedImage{
				ResourceID:     record.ModelImageID,
				ImageReference: record.ImageReference,
				Phase:          resourcePhaseFailed,
				Error:          pullErr,
			}
		}
	}

	// A cached inspect answers from memory; nothing
	// has looked at this image in this process — a CLI listing, or
	// startup before the persisted revision is replayed — so Docker is
	// asked once, and a failure there is reported on the resource with the
	// complete reason.
	if pinned == "" {
		// A tag-only image with no pull in flight and nothing resolved yet:
		// the next revision's reconcile starts its pull.
		return observedImage{ResourceID: record.ModelImageID, ImageReference: record.ImageReference, Phase: ResourcePhasePending}
	}
	if cachedSize != nil {
		return observedImage{
			ResourceID:     record.ModelImageID,
			ImageReference: record.ImageReference,
			Digest:         record.Digest(),
			SizeBytes:      *cachedSize,
			Phase:          resourcePhaseReady,
		}
	}
	if cachedSize == nil && r.hasLookedAt(pinned) {
		return observedImage{ResourceID: record.ModelImageID, ImageReference: record.ImageReference, Phase: ResourcePhasePending}
	}
	spec, specErr := SpecFromValues(record.ModelImageID, record.ImageReference, record.Digest(), "")
	if specErr != nil {
		// A tracked row that no longer parses as a spec: a defect on this
		// node, reported with the complete reason rather than silently
		// dropped.
		return observedImage{
			ResourceID:     record.ModelImageID,
			ImageReference: record.ImageReference,
			Phase:          resourcePhaseFailed,
			Error: &ResourceError{
				Code:      reasonSpecInvalid,
				Message:   redaction.RedactSensitiveText(specErr.Error(), redaction.DefaultTextLimit),
				Retryable: false,
				Context:   recordContext(record),
			},
		}
	}
	size, err := r.inspectPresent(ctx, pinned, spec)
	streakKey := "inspect/" + record.ModelImageID
	if err != nil {
		cause := causeText(err)
		failure := &ResourceError{
			Code: ReasonDockerCallFailed,
			Message: redaction.RedactSensitiveText(fmt.Sprintf(
				"Image check failed: %s.\nCause: %s", pinned, cause), redaction.DefaultTextLimit),
			Retryable: true,
			Context:   recordContext(record),
		}
		reportContext := recordContext(record)
		reportContext[knownerrors.ImageReference] = pinned
		reportContext[errorTextContextKey] = redaction.RedactSensitiveText(err.Error(), redaction.DefaultTextLimit)
		r.reportFailure(streakKey, "could not check whether this node holds a model image", failure, cause, reportContext)
		return observedImage{
			ResourceID:     record.ModelImageID,
			ImageReference: record.ImageReference,
			Phase:          resourcePhaseFailed,
			Error:          failure,
		}
	}
	r.endStreak(streakKey)
	if size != nil {
		r.recordPresent(pinned, *size)
		return observedImage{
			ResourceID:     record.ModelImageID,
			ImageReference: record.ImageReference,
			Digest:         record.Digest(),
			SizeBytes:      *size,
			Phase:          resourcePhaseReady,
		}
	}
	r.recordAbsent(pinned)
	return observedImage{ResourceID: record.ModelImageID, ImageReference: record.ImageReference, Phase: ResourcePhasePending}
}

// hasLookedAt reports whether the inspect cache holds an answer (present
// or absent) for the pinned reference.
func (r *Reconciler) hasLookedAt(pinned string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, looked := r.presentImages[pinned]
	return looked
}

// sortedStrandReferences orders the strand-error keys: the observation is
// deterministic, whatever the map's iteration order.
func sortedStrandReferences(strands map[string]*ResourceError) []string {
	references := make([]string, 0, len(strands))
	for reference := range strands {
		references = append(references, reference)
	}
	sort.Strings(references)
	return references
}
