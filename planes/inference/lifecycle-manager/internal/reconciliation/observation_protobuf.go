// The observation→protobuf builders for the replica loop. Enum fields map
// by name through the generated value maps, so a wrong name fails loudly —
// an error naming it — instead of silently mapping to zero.
// inference_gateway_route is deliberately NOT set here: the management
// client copies the tunnel's route status onto the built message.

package reconciliation

import (
	"fmt"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// toProtobufErrorDetail maps one replica error's complete reason onto the
// contract's ErrorDetail: the stable code, the complete sanitized message,
// retryability, and the context map. A nil error maps to a nil detail.
func toProtobufErrorDetail(err *replicaError) *platformv1.ErrorDetail {
	if err == nil {
		return nil
	}
	return &platformv1.ErrorDetail{
		Code:      err.Code,
		Message:   err.Message,
		Retryable: err.Retryable,
		Context:   err.Context,
	}
}

// ToProtobufReplicaStatus maps one replica's status observation onto the
// contract's InferenceServiceReplicaStatus, field by field: the ids, the
// phase by name, the progress percent, the status message, the GPU
// allocations (the spec's allocation, this replica's attributed used VRAM
// and utilization, and the per-GPU other-processes residual — the proto's
// pci_bus_id and MIG fields stay unset), the
// port allocations with protocol and exposure by name and the container
// publishing each, the error when one
// is present, and every container's status with state and health by name,
// the model image it runs, and started_at set only when the observation
// carries it.
func ToProtobufReplicaStatus(status StatusObservation) (*platformv1.InferenceServiceReplicaStatus, error) {
	phase, err := replicaPhaseValue(status.Phase)
	if err != nil {
		return nil, fmt.Errorf("could not map the replica %q phase: %w", status.InferenceServiceReplicaID, err)
	}
	message := &platformv1.InferenceServiceReplicaStatus{
		InferenceServiceReplicaId: status.InferenceServiceReplicaID,
		InferenceServiceId:        status.InferenceServiceID,
		Phase:                     phase,
		ProgressPercent:           uint32(status.ProgressPercent), //nolint:gosec // progress percent is 0-100
		StatusMessage:             status.StatusMessage,
		ConsoleLogStreamId:        status.ConsoleLogStreamID,
	}
	for _, allocation := range status.GPUAllocations {
		message.GpuAllocations = append(message.GpuAllocations, toProtobufGpuAllocation(allocation))
	}
	for _, port := range status.PortAllocations {
		mapped, err := toProtobufPortAllocation(port)
		if err != nil {
			return nil, fmt.Errorf("could not map the replica %q port allocations: %w", status.InferenceServiceReplicaID, err)
		}
		message.PortAllocations = append(message.PortAllocations, mapped)
	}
	for _, container := range status.Containers {
		mapped, err := toProtobufContainerStatus(container)
		if err != nil {
			return nil, fmt.Errorf("could not map the replica %q containers: %w", status.InferenceServiceReplicaID, err)
		}
		message.Containers = append(message.Containers, mapped)
	}
	if status.Error != nil {
		message.Error = toProtobufErrorDetail(status.Error)
	}
	return message, nil
}

// toProtobufGpuAllocation maps one GPU allocation: this replica's attributed used VRAM and utilization samples, and the
// per-GPU residual held by other processes. The proto also carries
// pci_bus_id and the MIG fields; the observation does not have them, so
// they stay unset.
func toProtobufGpuAllocation(allocation gpuAllocationObservation) *platformv1.GpuAllocation {
	return &platformv1.GpuAllocation{
		GpuUuid:                           allocation.GPUUUID,
		VramUsedBytes:                     allocation.VRAMUsedBytes,
		VramUsedByOtherProcessesBytes:     allocation.VRAMUsedByOtherProcessesBytes,
		SmUtilizationPercent:              allocation.SMUtilizationPercent,
		MemoryBandwidthUtilizationPercent: allocation.MemoryBandwidthUtilizationPercent,
		EncoderUtilizationPercent:         allocation.EncoderUtilizationPercent,
		DecoderUtilizationPercent:         allocation.DecoderUtilizationPercent,
	}
}

// toProtobufPortAllocation maps one published container port, the protocol
// and exposure by name.
func toProtobufPortAllocation(port portAllocationObservation) (*platformv1.PortAllocation, error) {
	protocol, err := transportProtocolValue(port.Protocol)
	if err != nil {
		return nil, fmt.Errorf("could not map the container port %d protocol: %w", port.ContainerPort, err)
	}
	exposure, err := ingressExposureValue(port.Exposure)
	if err != nil {
		return nil, fmt.Errorf("could not map the container port %d exposure: %w", port.ContainerPort, err)
	}
	return &platformv1.PortAllocation{
		ContainerPort: port.ContainerPort,
		HostPort:      port.HostPort,
		HostAddress:   port.HostAddress,
		Protocol:      protocol,
		Exposure:      exposure,
		ContainerName: port.ContainerName,
	}, nil
}

// toProtobufContainerStatus maps one container's status, the state and
// health by name; started_at is set only when the observation carries it.
func toProtobufContainerStatus(container ContainerStatusObservation) (*platformv1.ContainerStatus, error) {
	state, err := containerStateValue(container.State)
	if err != nil {
		return nil, fmt.Errorf("could not map the container %q state: %w", container.Name, err)
	}
	health, err := containerHealthValue(container.Health)
	if err != nil {
		return nil, fmt.Errorf("could not map the container %q health: %w", container.Name, err)
	}
	message := &platformv1.ContainerStatus{
		Name:          container.Name,
		State:         state,
		Health:        health,
		ExitCode:      container.ExitCode,
		RestartCount:  container.RestartCount,
		StatusMessage: container.StatusMessage,
		ModelImageId:  container.ModelImageID,

		RuntimeContainerName: container.RuntimeContainerName,
		RuntimeContainerId:   container.RuntimeContainerID,
		RuntimeImageId:       container.RuntimeImageID,
		OomKilled:            container.OOMKilled,
	}
	if container.StartedAt != nil {
		message.StartedAt = timestamppb.New(*container.StartedAt)
	}
	if container.FinishedAt != nil {
		message.FinishedAt = timestamppb.New(*container.FinishedAt)
	}
	return message, nil
}

// ToProtobufResourceResult maps one resource result: the resource id, the
// kind and phase by name, and the error when one is present.
func ToProtobufResourceResult(result resourceResultObservation) (*platformv1.ResourceResult, error) {
	kind, err := resourceKindValue(result.ResourceKind)
	if err != nil {
		return nil, fmt.Errorf("could not map the resource result %q kind: %w", result.ResourceID, err)
	}
	phase, err := resourcePhaseValue(result.Phase)
	if err != nil {
		return nil, fmt.Errorf("could not map the resource result %q phase: %w", result.ResourceID, err)
	}
	return &platformv1.ResourceResult{
		ResourceId: result.ResourceID,
		Kind:       kind,
		Phase:      phase,
		Error:      toProtobufErrorDetail(result.Error),
	}, nil
}

// The enum lookups: by name through the generated value maps, so a wrong
// name fails loudly instead of silently mapping to zero. (The event
// builder's replicaPhaseByName panics on the same breach — it maps values
// the transition engine just produced; these map observation data, so the
// failure is returned to the caller instead.)
func replicaPhaseValue(name string) (platformv1.InferenceServiceReplicaPhase, error) {
	value, ok := platformv1.InferenceServiceReplicaPhase_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not an InferenceServiceReplicaPhase name the contract defines", name)
	}
	return platformv1.InferenceServiceReplicaPhase(value), nil
}

func containerStateValue(name string) (platformv1.ContainerState, error) {
	value, ok := platformv1.ContainerState_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a ContainerState name the contract defines", name)
	}
	return platformv1.ContainerState(value), nil
}

func containerHealthValue(name string) (platformv1.ContainerHealth, error) {
	value, ok := platformv1.ContainerHealth_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a ContainerHealth name the contract defines", name)
	}
	return platformv1.ContainerHealth(value), nil
}

func transportProtocolValue(name string) (platformv1.TransportProtocol, error) {
	value, ok := platformv1.TransportProtocol_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a TransportProtocol name the contract defines", name)
	}
	return platformv1.TransportProtocol(value), nil
}

func ingressExposureValue(name string) (platformv1.IngressExposure, error) {
	value, ok := platformv1.IngressExposure_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not an IngressExposure name the contract defines", name)
	}
	return platformv1.IngressExposure(value), nil
}

func resourceKindValue(name string) (platformv1.ResourceKind, error) {
	value, ok := platformv1.ResourceKind_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a ResourceKind name the contract defines", name)
	}
	return platformv1.ResourceKind(value), nil
}

func resourcePhaseValue(name string) (platformv1.ResourcePhase, error) {
	value, ok := platformv1.ResourcePhase_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a ResourcePhase name the contract defines", name)
	}
	return platformv1.ResourcePhase(value), nil
}
