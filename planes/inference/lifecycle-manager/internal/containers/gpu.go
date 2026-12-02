package containers

import (
	"fmt"
	"slices"
	"sort"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// GPUDeviceMapping is how the GPUs one container was given reach it on the
// daemon the container is created against: built by GPUDeviceMappingFor and
// carried into the container's start as it is. Its zero value maps no GPU.
// A caller holds it as the fact that the node's GPUs were put the way this
// daemon takes them, and builds nothing from it.
type GPUDeviceMapping struct {
	// requests is the runtime's own host configuration fragment (the
	// adapter's words); nil maps no GPU.
	requests map[string]any
	// markers are the device paths a container given these GPUs sees.
	markers []string
	// deviceIDs are the ids the GPUs are requested by, in the order their
	// owner named them.
	deviceIDs []string
}

// DeviceIDs are the ids the mapped GPUs are requested by, in the order their
// owner named them: each GPU's driver id when the driver stated one, this
// node's id otherwise. Empty when the mapping maps no GPU by id.
func (m GPUDeviceMapping) DeviceIDs() []string {
	return slices.Clone(m.deviceIDs)
}

// hostConfig is a fresh copy of the mapping's host configuration fragment,
// for one create request to extend.
func (m GPUDeviceMapping) hostConfig() map[string]any {
	hostConfig := make(map[string]any, len(m.requests))
	for key, value := range m.requests {
		hostConfig[key] = value
	}
	return hostConfig
}

// GPUDeviceMappingFor maps GPUs into a container the way the daemon takes
// them, shared by full container verification, the replica executor and
// the GPU metrics exporter, so all three put a GPU into a container the
// same way.
//
// NVIDIA's registered-runtime route uses HostConfig.Runtime="nvidia" and a
// DeviceRequests entry with Driver="nvidia". The CDI route (Docker's native
// CDI, and Podman, which registers no nvidia runtime) uses Driver="cdi" and
// fully-qualified nvidia.com/gpu=<UUID> IDs. AMD uses the
// Docker Devices mapping for /dev/kfd and /dev/dri.
func GPUDeviceMappingFor(devices []domain.ComputeDevice, daemon DaemonFacts) (GPUDeviceMapping, error) {
	gpus := gpuDevices(devices)
	vendors := map[string]bool{}
	vendorless := 0
	for _, device := range gpus {
		if device.Vendor == nil || *device.Vendor == "" {
			// A GPU the inventory cannot name a vendor for is a refusal,
			// never a silent non-attachment: the node would start a
			// container that asked for GPUs and received none, and every
			// check that reads the same inventory would pass it -- the
			// exact shape of a workload that runs CPU-only with no
			// operator-visible reason.
			vendorless++
			continue
		}
		vendors[*device.Vendor] = true
	}
	if vendorless > 0 {
		return GPUDeviceMapping{}, fmt.Errorf(
			"this node's GPU inventory reports %d GPU(s) without a vendor, so the node cannot pass them through to containers. "+
				"This is a defect in the node's own GPU inventory, not a configuration problem; an error report has been generated, "+
				"so contact support with the error report id if it repeats",
			vendorless)
	}
	hostConfig := map[string]any{}
	var markers []string
	var requestedIDs []string

	var nvidiaDevices []domain.ComputeDevice
	for _, device := range gpus {
		if device.Vendor != nil && *device.Vendor == "nvidia" {
			nvidiaDevices = append(nvidiaDevices, device)
		}
	}
	if len(nvidiaDevices) > 0 {
		deviceIDs := make([]string, 0, len(nvidiaDevices))
		for _, device := range nvidiaDevices {
			id := device.ComputeDeviceID
			if device.ProviderDeviceID != nil && *device.ProviderDeviceID != "" {
				id = *device.ProviderDeviceID
			}
			deviceIDs = append(deviceIDs, id)
		}
		requestedIDs = deviceIDs
		if daemon.RegistersRuntime("nvidia") {
			hostConfig["Runtime"] = "nvidia"
			hostConfig["DeviceRequests"] = []any{map[string]any{
				"Driver":       "nvidia",
				"DeviceIDs":    deviceIDs,
				"Capabilities": []any{[]any{"gpu"}},
			}}
		} else {
			cdiIDs := make([]string, 0, len(deviceIDs))
			for _, id := range deviceIDs {
				cdiIDs = append(cdiIDs, "nvidia.com/gpu="+id)
			}
			hostConfig["DeviceRequests"] = []any{map[string]any{
				"Driver":    "cdi",
				"DeviceIDs": cdiIDs,
			}}
		}
		markers = append(markers, "/dev/nvidia")
	}

	if vendors["amd"] {
		devicesList, _ := hostConfig["Devices"].([]any)
		hostConfig["Devices"] = append(devicesList,
			map[string]any{
				"PathOnHost":        "/dev/kfd",
				"PathInContainer":   "/dev/kfd",
				"CgroupPermissions": "rwm",
			},
			map[string]any{
				"PathOnHost":        "/dev/dri",
				"PathInContainer":   "/dev/dri",
				"CgroupPermissions": "rwm",
			},
		)
		markers = append(markers, "/dev/kfd", "/dev/dri/")
	}

	var unknown []string
	for vendor := range vendors {
		if vendor != "nvidia" && vendor != "amd" {
			unknown = append(unknown, vendor)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return GPUDeviceMapping{}, fmt.Errorf("GPUs from vendor(s) %v cannot be passed through to containers (NVIDIA and AMD GPUs are supported); deploy this service to a node with NVIDIA or AMD GPUs", unknown)
	}
	return GPUDeviceMapping{requests: hostConfig, markers: markers, deviceIDs: requestedIDs}, nil
}

// GPUDevicesByUUID narrows this node's GPUs to the ones named, in the order
// named: the GPUs a replica's deployment plan gives one container. A named
// GPU this node does not report is an error naming it, never a silent
// narrowing to the rest; no names select no GPU.
func GPUDevicesByUUID(devices []domain.ComputeDevice, gpuUUIDs []string) ([]domain.ComputeDevice, error) {
	byUUID := map[string]domain.ComputeDevice{}
	for _, device := range gpuDevices(devices) {
		byUUID[device.ComputeDeviceID] = device
		if device.ProviderDeviceID != nil && *device.ProviderDeviceID != "" {
			byUUID[*device.ProviderDeviceID] = device
		}
	}
	selected := make([]domain.ComputeDevice, 0, len(gpuUUIDs))
	var missing []string
	for _, gpuUUID := range gpuUUIDs {
		device, ok := byUUID[gpuUUID]
		if !ok {
			missing = append(missing, gpuUUID)
			continue
		}
		selected = append(selected, device)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf(
			"the deployment plan gives this container the GPU(s) %v, which this inference node does not report; "+
				"check that the GPU is installed and visible to the node's driver, then restart the replica",
			missing)
	}
	return selected, nil
}

func gpuDevices(devices []domain.ComputeDevice) []domain.ComputeDevice {
	var result []domain.ComputeDevice
	for _, device := range devices {
		if device.Kind != nil && *device.Kind == domain.ComputeDeviceKindGPU {
			result = append(result, device)
		}
	}
	return result
}
