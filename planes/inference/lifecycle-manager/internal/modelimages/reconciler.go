// The model-image reconciler: turns DesiredState.model_images into pulled
// and digest-verified Docker images, with removal of images the revision
// no longer lists. Pulls run as BACKGROUND TASKS owned by the reconciler,
// at most maxConcurrentPulls at a time, folding the /images/create event
// stream LIVE — every layer, every byte, a bytes-per-second window — so
// the observation reports in-flight progress exactly while the bytes flow,
// and settles through verifying-digest to completed or failed.

package modelimages

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/enginesetup"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/machineroots"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// Reason codes, the resource results' failure vocabulary.
const (
	reasonSpecInvalid      = "model-image-spec-invalid"
	reasonPullFailed       = "model-image-pull-failed"
	reasonDigestMismatch   = "model-image-digest-mismatch"
	reasonRemovalFailed    = "model-image-removal-failed"
	ReasonDockerCallFailed = "model-image-docker-call-failed"
)

// The unsupported-on-direct-process refusal, pinned as contract vocabulary.
const (
	reasonUnsupportedOnDirectProcess  = "model-images-unsupported-on-direct-process-node"
	unsupportedOnDirectProcessMessage = "This inference node runs without a container runtime and cannot pull container images"
	reasonImagesStorageUnavailable    = "model-images-storage-unavailable"
	modelImagesStorageID              = "container-images"
)

// errImageNotPresent is the inspect answer "the daemon does not hold this
// image": a 404 from the daemon reads as absent; every other inspect error
// is a failure the resource reports.
var errImageNotPresent = errors.New("the container image store does not hold this image")

// maxConcurrentPulls is the default pull concurrency: one pull at a
// time, registry access being anonymous.
const maxConcurrentPulls = 1

// throughputSampleWindowSeconds is the live bytes-per-second window: the
// rate is measured over windows at least this long, so one burst of small
// events does not read as an implausible rate.
const throughputSampleWindowSeconds = 1.0

// DockerClient is the Docker surface the reconciler uses: the pull event
// STREAM (consumed live), the inspect, the removal, and the daemon facts
// the storage inventory reads the image store's directory from.
type DockerClient interface {
	// PullImageEvents pulls one image, invoking onEvent for every progress
	// event AS IT ARRIVES; reading the complete stream is what completes
	// the pull and exposes an error embedded in an HTTP 200. An onEvent
	// error aborts the stream.
	PullImageEvents(ctx context.Context, reference string, onEvent func(pullEvent) error) error
	// InspectImage answers the image's record; a missing image is
	// errImageNotPresent and a nil record.
	InspectImage(ctx context.Context, reference string) (*containers.ImageRecord, error)
	RemoveImage(ctx context.Context, reference string) error
	DaemonFacts(ctx context.Context) (containers.DaemonFacts, error)
}

// pullEvent is one event on the pull stream.
type pullEvent struct {
	Status  string
	LayerID string
	Current int64
	Total   int64
}

// StateRecord is one tracked image row (the state-store boundary).
type StateRecord struct {
	ModelImageID   string
	ImageReference string
	// ExpectedDigest is what the control plane asked for; "" names the
	// image by its tag only.
	ExpectedDigest string
	// ResolvedDigest is what a tag-only image's tag resolved to at this
	// node's first pull, kept until the image is removed; "" until then,
	// and always "" for a pinned image.
	ResolvedDigest       string
	DesiredStateRevision int64
	// LastUsedAt is when a replica that ran it was last released; nil for
	// none. Read for the report only: UpsertModelImage never writes it.
	LastUsedAt *time.Time
}

// Digest is the digest the tracked image is on this node: the expected
// one, or the one its tag resolved to; "" for a tag-only image not
// resolved yet.
func (record StateRecord) Digest() string {
	if record.ExpectedDigest != "" {
		return record.ExpectedDigest
	}
	return record.ResolvedDigest
}

// PinnedReference is the tracked image's <reference>@<digest>, or "" for a
// tag-only image not resolved yet.
func (record StateRecord) PinnedReference() string {
	digest := record.Digest()
	if digest == "" {
		return ""
	}
	return pinnedImageReference(record.ImageReference, digest)
}

// stateStore is the persistence seam.
type stateStore interface {
	UpsertModelImage(ctx context.Context, record StateRecord) error
	ListModelImages(ctx context.Context) ([]StateRecord, error)
	DeleteModelImage(ctx context.Context, modelImageID string) error
}

// ImageSpecProto is the desired-state spec boundary.
type ImageSpecProto struct {
	ModelImageID   string
	ImageReference string
	ExpectedDigest string
	Retention      string
	// Paused: an operator paused the image's pull (ModelImageSpec.paused).
	Paused bool
}

// ResourceError is the complete reason: Code stable, Message complete and
// sanitized, Context the identities the failure is about.
type ResourceError struct {
	Code      string
	Message   string
	Retryable bool
	Context   map[string]string
}

// pullAttempt is one pull attempt: the background task and everything
// observed about it. The observable state (stage, folded progress, throughput
// window, settle outcome) is guarded by the reconciler's state mutex; the
// task itself runs on its own goroutine.
type pullAttempt struct {
	spec Spec
	// desiredStateRevision is the revision that started this attempt; a
	// failed pull is retried only by a NEWER revision.
	desiredStateRevision int64
	// transferID is the stable identity the progress loop's change
	// detector keys on — one per attempt, minted at creation.
	transferID string
	// cancel stops the task; done closes when the task ends.
	cancel context.CancelFunc
	done   chan struct{}

	// state below is guarded by the reconciler's state mutex.
	tracker   *ProgressTracker
	startedAt *time.Time
	updatedAt time.Time
	err       *ResourceError
	sizeBytes uint64
	// resolvedDigest is what a tag-only spec's tag resolved to, set when the
	// pull completes; "" for a pinned spec.
	resolvedDigest string
	// bytesPerSecond is the live throughput window's rate; zeroed by every
	// stage change.
	bytesPerSecond uint64
	sampleAt       time.Time
	sampleBytes    int64
	// interrupt stops the running stream only, for the node's maintenance;
	// nil while no stream runs.
	interrupt context.CancelFunc
	// pausedForMaintenance: the node's maintenance stopped or holds this
	// pull, which is queued again.
	pausedForMaintenance bool
	// pausedByOperator: an operator paused this pull (ModelImageSpec.paused).
	// It waits, queued and holding no pull slot, until it is resumed; the
	// progress of the stream it stopped stays shown meanwhile.
	pausedByOperator bool
	// operatorResumed is closed while the operator's pause lets the pull
	// run; a pause replaces it with an open channel that the resume closes.
	operatorResumed chan struct{}
	// restartProgress: the next stream starts its progress afresh. An
	// operator's pause keeps the stopped stream's progress for the
	// observation; Docker reports the layers it kept as done again.
	restartProgress bool
}

// newPullAttempt is one pull attempt for spec, created by revision, paused
// when the spec is.
func newPullAttempt(spec Spec, revision int64, cancel context.CancelFunc) *pullAttempt {
	pull := &pullAttempt{
		spec:                 spec,
		desiredStateRevision: revision,
		transferID:           uuid.NewString(),
		cancel:               cancel,
		done:                 make(chan struct{}),
		tracker:              NewProgressTracker(),
		updatedAt:            time.Now().UTC(),
		operatorResumed:      closedChannel(),
	}
	if spec.Paused {
		pull.pausedByOperator = true
		pull.operatorResumed = make(chan struct{})
	}
	return pull
}

// setOperatorPause applies the operator's pause to a pull that has not
// settled: a pause stops a running stream at once (the pull is queued
// again, Docker keeping the layers it finished), a resume lets it run. A
// settled pull has nothing to pause.
func (r *Reconciler) setOperatorPause(pull *pullAttempt, paused bool) {
	r.mu.Lock()
	if pull.settled() || pull.pausedByOperator == paused {
		r.mu.Unlock()
		return
	}
	pull.pausedByOperator = paused
	var interrupt context.CancelFunc
	if paused {
		pull.operatorResumed = make(chan struct{})
		interrupt = pull.interrupt
	} else {
		close(pull.operatorResumed)
	}
	r.mu.Unlock()
	if interrupt != nil {
		interrupt()
	}
}

// settled reports whether the attempt reached a terminal stage.
func (p *pullAttempt) settled() bool {
	return p.tracker.stage == StageCompleted || p.tracker.stage == stageFailed
}

// begin moves the attempt into its pulling stage and opens the throughput
// window at zero bytes.
func (p *pullAttempt) begin(now time.Time) {
	p.tracker.SetStage(stagePulling)
	started := now.UTC()
	p.startedAt = &started
	p.updatedAt = started
	p.bytesPerSecond = 0
	p.sampleAt = now
	p.sampleBytes = 0
}

// applyEvent folds one stream event into the progress and refreshes the
// live throughput window: every window of at least
// throughputSampleWindowSeconds recomputes bytes_per_second from the bytes
// that arrived in it.
func (p *pullAttempt) applyEvent(event pullEvent, now time.Time) {
	p.tracker.Observe(event.Status, event.LayerID, event.Current, event.Total)
	p.updatedAt = now.UTC()
	if p.sampleAt.IsZero() {
		p.sampleAt, p.sampleBytes = now, p.tracker.Progress().CompletedBytes
		return
	}
	elapsed := now.Sub(p.sampleAt).Seconds()
	if elapsed < throughputSampleWindowSeconds {
		return
	}
	completed := p.tracker.Progress().CompletedBytes
	rate := int64(0)
	if completed > p.sampleBytes {
		rate = int64(float64(completed-p.sampleBytes) / elapsed)
	}
	if rate > 0 {
		p.bytesPerSecond = uint64(rate) //nolint:gosec // the rate derives from non-negative byte deltas over a positive window; a negative delta reads as 0 above
	} else {
		p.bytesPerSecond = 0
	}
	p.sampleAt, p.sampleBytes = now, completed
}

// setStage moves the stage and zeroes the throughput — a stage change
// (verifying-digest, completed, failed) is not transfer throughput.
func (p *pullAttempt) setStage(stage string, now time.Time) {
	p.tracker.SetStage(stage)
	p.updatedAt = now.UTC()
	p.bytesPerSecond = 0
}

// complete settles the attempt with the image's size.
func (p *pullAttempt) complete(sizeBytes uint64, now time.Time) {
	p.sizeBytes = sizeBytes
	p.setStage(StageCompleted, now)
}

// fail settles the attempt with its terminal reason.
func (p *pullAttempt) fail(err *ResourceError, now time.Time) {
	p.err = err
	p.setStage(stageFailed, now)
}

// Reconciler turns desired-state image specs into pulled images.
type Reconciler struct {
	// client is nil on a direct-process inference node — no Docker call
	// is made at all there.
	client        DockerClient
	directProcess bool
	store         stateStore
	logger        *slog.Logger
	// The error-report recorder seam: it receives a terminal image-pull
	// failure once per attempt — the pull task ends at the branch that
	// reports — and returns the error report id ("" when no recorder is
	// wired).
	recordErrorReport func(code, message string, retryable bool, context map[string]string) string
	// pullSlots bounds the concurrent pulls.
	pullSlots chan struct{}
	// resumed is closed while pulls may run; PauseDownloads replaces it with
	// an open channel that ResumeDownloads closes. Guarded by mu.
	resumed chan struct{}
	// paused: the node's maintenance paused the pulls. Guarded by mu.
	paused bool

	// reconcileMu serializes Reconcile and Close; the state mutex below
	// is NEVER held across a Docker call or a recorder call.
	reconcileMu sync.Mutex
	// mu guards the observable state: the tracked rows, the pull attempts,
	// the inspect cache, the removal and spec errors, the cached Docker
	// root directory.
	mu            sync.Mutex
	tracked       map[string]StateRecord
	pulls         map[string]*pullAttempt
	presentImages map[string]*uint64
	removalErrors map[string]*ResourceError
	// strandErrors carries a digest change's refused best-effort removal,
	// keyed by the OLD pinned reference: the image's tracked row now
	// belongs to the new digest, so nothing else names the bytes still on
	// disk — these surface as their own resource results until the daemon
	// no longer holds the reference.
	strandErrors   map[string]*ResourceError
	specErrors     map[string]*ResourceError
	revision       uint64
	dockerRootDir  string
	dockerRootRead bool
	// streaks are the failure streaks reported so far, by streak key (one
	// resource and one step: a pull, an addition, an inspect, a removal, the
	// tracked list); a success of that step ends its streak.
	streaks map[string]*failureStreak
}

// failureStreak is one step's run of failures until a success ends it: every
// report of the streak carries the first failure's message, and the newest
// cause beside it when that differs from the first.
type failureStreak struct {
	code         string
	firstMessage string
	firstCause   string
}

// dockerCallError is a Docker call that failed, named by what it did: the
// reconciler reports it as model-image-docker-call-failed with Docker's own
// text as the cause.
type dockerCallError struct {
	call string
	err  error
}

func (e *dockerCallError) Error() string { return e.call + ": " + e.err.Error() }

func (e *dockerCallError) Unwrap() error { return e.err }

// cause is the call with Docker's own words, for a Cause line.
func (e *dockerCallError) cause() string {
	return e.call + ": " + containers.DockerErrorText(e.err)
}

// NewReconciler creates the reconciler for a container inference node: the
// Docker client, the tracked-image rows, and the maxConcurrentPulls bound.
func NewReconciler(client DockerClient, store stateStore, logger *slog.Logger) *Reconciler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return newReconciler(client, false, store, logger)
}

// NewDirectProcessReconciler creates the reconciler a direct-process
// inference node builds: no Docker client and no container image store, so
// nothing is pulled, removed, or inspected, and every desired image
// reports model-images-unsupported-on-direct-process-node.
func NewDirectProcessReconciler(store stateStore, logger *slog.Logger) *Reconciler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return newReconciler(nil, true, store, logger)
}

func newReconciler(client DockerClient, directProcess bool, store stateStore, logger *slog.Logger) *Reconciler {
	return &Reconciler{
		client:        client,
		directProcess: directProcess,
		store:         store,
		logger:        logger,
		pullSlots:     make(chan struct{}, maxConcurrentPulls),
		resumed:       closedChannel(),
		tracked:       map[string]StateRecord{},
		pulls:         map[string]*pullAttempt{},
		presentImages: map[string]*uint64{},
		removalErrors: map[string]*ResourceError{},
		strandErrors:  map[string]*ResourceError{},
		specErrors:    map[string]*ResourceError{},
		streaks:       map[string]*failureStreak{},
	}
}

// SetErrorReportRecorder attaches the error-report writer hook, mirroring
// the replica reconciler's seam. It fires for every failure the image loop
// reports (reportFailure): once per terminal image-pull attempt, with the
// pull's evidence in the context, and for every failed addition, removal,
// inspect and tracked-list read, whose repeats the writer coalesces into the
// streak's one report. The context names the model image id and its pinned
// image reference. The recorder must not call back into this reconciler.
//
// THE COMPOSITION ROOT'S ONE WIRING POINT: cmd/onprem-ai-node/error_report_wiring.go's
// bindModelImageErrorReports, next to bindReplicaErrorReports.
func (r *Reconciler) SetErrorReportRecorder(recorder func(code, message string, retryable bool, context map[string]string) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recordErrorReport = recorder
}

// Close stops every pull task and releases the reconciler: each pull is
// cancelled and awaited, so no task outlives the reconciler. Idempotent.
func (r *Reconciler) Close() {
	r.reconcileMu.Lock()
	defer r.reconcileMu.Unlock()
	r.mu.Lock()
	pulls := r.pulls
	r.pulls = map[string]*pullAttempt{}
	r.mu.Unlock()
	for _, pull := range pulls {
		r.cancelPull(pull)
	}
}

// closedChannel is a channel a receive never waits on.
func closedChannel() chan struct{} {
	channel := make(chan struct{})
	close(channel)
	return channel
}

// PauseDownloads stops every running image download and starts none until
// ResumeDownloads, for the node's maintenance. A stopped download is queued
// again and starts from what Docker kept of its layers. The desired images
// are not changed.
func (r *Reconciler) PauseDownloads() {
	r.mu.Lock()
	if r.paused {
		r.mu.Unlock()
		return
	}
	r.paused = true
	r.resumed = make(chan struct{})
	var interrupts []context.CancelFunc
	for _, pull := range r.pulls {
		if pull.tracker.stage == stagePulling && pull.interrupt != nil {
			interrupts = append(interrupts, pull.interrupt)
		}
		if pull.tracker.stage == stageQueued {
			pull.pausedForMaintenance = true
		}
	}
	r.mu.Unlock()
	for _, interrupt := range interrupts {
		interrupt()
	}
}

// ResumeDownloads ends PauseDownloads: the queued downloads start.
func (r *Reconciler) ResumeDownloads() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.paused {
		return
	}
	r.paused = false
	for _, pull := range r.pulls {
		pull.pausedForMaintenance = false
	}
	close(r.resumed)
}

// Reconcile applies one desired state's model images.
func (r *Reconciler) Reconcile(ctx context.Context, revision int64, specs []ImageSpecProto) error {
	r.reconcileMu.Lock()
	defer r.reconcileMu.Unlock()
	return r.reconcileLocked(ctx, revision, specs)
}

// reconcileLocked is Reconcile's body under the reconcile mutex. Docker
// calls happen with the state mutex released; the state mutex is taken
// only around map reads and writes.
func (r *Reconciler) reconcileLocked(ctx context.Context, revision int64, specs []ImageSpecProto) error {
	// The desired-state revision is a uint64 on the wire; the legacy
	// signature carries int64 and the composition root converts at that
	// boundary. The observation carries the wire value — the HIGHEST
	// revision this loop has applied, never lowered by a stale
	// out-of-order delivery.
	r.mu.Lock()
	priorRevision := r.revision
	r.mu.Unlock()

	// 1. Validate every spec, refusing duplicate identities first. Ids whose
	// spec failed validation are still wanted by this revision, so they
	// are never removed either.
	specErrors := map[string]*ResourceError{}
	validSpecs := []Spec{}
	occurrences := map[string]int{}
	for _, protoSpec := range specs {
		occurrences[protoSpec.ModelImageID]++
	}
	undeterminedIDs := map[string]bool{}
	for index, protoSpec := range specs {
		resourceID := protoSpec.ModelImageID
		if resourceID == "" {
			resourceID = fmt.Sprintf("model-image-%d", index)
		}
		if occurrences[protoSpec.ModelImageID] > 1 {
			undeterminedIDs[protoSpec.ModelImageID] = true
			specErrors[resourceID] = &ResourceError{
				Code: reasonSpecInvalid,
				Message: fmt.Sprintf(
					"model_image_id %q appears %d times in desired state revision %d; a model image identity is listed exactly once",
					protoSpec.ModelImageID, occurrences[protoSpec.ModelImageID], revision),
				Retryable: false,
				Context:   map[string]string{"model_image_id": resourceID},
			}
			continue
		}
		spec, err := SpecFromValues(protoSpec.ModelImageID, protoSpec.ImageReference, protoSpec.ExpectedDigest, protoSpec.Retention)
		spec.Paused = protoSpec.Paused
		if err != nil {
			undeterminedIDs[protoSpec.ModelImageID] = true
			specErrors[resourceID] = &ResourceError{
				Code:      reasonSpecInvalid,
				Message:   err.Error(),
				Retryable: false,
				Context:   map[string]string{"model_image_id": resourceID},
			}
			continue
		}
		validSpecs = append(validSpecs, spec)
	}

	// 2. A direct-process node: no Docker call at all — nothing is pulled,
	// removed, or inspected — and every desired image says so.
	if r.directProcess {
		for _, spec := range validSpecs {
			specErrors[spec.ModelImageID] = &ResourceError{
				Code:      reasonUnsupportedOnDirectProcess,
				Message:   unsupportedOnDirectProcessMessage,
				Retryable: false,
				Context:   specContext(spec),
			}
		}
		r.mu.Lock()
		r.specErrors = specErrors
		if uint64(revision) > priorRevision { //nolint:gosec // the revision round-trips the wire's uint64 through the legacy int64 signature; the two conversions are inverse, so this always recovers the wire value
			r.revision = uint64(revision) //nolint:gosec // see the comment above: the observation carries the highest applied revision
		}
		r.mu.Unlock()
		return nil
	}

	// 3. The tracked rows come from the state store — including rows a
	// previous process wrote, so a restart neither leaks images nor
	// forgets them.
	tracked, err := r.listTracked(ctx)
	if err != nil {
		return fmt.Errorf("could not list the tracked model images: %w", err)
	}
	retainedIDs := map[string]bool{}
	for _, spec := range validSpecs {
		retainedIDs[spec.ModelImageID] = true
	}
	for id := range undeterminedIDs {
		retainedIDs[id] = true
	}

	// 4. Removals first: an image tracked by an older revision that this
	// revision no longer lists. An older or equal revision cannot remove
	// anything; a removal Docker refuses stays tracked and is retried by
	// the next revision that still omits the image.
	for _, record := range sortedTracked(tracked) {
		if retainedIDs[record.ModelImageID] {
			continue
		}
		if record.DesiredStateRevision >= revision {
			continue
		}
		if err := r.removeTrackedImage(ctx, record); err != nil {
			continue // the refusal is recorded and reported; the row stays tracked
		}
		delete(tracked, record.ModelImageID)
	}

	// 5. Additions — the decision ladder: a live pull is left alone, a
	// failed pull is retried only
	// by a newer revision, a completed pull is re-verified, and a missing
	// image starts a BACKGROUND pull task whose live progress the
	// observation reports.
	for _, spec := range validSpecs {
		streakKey := "addition/" + spec.ModelImageID
		err := r.reconcileAddition(ctx, spec, tracked[spec.ModelImageID], revision)
		if err == nil {
			r.endStreak(streakKey)
			continue
		}
		// One resource's failure must not abort the revision: the complete
		// reason is reported on that image, and one error report per
		// streak (its repeats coalesced) holds Docker's full text.
		code, cause := reasonPullFailed, err.Error()
		var dockerCall *dockerCallError
		if errors.As(err, &dockerCall) {
			// No operator action fixes a Docker call the daemon refused:
			// the report is what support needs.
			code, cause = ReasonDockerCallFailed, dockerCall.cause()
		}
		reference := spec.PinnedReference()
		if reference == "" {
			reference = spec.ImageReference
		}
		failure := &ResourceError{
			Code: code,
			Message: redaction.RedactSensitiveText(fmt.Sprintf(
				"Image preparation failed: %s.\nCause: %s", reference, cause), redaction.DefaultTextLimit),
			Retryable: true,
			Context:   specContext(spec),
		}
		reportContext := specContext(spec)
		reportContext[knownerrors.ImageReference] = reference
		reportContext[errorTextContextKey] = err.Error()
		r.reportFailure(streakKey, "could not prepare a model image", failure, cause, reportContext)
		specErrors[spec.ModelImageID] = failure
	}

	r.mu.Lock()
	r.specErrors = specErrors
	if uint64(revision) > priorRevision { //nolint:gosec // the revision round-trips the wire's uint64 through the legacy int64 signature; the two conversions are inverse, so this always recovers the wire value
		r.revision = uint64(revision) //nolint:gosec // see the comment above: the observation carries the highest applied revision
	}
	r.mu.Unlock()
	return nil
}

// listTracked reads the tracked rows from the state store and mirrors them
// into the reconciler's map. Without a persistence seam (the CLI and the
// tests build a reconciler with none), the reconciler's mirror IS the
// tracked set — the store's rows and the mirror are kept identical by
// track and removeTrackedImage, so the observation reads the same set.
func (r *Reconciler) listTracked(ctx context.Context) (map[string]StateRecord, error) {
	if r.store == nil {
		r.mu.Lock()
		tracked := make(map[string]StateRecord, len(r.tracked))
		for id, record := range r.tracked {
			tracked[id] = record
		}
		r.mu.Unlock()
		return tracked, nil
	}
	records, err := r.store.ListModelImages(ctx)
	if err != nil {
		return nil, err
	}
	tracked := make(map[string]StateRecord, len(records))
	for _, record := range records {
		tracked[record.ModelImageID] = record
	}
	r.mu.Lock()
	r.tracked = tracked
	r.mu.Unlock()
	return tracked, nil
}

// sortedTracked iterates a tracked map deterministically (model image id
// order), so logs and downstream iteration are stable.
func sortedTracked(tracked map[string]StateRecord) []StateRecord {
	ids := make([]string, 0, len(tracked))
	for id := range tracked {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	records := make([]StateRecord, 0, len(ids))
	for _, id := range ids {
		records = append(records, tracked[id])
	}
	return records
}

// reconcileAddition handles one desired image. Docker calls run with the
// state mutex released; each phase takes it only around its own reads and
// writes.
func (r *Reconciler) reconcileAddition(ctx context.Context, spec Spec, record StateRecord, revision int64) error {
	modelImageID := spec.ModelImageID

	// A tag-only image this node already resolved keeps its digest: the
	// tracked record's resolved digest stands in for the expected one, so
	// every path below treats it as the pinned image it now is, and the tag
	// is never looked up again until the image is removed. A tracked row
	// for the same identity that was pinned (another catalog revision named
	// a digest) is not reused: the tag-only spec resolves afresh.
	resolvedDigest := ""
	if spec.TagOnly() && record.ModelImageID != "" && record.ExpectedDigest == "" && record.ResolvedDigest != "" {
		resolvedDigest = record.ResolvedDigest
	}
	if spec.TagOnly() && resolvedDigest == "" {
		return r.reconcileUnresolvedAddition(ctx, spec, record, revision)
	}
	asked := spec
	if resolvedDigest != "" {
		spec.ExpectedDigest = resolvedDigest
	}

	// A revision older than the tracked row's is stale (an out-of-order
	// delivery): the image is untouched — no removal error withdrawn, no
	// pull cancelled, nothing re-decided.
	if record.ModelImageID != "" && revision < record.DesiredStateRevision {
		return nil
	}

	// Phase 1 — read the current pull and tracked row, and decide what the
	// digest-change path must retire.
	r.mu.Lock()
	delete(r.removalErrors, modelImageID) // a revision listing the image again withdraws its removal error
	pull := r.pulls[modelImageID]
	var previousPinned string
	if previous, tracked := r.tracked[modelImageID]; tracked && previous.Digest() != "" && previous.Digest() != spec.ExpectedDigest {
		// The same identity now pins another digest: the previously pinned
		// image is no longer desired. Its removal is best effort — the new
		// pull is what this revision asks for; a refusal is logged in full
		// and the old image stays until an operator or a later revision
		// removes it.
		previousPinned = previous.PinnedReference()
		delete(r.presentImages, previousPinned)
	}
	digestChanged := pull != nil && pull.spec.ExpectedDigest != asked.ExpectedDigest
	r.mu.Unlock()

	// A strand from an earlier digest change is withdrawn when the daemon
	// no longer holds the old reference — an operator removed it, or a
	// later revision's retry succeeded. The check is one inspect per
	// stranded reference, not per image.
	r.mu.Lock()
	stranded := make([]string, 0, len(r.strandErrors))
	for reference := range r.strandErrors {
		stranded = append(stranded, reference)
	}
	r.mu.Unlock()
	sort.Strings(stranded)
	for _, reference := range stranded {
		if _, err := r.client.InspectImage(ctx, reference); err != nil {
			r.mu.Lock()
			delete(r.strandErrors, reference)
			r.mu.Unlock()
		}
	}

	// Phase 2 — retire what phase 1 marked, outside the mutex: cancel the
	// old pull (a tracked digest change or a pull pinning another digest),
	// best-effort remove the previously pinned image.
	if previousPinned != "" || digestChanged {
		if pull != nil {
			r.cancelPull(pull)
			r.mu.Lock()
			delete(r.pulls, modelImageID)
			pull = nil
			r.mu.Unlock()
		}
		if previousPinned != "" {
			if err := r.client.RemoveImage(ctx, previousPinned); err != nil {
				// The refusal is operator-visible, never log-only: the old
				// bytes stay on this node's disk and nothing else names
				// them (the tracked row belongs to the new digest now), so
				// the strand becomes its own resource result until the
				// daemon no longer holds the reference.
				cause := "Docker could not remove the image: " + containers.DockerErrorText(err)
				failure := &ResourceError{
					Code: reasonRemovalFailed,
					Message: redaction.RedactSensitiveText(fmt.Sprintf(
						"Removal of the previous image failed: %s.\nCause: %s\n"+
							"The new digest is in use; the old image's bytes stay on this node.",
						previousPinned, cause), redaction.DefaultTextLimit),
					Retryable: true,
					Context: map[string]string{
						"model_image_id":  modelImageID,
						"image_reference": previousPinned,
					},
				}
				r.mu.Lock()
				r.strandErrors[previousPinned] = failure
				r.mu.Unlock()
				r.reportFailure("removal/"+previousPinned,
					"could not remove the previously pinned model image after its digest changed",
					failure, cause, map[string]string{
						"model_image_id":    modelImageID,
						"image_reference":   previousPinned,
						errorTextContextKey: err.Error(),
					})
			} else {
				r.endStreak("removal/" + previousPinned)
			}
		}
	}

	// Phase 3 — the decision ladder over the pull that remains.
	r.mu.Lock()
	if pull != nil {
		if !pull.settled() {
			// A pull that has not settled keeps running: the same revision
			// never starts a second pull. The operator's pause is the spec's.
			r.mu.Unlock()
			r.setOperatorPause(pull, spec.Paused)
			return r.track(ctx, asked, resolvedDigest, record, revision)
		}
		if pull.tracker.stage == stageFailed {
			// A failed pull is retried only by a NEWER revision — the
			// control plane's retry request; a resent revision (after a
			// reconnect) never does.
			if revision <= pull.desiredStateRevision {
				r.mu.Unlock()
				return nil
			}
			delete(r.pulls, modelImageID)
			pull = nil
		}
	}
	completed := pull != nil && pull.tracker.stage == StageCompleted
	r.mu.Unlock()

	// Phase 4 — presence. A completed pull is re-verified against the
	// store, and one that left is pulled again; with no pull, an image the
	// daemon already holds (digest recorded) is only tracked, and anything
	// else starts a new pull.
	if completed {
		size, err := r.inspectPresent(ctx, spec.PinnedReference(), spec)
		if err != nil {
			return err
		}
		if size != nil {
			r.recordPresent(spec.PinnedReference(), *size)
			r.endStreak(pullStreakKey(modelImageID))
			return r.track(ctx, asked, resolvedDigest, record, revision)
		}
		// The image left the store after the pull completed: pull it again.
		r.mu.Lock()
		delete(r.pulls, modelImageID)
		r.mu.Unlock()
	} else if pull == nil {
		size, err := r.inspectPresent(ctx, spec.PinnedReference(), spec)
		if err != nil {
			return err
		}
		if size != nil {
			r.recordPresent(spec.PinnedReference(), *size)
			r.endStreak(pullStreakKey(modelImageID))
			return r.track(ctx, asked, resolvedDigest, record, revision)
		}
	}

	// Phase 5 — start the background pull task: the task is created now,
	// and the observation reports its live progress from this moment on.
	pullContext, cancel := context.WithCancel(context.Background())
	newPull := newPullAttempt(spec, revision, cancel)
	r.mu.Lock()
	r.pulls[modelImageID] = newPull
	r.mu.Unlock()
	go r.runPull(pullContext, newPull)
	return r.track(ctx, asked, resolvedDigest, record, revision)
}

// reconcileUnresolvedAddition handles a tag-only image this node has not
// resolved yet. A pull already running for it keeps running; a failed one is
// retried only by a newer revision. A tag the container runtime already holds
// is adopted without a pull: its recorded digest becomes the resolved one.
// Anything else starts a pull of the tag, whose completion records the digest
// (runPull).
func (r *Reconciler) reconcileUnresolvedAddition(ctx context.Context, spec Spec, record StateRecord, revision int64) error {
	modelImageID := spec.ModelImageID
	if record.ModelImageID != "" && revision < record.DesiredStateRevision {
		return nil
	}
	r.mu.Lock()
	delete(r.removalErrors, modelImageID)
	pull := r.pulls[modelImageID]
	previous, tracked := r.tracked[modelImageID]
	r.mu.Unlock()

	// The identity was pinned to a digest before (an earlier catalog revision
	// named one): that image is no longer what is asked for.
	if tracked && previous.ExpectedDigest != "" {
		if pull != nil {
			r.cancelPull(pull)
			r.mu.Lock()
			delete(r.pulls, modelImageID)
			pull = nil
			r.mu.Unlock()
		}
		if err := r.removeTrackedImage(ctx, previous); err != nil {
			return err
		}
		record = StateRecord{}
	}

	if pull != nil {
		r.mu.Lock()
		settled := pull.settled()
		failed := pull.tracker.stage == stageFailed
		taskRevision := pull.desiredStateRevision
		r.mu.Unlock()
		switch {
		case !pull.spec.TagOnly():
			// A pull of a digest this identity no longer asks for.
			r.cancelPull(pull)
			r.mu.Lock()
			delete(r.pulls, modelImageID)
			r.mu.Unlock()
		case !settled:
			// The tag's pull is running: the same revision never starts a
			// second one. The operator's pause is the spec's.
			r.setOperatorPause(pull, spec.Paused)
			return r.track(ctx, spec, "", record, revision)
		case failed && revision <= taskRevision:
			// A failed pull is retried only by a newer revision.
			return nil
		default:
			// A failed pull a newer revision retries, or a completed one
			// whose digest the row lost: look again below.
			r.mu.Lock()
			delete(r.pulls, modelImageID)
			r.mu.Unlock()
		}
	}

	// The runtime may already hold the tag (an earlier pull by hand, or a
	// node that tracked the image before its row was lost): adopt it.
	inspect, err := r.client.InspectImage(ctx, spec.ImageReference)
	if err != nil && !errors.Is(err, errImageNotPresent) {
		return &dockerCallError{call: fmt.Sprintf("Docker could not inspect the image %q", spec.ImageReference), err: err}
	}
	if inspect != nil {
		if resolved := recordedDigestFor(spec.ImageReference, inspect.RepoDigests); resolved != "" {
			size := inspect.SizeBytes
			r.recordPresent(pinnedImageReference(spec.ImageReference, resolved), size)
			r.endStreak(pullStreakKey(modelImageID))
			r.logger.Info("adopted a model image named by tag",
				"model_image_id", modelImageID, "image_reference", spec.ImageReference,
				"resolved_digest", resolved)
			return r.track(ctx, spec, resolved, record, revision)
		}
	}

	if err := r.track(ctx, spec, "", record, revision); err != nil {
		return err
	}
	pullContext, cancel := context.WithCancel(context.Background())
	newPull := newPullAttempt(spec, revision, cancel)
	r.mu.Lock()
	r.pulls[modelImageID] = newPull
	r.mu.Unlock()
	go r.runPull(pullContext, newPull)
	return nil
}

// track upserts the tracked row: what the control plane asked for (spec,
// whose ExpectedDigest is "" for a tag-only image) beside what this node
// resolved it to (resolvedDigest, "" for a pinned image or one not resolved
// yet). A record that already carries this revision and both digests is
// left alone.
func (r *Reconciler) track(ctx context.Context, spec Spec, resolvedDigest string, record StateRecord, revision int64) error {
	if record.ModelImageID != "" &&
		record.DesiredStateRevision == revision &&
		record.ExpectedDigest == spec.ExpectedDigest &&
		record.ResolvedDigest == resolvedDigest {
		return nil
	}
	row := StateRecord{
		ModelImageID:         spec.ModelImageID,
		ImageReference:       spec.ImageReference,
		ExpectedDigest:       spec.ExpectedDigest,
		ResolvedDigest:       resolvedDigest,
		DesiredStateRevision: revision,
	}
	if r.store != nil {
		if err := r.store.UpsertModelImage(ctx, row); err != nil {
			return fmt.Errorf("could not record the tracked model image: %w", err)
		}
	}
	r.mu.Lock()
	r.tracked[spec.ModelImageID] = row
	r.mu.Unlock()
	return nil
}

// inspectPresent answers whether the daemon holds the pinned reference
// with the expected digest recorded, and the image's size when it does,
// uncached: the caller records the answer for the observation.
func (r *Reconciler) inspectPresent(ctx context.Context, pinned string, spec Spec) (*uint64, error) {
	inspect, err := r.client.InspectImage(ctx, pinned)
	if err != nil && !errors.Is(err, errImageNotPresent) {
		// An inspect failure is a Docker call failure the resource reports;
		// only "not present" reads as absence.
		return nil, &dockerCallError{call: fmt.Sprintf("Docker could not inspect the image %q", pinned), err: err}
	}
	if inspect == nil {
		return nil, nil
	}
	if err := verifyRecordedDigest(spec.ExpectedDigest, spec.ImageReference, inspect.RepoDigests); err != nil {
		return nil, nil //nolint:nilerr // held but mismatching is "not present", not a failure — a digest mismatch here makes the addition path start a new pull, and the mismatch itself is fully reported wherever the pull's verification fails
	}
	size := inspect.SizeBytes
	return &size, nil
}

// recordPresent caches an inspect answer: filled by reconcile and by
// completed pulls, so the observation re-inspects only an image nothing
// has looked at yet.
func (r *Reconciler) recordPresent(pinned string, sizeBytes uint64) {
	r.mu.Lock()
	r.presentImages[pinned] = &sizeBytes
	r.mu.Unlock()
}

// recordAbsent caches that the daemon does not hold the pinned reference.
func (r *Reconciler) recordAbsent(pinned string) {
	r.mu.Lock()
	r.presentImages[pinned] = nil
	r.mu.Unlock()
}

// runPull is one pull attempt's background task: under the pull semaphore
// the event stream is folded LIVE, then the image is inspected and its
// recorded digest verified; a failure is REPORTED BEFORE it becomes
// observable, and the task ends there (terminal by construction).
func (r *Reconciler) runPull(ctx context.Context, pull *pullAttempt) {
	defer close(pull.done)
	// What the pull asks the registry for, and what it is named by in
	// messages and Docker calls until a tag-only image is resolved: the
	// pinned reference, or the tag.
	pinned := pull.spec.PullReference()

	// A pull runs while downloads are not paused; one the node's maintenance
	// stopped waits here, queued, and runs again when maintenance ends.
	damagedTransferRetried := false
	for {
		r.mu.Lock()
		resumed, operatorResumed := r.resumed, pull.operatorResumed
		if r.paused {
			// Created or requeued while the node is in maintenance: it says so.
			pull.pausedForMaintenance = true
		}
		r.mu.Unlock()
		// Both pauses hold it: the node's maintenance and the operator's.
		// One that begins after these channels were read is caught by
		// pullOnce, which stops before the stream starts.
		for _, gate := range []chan struct{}{resumed, operatorResumed} {
			select {
			case <-gate:
			case <-ctx.Done():
				return // cancelled before it began; the canceller dropped the record
			}
		}
		interrupted, streamErr := r.pullOnce(ctx, pull, pinned)
		if ctx.Err() != nil {
			// Cancelled (a digest change, a removal, Close): the canceller
			// dropped the record; no failure is published.
			return
		}
		if interrupted {
			continue
		}
		if streamErr != nil && !damagedTransferRetried && isDamagedLayerTransfer(containers.DockerErrorText(streamErr)) {
			// A layer that arrived damaged is a broken transfer, not an
			// access problem: the node pulls once more on its own, the way a
			// weights download retries a file whose checksum did not match.
			// Docker keeps the layers it finished; the next stream reports
			// them done again.
			damagedTransferRetried = true
			r.logger.Warn("a model image layer arrived damaged; pulling the image once more",
				"model_image_id", pull.spec.ModelImageID, "image_reference", pinned,
				"error", redaction.RedactSensitiveText(streamErr.Error(), redaction.DefaultTextLimit))
			r.mu.Lock()
			pull.tracker = NewProgressTracker()
			pull.bytesPerSecond = 0
			r.mu.Unlock()
			continue
		}
		if r.finishPull(ctx, pull, pinned, streamErr) {
			return
		}
	}
}

// pullOnce runs one pull stream in a pull slot. interrupted: the node's
// maintenance stopped it, and the pull is queued again.
func (r *Reconciler) pullOnce(ctx context.Context, pull *pullAttempt, pinned string) (interrupted bool, streamErr error) {
	// The semaphore wraps begin and the stream; a pull waiting for a slot
	// stays queued.
	select {
	case r.pullSlots <- struct{}{}:
	case <-ctx.Done():
		return false, nil
	}
	defer func() { <-r.pullSlots }()

	streamContext, interrupt := context.WithCancel(ctx)
	defer interrupt()
	r.mu.Lock()
	if r.paused {
		pull.pausedForMaintenance = true
		r.mu.Unlock()
		return true, nil
	}
	if pull.pausedByOperator {
		r.mu.Unlock()
		return true, nil
	}
	if pull.restartProgress {
		pull.tracker = NewProgressTracker()
		pull.restartProgress = false
	}
	pull.interrupt = interrupt
	pull.pausedForMaintenance = false
	pull.begin(time.Now())
	r.mu.Unlock()

	streamErr = r.client.PullImageEvents(streamContext, pinned, func(event pullEvent) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		pull.applyEvent(event, time.Now())
		r.mu.Unlock()
		return nil
	})
	r.mu.Lock()
	pull.interrupt = nil
	interrupted = streamContext.Err() != nil && ctx.Err() == nil
	if interrupted && pull.pausedByOperator && !r.paused {
		// The operator's pause: back to queued, its progress kept for the
		// observation until the next stream starts afresh.
		pull.tracker.SetStage(stageQueued)
		pull.restartProgress = true
		pull.bytesPerSecond = 0
	} else if interrupted {
		// Back to queued with its progress cleared: Docker keeps the layers
		// it finished, and the next stream reports them done again.
		pull.tracker = NewProgressTracker()
		pull.pausedForMaintenance = true
		pull.bytesPerSecond = 0
	}
	r.mu.Unlock()
	return interrupted, streamErr
}

// finishPull settles one pull whose stream ended: a failure, or the digest
// check and the completion. It answers true; the attempt has ended.
func (r *Reconciler) finishPull(ctx context.Context, pull *pullAttempt, pinned string, streamErr error) bool {
	if streamErr != nil {
		// EXPECTED in the directive's sense: an operator action or a wait
		// can resolve it — the reason names what the registry or the
		// network said, and the next step is checking that access and
		// waiting for the retry a newer revision brings.
		message := redaction.RedactSensitiveText(PullFailureMessage(pinned, streamErr, enginesetup.TrustStoreDockerHasNotRead("/")), redaction.DefaultTextLimit)
		failure := &ResourceError{
			Code: reasonPullFailed, Message: message, Retryable: true, Context: specContext(pull.spec),
		}
		r.reportPullFailure(ctx, pull, failure, pinned, streamErr, "could not pull a model image")
		r.mu.Lock()
		pull.fail(failure, time.Now())
		r.mu.Unlock()
		return true
	}

	// The stream ended: verify the digest Docker recorded.
	r.mu.Lock()
	pull.setStage(stageVerifyingDigest, time.Now())
	r.mu.Unlock()
	inspect, err := r.client.InspectImage(ctx, pinned)
	if err != nil && !errors.Is(err, errImageNotPresent) {
		inspectErr := &dockerCallError{call: "Docker could not inspect the image after the pull", err: err}
		message := redaction.RedactSensitiveText(fmt.Sprintf(
			"Image pull failed: %s.\nCause: %s", pinned, inspectErr.cause()), redaction.DefaultTextLimit)
		failure := &ResourceError{
			Code: reasonPullFailed, Message: message, Retryable: true, Context: specContext(pull.spec),
		}
		r.reportPullFailure(ctx, pull, failure, pinned, inspectErr, "could not inspect a model image after its pull")
		r.mu.Lock()
		pull.fail(failure, time.Now())
		r.mu.Unlock()
		return true
	}
	if inspect == nil {
		// UNEXPECTED: Docker finished the download without an error but
		// does not hold the image — a defect, not a condition an operator
		// can fix; the error report the message names is recorded through
		// the recorder seam. The code and the retryability are the
		// mismatch family's: model-image-digest-mismatch, not
		// retryable — a newer revision is still the control plane's retry
		// request, which is the only path that re-attempts a failed pull.
		message := fmt.Sprintf(
			"The container image download reported success, but the image %q is not present "+
				"in the node's container image store afterwards: a defect in the node's "+
				"software, not an operator error. An error report has been generated; contact "+
				"support with the error report id if it repeats (Docker holds no image %q "+
				"although its pull stream completed without an error)",
			pinned, pinned)
		failure := &ResourceError{
			Code: reasonDigestMismatch, Message: message, Retryable: false, Context: specContext(pull.spec),
		}
		r.reportPullFailure(ctx, pull, failure, pinned, errors.New(message),
			"a model image pull finished without the image present")
		r.mu.Lock()
		pull.fail(failure, time.Now())
		r.mu.Unlock()
		return true
	}
	resolvedDigest := ""
	if pull.spec.TagOnly() {
		// The tag resolved to whatever digest Docker recorded for the
		// repository: that digest is the image from now on, on this node.
		resolvedDigest = recordedDigestFor(pull.spec.ImageReference, inspect.RepoDigests)
		if resolvedDigest == "" {
			// UNEXPECTED: a registry pull always records the repository's
			// digest; an image without one cannot be pinned, so it is not
			// used, and the error report says so.
			failure := &ResourceError{
				Code: reasonDigestMismatch,
				Message: fmt.Sprintf(
					"Image %q was downloaded but cannot be pinned.\nCause: Docker recorded no digest for it "+
						"(its recorded digests: %v)",
					pinned, inspect.RepoDigests),
				Retryable: false,
				Context:   specContext(pull.spec),
			}
			r.reportPullFailure(ctx, pull, failure, pinned, errors.New(failure.Message),
				"a tag-only model image pull recorded no digest")
			r.mu.Lock()
			pull.fail(failure, time.Now())
			r.mu.Unlock()
			return true
		}
	} else if verifyErr := verifyRecordedDigest(pull.spec.ExpectedDigest, pull.spec.ImageReference, inspect.RepoDigests); verifyErr != nil {
		// The pull ended in a digest mismatch: terminal for this attempt —
		// only a NEWER revision pulls again — and the report is recorded
		// BEFORE the failure becomes observable.
		failure := digestMismatchFailure("this node ended up holding", pinned, verifyErr, pull.spec)
		r.reportPullFailure(ctx, pull, failure, pinned, verifyErr, "a model image failed digest verification")
		r.mu.Lock()
		pull.fail(failure, time.Now())
		r.mu.Unlock()
		return true
	}

	sizeBytes := inspect.SizeBytes
	if resolvedDigest != "" {
		// Recorded before the pull reads as completed, so no observer sees a
		// ready tag-only image whose digest the node has not kept.
		if err := r.recordResolvedDigest(ctx, pull, resolvedDigest); err != nil {
			message := redaction.RedactSensitiveText(fmt.Sprintf(
				"Image pull failed: %s (resolved to %s).\nCause: this node could not record the digest in its database: %s",
				pinned, resolvedDigest, err.Error()), redaction.DefaultTextLimit)
			failure := &ResourceError{
				Code: reasonPullFailed, Message: message, Retryable: true, Context: specContext(pull.spec),
			}
			r.reportPullFailure(ctx, pull, failure, pinned, err,
				"could not record a tag-only model image's resolved digest")
			r.mu.Lock()
			pull.fail(failure, time.Now())
			r.mu.Unlock()
			return true
		}
		pinned = pinnedImageReference(pull.spec.ImageReference, resolvedDigest)
	}
	now := time.Now()
	r.mu.Lock()
	pull.resolvedDigest = resolvedDigest
	pull.complete(sizeBytes, now)
	r.presentImages[pinned] = &sizeBytes
	r.mu.Unlock()
	r.endStreak(pullStreakKey(pull.spec.ModelImageID))
	r.logger.Info("pulled a model image",
		"model_image_id", pull.spec.ModelImageID, "image_reference", pinned, "size_bytes", sizeBytes,
		"resolved_from_tag", resolvedDigest != "")
	return true
}

// recordResolvedDigest keeps what a tag-only image's tag resolved to on its
// tracked row, so every later revision, replica start and restart uses that
// digest and never looks the tag up again (until the image is removed).
func (r *Reconciler) recordResolvedDigest(ctx context.Context, pull *pullAttempt, resolvedDigest string) error {
	r.mu.Lock()
	record, tracked := r.tracked[pull.spec.ModelImageID]
	r.mu.Unlock()
	if !tracked || record.ExpectedDigest != "" {
		// The image was retired or re-pinned while it pulled; the canceller
		// owns the row.
		return nil
	}
	record.ResolvedDigest = resolvedDigest
	if r.store != nil {
		if err := r.store.UpsertModelImage(ctx, record); err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.tracked[pull.spec.ModelImageID] = record
	r.mu.Unlock()
	return nil
}

// errorTextContextKey is the report context key that holds a failure's
// complete error text, with the Docker call it came from: the operator
// message quotes Docker's words alone.
const errorTextContextKey = "error_text"

// pullStreakKey is the failure streak of one model image's pulls.
func pullStreakKey(modelImageID string) string { return "pull/" + modelImageID }

// reportPullFailure records one terminal pull failure's error report with
// the pull's evidence (progress, proxy, Docker's free space, registry sign
// in), called BEFORE the failure is published so a watcher that drains cannot
// arrive before the report was started. Runs with no reconciler mutex held.
func (r *Reconciler) reportPullFailure(
	ctx context.Context, pull *pullAttempt, failure *ResourceError, pinned string, err error, logMessage string,
) {
	r.mu.Lock()
	progress := pull.tracker.Progress()
	r.mu.Unlock()
	reportContext := PullFailureEvidence(ctx, r.client, pinned, progress)
	reportContext["model_image_id"] = pull.spec.ModelImageID
	reportContext["expected_digest"] = pull.spec.ExpectedDigest
	reportContext[errorTextContextKey] = redaction.RedactSensitiveText(err.Error(), redaction.DefaultTextLimit)
	r.reportFailure(pullStreakKey(pull.spec.ModelImageID), logMessage, failure, causeText(err), reportContext)
}

// causeText is a failure's cause in Docker's own words, for the streak's
// latest cause.
func causeText(err error) string {
	var dockerCall *dockerCallError
	if errors.As(err, &dockerCall) {
		return dockerCall.cause()
	}
	return containers.DockerErrorText(err)
}

// reportFailure is the one place a model image failure is logged and its
// error report written, through the recorder seam; it returns the report id
// ("" when no recorder is wired). Failures of one step of one resource form a
// streak until endStreak: every report of the streak carries the first
// failure's message, and latest_cause holds the newest cause when it differs
// from the first, so the report a customer copies says how the streak began
// and where it stands. Repeats of a streak are counted onto one report by the
// writer's coalescing. Runs with no reconciler mutex held.
func (r *Reconciler) reportFailure(
	streakKey, logMessage string, failure *ResourceError, cause string, reportContext map[string]string,
) string {
	cause = redaction.RedactSensitiveText(cause, redaction.DefaultTextLimit)
	message := failure.Message
	r.mu.Lock()
	streak := r.streaks[streakKey]
	if streak == nil || streak.code != failure.Code {
		r.streaks[streakKey] = &failureStreak{code: failure.Code, firstMessage: failure.Message, firstCause: cause}
	} else {
		message = streak.firstMessage
		if cause != streak.firstCause {
			reportContext[knownerrors.LatestCause] = cause
		}
	}
	recorder := r.recordErrorReport
	r.mu.Unlock()
	r.logger.Error(logMessage,
		"code", failure.Code,
		"model_image_id", reportContext["model_image_id"],
		"image_reference", reportContext[knownerrors.ImageReference],
		"error", failure.Message)
	if recorder == nil {
		return ""
	}
	return recorder(failure.Code, message, failure.Retryable, reportContext)
}

// endStreak ends a step's failure streak: the step succeeded, so its next
// failure starts a new streak.
func (r *Reconciler) endStreak(streakKey string) {
	r.mu.Lock()
	delete(r.streaks, streakKey)
	r.mu.Unlock()
}

// noSpaceLeftOnDevice is how the container runtime reports a full disk while
// it writes a layer: the kernel's ENOSPC text, inside the pull stream's error
// (it arrives as text over the Engine API, never as a typed error).
const noSpaceLeftOnDevice = "no space left on device"

// unexpectedCommitDigest is how containerd reports a layer whose bytes did
// not hash to the digest the registry named ("failed commit on ref
// \"layer-sha256:...\": commit failed: unexpected commit digest sha256:...,
// expected sha256:...: failed precondition"): the transfer damaged the
// layer. It arrives as text inside the pull stream's error.
const unexpectedCommitDigest = "unexpected commit digest"

// isDamagedLayerTransfer says whether a pull failed because a layer arrived
// damaged, which a new pull fixes, rather than because of the registry access.
func isDamagedLayerTransfer(cause string) bool {
	return strings.Contains(strings.ToLower(cause), unexpectedCommitDigest)
}

// PullFailureMessage is the operator's reading of a failed pull: what failed,
// and Docker's own reason; the detail support needs is in the error report's
// evidence. A full disk is the node's storage, not the registry: its fix is
// freeing space. A registry certificate the engine does not trust is fixed by
// the machine's trusted certificate authorities folder, which the next pull
// uses, or by restarting Docker when unread names a trust store it has not read
// (enginesetup.TrustStoreDockerHasNotRead).
func PullFailureMessage(pinned string, streamErr error, unread *enginesetup.UnreadTrustStore) string {
	cause := containers.DockerErrorText(streamErr)
	if machineroots.IsCertificateRefusal(cause) {
		return machineroots.ImagePullCertificateRefusal(pinned, cause, unread)
	}
	if strings.Contains(strings.ToLower(cause), noSpaceLeftOnDevice) {
		return fmt.Sprintf(
			"Image pull failed: %s.\nCause: the disk that holds this inference node's container images is full: %s\n"+
				"Fix: Free space under Downloads by removing model images or model weights that no deployed model uses",
			pinned, cause)
	}
	if isDamagedLayerTransfer(cause) {
		return fmt.Sprintf(
			"Image pull failed: %s.\nCause: a layer arrived damaged twice (its digest did not match): %s\n"+
				"Fix: Retry the download under Downloads (Retry download on the image's row)",
			pinned, cause)
	}
	return fmt.Sprintf("Image pull failed: %s.\nCause: %s", pinned, cause)
}

// cancelPullAndWait stops one pull task and waits for it to end.
func (r *Reconciler) cancelPullAndWait(cancel context.CancelFunc, done chan struct{}) {
	if cancel == nil {
		return
	}
	cancel()
	if done == nil {
		return
	}
	<-done
}

// cancelPull is cancelPullAndWait over one pull attempt.
func (r *Reconciler) cancelPull(pull *pullAttempt) {
	r.cancelPullAndWait(pull.cancel, pull.done)
}

// removeTrackedImage removes a tracked image from the store and from the
// tracked rows. A Docker refusal keeps the row tracked with the complete
// reason recorded for the observation; the returned error is only the
// non-Docker bookkeeping failure.
func (r *Reconciler) removeTrackedImage(ctx context.Context, record StateRecord) error {
	pinned := record.PinnedReference()
	if pinned == "" {
		// A tag-only image never resolved holds nothing of its own on this
		// node: only its row (and a pull, cancelled here) is retired. A tag
		// someone pulled by hand is not this node's to remove.
		r.mu.Lock()
		pull, hasPull := r.pulls[record.ModelImageID]
		delete(r.pulls, record.ModelImageID)
		r.mu.Unlock()
		if hasPull {
			r.cancelPull(pull)
		}
		return r.forgetTracked(ctx, record)
	}
	r.mu.Lock()
	pull, hasPull := r.pulls[record.ModelImageID]
	delete(r.pulls, record.ModelImageID)
	delete(r.presentImages, pinned)
	r.mu.Unlock()
	if hasPull {
		r.cancelPull(pull)
	}
	if err := r.client.RemoveImage(ctx, pinned); err != nil {
		removalErr := &dockerCallError{call: "Docker could not remove the image", err: err}
		failure := &ResourceError{
			Code: reasonRemovalFailed,
			Message: redaction.RedactSensitiveText(fmt.Sprintf(
				"Image removal failed: %s.\nCause: %s\nThe image stays on this node.",
				pinned, removalErr.cause()), redaction.DefaultTextLimit),
			Retryable: true,
			Context:   recordContext(record),
		}
		r.mu.Lock()
		r.removalErrors[record.ModelImageID] = failure
		r.mu.Unlock()
		reportContext := recordContext(record)
		reportContext[knownerrors.ImageReference] = pinned
		reportContext[errorTextContextKey] = redaction.RedactSensitiveText(err.Error(), redaction.DefaultTextLimit)
		r.reportFailure("removal/"+record.ModelImageID, "could not remove a model image the revision no longer lists",
			failure, removalErr.cause(), reportContext)
		return removalErr
	}
	// The tag reference the same pull created: Docker's tag+digest pull
	// applies BOTH references, so the plain tag (the repository:tag the
	// desired state named) also holds the image bytes, and removing only
	// the pinned digest once left them on disk after a "successful"
	// removal — a silent multi-gigabyte leak per retired image, still
	// counted by the storage inventory. The tag removal is best-effort
	// with its complete reason logged: a tag the operator has re-pointed
	// at a different image is not this removal's failure, and a 404 means
	// the tag was already gone.
	if record.ImageReference != "" && record.ImageReference != pinned {
		if tagErr := r.client.RemoveImage(ctx, record.ImageReference); tagErr != nil {
			var notFound *containers.DockerNotFoundError
			if !errors.As(tagErr, &notFound) {
				r.logger.Warn("could not remove the image tag the pull created beside the pinned digest",
					"model_image_id", record.ModelImageID,
					"image_reference", record.ImageReference,
					"error", redaction.RedactSensitiveText(tagErr.Error(), redaction.DefaultTextLimit))
			}
		}
	}
	if err := r.forgetTracked(ctx, record); err != nil {
		return err
	}
	r.logger.Info("removed a model image",
		"model_image_id", record.ModelImageID, "image_reference", pinned)
	return nil
}

// forgetTracked drops a retired image's row and mirror entry. A tag-only
// image's resolved digest goes with it: the next desire resolves the tag
// again.
func (r *Reconciler) forgetTracked(ctx context.Context, record StateRecord) error {
	r.mu.Lock()
	delete(r.removalErrors, record.ModelImageID)
	// The image is retired: every failure streak of its steps ends with it.
	for _, step := range []string{"pull/", "addition/", "inspect/", "removal/"} {
		delete(r.streaks, step+record.ModelImageID)
	}
	r.mu.Unlock()
	if r.store != nil {
		if err := r.store.DeleteModelImage(ctx, record.ModelImageID); err != nil {
			return fmt.Errorf("could not delete the tracked model image row: %w", err)
		}
	}
	r.mu.Lock()
	delete(r.tracked, record.ModelImageID)
	r.mu.Unlock()
	return nil
}

// specContext carries the identities a model-image failure is about.
func specContext(spec Spec) map[string]string {
	return map[string]string{
		"model_image_id":  spec.ModelImageID,
		"image_reference": spec.ImageReference,
		"expected_digest": spec.ExpectedDigest,
	}
}

// recordContext is the tracked record's own identity set: the identities
// a removal failure is about.
func recordContext(record StateRecord) map[string]string {
	context := map[string]string{
		"model_image_id":  record.ModelImageID,
		"image_reference": record.ImageReference,
		"expected_digest": record.ExpectedDigest,
	}
	if record.ResolvedDigest != "" {
		context["resolved_digest"] = record.ResolvedDigest
	}
	return context
}

// digestMismatchFailure is the complete digest-mismatch refusal: the
// technical detail stays whole (it is the evidence), and the message names
// the two operator-reachable causes and the error report the recorder seam
// writes.
func digestMismatchFailure(heldPhrase, pinned string, verifyErr error, spec Spec) *ResourceError {
	return &ResourceError{
		Code: reasonDigestMismatch,
		Message: fmt.Sprintf(
			"The container image %s does not match the digest the control plane specified for %q.\n"+
				"Cause: %s",
			heldPhrase, pinned, verifyErr.Error()),
		Retryable: false,
		Context:   specContext(spec),
	}
}

// verifyRecordedDigest verifies the digest Docker recorded.
func verifyRecordedDigest(expectedDigest, imageReference string, repoDigests []string) error {
	return verifyDigest(expectedDigest, imageReference, repoDigests)
}

// PinnedReferences returns the tracked images' pinned references
// (model_image_id → <reference>@<digest>): the references container
// replicas launch with.
func (r *Reconciler) PinnedReferences() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make(map[string]string, len(r.tracked))
	for modelImageID, record := range r.tracked {
		// A tag-only image runs by the digest its tag resolved to on this
		// node; one not resolved yet has nothing to launch with and is left
		// out, so a replica waits for it like for any image not present.
		if pinned := record.PinnedReference(); pinned != "" {
			result[modelImageID] = pinned
		}
	}
	return result
}
