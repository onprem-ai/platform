// One answer to "who holds this node's GPUs" and "stop that", shared by
// every caller. The CLI and the management stream used
// to be free to disagree: an operator at a shell and an operator in the UI
// would have been reading two implementations of ownership. There is one
// implementation here, and neither path may add a second copy of the
// decision.

package computedeviceprocesses

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// providerOperationTimeout bounds every provider probe in one scan round.
const providerOperationTimeout = 5 * time.Second

// notADeviceOccupant is what an operator is told when they name a pid
// nothing attributes to a GPU. This command stops GPU holders; kill(1)
// already exists and does not need a second one. The single %d is the
// process id. The wording is
// the operator's (GPU), per the debug guides' authoritative mapping —
// this package's own name for the concept never reaches this text.
const notADeviceOccupant = "no GPU on this node reports pid %d as an occupant, so nothing was signalled. `node hardware processes` lists what this command will accept; a process that left the GPU between samples has already released its memory"

// Settings is what the service needs from the node configuration.
type Settings struct {
	// InferenceNodeDatabasePath names the state database in the evidence
	// sources, so an operator can see which account was consulted.
	InferenceNodeDatabasePath string
	// DockerProbeTimeoutSeconds bounds the Docker socket dial.
	DockerProbeTimeoutSeconds float64
	// Getenv resolves the environment the Docker socket path is looked up
	// in; nil means os.Getenv.
	Getenv func(string) string
	// OwnUID is this service account's uid for ownership attribution; nil
	// means the real os.Geteuid(). The composition root never sets it — the
	// service account's uid IS the runtime's — but the fixture-backed tests
	// set it to the uid their /proc fixtures write, so "own process" means
	// the same thing on every machine the suite runs on, not only on hosts
	// whose test account happens to carry that uid.
	OwnUID *int
}

// stateStore is the local-state surface process attribution consults.
type stateStore interface {
	// ListTrackedInferenceServiceContainerIDs returns every container id
	// this node's local state believes exists, across all replicas.
	ListTrackedInferenceServiceContainerIDs(ctx context.Context) ([]string, error)
	// LoadInferenceNodeID returns this node's identity, empty when it has
	// not been assigned yet.
	LoadInferenceNodeID(ctx context.Context) (string, error)
}

// processInspector is the per-provider process-observation capability:
// a hardware provider implements it beside the base provider
// interface, or omits it and the scan says so instead of reporting silence
// as an empty list.
type processInspector interface {
	// InspectDeviceProcesses lists the processes holding this provider's
	// devices right now, with what could not be asked in the scan's notes.
	// The probe result is the one this round produced.
	InspectDeviceProcesses(ctx context.Context, detection hardware.ProviderDetection) (ComputeDeviceProcessScan, error)
}

// containerRuntimeClient is the Docker Engine API surface this service uses:
// what the runtime knows about one container, stopping one container, and
// releasing the connection. The real client (containers.EngineClient)
// satisfies it structurally.
type containerRuntimeClient interface {
	InspectContainer(ctx context.Context, containerID string) (containers.ContainerInspection, error)
	StopContainer(ctx context.Context, containerID string, timeoutSeconds float64) error
	Close()
}

// service is the observation and termination surface one command drives:
// opened for the command, closed after it, with the container
// runtime held for the lifetime of the service rather than per call — an
// inspection that finds a process in a container must be able to stop that
// container with the same connection it used to ask who owns it.
type service interface {
	// Inspect answers who holds each device right now, with the evidence
	// behind every verdict; an empty computeDeviceID means every device.
	Inspect(ctx context.Context, computeDeviceID string) (*computeDeviceProcessInspection, error)
	// Terminate stops one device-holding process and re-observes the device
	// it was holding. The returned error is only context cancellation.
	Terminate(ctx context.Context, request terminationRequest) (*computeDeviceProcessTerminationReport, error)
	// Close releases the container-runtime client.
	Close() error
}

// terminationRequest is one stop request as the transport decodes it, with
// the grace periods already resolved from the contract message's defaults.
type terminationRequest struct {
	ProcessID        int
	Force            bool
	Reason           string
	TermGraceSeconds float64
	KillGraceSeconds float64
}

// ServiceDependencies is what one service instance is opened from. Providers
// must return fresh instances per call: the cost is one NVML init, and a cached
// answer would let the UI offer to kill a process that is already gone.
type ServiceDependencies struct {
	Settings  Settings
	State     stateStore
	Providers func() []hardware.Provider
	// ProcRoot overrides the /proc tree for tests; empty means the real one.
	ProcRoot string
	Log      *slog.Logger
}

// computeDeviceProcessService observes and stops the processes holding this
// inference node's compute devices.
type computeDeviceProcessService struct {
	deps             ServiceDependencies
	log              *slog.Logger
	dockerClient     containerRuntimeClient
	dockerSocketPath string
}

// newComputeDeviceProcessService creates the service without touching
// anything; Open connects it.
func newComputeDeviceProcessService(deps ServiceDependencies) *computeDeviceProcessService {
	log := deps.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &computeDeviceProcessService{deps: deps, log: log}
}

// Open resolves the Docker socket and opens the container-runtime client:
// no socket found is not an error —
// the evidence sources say no container was checked against its labels.
func (s *computeDeviceProcessService) Open() error {
	getenv := s.deps.Settings.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	socketPath := containers.ResolveSocket(getenv)
	if socketPath == "" {
		s.dockerSocketPath = ""
		s.dockerClient = nil
		return nil
	}
	timeout := time.Duration(s.deps.Settings.DockerProbeTimeoutSeconds * float64(time.Second))
	client, err := containers.Dial(socketPath, timeout)
	if err != nil {
		return fmt.Errorf("could not open the Docker Engine API client at %s: %w", socketPath, err)
	}
	s.dockerSocketPath = socketPath
	s.dockerClient = client
	return nil
}

// Close releases the container-runtime client.
func (s *computeDeviceProcessService) Close() error {
	if s.dockerClient != nil {
		s.dockerClient.Close()
	}
	return nil
}

// Inspect answers who holds each device right now, with the evidence behind
// every verdict. Providers are probed afresh on every call.
func (s *computeDeviceProcessService) Inspect(ctx context.Context, computeDeviceID string) (*computeDeviceProcessInspection, error) {
	trackedIDs, err := s.deps.State.ListTrackedInferenceServiceContainerIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list the tracked inference service container ids: %w", err)
	}
	trackedContainerIDs := map[string]bool{}
	for _, containerID := range trackedIDs {
		trackedContainerIDs[containerID] = true
	}
	inferenceNodeID, err := s.deps.State.LoadInferenceNodeID(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not load the inference node id: %w", err)
	}

	providers := s.deps.Providers()
	defer closeProviders(ctx, s.log, providers)
	scan, err := scanDeviceProcesses(ctx, s.log, providers)
	if err != nil {
		return nil, err
	}

	var ownInferenceNodeID *string
	if inferenceNodeID != "" {
		ownInferenceNodeID = &inferenceNodeID
	}
	inspection := inspectComputeDeviceProcesses(ctx, scan, inspectionOptions{
		ProcRoot:            s.procRoot(),
		TrackedContainerIDs: trackedContainerIDs,
		OwnUID:              s.deps.Settings.OwnUID,
		OwnInferenceNodeID:  ownInferenceNodeID,
		ContainerOwner:      s.containerOwnerLookup(),
		EvidenceSources:     s.evidenceSources(inferenceNodeID, len(trackedIDs)),
	})

	if computeDeviceID == "" {
		return inspection, nil
	}
	filtered := []computeDeviceProcess{}
	for _, process := range inspection.Processes {
		if process.ComputeDeviceID == computeDeviceID {
			filtered = append(filtered, process)
		}
	}
	return &computeDeviceProcessInspection{
		ObservedAt:      inspection.ObservedAt,
		Processes:       filtered,
		SourceNotes:     inspection.SourceNotes,
		EvidenceSources: inspection.EvidenceSources,
	}, nil
}

// Terminate stops one device-holding process and re-observes the device it
// was holding. The process must appear in a fresh observation, and the
// second observation after the attempt is not decoration: the operator's
// question is whether the GPU is free, which a signal delivery does not
// answer.
func (s *computeDeviceProcessService) Terminate(ctx context.Context, request terminationRequest) (*computeDeviceProcessTerminationReport, error) {
	reason := request.Reason
	if reason == "" {
		reason = "none given"
	}
	// The reason is operator-supplied text, and the node log is copied
	// into error-report packages: it is redacted here at the service seam
	// (the transport layer redacts its own copy; this one once landed a
	// bearer token in the log verbatim because the raw text was passed
	// through).
	s.log.Info("Stopping compute-device process",
		"pid", request.ProcessID, "force", request.Force,
		"reason", redaction.RedactSensitiveText(reason, redaction.DefaultTextLimit))

	inspection, err := s.Inspect(ctx, "")
	if err != nil {
		return nil, err
	}
	matches := []computeDeviceProcess{}
	for _, process := range inspection.Processes {
		if process.ProcessID == request.ProcessID {
			matches = append(matches, process)
		}
	}
	if len(matches) > 0 {
		devices := map[string]bool{}
		for _, process := range matches {
			devices[process.ComputeDeviceID] = true
		}
		names := make([]string, 0, len(devices))
		for device := range devices {
			names = append(names, device)
		}
		sort.Strings(names)
		s.log.Info("pid holds", "pid", request.ProcessID, "devices", strings.Join(names, ", "))
	}
	if len(matches) == 0 {
		return &computeDeviceProcessTerminationReport{
			Result: computeDeviceProcessTerminationResult{
				ProcessID: request.ProcessID,
				Outcome:   outcomeRefused,
				Mechanism: mechanismNone,
				Message:   fmt.Sprintf(notADeviceOccupant, request.ProcessID),
			},
		}, nil
	}

	// One pid can hold several GPUs. The stop is one action either way, so
	// the row that permits it decides and the rows that object are reported
	// rather than dropped.
	target := chooseTerminationTarget(matches)
	result, err := terminateComputeProcess(ctx, target, terminationOptions{
		Force:            request.Force,
		TermGraceSeconds: request.TermGraceSeconds,
		KillGraceSeconds: request.KillGraceSeconds,
		ProcRoot:         s.procRoot(),
		ContainerClient:  s.dockerClient,
	})
	if err != nil {
		return nil, err
	}
	var deviceAfter *computeDeviceProcessInspection
	if result.Outcome != outcomeRefused {
		deviceAfter, err = s.Inspect(ctx, target.ComputeDeviceID)
		if err != nil {
			return nil, err
		}
	}
	return &computeDeviceProcessTerminationReport{Result: result, DeviceAfter: deviceAfter}, nil
}

func (s *computeDeviceProcessService) procRoot() string {
	if s.deps.ProcRoot == "" {
		return defaultProcRoot
	}
	return s.deps.ProcRoot
}

// containerOwnerLookup asks the runtime what it knows about one container
// id. A container the
// runtime does not know is a real answer, not a failure: it means a process
// outlived its container, which is one of the things an operator is looking
// for.
func (s *computeDeviceProcessService) containerOwnerLookup() containerOwnerLookup {
	if s.dockerClient == nil {
		return nil
	}
	return func(ctx context.Context, containerID string) (*containerOwnership, error) {
		inspected, err := s.dockerClient.InspectContainer(ctx, containerID)
		if err != nil {
			var notFound *containers.DockerNotFoundError
			if errors.As(err, &notFound) {
				return nil, nil
			}
			return nil, err
		}
		labels := inspected.Labels
		return &containerOwnership{
			ContainerID:               containerID,
			ContainerName:             nilIfEmpty(inspected.ContainerName),
			State:                     nilIfEmpty(inspected.StateWord),
			OwningInferenceNodeID:     nilIfEmpty(labels[containers.LabelInferenceNodeID]),
			InferenceServiceID:        nilIfEmpty(labels[containers.LabelInferenceServiceID]),
			InferenceServiceReplicaID: nilIfEmpty(labels[containers.LabelInferenceServiceReplicaID]),
		}, nil
	}
}

// evidenceSources says where each verdict was read from, printed beside the
// verdicts. Ownership is
// decided from this node's local state and from container labels, both of
// which depend on configuration read from the environment; saying so here is
// what stops a differently-configured reading from looking as authoritative
// as the real one.
func (s *computeDeviceProcessService) evidenceSources(inferenceNodeID string, trackedContainerCount int) []string {
	containerRuntimeNote := "container runtime: no Docker socket found, so no container was checked against its labels"
	if s.dockerSocketPath != "" {
		containerRuntimeNote = fmt.Sprintf("container runtime %s", s.dockerSocketPath)
	}
	inferenceNodeNote := "inference node id: not assigned yet, so container labels could not be matched to this node"
	if inferenceNodeID != "" {
		inferenceNodeNote = fmt.Sprintf("inference node id %s", inferenceNodeID)
	}
	return []string{
		fmt.Sprintf("state database %s (%d tracked container record(s))",
			s.deps.Settings.InferenceNodeDatabasePath, trackedContainerCount),
		containerRuntimeNote,
		inferenceNodeNote,
	}
}

// chooseTerminationTarget picks the row that permits the stop, if any row
// does. A pid holding
// several GPUs produces one row per device, and those rows can disagree
// about whether the stop is allowed — a process can be supervised on one
// device and orphaned on another. The permissive row is the one that
// describes the same process honestly; the blocking rows are still reported
// to the caller rather than dropped.
func chooseTerminationTarget(matches []computeDeviceProcess) computeDeviceProcess {
	for _, process := range matches {
		if process.TerminationBlocker == nil {
			return process
		}
	}
	return matches[0]
}

// scanDeviceProcesses probes every provider and aggregates what the
// available ones report about who holds their devices: providers without the
// capability and providers whose query failed both produce a note rather
// than silence, because an operator deciding "nobody is using this GPU"
// from a short list needs to know which providers were asked and which
// refused to answer. A round in which no provider is available is an error,
// because the empty answer would mean nothing.
func scanDeviceProcesses(
	ctx context.Context,
	logger *slog.Logger,
	providers []hardware.Provider,
) (ComputeDeviceProcessScan, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var processes []ComputeDeviceProcessObservation
	var notes []string
	usableProviders := 0
	for _, provider := range providers {
		detection := probeProvider(ctx, provider)
		if !detection.Usable() {
			// No hardware and a chain that never completed are information;
			// hardware present but unusable is a warning the operator can
			// act on (the capability reasons say how).
			level := slog.LevelInfo
			if detection.Overall == hardware.DetectionStatusHardwarePresentButUnusable {
				level = slog.LevelWarn
			}
			logger.Log(ctx, level, "Hardware provider is not active",
				"provider", provider.ProviderName(), "detection", string(detection.Overall),
				"detail", hardware.DetectionHeadline(detection))
			continue
		}
		usableProviders++
		inspector, implements := provider.(processInspector)
		if !implements {
			notes = append(notes, fmt.Sprintf(
				"%s cannot attribute processes to this node's GPUs; they were not sampled",
				provider.ProviderName()))
			continue
		}
		scan, err := inspector.InspectDeviceProcesses(ctx, detection)
		if err != nil {
			notes = append(notes, fmt.Sprintf(
				"%s process inspection failed: %v", provider.ProviderName(), err))
			continue
		}
		processes = append(processes, scan.Processes...)
		notes = append(notes, scan.SourceNotes...)
	}
	if usableProviders == 0 {
		return ComputeDeviceProcessScan{}, errors.New(
			"this node's GPUs are not usable right now, so no process list can be honest; " +
				"each provider's probe reason is in the node's log")
	}
	return ComputeDeviceProcessScan{
		Processes:   processes,
		SourceNotes: dedupeStrings(notes),
	}, nil
}

// probeProvider runs one provider's detection inside the operation timeout:
// a timeout or a crash is one
// provider's failed detection, never the node's. The timeout shape is the
// registry's own — a detection that never completed is the unspecified
// verdict with every capability not_checked naming the blocker — so this
// seam and the registry's loop can never describe the same timeout two
// ways.
func probeProvider(ctx context.Context, provider hardware.Provider) hardware.ProviderDetection {
	probeContext, cancel := context.WithTimeout(ctx, providerOperationTimeout)
	defer cancel()
	finished := make(chan hardware.ProviderDetection, 1)
	go func() { finished <- provider.Probe(probeContext) }()
	select {
	case detection := <-finished:
		return detection
	case <-probeContext.Done():
		if probeContext.Err() == context.DeadlineExceeded {
			return hardware.TimedOutDetection(provider.ProviderName(), fmt.Sprintf(
				"exceeded %.0f seconds", providerOperationTimeout.Seconds()))
		}
		return hardware.TimedOutDetection(provider.ProviderName(), probeContext.Err().Error())
	}
}

// closeProviders closes every provider after one round, logging each
// complete failure reason, because a provider left
// holding an NVML handle is an operator-visible leak.
func closeProviders(ctx context.Context, logger *slog.Logger, providers []hardware.Provider) {
	for _, provider := range providers {
		if err := provider.Close(ctx); err != nil {
			logger.WarnContext(ctx, "could not close the hardware provider",
				"provider", provider.ProviderName(), "error", err.Error())
		}
	}
}

func nilIfEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
