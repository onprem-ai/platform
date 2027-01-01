// The inference-service-replica domain: the validated spec, the state
// machine, the reason codes, and the records the node persists. The spec
// validation rules are the domain model for both execution classes, pinned
// by tests: a deployment plan for container execution, and the node's own
// direct-process path.

package reconciliation

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"google.golang.org/protobuf/proto"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Resource kind and reason codes, verbatim.
const (
	replicaResourceKind = "RESOURCE_KIND_INFERENCE_SERVICE_REPLICA"

	specInvalidCode               = "inference-service-replica-spec-invalid"
	gpuModeNotSupportedCode       = "inference-service-replica-gpu-mode-not-supported"
	secretSourceNotSupportedCode  = "inference-service-replica-secret-source-not-supported"
	gpuDrainPolicyMissingCode     = "inference-service-replica-gpu-drain-policy-missing"
	directProcessNotSupportedCode = "inference-service-replica-direct-process-execution-not-supported"
	modelWeightNotDesiredCode     = "inference-service-replica-model-weight-not-desired"
	engineNotSupportedCode        = "inference-service-replica-engine-not-supported"
	// The direct-process workload's own failures: the engine process could
	// not be launched, exited (during the health wait or after READY), or
	// could not be stopped.
	engineLaunchFailedCode = "inference-service-replica-engine-launch-failed"
	engineExitedCode       = "inference-service-replica-engine-exited"
	engineStopFailedCode   = "inference-service-replica-engine-stop-failed"
	// The engine declared its own failure in its log: a log-phase marker
	// whose phase is FAILED matched a line of the workload's output while
	// the replica was still starting. Retryable — the operator fixes what
	// the matched line names and deploys again.
	engineLogDeclaredFailureCode = "inference-service-replica-engine-log-declared-failure"
	// The engine ran out of GPU memory while the replica was starting: the
	// engine's own log names it (the code's engine_log_lines in
	// contracts/error-codes/known-errors.yaml). A start failure
	// that would otherwise carry the container-exited or the
	// engine-log-declared-failure code carries this one instead, so the
	// operator sees "Not enough VRAM", not a generic crash. Retryable, as the
	// codes it refines: freeing memory on the GPU changes the outcome.
	gpuOutOfMemoryCode = "inference-service-replica-gpu-out-of-memory"
)

// directProcessNodeMessage is the complete reason a direct-process node
// refuses a container replica spec: the node runs direct-process
// execution — because the Docker probe did not reach the container class
// or because EXECUTION_CLASS=direct-process is pinned — so it has no
// container runtime and the service belongs on a container inference
// node.
const directProcessNodeMessage = "This inference node runs direct-process execution and has no container runtime, so it " +
	"cannot run inference service replicas; deploy this service to a container inference " +
	"node instead"

// Replica phase names, the complete state machine.
const (
	PhaseUnspecified         = "INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED"
	phasePending             = "INFERENCE_SERVICE_REPLICA_PHASE_PENDING"
	phaseDependenciesLoading = "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING"
	phaseDependenciesBlocked = "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED"
	phaseImagePulling        = "INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING"
	phaseWaitingForGPUs      = "INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS"
	phaseStoppingPredecessor = "INFERENCE_SERVICE_REPLICA_PHASE_STOPPING_PREDECESSOR"
	phaseDrainingVRAM        = "INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM"
	phaseContainerStarting   = "INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING"
	phaseModelLoading        = "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING"
	phaseModelStarting       = "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING"
	PhaseReady               = "INFERENCE_SERVICE_REPLICA_PHASE_READY"
	phaseStopping            = "INFERENCE_SERVICE_REPLICA_PHASE_STOPPING"
	phaseStopped             = "INFERENCE_SERVICE_REPLICA_PHASE_STOPPED"
	phaseFailed              = "INFERENCE_SERVICE_REPLICA_PHASE_FAILED"
)

var (
	safeComponentPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	safeContainerNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// specInvalidError is a spec the node refuses; Code is stable, Message is
// the complete reason.
type specInvalidError struct {
	Code    string
	Message string
}

func (e *specInvalidError) Error() string { return e.Message }

// directProcessExecution is the validated direct-process execution spec.
type directProcessExecution struct {
	// Engine is the contract enum name; the direct-process engines are
	// the native ones (llama-server, MLX-LM, oMLX, Ollama) — never the
	// container-path vLLM/SGLang.
	Engine      string
	Args        []string
	Environment map[string]string
	healthCheck *healthCheck
}

// containerExecution is the containers a held deployment plan describes,
// and the engine its marker names (runtime.engine; empty when it names
// none), which keys the engine's log-phase markers and phase time limits.
type containerExecution struct {
	Containers []ContainerSpec
	Engine     string
}

// healthCheck is the validated probe.
type healthCheck struct {
	Kind               string // "http" or "tcp"
	Path               string
	Port               uint32
	IntervalSeconds    float64
	TimeoutSeconds     float64
	StartPeriodSeconds float64
	// StartPeriodRetries is how many failed checks in a row a READY container
	// tolerates inside its start period; 0 means Retries applies there too.
	StartPeriodRetries uint32
	Retries            uint32
}

// ContainerSpec is one container of a held deployment plan, translated.
type ContainerSpec struct {
	Name         string
	ModelImageID string
	// Entrypoint replaces the image's own entrypoint; empty keeps it.
	Entrypoint []string
	// Command is the arguments to the entrypoint (Docker's Cmd).
	Command              []string
	Environment          map[string]string
	ModelWeightMounts    []ModelWeightMount
	ContainerFilesMounts []ContainerFilesMount
	EnvFileMounts        []EnvFileMount
	healthCheck          *healthCheck
	Liveness             *CrossServiceLiveness
	Ports                []containerPort
	Resources            *containerResources
	// SharedMemoryBytes is the plan's shm_size in bytes; zero when the plan sets
	// none, and then the node's own default applies.
	SharedMemoryBytes uint64
	// LockedMemoryLimitBytes is the plan's ulimits.memlock: how much memory
	// the container may lock, containers.UnlimitedLockedMemory for no limit.
	// Zero when the plan sets none, and then the container engine's default
	// applies.
	LockedMemoryLimitBytes int64
	// SeccompFilterPath is the file the plan's security_opt names as the
	// container's seccomp filter, as a path in the plan
	// ("container-files/..."); empty when the plan names none, and then the
	// container engine's default filter applies.
	SeccompFilterPath string
	// SeccompFilter is that file's content, set once the held plan is read
	// and the file is found to be a filter a replica may run under
	// (iouringseccomp): the engine's default with the io_uring system calls
	// allowed beside it.
	SeccompFilter   string
	LogPhaseMarkers []logPhaseMarker
}

// ModelWeightMount is one model-weight directory mounted into a container,
// with the container-side path and read-only flag.
type ModelWeightMount struct {
	ModelWeightDirectory string
	ContainerPath        string
	ReadOnly             bool
}

// ContainerFilesMount is the held plan's container-files directory bound
// into a container at one path, always read-only: the compose file's
// `./container-files:<path>:ro`.
type ContainerFilesMount struct {
	ContainerPath string
}

// EnvFileMount is one of the replica's mounted env files bound into a
// container, always read-only: the file the node wrote into the replica's
// env files directory, at the container path the operator chose.
type EnvFileMount struct {
	EnvFileNameAsRendered string
	ContainerPath         string
}

// CrossServiceLiveness is a declared coupling: this container must not outlive
// another container's health. The reconciler probes the target container's
// HTTP health endpoint on its own cadence, and sustained failure restarts the
// whole replica -- the unit the node restarts -- which is what breaks the VRAM
// deadlock the coupling exists for: both containers stop, all VRAM drains, and
// the start order (with the dependent container's own wait-for-health command)
// re-establishes the allocation order on the way up.
type CrossServiceLiveness struct {
	TargetContainer string
	Path            string
	Port            uint32
}

// GatewayPathPrefix is one passthrough API's path on the API gateway and the
// prefix the engine receives in its place.
type GatewayPathPrefix struct {
	PathPrefix         string
	UpstreamPathPrefix string
	// GatewayUpstream is the container and port this path's requests go to.
	GatewayUpstream GatewayUpstream
}

// GatewayUpstream is a port of one of the replica's containers that the API
// gateway connects to (the contract's GatewayUpstream).
type GatewayUpstream struct {
	Container string
	Port      uint32
}

// APIFamilyUpstream is the container and port that answer one API family the
// API gateway routes by the request's model (the contract's ApiProtocol name).
type APIFamilyUpstream struct {
	APIProtocol     string
	GatewayUpstream GatewayUpstream
}

// ReplicaSpec is a validated InferenceServiceReplicaSpec.
type ReplicaSpec struct {
	InferenceServiceID        string
	InferenceServiceReplicaID string
	RoutingModelID            string
	// GatewayPathPrefixes are the replica's passthrough API path prefixes on the API
	// gateway; passed to the gateway with its route, never parsed here.
	GatewayPathPrefixes []GatewayPathPrefix
	// APIFamilyUpstreams name the port of each API family routed by the
	// request's model; passed to the gateway with the route.
	APIFamilyUpstreams []APIFamilyUpstream
	// ByteStreamUpstreams are the ports the engine publishes its event
	// streams on, reached by the API gateway only by a byte stream.
	ByteStreamUpstreams    []GatewayUpstream
	ModelWeightDirectories []string
	GPU                    gpuRequest
	ExclusiveResourceGroup string
	GPUDrain               *gpuDrainPolicy
	RestartedAt            *time.Time
	// Exactly one of DeploymentPlan and DirectProcess is set by the spec. A
	// deployment plan's containers are read from the held plan once it is
	// on disk, and Containers carries them from then on.
	DirectProcess  *directProcessExecution
	Containers     *containerExecution
	DeploymentPlan *deploymentplans.Reference
	// ContainerFilesDirectory is the directory the containers' container
	// files mounts bind: the held plan's container-files, set with
	// Containers.
	ContainerFilesDirectory string
	// EnvFilesDirectory is the directory the replica's env files are
	// written to, which its env file mounts bind files of; set with
	// Containers.
	EnvFilesDirectory string
	SpecFingerprint   string
}

// containerPort is one port a container publishes, with its protocol and
// exposure.
type containerPort struct {
	containerPort uint32
	Protocol      string
	Exposure      string
}

// containerResources is a container's CPU and memory limits and
// reservations, and the GPUs its service's device request names.
type containerResources struct {
	CPULimitMillicores       uint32
	MemoryLimitBytes         uint64
	CPUReservationMillicores uint32
	MemoryReservationBytes   uint64
	// The GPU UUIDs the plan's device request names for this container, as
	// written; empty when the service requests none, and then it gets none.
	GPUUUIDs []string
}

// logPhaseMarker is one log-evidenced phase: the phase a matching log line
// proves the workload entered, the pattern that matches the line, and the
// stream the line must have arrived on — LogStreamUnspecified matches
// either stream.
type logPhaseMarker struct {
	Phase      string
	LogPattern string
	Stream     containers.LogStream
}

// gpuRequest is the validated GPU allocation request: the GPUs the replica
// holds whole.
type gpuRequest struct {
	GPUUUIDs []string
}

// gpuDrainPolicy is the validated drain policy.
type gpuDrainPolicy struct {
	MaximumUsedVRAMBytes uint64
	StableForSeconds     float64
	TimeoutSeconds       float64
	PollIntervalSeconds  float64
}

// specFingerprint returns the SHA-256 of the deterministic serialization.
func specFingerprint(spec *platformv1.InferenceServiceReplicaSpec) string {
	data, err := proto.Marshal(spec)
	if err != nil {
		// A Marshal failure on a decoded message is unreachable in practice;
		// an empty input still yields a stable (if useless) fingerprint.
		data = nil
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// replicaSpecFromProtobuf validates an untrusted spec, accepting both
// execution classes: a deployment plan reference and a direct-process spec.
func replicaSpecFromProtobuf(spec *platformv1.InferenceServiceReplicaSpec) (*ReplicaSpec, error) {
	replicaID := spec.GetInferenceServiceReplicaId()
	if replicaID == "" || spec.GetInferenceServiceId() == "" {
		return nil, invalid(replicaID, "inference_service_replica_id and inference_service_id are required")
	}

	// GPU mode: the field is reserved for MIG partitions, which are not
	// implemented; a replica holds its GPUs whole, so FULL gates nothing
	// and MIG is refused until it exists.
	if spec.GetGpu().GetMode() == platformv1.GpuMode_GPU_MODE_MIG {
		return nil, &specInvalidError{
			Code: gpuModeNotSupportedCode,
			Message: fmt.Sprintf("Inference service replica %q requests GPU_MODE_MIG; MIG partitions are "+
				"not supported yet. A replica holds its GPUs whole: leave the mode unset",
				replicaID),
		}
	}

	// The cached file sets the replica mounts: each is <provider>/<cache_key>.
	mounts := modelweights.ReplicaCachedFileSetMounts(spec)
	for _, directory := range mounts {
		if err := validateModelWeightDirectory(replicaID, directory); err != nil {
			return nil, err
		}
	}

	gpuUUIDs := spec.GetGpu().GetDeviceIds()
	var gpuDrain *gpuDrainPolicy
	if drain := spec.GetTransition().GetGpuDrain(); drain.GetTimeout() != nil {
		gpuDrain = &gpuDrainPolicy{
			MaximumUsedVRAMBytes: drain.GetMaximumUsedVramBytes(),
			StableForSeconds:     secondsFromDuration(drain.GetStableFor()),
			TimeoutSeconds:       secondsFromDuration(drain.GetTimeout()),
			PollIntervalSeconds:  secondsFromDuration(drain.GetPollInterval()),
		}
	}
	if len(gpuUUIDs) > 0 && gpuDrain == nil {
		return nil, &specInvalidError{
			Code: gpuDrainPolicyMissingCode,
			Message: fmt.Sprintf("Inference service replica %q allocates GPUs %v but its transition carries "+
				"no complete gpu_drain policy (the control plane fills one for every GPU replica)",
				replicaID, gpuUUIDs),
		}
	}

	// The execution branch.
	var directProcess *directProcessExecution
	var deploymentPlan *deploymentplans.Reference
	switch execution := spec.GetExecution().(type) {
	case *platformv1.InferenceServiceReplicaSpec_DirectProcess:
		var err error
		directProcess, err = directProcessFromProtobuf(replicaID, execution.DirectProcess)
		if err != nil {
			return nil, err
		}
		// A direct-process engine takes ONE model weight directory: its
		// launch is a single model path handed to the engine's own
		// command line, so a spec with a model plus an adapter directory
		// would launch an engine that sees only the model. The spec that
		// genuinely needs several directories beside one workload is a
		// deployment plan, whose mounts carry all of them.
		if len(mounts) > 1 {
			return nil, invalid(replicaID,
				fmt.Sprintf("direct_process execution accepts one model weight directory (this spec lists %d: %s); "+
					"an engine process is launched with a single model path. Use a deployment plan to serve "+
					"several model weight directories beside one workload",
					len(mounts), strings.Join(mounts, ", ")))
		}
	case *platformv1.InferenceServiceReplicaSpec_DeploymentPlan:
		reference, err := deploymentplans.ReferenceFromProtobuf(execution.DeploymentPlan)
		if err != nil {
			return nil, invalid(replicaID, err.Error())
		}
		if deploymentplans.IsJobFormat(reference.FormatVersion) {
			return nil, invalid(replicaID, fmt.Sprintf(
				"deployment plan %s is format version %d, the format of a job plan; a replica's plan is an earlier format",
				reference.Digest, reference.FormatVersion))
		}
		if !slices.ContainsFunc(reference.Files, func(file deploymentplans.File) bool {
			return file.RelativePath == planComposePath
		}) {
			return nil, invalid(replicaID, fmt.Sprintf(
				"deployment plan %s lists no %s, so it describes no containers", reference.Digest, planComposePath))
		}
		deploymentPlan = &reference
	default:
		return nil, invalid(replicaID, "a deployment_plan or direct_process execution spec is required")
	}

	result := &ReplicaSpec{
		InferenceServiceID:        spec.GetInferenceServiceId(),
		InferenceServiceReplicaID: replicaID,
		RoutingModelID:            spec.GetRoutingModelId(),
		GatewayPathPrefixes:       gatewayPathPrefixesFrom(spec.GetGatewayPathPrefixes()),
		APIFamilyUpstreams:        apiFamilyUpstreamsFrom(spec.GetApiFamilyUpstreams()),
		ByteStreamUpstreams:       gatewayUpstreamsFrom(spec.GetByteStreamUpstreams()),
		ModelWeightDirectories:    mounts,
		GPU:                       gpuRequest{GPUUUIDs: gpuUUIDs},
		ExclusiveResourceGroup:    spec.GetTransition().GetExclusiveResourceGroup(),
		GPUDrain:                  gpuDrain,
		DirectProcess:             directProcess,
		DeploymentPlan:            deploymentPlan,
		SpecFingerprint:           specFingerprint(spec),
	}
	if restarted := spec.GetRestartedAt(); restarted != nil {
		t := time.Unix(restarted.GetSeconds(), int64(restarted.GetNanos())).UTC()
		result.RestartedAt = &t
	}
	return result, nil
}

// directProcessFromProtobuf validates the direct-process execution spec.
//
// WHY THE ENGINE LIST LOOKS LIKE THIS: direct-process execution is the
// native path for hosts without GPU containers, chiefly macOS (Docker runs
// a Linux VM with no Apple-Metal passthrough there, so no GPU container can
// exist). vLLM and SGLang are Linux datacenter engines — nobody runs them
// as native macOS processes for serving — and are REFUSED here with that
// reason; they run through the container execution path (their model
// images) on Linux inference nodes. The accepted engines are exactly the
// ones registered in the engines package (llama-server, MLX-LM, oMLX,
// Ollama), so adding a native engine is one adapter plus one registration,
// and this validation follows it automatically.
func directProcessFromProtobuf(replicaID string, spec *platformv1.DirectProcessExecutionSpec) (*directProcessExecution, error) {
	engine := spec.GetEngine()
	switch engine {
	case platformv1.InferenceEngine_INFERENCE_ENGINE_VLLM,
		platformv1.InferenceEngine_INFERENCE_ENGINE_SGLANG:
		return nil, &specInvalidError{
			Code: engineNotSupportedCode,
			Message: fmt.Sprintf("Inference service replica %q requests inference engine %s. "+
				"That engine is a Linux datacenter engine and belongs in a model container on an "+
				"inference node with GPU containers; this inference node, which has no GPU "+
				"containers (typically a macOS machine), starts engines as plain node processes "+
				"and offers %v. Deploy this service to an inference node that runs model "+
				"containers, or choose one of the engines this node offers",
				replicaID, engine.String(), engines.RegisteredEngines()),
		}
	default:
		if !slices.Contains(engines.RegisteredEngines(), engine.String()) {
			return nil, &specInvalidError{
				Code: engineNotSupportedCode,
				Message: fmt.Sprintf("Inference service replica %q requests inference engine %s; "+
					"this node starts engines as plain node processes and offers %v. Choose one "+
					"of those engines, or deploy this service to an inference node that runs "+
					"model containers",
					replicaID, engine.String(), engines.RegisteredEngines()),
			}
		}
	}

	// Environment: plain values only (the same rule as containers).
	environment := map[string]string{}
	for _, variable := range spec.GetEnvironment() {
		if _, isSecret := variable.GetSource().(*platformv1.EnvironmentVariable_SecretId); isSecret {
			return nil, &specInvalidError{
				Code: secretSourceNotSupportedCode,
				Message: fmt.Sprintf("Inference service replica %q: environment variable %q references "+
					"secret %q; secret-backed environment variables are not supported yet, only plain values",
					replicaID, variable.GetName(), variable.GetSecretId()),
			}
		}
		environment[variable.GetName()] = variable.GetValue()
	}

	// The health check is required for direct-process replicas (the node has
	// no other way to know the engine is serving).
	var healthCheck *healthCheck
	if probe := spec.GetHealthCheck(); probe != nil {
		var err error
		healthCheck, err = healthCheckFromProtobuf(replicaID, "direct_process", probe, nil)
		if err != nil {
			return nil, err
		}
	} else {
		return nil, invalid(replicaID,
			"direct_process execution requires a health_check (the node has no other readiness signal)")
	}

	return &directProcessExecution{
		Engine:      engine.String(),
		Args:        spec.GetArgs(),
		Environment: environment,
		healthCheck: healthCheck,
	}, nil
}

// healthCheckFromProtobuf validates a health check. For containers, the
// port must be one of the declared ports; for direct-process, there are no
// declared ports (the node assigns one).
func healthCheckFromProtobuf(replicaID, context string, probe *platformv1.HealthCheckSpec, declaredPorts map[uint32]bool) (*healthCheck, error) {
	switch which := probe.GetProbe().(type) {
	case *platformv1.HealthCheckSpec_Http:
		port := which.Http.GetPort()
		if declaredPorts != nil && !declaredPorts[port] {
			return nil, invalid(replicaID,
				fmt.Sprintf("%s health check port %d is not one of its declared ports %v", context, port, sortedPorts(declaredPorts)))
		}
		return &healthCheck{
			Kind:               "http",
			Path:               which.Http.GetPath(),
			Port:               port,
			IntervalSeconds:    secondsFromDuration(probe.GetInterval()),
			TimeoutSeconds:     secondsFromDuration(probe.GetTimeout()),
			StartPeriodSeconds: secondsFromDuration(probe.GetStartPeriod()),
			Retries:            probe.GetRetries(),
		}, nil
	case *platformv1.HealthCheckSpec_Tcp:
		port := which.Tcp.GetPort()
		if declaredPorts != nil && !declaredPorts[port] {
			return nil, invalid(replicaID,
				fmt.Sprintf("%s health check port %d is not one of its declared ports %v", context, port, sortedPorts(declaredPorts)))
		}
		return &healthCheck{
			Kind:               "tcp",
			Port:               port,
			IntervalSeconds:    secondsFromDuration(probe.GetInterval()),
			TimeoutSeconds:     secondsFromDuration(probe.GetTimeout()),
			StartPeriodSeconds: secondsFromDuration(probe.GetStartPeriod()),
			Retries:            probe.GetRetries(),
		}, nil
	default:
		return nil, invalid(replicaID, fmt.Sprintf("%s health_check has no probe", context))
	}
}

// checkContainers holds for a replica's containers: the names are unique
// and every liveness coupling names a sibling.
func checkContainers(replicaID string, containers []ContainerSpec) error {
	// Duplicate container names.
	names := map[string]int{}
	for _, container := range containers {
		names[container.Name]++
	}
	var duplicates []string
	for name, count := range names {
		if count > 1 {
			duplicates = append(duplicates, name)
		}
	}
	if len(duplicates) > 0 {
		sort.Strings(duplicates)
		return invalid(replicaID, fmt.Sprintf("duplicate container name %v", duplicates))
	}
	// Liveness couplings must name a sibling container of the same replica:
	// the target's port is reachable inside the shared network namespace, and
	// a coupling to a missing container or to itself means nothing.
	nameSet := map[string]bool{}
	for _, container := range containers {
		nameSet[container.Name] = true
	}
	for _, container := range containers {
		if container.Liveness == nil {
			continue
		}
		target := container.Liveness.TargetContainer
		if target == container.Name {
			return invalid(replicaID,
				fmt.Sprintf("container %q declares a liveness coupling to itself; its own health is its healthcheck, not a coupling", container.Name))
		}
		if !nameSet[target] {
			return invalid(replicaID,
				fmt.Sprintf("container %q declares a liveness coupling to %q, which is not a container of this replica; the containers are %v",
					container.Name, target, containerNames(containers)))
		}
	}
	return nil
}

func containerNames(containers []ContainerSpec) []string {
	names := make([]string, 0, len(containers))
	for _, container := range containers {
		names = append(names, container.Name)
	}
	return names
}

func validateModelWeightDirectory(replicaID, directory string) error {
	components := strings.Split(directory, "/")
	if len(components) != 2 {
		return invalid(replicaID,
			fmt.Sprintf("model weight directory %q must be `<provider>/<model_weights_cache_key>`, two safe path components", directory))
	}
	for _, component := range components {
		if !safeComponentPattern.MatchString(component) {
			return invalid(replicaID,
				fmt.Sprintf("model weight directory %q must be `<provider>/<model_weights_cache_key>`, two safe path components", directory))
		}
	}
	return nil
}

func secondsFromDuration(duration interface {
	GetSeconds() int64
	GetNanos() int32
}) float64 {
	return float64(duration.GetSeconds()) + float64(duration.GetNanos())/1_000_000_000
}

func sortedPorts(ports map[uint32]bool) []uint32 {
	var result []uint32
	for port := range ports {
		result = append(result, port)
	}
	slices.Sort(result)
	return result
}

func invalid(replicaID, reason string) *specInvalidError {
	if replicaID == "" {
		replicaID = "<empty>"
	}
	return &specInvalidError{
		Code:    specInvalidCode,
		Message: fmt.Sprintf("Inference service replica %q: %s", replicaID, reason),
	}
}

// gatewayPathPrefixesFrom copies the spec's passthrough API path prefixes.
func gatewayPathPrefixesFrom(prefixes []*platformv1.GatewayPathPrefix) []GatewayPathPrefix {
	var result []GatewayPathPrefix
	for _, prefix := range prefixes {
		result = append(result, GatewayPathPrefix{
			PathPrefix:         prefix.GetPathPrefix(),
			UpstreamPathPrefix: prefix.GetUpstreamPathPrefix(),
			GatewayUpstream:    gatewayUpstreamFrom(prefix.GetGatewayUpstream()),
		})
	}
	return result
}

// apiFamilyUpstreamsFrom copies the spec's API family upstreams.
func apiFamilyUpstreamsFrom(upstreams []*platformv1.ApiFamilyUpstream) []APIFamilyUpstream {
	var result []APIFamilyUpstream
	for _, upstream := range upstreams {
		result = append(result, APIFamilyUpstream{
			APIProtocol:     upstream.GetApiProtocol().String(),
			GatewayUpstream: gatewayUpstreamFrom(upstream.GetGatewayUpstream()),
		})
	}
	return result
}

// gatewayUpstreamFrom copies one contract gateway upstream.
func gatewayUpstreamFrom(upstream *platformv1.GatewayUpstream) GatewayUpstream {
	return GatewayUpstream{Container: upstream.GetContainer(), Port: upstream.GetPort()}
}

// gatewayUpstreamsFrom copies the contract's gateway upstreams.
func gatewayUpstreamsFrom(upstreams []*platformv1.GatewayUpstream) []GatewayUpstream {
	var result []GatewayUpstream
	for _, upstream := range upstreams {
		result = append(result, gatewayUpstreamFrom(upstream))
	}
	return result
}

// HTTPUpstreams are the replica's ports for client requests: every proxy
// path's and every API family's, each once, in spec order.
func (spec *ReplicaSpec) HTTPUpstreams() []GatewayUpstream {
	var result []GatewayUpstream
	for _, prefix := range spec.GatewayPathPrefixes {
		if !slices.Contains(result, prefix.GatewayUpstream) {
			result = append(result, prefix.GatewayUpstream)
		}
	}
	for _, family := range spec.APIFamilyUpstreams {
		if !slices.Contains(result, family.GatewayUpstream) {
			result = append(result, family.GatewayUpstream)
		}
	}
	return result
}
