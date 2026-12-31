// The composition root's workload observer: one poll of every reconciler's
// observation, mapped onto the contract's protobuf shapes for the
// management client's progress loop — the three reconcilers wired into the
// client. Also the event
// sink (replica events → the durable outbox) and the artifact-readiness
// source (the model-weights and model-images observations, cached for one
// progress interval so N waiting replicas cost one pair of observations).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diskuse"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware/nvidia"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/maintenance"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processes"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// workloadObserver implements managementstream.WorkloadObserver over the
// three reconcilers, the tunnel, and the metrics-forwarding connection.
type workloadObserver struct {
	// maintenance is the node's maintenance every snapshot reports.
	maintenance *maintenance.Controller
	// lastMaintenance is the maintenance the last snapshot reported: a
	// snapshot whose read failed reports it again, so the control plane
	// never reads a failed read as a node without maintenance.
	lastMaintenance atomic.Pointer[platformv1.NodeMaintenance]
	modelWeights    *modelweights.Reconciler
	modelImages     *modelimages.Reconciler // on every node: a direct-process node's loop makes no Docker call and reports the unsupported refusal
	replicas        *reconciliation.ReplicaReconciler
	tunnel          *inferenceapitunnel.TunnelClient
	vmagent         *telemetry.VmagentReconciler
	// deploymentPlans is the store whose held plans every snapshot reports.
	deploymentPlans *deploymentplans.Store
	// diskUse is the latest measurement of what the container engine and
	// the console logs hold on disk; nil reports none.
	diskUse *diskuse.Sampler
	logger  *slog.Logger

	// modelWeightsLocation and deviceOf name the filesystem the cached
	// filesets' folder is on; either nil leaves it untraced.
	modelWeightsLocation *modelweights.Location
	deviceOf             func(path string) (string, error)

	// vmagentReconciliationError is the vmagent reconciler's failure to apply
	// the desired state it was last handed — the startup replay's persisted
	// revision or a live one — carried onto the metrics-forwarding
	// connection resource. The startup replay sets it; every live
	// reconcile resets it before applying and re-sets it on failure.
	// Guarded by vmagentErrorMu because
	// the desired-state observer and the progress loop run on different
	// goroutines.
	vmagentErrorMu             sync.Mutex
	vmagentReconciliationError *platformv1.ErrorDetail
}

// ObserveWorkloads polls every reconciler once and maps the observations
// onto the contract's shapes. A mapping failure of one replica's status is
// that replica's defect, named in full — it never fails the whole poll.
func (w *workloadObserver) ObserveWorkloads(ctx context.Context) (managementstream.WorkloadObservation, error) {
	observation := managementstream.WorkloadObservation{}

	// The model weights: directories, transfers, storage, resource results.
	weights := w.modelWeights.Observe()
	for _, directory := range weights.Directories {
		cachedFileSet, err := modelweights.ToProtobufCachedFileSet(directory)
		if err != nil {
			w.logger.Error("could not map a cached file set observation",
				"directory", directory.DirectoryName, "error", err.Error())
			continue
		}
		observation.CachedFileSets = append(observation.CachedFileSets, cachedFileSet)
		if !modelweights.IsModelWeights(directory) {
			continue
		}
		message, err := modelweights.ToProtobufModelWeightDirectory(directory)
		if err != nil {
			w.logger.Error("could not map a model weight directory observation",
				"directory", directory.DirectoryName, "error", err.Error())
			continue
		}
		observation.ModelWeights = append(observation.ModelWeights, message)
	}
	for _, transfer := range weights.Transfers {
		message, err := modelweights.ToProtobufTransferProgress(transfer)
		if err != nil {
			w.logger.Error("could not map a model weight transfer observation",
				"transfer", transfer.TransferID, "error", err.Error())
			continue
		}
		observation.Transfers = append(observation.Transfers, message)
	}
	if storage, err := modelweights.ToProtobufStorage(weights.Storage); err != nil {
		w.logger.Error("could not map the model weight storage inventory",
			"error", err.Error())
	} else if storage != nil {
		if w.deviceOf != nil && w.modelWeightsLocation != nil {
			// The disk usage read places the cached filesets on the
			// filesystem their folder is on; an untraced one stays empty.
			storage.Device, _ = w.deviceOf(w.modelWeightsLocation.Root())
		}
		observation.Storage = append(observation.Storage, storage)
	}
	for _, result := range weights.ResourceResults {
		message, err := modelweights.ToProtobufResourceResult(result)
		if err != nil {
			w.logger.Error("could not map a model weight resource result",
				"resource", result.ResourceID, "error", err.Error())
			continue
		}
		observation.ResourceResults = append(observation.ResourceResults, message)
	}

	// The model images: observed images, their LIVE pull transfers, the
	// resource results, and the container image store's storage inventory —
	// the image-loop inventory carried next to the model-weights one. A
	// direct-process
	// node's image loop reports its tracked images' unsupported refusals
	// and no inventory.
	if w.modelImages != nil {
		images := w.modelImages.ObserveDetailed(ctx)
		for _, image := range images.ModelImages {
			message, err := modelimages.ToProtobufModelImage(image)
			if err != nil {
				// A wrong phase name is a defect in the node's own
				// software, named in full: the message is skipped, never
				// the process killed over it.
				w.logger.Error("could not map a model image observation",
					"model_image_id", image.ResourceID, "error", err.Error())
				continue
			}
			observation.ModelImages = append(observation.ModelImages, message)
		}
		for _, transfer := range images.Transfers {
			message, err := modelimages.ToProtobufTransferProgress(transfer)
			if err != nil {
				w.logger.Error("could not map a model image transfer observation",
					"transfer", transfer.TransferID, "error", err.Error())
				continue
			}
			observation.Transfers = append(observation.Transfers, message)
		}
		if storage, err := modelimages.ToProtobufStorageInventory(images.Storage); err != nil {
			w.logger.Error("could not map the container image storage inventory",
				"error", err.Error())
		} else if storage != nil {
			observation.Storage = append(observation.Storage, storage)
		}
		for _, result := range images.ResourceResults {
			message, err := modelimages.ToProtobufResourceResult(result)
			if err != nil {
				w.logger.Error("could not map a model image resource result",
					"resource", result.ResourceID, "error", err.Error())
				continue
			}
			observation.ResourceResults = append(observation.ResourceResults, message)
		}
	}

	// What the container engine and the console logs hold on disk, and every
	// image of the engine the node did not pull as a model image.
	if w.diskUse != nil {
		if latest := w.diskUse.Latest(); latest != nil {
			observation.DiskUse = latest.Uses
			observation.ModelImages = append(observation.ModelImages,
				imagesNotPulledAsModelImages(latest.Images, observation.ModelImages)...)
		}
	}

	// The deployment plans this node holds, so the control plane requests
	// only the files of the desired plans it does not.
	if w.deploymentPlans != nil {
		held, err := w.deploymentPlans.HeldDigests()
		if err != nil {
			w.logger.Error("could not list the deployment plans this inference node holds",
				"directory", w.deploymentPlans.Directory(), "error", err.Error())
		} else {
			observation.HeldDeploymentPlanDigests = held
		}
	}

	// The replicas: statuses (with the tunnel's route acknowledgement) and
	// resource results.
	replicaObservation := w.replicas.ObserveDetailed()
	for _, status := range replicaObservation.Replicas {
		message, err := reconciliation.ToProtobufReplicaStatus(status)
		if err != nil {
			w.logger.Error("could not map an inference service replica status",
				"replica_id", status.InferenceServiceReplicaID, "error", err.Error())
			continue
		}
		if w.tunnel != nil {
			routeState, apiGateway, advertised := w.tunnel.RouteStatus(status.InferenceServiceReplicaID)
			message.InferenceGatewayRoute, message.InferenceGatewayRoutes =
				inferenceapitunnel.ToProtobufRouteStatus(routeState, apiGateway, advertised)
		}
		observation.Replicas = append(observation.Replicas, message)
	}
	for _, result := range replicaObservation.ResourceResults {
		message, err := reconciliation.ToProtobufResourceResult(result)
		if err != nil {
			w.logger.Error("could not map an inference service replica resource result",
				"resource", result.ResourceID, "error", err.Error())
			continue
		}
		observation.ResourceResults = append(observation.ResourceResults, message)
	}

	// The metrics-forwarding connection as one resource of the revision:
	// FAILED with
	// the recorded reconciliation error when the vmagent reconciler could
	// not apply the desired state it was handed; otherwise READY unless
	// the supervisor is failing, STARTING/STOPPING in progress, and the
	// connection status's error carried whole.
	if w.vmagent != nil {
		observation.ResourceResults = append(observation.ResourceResults,
			vmagentConnectionResource(w.vmagent, w.vmagentErrorDetail()))
	}
	if w.maintenance != nil {
		current, err := w.maintenance.Current(ctx)
		if err != nil {
			// The last maintenance stands: no field would read as a node of a
			// release without maintenance. The failure is reported.
			w.logger.Error("could not read the node's maintenance for the snapshot; the last one is reported again", "error", err.Error())
			errorreports.RecordUnexpectedException(ctx,
				fmt.Errorf("could not read the inference node's maintenance from its database: %w", err),
				errorreports.Site{Domain: errorreports.DomainInferenceNodes, Operation: "maintenance"})
			current = w.lastMaintenance.Load()
		} else {
			w.lastMaintenance.Store(current)
		}
		observation.Maintenance = current
	}
	return observation, nil
}

// setVmagentReconciliationError records the vmagent reconciler's outcome for
// the connection resource: a failure is stored as an error detail, code
// victoria-metrics-reconciliation-failed, the reason redacted because it can
// echo credentials from a configured remote-write URL, retryable; a nil
// failure clears whatever the previous revision left, the reset at the
// start of every live reconcile. The stored detail is returned so the live
// path feeds the same object to its RECONCILING result — one stored error
// detail handed to both carriers.
func (w *workloadObserver) setVmagentReconciliationError(err error) *platformv1.ErrorDetail {
	w.vmagentErrorMu.Lock()
	defer w.vmagentErrorMu.Unlock()
	if err == nil {
		w.vmagentReconciliationError = nil
		return nil
	}
	detail := &platformv1.ErrorDetail{
		Code:      "victoria-metrics-reconciliation-failed",
		Message:   redaction.RedactSensitiveText(err.Error(), redaction.DefaultTextLimit),
		Retryable: true,
	}
	w.vmagentReconciliationError = detail
	return detail
}

// vmagentErrorDetail reports the recorded vmagent reconciliation error, nil
// when the last desired state the reconciler was handed applied.
func (w *workloadObserver) vmagentErrorDetail() *platformv1.ErrorDetail {
	w.vmagentErrorMu.Lock()
	defer w.vmagentErrorMu.Unlock()
	return w.vmagentReconciliationError
}

// vmagentConnectionResource builds the VictoriaMetrics connection resource.
// A recorded reconciliation error fails the resource with that
// error and returns before the supervised process's state is read — a
// desired state the reconciler could not apply is the connection's own
// failure, whatever the process did before it. Without one, the supervisor
// decides: FAILED/RETRYING failed, STARTING/STOPPING in progress, and the
// connection status's error carried whole.
func vmagentConnectionResource(
	vmagent *telemetry.VmagentReconciler, reconciliationError *platformv1.ErrorDetail,
) *platformv1.ResourceResult {
	result := &platformv1.ResourceResult{
		ResourceId: "victoria-metrics",
		Kind:       platformv1.ResourceKind_RESOURCE_KIND_CONNECTION,
		Phase:      platformv1.ResourcePhase_RESOURCE_PHASE_READY,
	}
	if reconciliationError != nil {
		result.Phase = platformv1.ResourcePhase_RESOURCE_PHASE_FAILED
		result.Error = reconciliationError
		return result
	}
	if vmagent.AwaitingControlPlaneMachine() {
		// Switched on, waiting for the node's connection to a control-plane
		// machine: in progress, never READY before the writes started.
		result.Phase = platformv1.ResourcePhase_RESOURCE_PHASE_IN_PROGRESS
		return result
	}
	switch vmagent.State().Phase {
	case processes.PhaseFailed, processes.PhaseRetrying:
		result.Phase = platformv1.ResourcePhase_RESOURCE_PHASE_FAILED
	case processes.PhaseStarting, processes.PhaseStopping:
		result.Phase = platformv1.ResourcePhase_RESOURCE_PHASE_IN_PROGRESS
	}
	if connectionStatus := vmagent.ConnectionStatus(); connectionStatus.GetError() != nil {
		result.Error = connectionStatus.GetError()
	}
	return result
}

// hardwareSampleAdapter adapts the hardware registry's sample to the
// replica reconciler's seam, resolving each observation's identity the way
// the registry does.
func hardwareSampleAdapter(registry *hardware.Registry) reconciliation.HardwareSample {
	return func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		observations, telemetry, err := registry.Sample(ctx)
		if err != nil {
			return nil, nil, err
		}
		devices := make([]domain.ComputeDevice, 0, len(observations))
		for _, observation := range observations {
			computeDeviceID := ""
			if observation.ComputeDeviceID != nil {
				computeDeviceID = *observation.ComputeDeviceID
			}
			devices = append(devices, observation.ToComputeDevice(computeDeviceID))
		}
		return devices, telemetry, nil
	}
}

// gpuProcessSamplerAdapter adapts the NVIDIA provider's per-PID device
// process scan to the replica reconciler's attribution seam, keyed by GPU
// UUID. Every GPU the registry discovered is seeded with an empty entry, so
// "sampled and nobody holds it" stays distinguishable from "not sampled" —
// the residual is honest on an empty card. A provider that is not available
// answers with an empty map — nothing can be attributed, which the statuses
// report as 0, the fields' unknown convention — rather than an error; a
// scan that fails is returned whole so the reconciler reuses its last
// sample.
func gpuProcessSamplerAdapter(
	provider *nvidia.Provider,
	registry *hardware.Registry,
) reconciliation.GPUProcessSampler {
	return func(ctx context.Context) (map[string][]reconciliation.GPUProcessUsage, error) {
		detection, probed := registry.DetectionOf(provider.ProviderName())
		if !probed || !detection.Usable() {
			return map[string][]reconciliation.GPUProcessUsage{}, nil
		}
		scan, err := provider.InspectDeviceProcesses(ctx, detection)
		if err != nil {
			return nil, err
		}
		processes := map[string][]reconciliation.GPUProcessUsage{}
		for _, device := range registry.Devices() {
			if device.Kind == nil || *device.Kind != domain.ComputeDeviceKindGPU {
				continue
			}
			gpuUUID := device.ComputeDeviceID
			if device.ProviderDeviceID != nil && *device.ProviderDeviceID != "" {
				gpuUUID = *device.ProviderDeviceID
			}
			processes[gpuUUID] = nil
		}
		for _, observation := range scan.Processes {
			processes[observation.ComputeDeviceID] = append(processes[observation.ComputeDeviceID],
				reconciliation.GPUProcessUsage{
					ProcessID:                         observation.ProcessID,
					UsedMemoryBytes:                   observation.UsedDeviceMemoryBytes,
					SMUtilizationPercent:              observation.SMUtilizationPercent,
					MemoryBandwidthUtilizationPercent: observation.MemoryBandwidthUtilizationPercent,
					EncoderUtilizationPercent:         observation.EncoderUtilizationPercent,
					DecoderUtilizationPercent:         observation.DecoderUtilizationPercent,
				})
		}
		return processes, nil
	}
}

// replicaEventSink records one replica event in the durable outbox,
// wrapped in the contract's NodeEvent with the observed-state revision the
// node currently reports. A sink failure is logged in full and never fails
// the replica.
type replicaEventSink struct {
	outbox          *nodeevents.Outbox
	appliedRevision func() uint64 // the applied desired-state revision at append time
	logger          *slog.Logger
}

// phaseTransitionRecorder records one replica phase transition atomically:
// the replica's phase row, the outbox event that delivers the transition,
// and the audit ledger row that records it commit in ONE transaction — the
// dual-write rule of docs/architecture/audit-log.md (one transition, one ledger row, one
// outbox event, same transaction; the outbox remains the event delivery
// mechanism). The NodeEvent build is the sink's own, so either path
// delivers the same event.
type phaseTransitionRecorder struct {
	outbox          *nodeevents.Outbox
	auditRecorder   *audit.Recorder
	appliedRevision func() uint64 // the applied desired-state revision at append time
	logger          *slog.Logger
}

// record is the seam the replica reconciler calls for every phase change
// when it is wired. A failure is returned whole and fails the transition
// loudly — a phase change without its event or its ledger row rolls back
// together.
func (s *phaseTransitionRecorder) record(ctx context.Context, transition reconciliation.PhaseTransition) error {
	nodeEvent := &platformv1.NodeEvent{
		// A fresh uuid per event: every phase change of one transition is
		// its own event, and the outbox's event ids are unique.
		EventId:               uuid.NewString(),
		ObservedStateRevision: s.appliedRevision(),
		OccurredAt:            timestamppbNew(transition.Event.OccurredAt),
		Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{
			InferenceServiceReplicaEvent: reconciliation.ToProtobufReplicaEvent(transition.Event),
		},
	}
	// The audit row's trigger names the revision the event itself carries —
	// the join key with the control plane's ledger, so one line runs from
	// click to revision to what happened on the machine.
	errorCode := ""
	if transition.Event.Error != nil {
		errorCode = transition.Event.Error.Code
	}
	auditRow, err := s.auditRecorder.PrepareReplicaTransitioned(
		transition.Event.DesiredStateRevision,
		transition.ReplicaID,
		transition.Event.InferenceServiceID,
		stringOrEmpty(transition.Event.PhaseFrom),
		stringOrEmpty(transition.Event.PhaseTo),
		transition.Event.Message,
		errorCode,
		transition.Event.ErrorReportID,
	)
	if err != nil {
		return err
	}
	_, err = s.outbox.AppendReplicaPhaseTransition(
		ctx, transition.ReplicaID, transition.Phase,
		nodeEvent, nodeevents.PayloadKindReplicaEvent,
		transition.Event.OccurredAt, auditRow)
	return err
}

// stringOrEmpty dereferences an optional string the way the protobuf build
// treats a nil one.
func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (s *replicaEventSink) record(ctx context.Context, event reconciliation.ReplicaEvent) error {
	nodeEvent := &platformv1.NodeEvent{
		// A fresh uuid per event: every phase change of one transition is
		// its own event, and the outbox's event ids are unique.
		EventId:               uuid.NewString(),
		ObservedStateRevision: s.appliedRevision(),
		OccurredAt:            timestamppbNew(event.OccurredAt),
		Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{
			InferenceServiceReplicaEvent: reconciliation.ToProtobufReplicaEvent(event),
		},
	}
	if _, err := s.outbox.Append(ctx, nodeEvent, nodeevents.PayloadKindReplicaEvent, event.OccurredAt); err != nil {
		return err
	}
	return nil
}

// artifactReadinessSource polls the model-weights and model-images
// observations once per progress interval and caches the readiness, so N
// waiting replicas cost one pair of observations per poll.
type artifactReadinessSource struct {
	modelWeights *modelweights.Reconciler
	modelImages  *modelimages.Reconciler
	interval     time.Duration
	logger       *slog.Logger

	mu       sync.Mutex
	cachedAt time.Time
	cached   reconciliation.ArtifactReadiness
}

func (s *artifactReadinessSource) readiness(ctx context.Context) (reconciliation.ArtifactReadiness, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.cachedAt) < s.interval && !s.cachedAt.IsZero() {
		return s.cached, nil
	}
	weights := s.modelWeights.Observe()
	pausedWeights := map[string]bool{}
	for _, transfer := range weights.Transfers {
		if transfer.Phase == modelweights.TransferPhasePaused {
			pausedWeights[transfer.ResourceID] = true
		}
	}
	observedWeights := make([]reconciliation.ObservedModelWeightDirectory, 0, len(weights.Directories))
	for _, directory := range weights.Directories {
		observedWeights = append(observedWeights, reconciliation.ObservedModelWeightDirectory{
			ResourceID:    directory.ResourceID,
			Provider:      directory.Provider,
			DirectoryName: directory.DirectoryName,
			Phase:         directory.Phase,
			Error:         resourceErrorDetailOf(directory.Error),
			Paused:        directory.ResourceID != "" && pausedWeights[directory.ResourceID],
		})
	}
	var observedImages []reconciliation.ObservedModelImage
	if s.modelImages != nil {
		images := s.modelImages.ObserveDetailed(ctx)
		pausedImages := map[string]bool{}
		for _, transfer := range images.Transfers {
			if transfer.Phase == modelimages.TransferPhasePaused {
				pausedImages[transfer.ResourceID] = true
			}
		}
		observedImages = make([]reconciliation.ObservedModelImage, 0, len(images.ModelImages))
		for _, image := range images.ModelImages {
			observedImages = append(observedImages, reconciliation.ObservedModelImage{
				ResourceID: image.ResourceID,
				Phase:      image.Phase,
				Error:      resourceErrorDetailOfImage(image.Error),
				Paused:     pausedImages[image.ResourceID],
			})
		}
	}
	s.cached = reconciliation.ArtifactReadinessFromObservations(observedWeights, observedImages)
	s.cachedAt = time.Now()
	return s.cached, nil
}

// resourceErrorDetailOf converts the model-weights error shape to the
// readiness seam's shape.
func resourceErrorDetailOf(err *modelweights.ResourceError) *reconciliation.ResourceErrorDetail {
	if err == nil {
		return nil
	}
	return &reconciliation.ResourceErrorDetail{
		Code:      err.Code,
		Message:   err.Message,
		Retryable: err.Retryable,
		Context:   err.Context,
	}
}

// resourceErrorDetailOfImage converts the model-images error shape.
func resourceErrorDetailOfImage(err *modelimages.ResourceError) *reconciliation.ResourceErrorDetail {
	if err == nil {
		return nil
	}
	return &reconciliation.ResourceErrorDetail{
		Code:      err.Code,
		Message:   err.Message,
		Retryable: err.Retryable,
		Context:   err.Context,
	}
}

// timestamppbNew keeps the event builder readable.
func timestamppbNew(value time.Time) *timestamppb.Timestamp {
	return timestamppb.New(value)
}
