package reconciliation

import (
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// One status observation exercising every field the §8.3 table maps, so
// the field-by-field test below can assert each mapping in isolation.
func fullStatusObservation() StatusObservation {
	started := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	return StatusObservation{
		InferenceServiceReplicaID: "replica-1",
		InferenceServiceID:        "svc-1",
		RoutingModelID:            "model-a",
		Phase:                     phaseModelLoading,
		ProgressPercent:           60,
		StatusMessage:             "Loading model",
		GPUAllocations: []gpuAllocationObservation{{
			GPUUUID:                           "GPU-88b4db3b-1a3d",
			VRAMUsedBytes:                     4 << 30,
			VRAMUsedByOtherProcessesBytes:     1 << 30,
			SMUtilizationPercent:              62.5,
			MemoryBandwidthUtilizationPercent: 40.25,
			EncoderUtilizationPercent:         3.5,
			DecoderUtilizationPercent:         1.25,
		}},
		PortAllocations: []portAllocationObservation{{
			ContainerPort: 80,
			HostPort:      32768,
			HostAddress:   "127.0.0.1",
			Protocol:      "TRANSPORT_PROTOCOL_TCP",
			Exposure:      "INGRESS_EXPOSURE_GATEWAY",
			ContainerName: "engine",
		}},
		Containers: []ContainerStatusObservation{{
			Name:          "engine",
			State:         ContainerStateRunning,
			Health:        ContainerHealthStarting,
			ExitCode:      0,
			RestartCount:  2,
			StartedAt:     &started,
			StatusMessage: "Docker state running",
			ModelImageID:  "registry.example/vllm-openai:v1",

			RuntimeContainerName: "onprem-ai-replica-replica-1-engine",
			RuntimeContainerID:   "4f3c2b1a0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a",
			RuntimeImageID:       "sha256:abcd",
			FinishedAt:           &started,
			OOMKilled:            true,
		}},
		Error: &replicaError{
			Code:      "inference-service-replica-gpu-in-use",
			Message:   "GPU GPU-88b4db3b-1a3d has 1024 bytes of its memory in use by a process this inference node did not start",
			Retryable: true,
			Context:   map[string]string{"inference_service_replica_id": "replica-1", "gpu_uuid": "GPU-88b4db3b-1a3d"},
		},
	}
}

func TestToProtobufErrorDetailMapsEveryField(t *testing.T) {
	detail := toProtobufErrorDetail(&replicaError{
		Code:      "some-code",
		Message:   "the complete sanitized reason",
		Retryable: false,
		Context:   map[string]string{"inference_service_replica_id": "replica-1", "gpu_uuid": "GPU-88b4db3b-1a3d"},
	})
	if detail.GetCode() != "some-code" {
		t.Fatalf("code = %q", detail.GetCode())
	}
	if detail.GetMessage() != "the complete sanitized reason" {
		t.Fatalf("message = %q", detail.GetMessage())
	}
	if detail.GetRetryable() {
		t.Fatal("retryable = true, want false")
	}
	if len(detail.GetContext()) != 2 || detail.GetContext()["gpu_uuid"] != "GPU-88b4db3b-1a3d" {
		t.Fatalf("context = %v, want both entries", detail.GetContext())
	}
	if toProtobufErrorDetail(nil) != nil {
		t.Fatal("a nil error must map to a nil detail")
	}
}

func TestToProtobufReplicaStatusMapsEveryField(t *testing.T) {
	message, err := ToProtobufReplicaStatus(fullStatusObservation())
	if err != nil {
		t.Fatalf("ToProtobufReplicaStatus() error = %v", err)
	}
	if message.GetInferenceServiceReplicaId() != "replica-1" {
		t.Fatalf("inference_service_replica_id = %q", message.GetInferenceServiceReplicaId())
	}
	if message.GetInferenceServiceId() != "svc-1" {
		t.Fatalf("inference_service_id = %q", message.GetInferenceServiceId())
	}
	if message.GetPhase() != platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING {
		t.Fatalf("phase = %v, want MODEL_LOADING (mapped by name)", message.GetPhase())
	}
	if message.GetProgressPercent() != 60 {
		t.Fatalf("progress_percent = %d", message.GetProgressPercent())
	}
	if message.GetStatusMessage() != "Loading model" {
		t.Fatalf("status_message = %q", message.GetStatusMessage())
	}

	// The GPU allocation carries exactly the fields the proto maps from
	// the observation — the spec's allocation, this replica's attributed
	// used VRAM, the per-GPU other-processes residual, and the attributed
	// utilization samples; pci_bus_id and the MIG fields stay unset.
	gpu := message.GetGpuAllocations()[0]
	if gpu.GetGpuUuid() != "GPU-88b4db3b-1a3d" {
		t.Fatalf("gpu_uuid = %q", gpu.GetGpuUuid())
	}
	if gpu.GetVramUsedBytes() != 4<<30 {
		t.Fatalf("vram_used_bytes = %d", gpu.GetVramUsedBytes())
	}
	if gpu.GetVramUsedByOtherProcessesBytes() != 1<<30 {
		t.Fatalf("vram_used_by_other_processes_bytes = %d", gpu.GetVramUsedByOtherProcessesBytes())
	}
	if gpu.GetSmUtilizationPercent() != 62.5 {
		t.Fatalf("sm_utilization_percent = %v", gpu.GetSmUtilizationPercent())
	}
	if gpu.GetMemoryBandwidthUtilizationPercent() != 40.25 {
		t.Fatalf("memory_bandwidth_utilization_percent = %v", gpu.GetMemoryBandwidthUtilizationPercent())
	}
	if gpu.GetEncoderUtilizationPercent() != 3.5 || gpu.GetDecoderUtilizationPercent() != 1.25 {
		t.Fatalf("encoder/decoder utilization = %v/%v", gpu.GetEncoderUtilizationPercent(), gpu.GetDecoderUtilizationPercent())
	}
	if gpu.GetPciBusId() != "" || gpu.GetMigDeviceUuid() != "" || gpu.GetMigProfile() != "" {
		t.Fatalf("pci/MIG fields must stay unset: %v", gpu)
	}

	port := message.GetPortAllocations()[0]
	if port.GetContainerPort() != 80 || port.GetHostPort() != 32768 {
		t.Fatalf("ports = %d/%d", port.GetContainerPort(), port.GetHostPort())
	}
	if port.GetHostAddress() != "127.0.0.1" {
		t.Fatalf("host_address = %q", port.GetHostAddress())
	}
	if port.GetProtocol() != platformv1.TransportProtocol_TRANSPORT_PROTOCOL_TCP {
		t.Fatalf("protocol = %v, want TCP (mapped by name)", port.GetProtocol())
	}
	if port.GetExposure() != platformv1.IngressExposure_INGRESS_EXPOSURE_GATEWAY {
		t.Fatalf("exposure = %v, want GATEWAY (mapped by name)", port.GetExposure())
	}
	// The port names its container: the join key onto containers[].name.
	if port.GetContainerName() != "engine" {
		t.Fatalf("container_name = %q, want the publishing container", port.GetContainerName())
	}

	container := message.GetContainers()[0]
	if container.GetName() != "engine" {
		t.Fatalf("name = %q", container.GetName())
	}
	if container.GetState() != platformv1.ContainerState_CONTAINER_STATE_RUNNING {
		t.Fatalf("state = %v, want RUNNING (mapped by name)", container.GetState())
	}
	if container.GetHealth() != platformv1.ContainerHealth_CONTAINER_HEALTH_STARTING {
		t.Fatalf("health = %v, want STARTING (mapped by name)", container.GetHealth())
	}
	if container.GetExitCode() != 0 {
		t.Fatalf("exit_code = %d", container.GetExitCode())
	}
	if container.GetRestartCount() != 2 {
		t.Fatalf("restart_count = %d", container.GetRestartCount())
	}
	if !container.GetStartedAt().AsTime().Equal(time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("started_at = %v", container.GetStartedAt())
	}
	if container.GetStatusMessage() != "Docker state running" {
		t.Fatalf("container status_message = %q", container.GetStatusMessage())
	}
	if container.GetModelImageId() != "registry.example/vllm-openai:v1" {
		t.Fatalf("model_image_id = %q", container.GetModelImageId())
	}
	if container.GetRuntimeContainerName() != "onprem-ai-replica-replica-1-engine" ||
		container.GetRuntimeContainerId() != "4f3c2b1a0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a" ||
		container.GetRuntimeImageId() != "sha256:abcd" {
		t.Fatalf("runtime identity = %q %q %q", container.GetRuntimeContainerName(),
			container.GetRuntimeContainerId(), container.GetRuntimeImageId())
	}
	if container.GetFinishedAt() == nil || !container.GetOomKilled() {
		t.Fatalf("finished_at = %v oom_killed = %v", container.GetFinishedAt(), container.GetOomKilled())
	}

	if message.GetError().GetCode() != "inference-service-replica-gpu-in-use" {
		t.Fatalf("error code = %q", message.GetError().GetCode())
	}
	if !message.GetError().GetRetryable() {
		t.Fatal("error retryable = false, want true")
	}
	if message.GetError().GetContext()["gpu_uuid"] != "GPU-88b4db3b-1a3d" {
		t.Fatalf("error context = %v", message.GetError().GetContext())
	}

	// The route is NOT set here: the management client copies the tunnel's
	// route status onto the built message.
	if message.GetInferenceGatewayRoute() != nil {
		t.Fatal("inference_gateway_route must stay unset")
	}
}

func TestToProtobufReplicaStatusMinimalStatus(t *testing.T) {
	message, err := ToProtobufReplicaStatus(StatusObservation{
		InferenceServiceReplicaID: "replica-1",
		Phase:                     PhaseReady,
	})
	if err != nil {
		t.Fatalf("ToProtobufReplicaStatus() error = %v", err)
	}
	if message.GetError() != nil {
		t.Fatal("error must be nil when the observation carries none")
	}
	if len(message.GetGpuAllocations()) != 0 || len(message.GetPortAllocations()) != 0 || len(message.GetContainers()) != 0 {
		t.Fatalf("allocations/containers must be empty: %v", message)
	}
	if message.GetPhase() != platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_READY {
		t.Fatalf("phase = %v", message.GetPhase())
	}
}

func TestToProtobufReplicaStatusLeavesStartedAtUnsetWhenNil(t *testing.T) {
	status := fullStatusObservation()
	status.Containers[0].StartedAt = nil
	message, err := ToProtobufReplicaStatus(status)
	if err != nil {
		t.Fatalf("ToProtobufReplicaStatus() error = %v", err)
	}
	if message.GetContainers()[0].GetStartedAt() != nil {
		t.Fatal("started_at must stay unset when the observation carries no start time")
	}
}

func TestToProtobufReplicaStatusFailsLoudlyOnAnUnknownPhaseName(t *testing.T) {
	status := fullStatusObservation()
	status.Phase = "INFERENCE_SERVICE_REPLICA_PHASE_NOT_A_PHASE"
	_, err := ToProtobufReplicaStatus(status)
	if err == nil {
		t.Fatal("an unknown phase name must fail loudly")
	}
	if !strings.Contains(err.Error(), "INFERENCE_SERVICE_REPLICA_PHASE_NOT_A_PHASE") {
		t.Fatalf("error = %v, want it to name the unknown phase", err)
	}
	if !strings.Contains(err.Error(), "replica-1") {
		t.Fatalf("error = %v, want it to name the replica", err)
	}
}

func TestToProtobufReplicaStatusFailsLoudlyOnUnknownContainerEnumNames(t *testing.T) {
	status := fullStatusObservation()
	status.Containers[0].State = "CONTAINER_STATE_NOT_A_STATE"
	if _, err := ToProtobufReplicaStatus(status); err == nil || !strings.Contains(err.Error(), "CONTAINER_STATE_NOT_A_STATE") {
		t.Fatalf("unknown container state error = %v, want it to fail loudly naming the state", err)
	}
	status = fullStatusObservation()
	status.Containers[0].Health = "CONTAINER_HEALTH_NOT_A_HEALTH"
	if _, err := ToProtobufReplicaStatus(status); err == nil || !strings.Contains(err.Error(), "CONTAINER_HEALTH_NOT_A_HEALTH") {
		t.Fatalf("unknown container health error = %v, want it to fail loudly naming the health", err)
	}
	// The failure names the replica whose container could not be mapped.
	if _, err := ToProtobufReplicaStatus(status); err == nil || !strings.Contains(err.Error(), "replica-1") {
		t.Fatalf("error = %v, want it to name the replica", err)
	}
}

func TestToProtobufPortAllocationFailsLoudlyOnUnknownEnumNames(t *testing.T) {
	port := portAllocationObservation{ContainerPort: 80, Protocol: "TRANSPORT_PROTOCOL_ICMP", Exposure: "INGRESS_EXPOSURE_GATEWAY"}
	if _, err := toProtobufPortAllocation(port); err == nil || !strings.Contains(err.Error(), "TRANSPORT_PROTOCOL_ICMP") {
		t.Fatalf("unknown protocol error = %v, want it to fail loudly naming the protocol", err)
	}
	port = portAllocationObservation{ContainerPort: 80, Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_EVERYWHERE"}
	if _, err := toProtobufPortAllocation(port); err == nil || !strings.Contains(err.Error(), "INGRESS_EXPOSURE_EVERYWHERE") {
		t.Fatalf("unknown exposure error = %v, want it to fail loudly naming the exposure", err)
	}
}

func TestToProtobufResourceResultMapsEveryField(t *testing.T) {
	result, err := ToProtobufResourceResult(resourceResultObservation{
		ResourceID:   "replica-1",
		ResourceKind: replicaResourceKind,
		Phase:        "RESOURCE_PHASE_IN_PROGRESS",
		Error:        &replicaError{Code: "some-code", Message: "the reason", Context: map[string]string{"k": "v"}},
	})
	if err != nil {
		t.Fatalf("ToProtobufResourceResult() error = %v", err)
	}
	if result.GetResourceId() != "replica-1" {
		t.Fatalf("resource_id = %q", result.GetResourceId())
	}
	if result.GetKind() != platformv1.ResourceKind_RESOURCE_KIND_INFERENCE_SERVICE_REPLICA {
		t.Fatalf("kind = %v, want the replica kind (mapped by name)", result.GetKind())
	}
	if result.GetPhase() != platformv1.ResourcePhase_RESOURCE_PHASE_IN_PROGRESS {
		t.Fatalf("phase = %v, want IN_PROGRESS (mapped by name)", result.GetPhase())
	}
	if result.GetError().GetCode() != "some-code" || result.GetError().GetContext()["k"] != "v" {
		t.Fatalf("error = %v, want the complete detail", result.GetError())
	}

	// Without an error the message carries none.
	bare, err := ToProtobufResourceResult(resourceResultFrom(StatusObservation{
		InferenceServiceReplicaID: "replica-1",
		Phase:                     PhaseReady,
	}))
	if err != nil {
		t.Fatalf("ToProtobufResourceResult() error = %v", err)
	}
	if bare.GetError() != nil {
		t.Fatal("error must be nil when the result carries none")
	}
	if bare.GetPhase() != platformv1.ResourcePhase_RESOURCE_PHASE_READY {
		t.Fatalf("phase = %v", bare.GetPhase())
	}
}

func TestToProtobufResourceResultFailsLoudlyOnUnknownEnumNames(t *testing.T) {
	result := resourceResultObservation{ResourceID: "replica-1", ResourceKind: "RESOURCE_KIND_NOT_A_KIND", Phase: "RESOURCE_PHASE_READY"}
	if _, err := ToProtobufResourceResult(result); err == nil || !strings.Contains(err.Error(), "RESOURCE_KIND_NOT_A_KIND") {
		t.Fatalf("unknown kind error = %v, want it to fail loudly naming the kind", err)
	}
	result = resourceResultObservation{ResourceID: "replica-1", ResourceKind: replicaResourceKind, Phase: "RESOURCE_PHASE_NOT_A_PHASE"}
	if _, err := ToProtobufResourceResult(result); err == nil || !strings.Contains(err.Error(), "RESOURCE_PHASE_NOT_A_PHASE") {
		t.Fatalf("unknown phase error = %v, want it to fail loudly naming the phase", err)
	}
}
