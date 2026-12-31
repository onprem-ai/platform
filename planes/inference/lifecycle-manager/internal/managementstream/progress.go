package managementstream

// The workload progress reporting: one poll of every reconciler's observe()
// per interval, reported to the control plane as transfer events, replica
// status events, fresh snapshots on resource changes, and DesiredStateResult
// progress. APPLIED is emitted exactly once per
// revision when every resource is READY; while any resource is FAILED,
// RECONCILING with the failed resources is emitted once per change.

import (
	"cmp"
	"context"
	"fmt"
	"github.com/google/uuid"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"slices"
	"time"
)

// WorkloadObservation is one poll of every workload reconciler's observe(),
// already mapped to the contract's protobuf shapes by the composition root.
type WorkloadObservation struct {
	Transfers    []*platformv1.TransferProgress
	ModelWeights []*platformv1.ModelWeightDirectory
	// CachedFileSets is every tracked and untracked cached file set, of
	// every content kind; ModelWeights holds those of content kind model
	// weights, for a control plane of an earlier release.
	CachedFileSets []*platformv1.CachedFileSet
	ModelImages    []*platformv1.ModelImage
	Replicas       []*platformv1.InferenceServiceReplicaStatus
	// DiskUse is the latest measurement of what the container engine and
	// the console logs hold on disk, one entry per type.
	DiskUse []*platformv1.DiskUse
	// Storage is the model-weights storage inventory the snapshot carries.
	Storage []*platformv1.StorageInventory
	// ResourceResults is every resource of the revision — model weights,
	// model images, inference service replicas, and the metrics-forwarding
	// connection — assembled by the composition root into the observation's
	// own resource results.
	ResourceResults []*platformv1.ResourceResult
	// HeldDeploymentPlanDigests is every deployment plan this node holds
	// whole and verified.
	HeldDeploymentPlanDigests []string
	// Maintenance is the node's maintenance; nil leaves the snapshot's
	// field unset (the observer could not read it).
	Maintenance *platformv1.NodeMaintenance
}

// WorkloadObserver is the seam the composition root implements over the
// model-weight, model-image, and inference-service-replica reconcilers.
type WorkloadObserver interface {
	// ObserveWorkloads polls every reconciler once and returns the whole
	// observation. An error is logged in full and retried on the next
	// interval; it never stops the reporting loop.
	ObserveWorkloads(ctx context.Context) (WorkloadObservation, error)
}

// ApplyError is a workload reconciler's failure while applying one desired
// state, reported on the RECONCILING result; Code is the per-domain code,
// Message is the complete sanitized reason.
type ApplyError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *ApplyError) Error() string { return e.Message }

// SetWorkloadObserver attaches the workload observation source; without it
// the client reports no workload progress and sends no DesiredStateResult
// beyond ACCEPTED/REJECTED.
func (c *Client) SetWorkloadObserver(observer WorkloadObserver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.workloadObserver = observer
}

// sendObservedProgress polls every reconciler's observation and reports what
// changed, for the life of one connection. It never ends on an observation
// error: the reason is logged in full — redacted, because it can echo
// credentials from a configured URL — reported as an error report, and the
// next interval retries.
func (c *Client) sendObservedProgress(
	ctx context.Context,
	outbound chan *platformv1.InferenceNodeMessage,
	inventory *platformv1.NodeHardwareInventory,
) {
	interval := c.progressInterval()
	history := progressHistory{}
	for {
		c.mu.Lock()
		observedRevision := c.reconcilingDesiredStateRevision
		c.mu.Unlock()
		observation, err := c.observeWorkloads(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// One redacted spelling of the reason before it reaches the log:
			// an observation failure's
			// detail can echo credentials from a provider URL an operator
			// configured, and the log is operator-visible.
			redactedDetail := redaction.RedactSensitiveText(err.Error(), redaction.DefaultTextLimit)
			c.log.ErrorContext(ctx,
				"could not observe model weights, model images, and inference service replicas",
				"error", redactedDetail)
			// Every failed pass is reported: the repeats of a streak are
			// counted onto one report by the writer's coalescing window, the
			// one-report-per-streak rule.
			c.recordUnexpectedException(ctx, err, "reconcile: observe")
			if !c.sleepOrWake(ctx, interval) {
				return
			}
			continue
		}

		changes := history.observe(observation)
		for _, transfer := range changes.transfers {
			c.sendOrDrop(ctx, outbound, c.transferEventMessage(transfer))
		}
		for _, replica := range changes.replicas {
			c.sendOrDrop(ctx, outbound, c.replicaStatusEventMessage(replica))
		}
		if changes.snapshot {
			c.sendOrDrop(ctx, outbound, c.buildSnapshotMessage(inventory, observation))
		}

		c.reportDesiredStateProgress(ctx, outbound, observedRevision, observation)

		if !c.sleepOrWake(ctx, interval) {
			return
		}
	}
}

// reportDesiredStateProgress emits APPLIED exactly once when every resource
// of the reconciling revision is READY; while any resource is FAILED, it
// emits RECONCILING with the failed resources once per change.
func (c *Client) reportDesiredStateProgress(
	ctx context.Context,
	outbound chan *platformv1.InferenceNodeMessage,
	reconcilingRevision uint64,
	observation WorkloadObservation,
) {
	if reconcilingRevision == 0 {
		return
	}
	resources := resourceResultsOf(observation)
	allReady := true
	for _, resource := range resources {
		if resource.GetPhase() != platformv1.ResourcePhase_RESOURCE_PHASE_READY {
			allReady = false
			break
		}
	}
	var failedResources []*platformv1.ResourceResult
	for _, resource := range resources {
		if resource.GetPhase() == platformv1.ResourcePhase_RESOURCE_PHASE_FAILED {
			failedResources = append(failedResources, resource)
		}
	}
	fingerprint := deterministicMarshalAll(failedResources)
	// The observation belongs to the revision captured before the provider
	// call. Compare and update under one lock so neither stale observations
	// nor concurrent reporting calls can finish a newer revision.
	c.mu.Lock()
	if c.reconcilingDesiredStateRevision != reconcilingRevision {
		c.mu.Unlock()
		return
	}
	if allReady {
		_, alreadyApplied := c.appliedDesiredStateRevisions[reconcilingRevision]
		if !alreadyApplied {
			c.appliedDesiredStateRevisions[reconcilingRevision] = true
		}
		c.reconcilingDesiredStateRevision = 0
		c.lastFailedResourcesFingerprint = nil
		c.mu.Unlock()
		if alreadyApplied {
			return
		}
		c.appliedDesiredStateRevision(reconcilingRevision)
		c.sendOrDrop(ctx, outbound, desiredStateResultMessage(
			reconcilingRevision, platformv1.ApplyState_APPLY_STATE_APPLIED,
			withResources(resources...),
		))
		c.log.InfoContext(ctx, "applied desired state revision from the control plane",
			"desired_state_revision", reconcilingRevision)
		return
	}
	if len(failedResources) == 0 {
		// Still pending; a failure that cleared is reported again if it recurs.
		c.lastFailedResourcesFingerprint = nil
		c.mu.Unlock()
		return
	}
	sameAsLast := c.lastFailedResourcesFingerprint != nil && bytesEqual(*c.lastFailedResourcesFingerprint, fingerprint)
	if sameAsLast {
		c.mu.Unlock()
		return
	}
	fingerprintCopy := append([]byte(nil), fingerprint...)
	c.lastFailedResourcesFingerprint = &fingerprintCopy
	c.mu.Unlock()
	c.sendOrDrop(ctx, outbound, desiredStateResultMessage(
		reconcilingRevision, platformv1.ApplyState_APPLY_STATE_RECONCILING,
		withResources(failedResources...),
	))
}

// beginReconciling records that a revision is being applied: a new revision
// replaces whatever the previous one was still reconciling, and its failures
// are reported afresh even when identical.
func (c *Client) beginReconciling(revision uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reconcilingDesiredStateRevision = revision
	c.lastFailedResourcesFingerprint = nil
}

// suspendReconciling stops the progress loop from reporting any revision
// until the next beginReconciling: handleDesiredState holds it while a new
// revision's RECONCILING result is not queued yet. An observation already in
// flight for the previous revision is dropped by reportDesiredStateProgress's
// revision check.
func (c *Client) suspendReconciling() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reconcilingDesiredStateRevision = 0
}

// BeginReconciling records that a revision is being applied without a
// control-plane message to apply it from — the startup replay's persisted
// revision, the replay tail: the replayed revision's resource results are
// reported on the next connection, so a replay failure (the vmagent error
// the metrics-forwarding connection resource carries) reaches the control
// plane without waiting for a new desired state, and a fully restored
// revision reports APPLIED exactly once. The live path spells the same
// recording inside handleDesiredState.
func (c *Client) BeginReconciling(revision uint64) { c.beginReconciling(revision) }

// observeWorkloads polls the workload observer once; a nil observer yields
// the empty observation so the result reporting still runs.
func (c *Client) observeWorkloads(ctx context.Context) (WorkloadObservation, error) {
	c.mu.Lock()
	observer := c.workloadObserver
	c.mu.Unlock()
	if observer == nil {
		return WorkloadObservation{}, nil
	}
	return observer.ObserveWorkloads(ctx)
}

// progressInterval is the reporting cadence: the configured
// TransferProgressIntervalSeconds, 2 seconds when unset.
func (c *Client) progressInterval() time.Duration {
	interval := c.settings.TransferProgressIntervalSeconds
	if interval <= 0 {
		interval = 2.0
	}
	return time.Duration(interval * float64(time.Second))
}

// appliedDesiredStateRevision records the applied revision on the client's
// externally visible state.
func (c *Client) appliedDesiredStateRevision(revision uint64) {
	for current := c.desiredStateRevision.Load(); current < revision; current = c.desiredStateRevision.Load() {
		if c.desiredStateRevision.CompareAndSwap(current, revision) {
			return
		}
	}
}

// resourceResultsOf returns the revision's resources in a deterministic
// order: the control plane's consumers compare results by id, and a stable
// order keeps the serialized fingerprints stable too.
func resourceResultsOf(observation WorkloadObservation) []*platformv1.ResourceResult {
	results := append([]*platformv1.ResourceResult(nil), observation.ResourceResults...)
	slices.SortFunc(results, func(left, right *platformv1.ResourceResult) int {
		if kind := cmp.Compare(left.GetKind(), right.GetKind()); kind != 0 {
			return kind
		}
		return cmp.Compare(left.GetResourceId(), right.GetResourceId())
	})
	return results
}

// desiredStateResultMessage builds one DesiredStateResult message.
func desiredStateResultMessage(
	desiredStateRevision uint64,
	state platformv1.ApplyState,
	options ...func(*platformv1.DesiredStateResult),
) *platformv1.InferenceNodeMessage {
	result := &platformv1.DesiredStateResult{
		DesiredStateRevision: desiredStateRevision,
		State:                state,
	}
	for _, option := range options {
		option(result)
	}
	return &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload:   &platformv1.InferenceNodeMessage_DesiredStateResult{DesiredStateResult: result},
	}
}

func withResources(resources ...*platformv1.ResourceResult) func(*platformv1.DesiredStateResult) {
	return func(result *platformv1.DesiredStateResult) {
		result.Resources = append(result.Resources, resources...)
	}
}

func withError(err *platformv1.ErrorDetail) func(*platformv1.DesiredStateResult) {
	return func(result *platformv1.DesiredStateResult) {
		result.Error = err
	}
}

func errorDetailOf(applyErr *ApplyError) *platformv1.ErrorDetail {
	if applyErr == nil {
		return nil
	}
	return &platformv1.ErrorDetail{
		Code:      applyErr.Code,
		Message:   applyErr.Message,
		Retryable: applyErr.Retryable,
	}
}

// transferEventMessage wraps one transfer progress as a node event.
func (c *Client) transferEventMessage(transfer *platformv1.TransferProgress) *platformv1.InferenceNodeMessage {
	return &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_Event{Event: &platformv1.NodeEvent{
			EventId:               uuid.NewString(),
			ObservedStateRevision: c.desiredStateRevision.Load(),
			OccurredAt:            timestamppb.Now(),
			Payload:               &platformv1.NodeEvent_Transfer{Transfer: transfer},
		}},
	}
}

// replicaStatusEventMessage wraps one replica status as a node event.
func (c *Client) replicaStatusEventMessage(status *platformv1.InferenceServiceReplicaStatus) *platformv1.InferenceNodeMessage {
	return &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_Event{Event: &platformv1.NodeEvent{
			EventId:               uuid.NewString(),
			ObservedStateRevision: c.desiredStateRevision.Load(),
			OccurredAt:            timestamppb.Now(),
			Payload:               &platformv1.NodeEvent_InferenceServiceReplica{InferenceServiceReplica: status},
		}},
	}
}

// comparableTransfer clears the always-changing updated-at timestamp and
// serializes deterministically, so a transfer is reported only when its
// real progress changed.
func comparableTransfer(transfer *platformv1.TransferProgress) []byte {
	comparable := proto.Clone(transfer).(*platformv1.TransferProgress)
	comparable.UpdatedAt = nil
	return deterministicMarshal(comparable)
}

// resourcesFingerprintOf folds the resource-identifying fields into one
// comparable string: phase, size, and digest changes re-trigger a snapshot.
func resourcesFingerprintOf(observation WorkloadObservation) string {
	// Every cached file set, of every content kind (model weights are
	// among them): a benchmark set's change re-triggers a snapshot as a
	// model weight's does.
	type fileSetKey struct {
		provider, cacheKey, directoryName, contentKind, phase string
		sizeBytes                                             uint64
	}
	type imageKey struct {
		resourceID, reference, digest, phase string
		sizeBytes                            uint64
	}
	type replicaKey struct{ replicaID, phase string }
	fingerprint := struct {
		fileSets []fileSetKey
		images   []imageKey
		replica  []replicaKey
	}{
		fileSets: make([]fileSetKey, 0, len(observation.CachedFileSets)),
		images:   make([]imageKey, 0, len(observation.ModelImages)),
		replica:  make([]replicaKey, 0, len(observation.Replicas)),
	}
	for _, fileSet := range observation.CachedFileSets {
		fingerprint.fileSets = append(fingerprint.fileSets, fileSetKey{
			provider: fileSet.GetProvider(), cacheKey: fileSet.GetCacheKey(),
			directoryName: fileSet.GetDirectoryName(), contentKind: fileSet.GetContentKind().String(),
			phase: fileSet.GetPhase().String(), sizeBytes: fileSet.GetSizeBytes(),
		})
	}
	for _, image := range observation.ModelImages {
		fingerprint.images = append(fingerprint.images, imageKey{
			resourceID: image.GetResourceId(), reference: image.GetImageReference(),
			digest: image.GetDigest(), phase: image.GetPhase().String(), sizeBytes: image.GetSizeBytes(),
		})
	}
	for _, replica := range observation.Replicas {
		fingerprint.replica = append(fingerprint.replica, replicaKey{
			replicaID: replica.GetInferenceServiceReplicaId(), phase: replica.GetPhase().String(),
		})
	}
	// Collection order is not a resource change. Providers may construct
	// these collections from maps, whose iteration order is unspecified.
	slices.SortFunc(fingerprint.fileSets, func(left, right fileSetKey) int {
		return cmp.Or(cmp.Compare(left.provider, right.provider), cmp.Compare(left.directoryName, right.directoryName))
	})
	slices.SortFunc(fingerprint.images, func(left, right imageKey) int {
		return cmp.Or(cmp.Compare(left.resourceID, right.resourceID), cmp.Compare(left.reference, right.reference))
	})
	slices.SortFunc(fingerprint.replica, func(left, right replicaKey) int { return cmp.Compare(left.replicaID, right.replicaID) })
	// The maintenance's every change (phase, reason, note, the grace period)
	// is a snapshot of its own: the control plane shows it at once.
	// A new disk use measurement (every 10 minutes) is a snapshot of its own.
	var diskUseMeasuredAt []int64
	for _, use := range observation.DiskUse {
		diskUseMeasuredAt = append(diskUseMeasuredAt, use.GetMeasuredAt().AsTime().UnixNano())
	}
	return fmt.Sprintf("%+v|maintenance=%x|disk_use=%v", fingerprint, deterministicMarshal(observation.Maintenance), diskUseMeasuredAt)
}

func deterministicMarshal(message proto.Message) []byte {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	if err != nil {
		return nil
	}
	return data
}

func deterministicMarshalAll(messages []*platformv1.ResourceResult) []byte {
	var combined []byte
	for _, message := range messages {
		combined = append(combined, deterministicMarshal(message)...)
	}
	return combined
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

func sameKeySet(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for key := range a {
		if _, ok := b[key]; !ok {
			return false
		}
	}
	return true
}

// sleepOrWake waits for the next interval or a wake (ReportProgressNow);
// false when ctx ends.
func (c *Client) sleepOrWake(ctx context.Context, interval time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-c.progressWake:
		return true
	case <-time.After(interval):
		return true
	}
}
