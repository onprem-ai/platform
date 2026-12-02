package managementstream

import (
	"slices"
	"strconv"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// BuildNodeCapabilities builds the capabilities reported in NodeHello:
// the execution class and container-runtime verdict over the Docker
// runtime probe, plus this
// node's full provider detections (the ProviderDetection messages of
// docs/architecture/hardware-detection.md), carried from the registry's own detection
// pass so the registration can never disagree with the hardware wiring
// that ran, plus the engine presence detections — one check per
// direct-process engine through the adapter's own Discover, so the
// registration's engine report and a replica launch read one probe.
//
// The pin and the probe are combined by containers.DeclaredExecutionClass,
// the one place that decides this, so `onprem-ai-node doctor` cannot disagree with what
// the node registers. Pinning direct-process is a deliberate operator
// choice, not a failure, so no container_runtime_error is fabricated for it.
func BuildNodeCapabilities(
	inferenceNodeDisplayName string,
	dockerRuntimeProbeResult *containers.ProbeResult,
	executionClassOverride string,
	providerDetections []hardware.ProviderDetection,
	engineDetections []engines.EngineDetection,
) *platformv1.NodeCapabilities {
	capabilities := &platformv1.NodeCapabilities{
		Hostname:       inferenceNodeDisplayName,
		ExecutionClass: platformv1.ExecutionClass_EXECUTION_CLASS_DIRECT_PROCESS,
	}
	for _, detection := range providerDetections {
		capabilities.ProviderDetections = append(capabilities.ProviderDetections, detection.ToProtobuf())
	}
	for _, detection := range engineDetections {
		capabilities.InferenceEngineDetections = append(
			capabilities.InferenceEngineDetections, detection.ToProtobuf())
	}
	if dockerRuntimeProbeResult == nil {
		capabilities.ContainerRuntimeError = &platformv1.ErrorDetail{
			Code:      containers.ReasonDockerProbeFailed,
			Message:   "The container-runtime probe did not run before registration",
			Retryable: true,
		}
		return capabilities
	}
	// Every path below this point ran the probe, so every path carries its
	// evidence: one entry per ordered check, what ran and what came back —
	// the same transparency record the engine detections ship, so the
	// panel's runtime dialog explains a refusal as concretely as the
	// engine dialogs do, without an operator logging into the node.
	capabilities.ContainerRuntimeProbeEvidence = probeEvidenceOf(dockerRuntimeProbeResult)
	if containers.DeclaredExecutionClass(dockerRuntimeProbeResult, executionClassOverride) ==
		containers.ExecutionClassContainer {
		capabilities.ExecutionClass = platformv1.ExecutionClass_EXECUTION_CLASS_CONTAINER
		capabilities.ContainerRuntime = "docker"
		capabilities.ContainerRuntimeVersion = dockerRuntimeProbeResult.DockerServerVersion
		// A deployment plan is containers, so only a container node runs one.
		capabilities.SupportedDeploymentPlanFormatVersions = slices.Clone(deploymentplans.SupportedFormatVersions)
		return capabilities
	}
	if dockerRuntimeProbeResult.ExecutionClass == containers.ExecutionClassContainer {
		// The probe found the host could run containers, but the operator pinned
		// direct-process. That is a deliberate choice, not a failure: report
		// direct-process (the default set above) without a container_runtime_error.
		return capabilities
	}
	reasonCode := dockerRuntimeProbeResult.ReasonCode
	if reasonCode == "" {
		reasonCode = containers.ReasonDockerProbeFailed
	}
	checksFailed := 0
	for _, check := range dockerRuntimeProbeResult.Trace {
		if check.Status == containers.CheckStatusFailed {
			checksFailed++
		}
	}
	capabilities.ContainerRuntimeError = &platformv1.ErrorDetail{
		Code:      reasonCode,
		Message:   dockerRuntimeProbeResult.Message,
		Retryable: dockerRuntimeProbeResult.Retryable,
		// The only place an operator sees which Docker API version was probed
		// and how many of the ordered checks actually failed.
		Context: map[string]string{
			"docker_api_version": dockerRuntimeProbeResult.DockerAPIVersion,
			"checks_failed":      strconv.Itoa(checksFailed),
		},
	}
	return capabilities
}

// probeEvidenceOf maps the probe's ordered trace to the contract's evidence
// entries: the check's name is what ran, and the check's message is what came
// back — on the output side when the check passed, on the error side when it
// failed, the same split the engine detections' evidence carries.
func probeEvidenceOf(result *containers.ProbeResult) []*platformv1.ProbeEvidence {
	evidence := make([]*platformv1.ProbeEvidence, 0, len(result.Trace))
	for _, check := range result.Trace {
		entry := &platformv1.ProbeEvidence{
			Probe: check.Name,
		}
		if check.Status == containers.CheckStatusFailed {
			entry.Error = check.Message
		} else {
			entry.Output = check.Message
		}
		evidence = append(evidence, entry)
	}
	return evidence
}
