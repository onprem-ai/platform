package managementstream

import (
	"slices"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// The builder's tests pin BuildNodeCapabilities's branches one by one, so
// the registration cannot disagree with what the builder decides.

func availableProbeResult() *containers.ProbeResult {
	return &containers.ProbeResult{
		ExecutionClass:      containers.ExecutionClassContainer,
		NodeStatus:          containers.NodeStatusAvailable,
		Retryable:           true,
		DockerAPIVersion:    "1.44",
		DockerServerVersion: "25.0.3",
	}
}

// A probe that reached the container class declares it, with the runtime
// and the daemon's own server version.
func TestBuildNodeCapabilitiesAvailableProbeDeclaresContainerClass(t *testing.T) {
	capabilities := BuildNodeCapabilities("node-1", availableProbeResult(), "auto", nil, nil)
	if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_CONTAINER {
		t.Fatalf("execution class = %v, want container", capabilities.GetExecutionClass())
	}
	if capabilities.GetContainerRuntime() != "docker" {
		t.Fatalf("container runtime = %q, want docker", capabilities.GetContainerRuntime())
	}
	if capabilities.GetContainerRuntimeVersion() != "25.0.3" {
		t.Fatalf("container runtime version = %q, want the probe's docker server version", capabilities.GetContainerRuntimeVersion())
	}
	if capabilities.GetContainerRuntimeError() != nil {
		t.Fatalf("container runtime error = %v, want none for a probe that passed", capabilities.GetContainerRuntimeError())
	}
	if versions := capabilities.GetSupportedDeploymentPlanFormatVersions(); !slices.Equal(versions, deploymentplans.SupportedFormatVersions) ||
		!slices.Contains(versions, deploymentplans.FormatVersion) {
		t.Fatalf("deployment plan format versions = %v, want %v", versions, deploymentplans.SupportedFormatVersions)
	}
}

// A probe that genuinely failed reports direct-process with the probe's own
// reason, retryable verdict, and context.
func TestBuildNodeCapabilitiesFailedProbeDeclaresDirectProcessAndReportsWhy(t *testing.T) {
	failedProbe := &containers.ProbeResult{
		ExecutionClass:   containers.ExecutionClassDirectProcess,
		NodeStatus:       containers.NodeStatusMisconfigured,
		ReasonCode:       "docker-daemon-not-running",
		Message:          "ConnectionRefusedError: [Errno 61] Connection refused",
		Retryable:        true,
		DockerAPIVersion: "1.44",
		Trace: []containers.CheckResult{
			{Name: "host-platform-supports-containers", Status: containers.CheckStatusPassed, Message: "ok"},
			{Name: "docker-daemon-reachable", Status: containers.CheckStatusFailed,
				Message: "ConnectionRefusedError: [Errno 61] Connection refused"},
		},
	}
	capabilities := BuildNodeCapabilities("node-1", failedProbe, "auto", nil, nil)
	if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_DIRECT_PROCESS {
		t.Fatalf("execution class = %v, want direct-process", capabilities.GetExecutionClass())
	}
	probeError := capabilities.GetContainerRuntimeError()
	if probeError == nil {
		t.Fatal("container runtime error = nil, want the probe's own reason")
	}
	if probeError.GetCode() != "docker-daemon-not-running" {
		t.Fatalf("container runtime error code = %q, want the probe's reason code", probeError.GetCode())
	}
	if probeError.GetMessage() != "ConnectionRefusedError: [Errno 61] Connection refused" {
		t.Fatalf("container runtime error message = %q, want the probe's own message", probeError.GetMessage())
	}
	if !probeError.GetRetryable() {
		t.Fatal("container runtime error retryable = false, want the probe's own retryable verdict")
	}
	// The context is the only place an operator sees which Docker API
	// version was probed and how many of the ordered checks actually failed;
	// unasserted, a change that stopped populating it would go unnoticed.
	if probeError.GetContext()["docker_api_version"] != "1.44" {
		t.Fatalf("docker_api_version context = %q, want 1.44", probeError.GetContext()["docker_api_version"])
	}
	if probeError.GetContext()["checks_failed"] != "1" {
		t.Fatalf("checks_failed context = %q, want the one failed check counted", probeError.GetContext()["checks_failed"])
	}
	// The evidence is the transparency record the panel's runtime dialog
	// renders: every check that ran, in order, its name on the probe side
	// and its message on the output or error side by verdict.
	evidence := capabilities.GetContainerRuntimeProbeEvidence()
	if len(evidence) != 2 {
		t.Fatalf("probe evidence entries = %d, want the trace's two checks", len(evidence))
	}
	if evidence[0].GetProbe() != "host-platform-supports-containers" || evidence[0].GetOutput() != "ok" || evidence[0].GetError() != "" {
		t.Fatalf("the passing check's evidence = %+v, want its name and output", evidence[0])
	}
	if evidence[1].GetProbe() != "docker-daemon-reachable" || evidence[1].GetError() != "ConnectionRefusedError: [Errno 61] Connection refused" || evidence[1].GetOutput() != "" {
		t.Fatalf("the failed check's evidence = %+v, want its name and error", evidence[1])
	}
}

// A nil probe reports direct-process without claiming a reason beyond the
// probe-did-not-run fact.
func TestBuildNodeCapabilitiesMissingProbeReportsDirectProcessWithoutClaimingAReason(t *testing.T) {
	capabilities := BuildNodeCapabilities("node-1", nil, "auto", nil, nil)
	if capabilities.GetHostname() != "node-1" {
		t.Fatalf("hostname = %q, want the display name", capabilities.GetHostname())
	}
	if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_DIRECT_PROCESS {
		t.Fatalf("execution class = %v, want direct-process", capabilities.GetExecutionClass())
	}
	probeError := capabilities.GetContainerRuntimeError()
	if probeError == nil {
		t.Fatal("container runtime error = nil, want the probe-did-not-run reason")
	}
	if probeError.GetCode() != "docker-probe-failed" {
		t.Fatalf("container runtime error code = %q, want docker-probe-failed", probeError.GetCode())
	}
	if probeError.GetMessage() != "The container-runtime probe did not run before registration" {
		t.Fatalf("container runtime error message = %q, want the nil-probe wording", probeError.GetMessage())
	}
	if !probeError.GetRetryable() {
		t.Fatal("container runtime error retryable = false, want true")
	}
}

// Pinning direct-process forces direct-process even when the probe found
// the host could run containers: a deliberate operator choice, reported
// without a fabricated container_runtime_error.
func TestBuildNodeCapabilitiesPinningDirectProcessForcesDirectProcessEvenWhenContainerIsAvailable(t *testing.T) {
	capabilities := BuildNodeCapabilities("node-1", availableProbeResult(), "direct-process", nil, nil)
	if capabilities.GetExecutionClass() != platformv1.ExecutionClass_EXECUTION_CLASS_DIRECT_PROCESS {
		t.Fatalf("execution class = %v, want the pinned direct-process class", capabilities.GetExecutionClass())
	}
	if capabilities.GetContainerRuntime() != "" {
		t.Fatalf("container runtime = %q, want none for a direct-process pin", capabilities.GetContainerRuntime())
	}
	if capabilities.GetContainerRuntimeError() != nil {
		t.Fatalf("container runtime error = %v, want none fabricated for a deliberate operator choice", capabilities.GetContainerRuntimeError())
	}
	// A deployment plan is containers: a direct-process node runs none.
	if versions := capabilities.GetSupportedDeploymentPlanFormatVersions(); len(versions) != 0 {
		t.Fatalf("deployment plan format versions = %v, want none on a direct-process node", versions)
	}
}

// The provider detections ride NodeHello additively: every detection the
// registry produced, converted to the contract's shape, with the four-state
// capability statuses the panel renders.
func TestBuildNodeCapabilitiesCarriesTheProviderDetections(t *testing.T) {
	detections := []hardware.ProviderDetection{
		{
			ProviderName: "nvidia",
			Overall:      hardware.DetectionStatusFullyCapable,
			Devices:      []hardware.DetectedHardware{{DeviceIdentifier: "GPU-a", Vendor: "nvidia", Usability: hardware.UsabilityUsable}},
			Capabilities: []hardware.ProviderCapability{
				{Name: hardware.CapabilityInferenceDirectProcess, Status: hardware.CapabilityStatusAvailable},
				{Name: hardware.CapabilityInferenceContainer, Status: hardware.CapabilityStatusUnavailable,
					Reason: "the NVIDIA driver works but containers cannot use the GPU"},
			},
		},
		{
			ProviderName: "apple-metal",
			Overall:      hardware.DetectionStatusNotPresent,
			Capabilities: []hardware.ProviderCapability{
				{Name: hardware.CapabilityInferenceContainer, Status: hardware.CapabilityStatusNotApplicable,
					Reason: "not applicable: macOS executes containers inside a Linux virtual machine"},
			},
		},
	}
	capabilities := BuildNodeCapabilities("node-1", availableProbeResult(), "auto", detections, nil)
	if len(capabilities.GetProviderDetections()) != 2 {
		t.Fatalf("provider detections = %d, want both providers", len(capabilities.GetProviderDetections()))
	}
	first := capabilities.GetProviderDetections()[0]
	if first.GetProviderName() != "nvidia" ||
		first.GetOverall() != platformv1.DetectionStatus_DETECTION_STATUS_FULLY_CAPABLE ||
		len(first.GetDevices()) != 1 || len(first.GetCapabilities()) != 2 {
		t.Fatalf("the first detection is wrong: %s", first.String())
	}
	if first.GetCapabilities()[1].GetStatus() != platformv1.CapabilityStatus_CAPABILITY_UNAVAILABLE ||
		first.GetCapabilities()[1].GetReason() != "the NVIDIA driver works but containers cannot use the GPU" {
		t.Fatalf("the unavailable capability must carry its reason: %s", first.String())
	}
	second := capabilities.GetProviderDetections()[1]
	if second.GetCapabilities()[0].GetStatus() != platformv1.CapabilityStatus_CAPABILITY_NOT_APPLICABLE {
		t.Fatalf("the not-applicable status must survive the wire: %s", second.String())
	}
}

// The engine presence detections ride NodeHello beside the provider
// detections: every checked engine in the caller's order, detected with its
// version or not detected with the adapter's own reason — the panel's
// engine report is the node's own answer, never a re-derivation.
func TestBuildNodeCapabilitiesCarriesTheEngineDetections(t *testing.T) {
	engineDetections := []engines.EngineDetection{
		{
			EngineName: "INFERENCE_ENGINE_MLX_LM",
			Status:     engines.EngineDetectionStatusDetected,
			Version:    "0.22.0",
		},
		{
			EngineName: "INFERENCE_ENGINE_LLAMA_SERVER",
			Status:     engines.EngineDetectionStatusNotDetected,
			Reason:     "could not find the llama-server engine: the llama-server command is not on PATH",
		},
		{
			EngineName: "INFERENCE_ENGINE_OLLAMA",
			Status:     engines.EngineDetectionStatusUnspecified,
			Reason:     "the engine presence check did not complete (exceeded 5 seconds)",
		},
	}
	capabilities := BuildNodeCapabilities("node-1", availableProbeResult(), "auto", nil, engineDetections)
	reported := capabilities.GetInferenceEngineDetections()
	if len(reported) != 3 {
		t.Fatalf("engine detections = %d, want every checked engine", len(reported))
	}
	if reported[0].GetEngineName() != "INFERENCE_ENGINE_MLX_LM" ||
		reported[0].GetStatus() != platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_DETECTED ||
		reported[0].GetVersion() != "0.22.0" || reported[0].GetReason() != "" {
		t.Fatalf("the detected engine's row is wrong: %s", reported[0].String())
	}
	if reported[1].GetStatus() != platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_NOT_DETECTED ||
		reported[1].GetVersion() != "" ||
		reported[1].GetReason() != "could not find the llama-server engine: the llama-server command is not on PATH" {
		t.Fatalf("the not-detected engine's row is wrong: %s", reported[1].String())
	}
	if reported[2].GetStatus() != platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_UNSPECIFIED {
		t.Fatalf("the wedged check's verdict must stay unspecified, never an absence: %s", reported[2].String())
	}
}
