// The GPU allocation checks: a replica holds its GPUs whole, and the
// resolution refuses only what it cannot place — a GPU listed twice, or one
// this inference node does not have. The VRAM drain lives in drain.go.

package reconciliation

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// GPU allocation reason codes.
const (
	gpuUnavailableCode        = "inference-service-replica-gpu-unavailable"
	drainTimeoutCode          = "gpu-vram-drain-timeout"
	gpuMemorySampleFailedCode = "inference-service-replica-gpu-memory-sample-failed"
)

// computeDeviceForGPU is the compute-device information the allocator needs.
type computeDeviceForGPU struct {
	ComputeDeviceID  string
	ProviderDeviceID string
}

// gpuUUIDOf returns the GPU's UUID: the provider's device id, falling back
// to the compute device id.
func gpuUUIDOf(device computeDeviceForGPU) string {
	if device.ProviderDeviceID != "" {
		return device.ProviderDeviceID
	}
	return device.ComputeDeviceID
}

// resolveGPUDevices resolves the spec's GPU UUIDs to compute devices, in
// evaluation order: duplicate UUID, then unknown UUID. A replica holds its
// GPUs whole, so there is no share of a GPU's memory to fit: what else runs
// on a GPU is the drain's to wait out before the engine starts, and the
// GPU mode field is ignored for admission (reserved for MIG).
func resolveGPUDevices(
	replicaID string,
	requestedUUIDs []string,
	computeDevices []computeDeviceForGPU,
) ([]computeDeviceForGPU, error) {
	if len(requestedUUIDs) == 0 {
		return nil, nil
	}

	// The available GPUs, keyed by UUID.
	available := map[string]computeDeviceForGPU{}
	for _, device := range computeDevices {
		available[gpuUUIDOf(device)] = device
	}

	// 1. Duplicate UUIDs.
	counts := map[string]int{}
	for _, uuid := range requestedUUIDs {
		counts[uuid]++
	}
	var duplicates []string
	for uuid, count := range counts {
		if count > 1 {
			duplicates = append(duplicates, uuid)
		}
	}
	if len(duplicates) > 0 {
		sort.Strings(duplicates)
		var details []string
		for _, uuid := range duplicates {
			details = append(details, fmt.Sprintf("GPU %s %d times", uuid, counts[uuid]))
		}
		return nil, &specInvalidError{
			Code: gpuUnavailableCode,
			Message: fmt.Sprintf("Inference service replica %q lists %s; each GPU UUID may appear once.",
				replicaID, strings.Join(details, "; ")),
		}
	}

	var result []computeDeviceForGPU
	for _, uuid := range requestedUUIDs {
		// 2. Unknown UUID.
		device, ok := available[uuid]
		if !ok {
			var sortedAvailable []string
			for key := range available {
				sortedAvailable = append(sortedAvailable, key)
			}
			sort.Strings(sortedAvailable)
			availableList := strings.Join(sortedAvailable, ", ")
			if availableList == "" {
				availableList = "(none)"
			}
			return nil, &specInvalidError{
				Code: gpuUnavailableCode,
				Message: fmt.Sprintf("Inference service replica %q asks for GPU %s, which this inference node does not have. Its GPUs are %s.",
					replicaID, uuid, availableList),
			}
		}
		result = append(result, device)
	}

	return result, nil
}

// formatGiB renders bytes as a GiB value with one decimal, the one spelling
// every drain message uses.
func formatGiB(bytes int64) string {
	return fmt.Sprintf("%.1f GiB", float64(bytes)/(1024*1024*1024))
}

// gpuMemorySampler samples the used VRAM per GPU UUID. A GPU the sampler
// said nothing about is absent from the returned map.
type gpuMemorySampler func(ctx context.Context) (map[string]int64, error)
